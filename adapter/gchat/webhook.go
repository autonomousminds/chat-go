package gchat

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/internal/httpbody"
	"github.com/autonomousminds/chat-go/internal/utf16"
	"github.com/autonomousminds/chat-go/markdown"
)

// maxBodySize caps the size of a webhook request.
const maxBodySize = 4 << 20

// ServeHTTP receives Google Chat events and Pub/Sub pushes of Workspace
// Events on one endpoint. Each kind is verified by its own verifier, so
// that a request cannot pass as the kind that is not checked.
func (a *Adapter) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	host, err := a.hostOf()
	if err != nil {
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	body, ok := httpbody.Read(w, r, maxBodySize)
	if !ok {
		return
	}
	ctx := r.Context()
	var push PubSubPush
	if err := json.Unmarshal(body, &push); err != nil {
		http.Error(w, "invalid JSON", http.StatusBadRequest)
		return
	}
	if push.Message.Data != "" && push.Subscription != "" {
		if err := a.checkPush(ctx, r); err != nil {
			host.Logger().WarnContext(ctx, "gchat: refused a Pub/Sub push", "error", err)
			refuse(w, err)
			return
		}
		if err := a.handlePush(ctx, host, &push); err != nil {
			host.Logger().ErrorContext(ctx, "gchat: handling a Pub/Sub push", "error", err)
			http.Error(w, "cannot handle the push now", http.StatusServiceUnavailable) // Pub/Sub sends it again
			return
		}
		writeJSON(w, map[string]bool{"success": true})
		return
	}

	if err := a.checkWebhook(ctx, r); err != nil {
		host.Logger().WarnContext(ctx, "gchat: refused a webhook", "error", err)
		refuse(w, err)
		return
	}
	a.learnEndpoint(r)
	e, err := decodeEvent(body)
	if err != nil {
		http.Error(w, "invalid event", http.StatusBadRequest)
		return
	}
	if e != nil {
		if err := a.handleEvent(ctx, host, e); err != nil {
			http.Error(w, "service unavailable", http.StatusServiceUnavailable)
			return
		}
	}
	// An empty object acknowledges the event without a synchronous reply.
	writeJSON(w, struct{}{})
}

// refuse answers a request that failed verification. When the signing keys
// could not be fetched the sender should try again, so that is not a 401.
func refuse(w http.ResponseWriter, err error) {
	if errors.Is(err, chat.ErrUnauthorized) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	http.Error(w, "cannot verify the request now", http.StatusServiceUnavailable)
}

// decodeEvent decodes an interaction event in the add-on format or, for a
// Chat app that is not an add-on, the legacy one. It returns nil for an
// event the adapter does not handle.
func decodeEvent(body []byte) (*Event, error) {
	var e Event
	if err := json.Unmarshal(body, &e); err != nil {
		return nil, err
	}
	if e.Chat != nil || e.CommonEventObject != nil {
		return &e, nil
	}
	var legacy legacyEvent
	if err := json.Unmarshal(body, &legacy); err != nil {
		return nil, err
	}
	return legacy.addOn(), nil
}

// checkPush verifies a Pub/Sub push, or lets it through when verification
// is disabled.
func (a *Adapter) checkPush(ctx context.Context, r *http.Request) error {
	switch {
	case a.cfg.PubSubAudience != "":
		return a.verifyPush(ctx, r)
	case a.cfg.DisableSignatureVerification:
		return nil
	}
	return fmt.Errorf("%w: PubSubAudience is not set", chat.ErrUnauthorized)
}

// checkWebhook verifies a direct webhook, or lets it through when
// verification is disabled.
func (a *Adapter) checkWebhook(ctx context.Context, r *http.Request) error {
	switch {
	case a.cfg.ProjectNumber != "" || a.cfg.EndpointURL != "":
		return a.verifyWebhook(ctx, r)
	case a.cfg.DisableSignatureVerification:
		return nil
	}
	return fmt.Errorf("%w: neither ProjectNumber nor EndpointURL is set", chat.ErrUnauthorized)
}

// learnEndpoint remembers the URL of a verified request as the function of
// card buttons, when EndpointURL is not set. It is never used to verify a
// token: the Host header is the caller's to choose.
func (a *Adapter) learnEndpoint(r *http.Request) {
	if a.cfg.EndpointURL != "" {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.endpoint != "" {
		return
	}
	scheme := "http"
	if r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https" {
		scheme = "https"
	}
	a.endpoint = scheme + "://" + r.Host + r.URL.RequestURI()
}

// handleEvent dispatches a direct Google Chat event.
func (a *Adapter) handleEvent(ctx context.Context, host chat.Host, e *Event) error {
	if e.Chat == nil && e.CommonEventObject == nil {
		return nil
	}
	if e.Chat != nil && e.Chat.AddedToSpacePayload != nil {
		space := e.Chat.AddedToSpacePayload.Space.Name
		host.Go(ctx, func(ctx context.Context) error { return a.EnsureSpaceSubscription(ctx, space) })
	}
	clicked := e.Chat != nil && e.Chat.ButtonClickedPayload != nil
	if clicked || e.CommonEventObject != nil && e.CommonEventObject.InvokedFunction != "" {
		return a.handleClick(ctx, host, e)
	}
	if e.Chat != nil && e.Chat.MessagePayload != nil {
		p := e.Chat.MessagePayload
		if p.Space.saysType() {
			a.spaces.learn(p.Space.Name, p.Space.isDM(false))
		}
		if space := p.Space.Name; space != "" && e.Chat.AddedToSpacePayload == nil {
			// A subscription that has lapsed or is suspended sends nothing that
			// would renew it, but a mention still arrives.
			host.Go(ctx, func(ctx context.Context) error { return a.EnsureSpaceSubscription(ctx, space) })
		}
		threadID := a.eventThreadID(&p.Space, &p.Message)
		if err := a.users.set(ctx, p.Message.Sender); err != nil {
			host.Logger().WarnContext(ctx, "gchat: caching the sender", "error", err)
		}
		return host.ProcessMessage(ctx, a, threadID, a.parseMessage(&p.Message, threadID, p.Message.senderName(), p.Message.senderEmail(), e))
	}
	return nil
}

// handleClick delivers a card button press or selection as an action. For
// an HTTP endpoint app the action's ID is in the "actionId" parameter,
// since the function is the endpoint; otherwise it is the function.
func (a *Adapter) handleClick(ctx context.Context, host chat.Host, e *Event) error {
	var params map[string]string
	var invoked string
	if c := e.CommonEventObject; c != nil {
		params, invoked = c.Parameters, c.InvokedFunction
	}
	actionID := cmp.Or(params["actionId"], invoked)
	if actionID == "" {
		host.Logger().DebugContext(ctx, "gchat: card click without an action ID")
		return nil
	}
	var space *Space
	var msg *Message
	var user *User
	if e.Chat != nil {
		user = e.Chat.User
		if p := e.Chat.ButtonClickedPayload; p != nil {
			space, msg = &p.Space, &p.Message
			if p.User != nil {
				user = p.User
			}
		}
	}
	if space == nil || space.Name == "" {
		host.Logger().WarnContext(ctx, "gchat: card click without a space", "action", actionID)
		return nil
	}
	values, multi := formValues(e)
	value, ok := params["value"]
	if !ok && len(multi[actionID]) > 0 {
		value = multi[actionID][0]
	}
	ev := chat.ActionEvent{
		Adapter:     a,
		ThreadID:    a.eventThreadID(space, msg),
		ActionID:    actionID,
		Value:       value,
		Values:      values,
		MultiValues: multi,
		User:        author(user, false),
		Raw:         e,
	}
	if msg != nil {
		ev.MessageID = msg.Name
	}
	return host.ProcessAction(ctx, ev)
}

// formValues returns the card's inputs: each input's first value, and all
// its values, for checkboxes and multi-selects.
func formValues(e *Event) (map[string]string, map[string][]string) {
	if e.CommonEventObject == nil || len(e.CommonEventObject.FormInputs) == 0 {
		return nil, nil
	}
	single, multi := map[string]string{}, map[string][]string{}
	for id, input := range e.CommonEventObject.FormInputs {
		if input.StringInputs == nil {
			continue
		}
		v := input.StringInputs.Value
		multi[id] = v
		if len(v) > 0 {
			single[id] = v[0]
		}
	}
	return single, multi
}

// pushEventTypes are the Workspace Events the adapter handles; others are
// acknowledged unread. A batch, which Google sends in place of several
// events that happen close together, whether or not the subscription names
// it, maps to the type of the events in it.
var pushEventTypes = map[string]string{
	"google.workspace.chat.message.v1.created":       "google.workspace.chat.message.v1.created",
	"google.workspace.chat.message.v1.batchCreated":  "google.workspace.chat.message.v1.created",
	"google.workspace.chat.reaction.v1.created":      "google.workspace.chat.reaction.v1.created",
	"google.workspace.chat.reaction.v1.batchCreated": "google.workspace.chat.reaction.v1.created",
	"google.workspace.chat.reaction.v1.deleted":      "google.workspace.chat.reaction.v1.deleted",
	"google.workspace.chat.reaction.v1.batchDeleted": "google.workspace.chat.reaction.v1.deleted",
}

// handlePush dispatches a Workspace Events notification. A push that cannot
// be decoded is logged and acknowledged, since Pub/Sub would only send it
// again. An error means that the push should be sent again: what was dispatched
// already is then a duplicate.
func (a *Adapter) handlePush(ctx context.Context, host chat.Host, push *PubSubPush) error {
	if t := push.Message.Attributes["ce-type"]; t == subscriptionReminder || t == subscriptionSuspended {
		name := strings.TrimPrefix(push.Message.Attributes["ce-subject"], "//workspaceevents.googleapis.com/")
		return a.handleLifecycle(ctx, host, t, name)
	}
	if t := push.Message.Attributes["ce-type"]; t != "" && pushEventTypes[t] == "" {
		return nil
	}
	events, err := decodeEvents(push)
	if err != nil {
		host.Logger().WarnContext(ctx, "gchat: undecodable Pub/Sub push", "subscription", push.Subscription, "error", err)
		return nil
	}
	// Complete every message and find out about its space before dispatching
	// any.
	dms := make([]bool, len(events))
	for i, n := range events {
		if n.Message == nil {
			continue
		}
		if n.Message, err = a.completeMessage(ctx, n.Message); err != nil {
			return err
		}
		if n.Message == nil {
			host.Logger().WarnContext(ctx, "gchat: a pushed message can't be read", "subscription", push.Subscription, "event", n.EventID)
			continue
		}
		described := n.Message.Space
		if n.Space.saysType() {
			described = n.Space
		}
		if dms[i], err = a.inDM(ctx, described, n.spaceName()); err != nil {
			return err
		}
	}
	var failed error
	for i, n := range events {
		if n.Message != nil {
			failed = errors.Join(failed, a.handlePushedMessage(ctx, host, n, dms[i]))
		}
		if n.Reaction != nil {
			host.Go(ctx, func(ctx context.Context) error { return a.handleReaction(ctx, host, n) })
		}
	}
	return failed
}

// completeMessage returns a pushed message, fetching it when the push has
// only its name, as from a subscription made without includeResource.
// Delivered as it is, it would be empty and have the webhook's copy dropped
// as a duplicate. It returns nil when the app can't read the message.
func (a *Adapter) completeMessage(ctx context.Context, m *Message) (*Message, error) {
	if m.Sender != nil || m.CreateTime != "" {
		return m, nil
	}
	if !messageNamePattern.MatchString(m.Name) {
		return nil, nil
	}
	var full Message
	err := a.call(ctx, asBot, request{op: "spaces.messages.get", method: http.MethodGet, url: a.api + resourcePath(m.Name)}, &full)
	if isUnreadable(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &full, nil
}

// handlePushedMessage delivers a message from a Workspace Events
// notification. dm says whether it is in a direct message.
func (a *Adapter) handlePushedMessage(ctx context.Context, host chat.Host, n *Notification, dm bool) error {
	space := n.spaceName()
	if space != "" {
		host.Go(ctx, func(ctx context.Context) error { return a.EnsureSpaceSubscription(ctx, space) })
	}
	threadID := conversationID(space, n.Message.threadName(), dm)
	// Pub/Sub messages carry no display names: they come from the cache.
	// Names are cosmetic, so a failed lookup falls back.
	name, email, err := a.users.resolve(ctx, n.Message.senderID(), n.Message.senderName(), a.cfg.BotUserID, a.UserName())
	if err != nil {
		host.Logger().WarnContext(ctx, "gchat: looking up the sender", "error", err)
		name = strings.Replace(n.Message.senderID(), "users/", "User ", 1)
	}
	return host.ProcessMessage(ctx, a, threadID, a.parseMessage(n.Message, threadID, name, cmp.Or(n.Message.senderEmail(), email), n))
}

// handleReaction delivers a reaction. It fetches the message to find its
// thread, which the notification does not say.
func (a *Adapter) handleReaction(ctx context.Context, host chat.Host, n *Notification) error {
	r, space := n.Reaction, n.spaceName()
	messageName, _, _ := strings.Cut(r.Name, "/reactions/")
	if !messageNamePattern.MatchString(messageName) {
		messageName = ""
	}
	var msg *Message
	if messageName != "" {
		var fetched Message
		if err := a.call(ctx, asBot, request{op: "spaces.messages.get", method: http.MethodGet, url: a.api + resourcePath(messageName)}, &fetched); err != nil {
			// The reaction is still worth delivering, at the space's top level.
			host.Logger().WarnContext(ctx, "gchat: fetching a reacted-to message", "message", messageName, "error", err)
		} else {
			msg = &fetched
		}
	}
	var thread string
	var msgSpace *Space
	if msg != nil {
		if msg.Thread != nil {
			thread = msg.Thread.Name
		}
		msgSpace = msg.Space
		space = cmp.Or(space, spaceOf(msg))
	}
	if n.Space.saysType() {
		msgSpace = n.Space
	}
	dm, err := a.inDM(ctx, msgSpace, space)
	if err != nil {
		host.Logger().WarnContext(ctx, "gchat: looking up a reaction's space", "space", space, "error", err)
	}
	userID := "unknown"
	var user User
	if r.User != nil {
		user = *r.User
		userID = cmp.Or(user.Name, userID)
	}
	who := author(&user, a.isSelf(&user))
	if cached, err := a.users.get(ctx, userID); err != nil {
		host.Logger().WarnContext(ctx, "gchat: looking up the reacting user", "error", err)
	} else if cached != nil {
		// Pub/Sub sends neither the name nor the email.
		who.Email = cached.Email
		if user.DisplayName == "" && cached.DisplayName != "" {
			who.UserName, who.FullName = cached.DisplayName, cached.DisplayName
		}
	}
	emoji, raw := a.reactionEmoji(r)
	_ = host.ProcessReaction(ctx, chat.ReactionEvent{
		Adapter:   a,
		ThreadID:  conversationID(space, thread, dm),
		MessageID: messageName,
		Emoji:     emoji,
		RawEmoji:  raw,
		Added:     strings.HasSuffix(n.EventType, ".created"),
		User:      who,
		Raw:       n,

		DeliveryID: n.EventID,
	}) // a failure went to Config.OnError
	return nil
}

// reactionEmoji returns the emoji of r and its form in Google Chat. For an
// organization's own emoji that is its name between colons, or its resource
// name when Google Chat leaves the first out.
func (a *Adapter) reactionEmoji(r *Reaction) (emoji chat.Emoji, raw string) {
	c := r.Emoji.CustomEmoji
	if c == nil {
		return a.emoji.FromUnicode(r.Emoji.Unicode), r.Emoji.Unicode
	}
	raw = cmp.Or(c.EmojiName, c.Name)
	return chat.Emoji(strings.Trim(raw, ":")), raw
}

// decodeEvents decodes the events a Pub/Sub push carries: one, or each of a
// batch as if it had been pushed alone.
func decodeEvents(push *PubSubPush) ([]*Notification, error) {
	n, err := DecodePush(push)
	if err != nil {
		return nil, err
	}
	single := pushEventTypes[n.EventType]
	if single == n.EventType {
		return []*Notification{n}, nil
	}
	data, err := base64.StdEncoding.DecodeString(push.Message.Data)
	if err != nil {
		return nil, fmt.Errorf("gchat: push data: %w", err)
	}
	var batch struct {
		Messages []struct {
			Message *Message `json:"message"`
		} `json:"messages"`
		Reactions []struct {
			Reaction *Reaction `json:"reaction"`
		} `json:"reactions"`
	}
	if err := json.Unmarshal(data, &batch); err != nil {
		return nil, fmt.Errorf("gchat: push data: %w", err)
	}
	var events []*Notification
	add := func(name string, m *Message, r *Reaction) {
		e := *n
		e.EventType, e.EventID = single, n.EventID+"|"+name
		e.Message, e.Reaction = m, r
		events = append(events, &e)
	}
	for _, m := range batch.Messages {
		if m.Message != nil {
			add(m.Message.Name, m.Message, nil)
		}
	}
	for _, r := range batch.Reactions {
		if r.Reaction != nil {
			add(r.Reaction.Name, nil, r.Reaction)
		}
	}
	return events, nil
}

// DecodePush decodes the Workspace Events notification a Pub/Sub push
// carries. Its metadata comes from the push's CloudEvents attributes. The
// notification of a batch of events has only the metadata.
func DecodePush(push *PubSubPush) (*Notification, error) {
	data, err := base64.StdEncoding.DecodeString(push.Message.Data)
	if err != nil {
		return nil, fmt.Errorf("gchat: push data: %w", err)
	}
	var payload struct {
		Message  *Message  `json:"message"`
		Reaction *Reaction `json:"reaction"`
		Space    *Space    `json:"space"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		return nil, fmt.Errorf("gchat: push data: %w", err)
	}
	attrs := push.Message.Attributes
	return &Notification{
		Subscription:   push.Subscription,
		TargetResource: attrs["ce-subject"],
		EventID:        cmp.Or(attrs["ce-id"], push.Message.MessageID),
		EventType:      attrs["ce-type"],
		EventTime:      cmp.Or(attrs["ce-time"], push.Message.PublishTime),
		Message:        payload.Message,
		Reaction:       payload.Reaction,
		Space:          payload.Space,
	}, nil
}

// eventThreadID returns the conversation of a message from an event: its
// thread, or the message itself when it has none.
func (a *Adapter) eventThreadID(space *Space, msg *Message) string {
	var thread string
	var msgSpace *Space
	if msg != nil {
		thread, msgSpace = msg.threadName(), msg.Space
	}
	return conversationID(space.Name, thread, space.isDM(msgSpace.isDM(false)))
}

// parseMessage converts a Google Chat message in threadID. name and email
// are the sender's, which Pub/Sub and fetched messages lack.
func (a *Adapter) parseMessage(m *Message, threadID, name, email string, raw any) *chat.Message {
	formatted := ParseMessage(a.normalizeMentions(m))
	isMention, checked := a.mentionsBot(m)
	sender := author(m.Sender, a.isSelf(m.Sender))
	sender.UserName, sender.FullName = cmp.Or(name, "unknown"), cmp.Or(name, "unknown")
	sender.Email = email
	out := &chat.Message{
		ID:             m.Name,
		ThreadID:       threadID,
		Text:           markdown.PlainText(formatted),
		Formatted:      formatted,
		Raw:            raw,
		Author:         sender,
		Metadata:       chat.MessageMetadata{DateSent: m.created()},
		IsMention:      isMention,
		MentionChecked: checked,
	}
	for _, att := range m.Attachment {
		out.Attachments = append(out.Attachments, a.attachment(att))
	}
	return out
}

// normalizeMentions rewrites mentions of the bot as "@" + UserName, since
// Google Chat writes the app's display name and handlers match the bot's
// name. Only mentions of BotUserID are rewritten.
func (a *Adapter) normalizeMentions(m *Message) string {
	text := m.Text
	var mentions []Annotation
	for _, an := range m.Annotations {
		if a.isBotMention(an) {
			mentions = append(mentions, an)
		}
	}
	// From the end backwards, so each rewrite leaves earlier offsets valid.
	slices.SortStableFunc(mentions, func(x, y Annotation) int { return deref(y.StartIndex, -1) - deref(x.StartIndex, -1) })
	replacement := "@" + a.UserName()
	for _, an := range mentions {
		u := an.UserMention.User
		// Google leaves out a StartIndex of zero.
		atStart := an.StartIndex == nil && strings.HasPrefix(text, "@"+u.DisplayName)
		if (an.StartIndex != nil || atStart) && deref(an.Length, 0) > 0 {
			at := deref(an.StartIndex, 0)
			start, end := utf16.ByteOffset(text, at), utf16.ByteOffset(text, at+*an.Length)
			text = text[:start] + replacement + text[end:]
			continue
		}
		if u.DisplayName != "" {
			text = strings.Replace(text, "@"+u.DisplayName, replacement, 1)
		}
	}
	return text
}

// mentionsBot reports whether the message's mention annotations mention the
// bot, and whether that answer is definitive. Without BotUserID the bot
// cannot be identified: a message mentioning only humans does not mention
// it, and otherwise the Chat looks for "@name" in the text.
func (a *Adapter) mentionsBot(m *Message) (mentioned, checked bool) {
	var mentions []Annotation
	for _, an := range m.Annotations {
		if an.Type == "USER_MENTION" {
			mentions = append(mentions, an)
		}
	}
	if a.cfg.BotUserID == "" {
		onlyHumans := len(mentions) > 0 && !slices.ContainsFunc(mentions, func(an Annotation) bool {
			return an.UserMention == nil || an.UserMention.User == nil || an.UserMention.User.Type != "HUMAN"
		})
		return false, onlyHumans
	}
	return slices.ContainsFunc(mentions, a.isBotMention), true
}

func (a *Adapter) isBotMention(an Annotation) bool {
	return a.cfg.BotUserID != "" && an.Type == "USER_MENTION" &&
		an.UserMention != nil && an.UserMention.User != nil && an.UserMention.User.Name == a.cfg.BotUserID
}

// isSelf reports whether u is the bot. Without BotUserID any app counts, so
// that the bot never answers itself in a loop.
func (a *Adapter) isSelf(u *User) bool {
	if u == nil {
		return false
	}
	if a.cfg.BotUserID != "" {
		return u.Name == a.cfg.BotUserID
	}
	return u.Type == "BOT"
}

// attachment converts a message attachment. Its data is downloaded through
// the media API by its resource name; a download URI alone needs the
// user's own sign-in, so it gives no Fetch.
func (a *Adapter) attachment(att Attachment) chat.Attachment {
	c := chat.Attachment{
		Type:     attachmentType(att.ContentType),
		URL:      att.DownloadURI,
		Name:     att.ContentName,
		MIMEType: att.ContentType,
	}
	meta := map[string]string{}
	if att.DownloadURI != "" {
		meta["url"] = att.DownloadURI
	}
	if att.AttachmentDataRef != nil && att.AttachmentDataRef.ResourceName != "" {
		meta["resourceName"] = att.AttachmentDataRef.ResourceName
	}
	if len(meta) > 0 {
		c.FetchMetadata = meta
	}
	return a.RehydrateAttachment(c)
}

// RehydrateAttachment implements chat.AttachmentRehydrater: it restores
// Fetch from the attachment's resource name.
func (a *Adapter) RehydrateAttachment(att chat.Attachment) chat.Attachment {
	name := att.FetchMetadata["resourceName"]
	if name == "" {
		return att
	}
	att.Fetch = func(ctx context.Context) (io.ReadCloser, error) { return a.download(ctx, name) }
	return att
}

func attachmentType(contentType string) chat.AttachmentType {
	switch {
	case strings.HasPrefix(contentType, "image/"):
		return chat.AttachmentImage
	case strings.HasPrefix(contentType, "video/"):
		return chat.AttachmentVideo
	case strings.HasPrefix(contentType, "audio/"):
		return chat.AttachmentAudio
	}
	return chat.AttachmentFile
}

// author converts a Google Chat user.
func author(u *User, isMe bool) chat.Author {
	if u == nil {
		u = &User{}
	}
	name := cmp.Or(u.DisplayName, "unknown")
	bot := chat.NotBot
	if u.Type == "BOT" {
		bot = chat.Bot
	}
	return chat.Author{
		UserID:   cmp.Or(u.Name, "unknown"),
		UserName: name,
		FullName: name,
		Email:    u.Email,
		IsBot:    bot,
		IsMe:     isMe,
	}
}

// threadName returns the name of the message's thread, or of the message
// itself when it has none.
func (m *Message) threadName() string {
	if m.Thread != nil && m.Thread.Name != "" {
		return m.Thread.Name
	}
	return m.Name
}

func (m *Message) senderID() string {
	if m.Sender == nil {
		return "unknown"
	}
	return cmp.Or(m.Sender.Name, "unknown")
}

func (m *Message) senderName() string {
	if m.Sender == nil {
		return ""
	}
	return m.Sender.DisplayName
}

func (m *Message) senderEmail() string {
	if m.Sender == nil {
		return ""
	}
	return m.Sender.Email
}

func spaceOf(m *Message) string {
	if m.Space != nil {
		return m.Space.Name
	}
	if t, _, ok := strings.Cut(m.Name, "/messages/"); ok {
		return t
	}
	return ""
}

func deref(p *int, fallback int) int {
	if p == nil {
		return fallback
	}
	return *p
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}
