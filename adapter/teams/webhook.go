package teams

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"slices"
	"strings"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/markdown"
)

// ServeHTTP receives Bot Framework activities. It verifies each request's
// token, hands the activity to the Chat and answers invokes, such as card
// actions and dialogs, with their response.
func (a *Adapter) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	host, err := a.hostOf()
	if err != nil {
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRequestSize))
	if err != nil {
		http.Error(w, "request too large", http.StatusRequestEntityTooLarge)
		return
	}
	var act Activity
	if err := json.Unmarshal(body, &act); err != nil {
		http.Error(w, "invalid activity", http.StatusBadRequest)
		return
	}
	ctx := r.Context()
	if err := a.verify(ctx, r, body, &act); err != nil {
		host.Logger().WarnContext(ctx, "teams: rejected webhook", "error", err)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	a.rememberContext(ctx, host, &act)
	res, err := a.dispatch(ctx, host, &act)
	if err != nil {
		host.Logger().ErrorContext(ctx, "teams: handling activity", "type", act.Type, "name", act.Name, "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if res == nil {
		w.WriteHeader(http.StatusOK)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(res) // the status is sent; a failed write has no one to tell
}

func (a *Adapter) verify(ctx context.Context, r *http.Request, body []byte, act *Activity) error {
	if a.cfg.VerifyRequest != nil {
		if err := a.cfg.VerifyRequest(r, body); err != nil {
			return errors.Join(chat.ErrUnauthorized, err)
		}
		return nil
	}
	return a.verifier.verify(ctx, r.Header.Get("Authorization"), act.ServiceURL, act.ChannelID)
}

// dispatch hands an activity to the Chat and returns the invoke response,
// or nil for an empty 200.
func (a *Adapter) dispatch(ctx context.Context, host chat.Host, act *Activity) (any, error) {
	switch act.Type {
	case "message":
		var submit map[string]any
		if json.Unmarshal(act.Value, &submit) == nil {
			if id, _ := submit["actionId"].(string); id != "" {
				a.cardAction(ctx, host, act, submit)
				return nil, nil
			}
		}
		threadID := act.threadID()
		host.ProcessMessage(ctx, a, threadID, a.message(act, threadID))
	case "messageUpdate":
		if act.channelData().EventType != "editMessage" {
			return nil, nil // undeletes and other updates
		}
		threadID := act.threadID()
		m := a.message(act, threadID)
		// The timestamp is the edit's; Teams doesn't send the original.
		m.Metadata.Edited, m.Metadata.EditedAt = true, m.Metadata.DateSent
		host.ProcessMessageUpdated(ctx, a, threadID, m, nil)
	case "messageReaction":
		a.reactions(ctx, host, act)
	case "invoke":
		return a.invoke(ctx, host, act)
	case "conversationUpdate":
		a.conversationUpdate(ctx, host, act)
	case "installationUpdate":
		a.installationUpdate(ctx, host, act)
	}
	return nil, nil
}

// invoke answers an invoke activity.
func (a *Adapter) invoke(ctx context.Context, host chat.Host, act *Activity) (any, error) {
	var value map[string]any
	_ = json.Unmarshal(act.Value, &value) // a missing or odd value reads as empty
	switch act.Name {
	case "adaptiveCard/action":
		action, _ := value["action"].(map[string]any)
		data, _ := action["data"].(map[string]any)
		if id, _ := data["actionId"].(string); id != "" {
			a.cardAction(ctx, host, act, data)
		}
		// An empty value makes Teams show "Unable to reach app" and retry.
		return map[string]any{"statusCode": 200, "type": "application/vnd.microsoft.activity.message", "value": "OK"}, nil
	case "application/search":
		return a.search(ctx, host, act, value), nil
	case "message/submitAction":
		if value["actionName"] == "feedback" {
			a.feedback(ctx, host, act, value)
		}
		return nil, nil
	case "task/fetch":
		data, _ := value["data"].(map[string]any)
		return a.dialogOpen(ctx, host, act, data), nil
	case "task/submit":
		data, _ := value["data"].(map[string]any)
		return a.dialogSubmit(ctx, host, act, data)
	}
	return nil, nil
}

// cardAction delivers an Action.Submit: a button press, or for the added
// Submit button one action per input.
func (a *Adapter) cardAction(ctx context.Context, host chat.Host, act *Activity, data map[string]any) {
	e := chat.ActionEvent{
		Adapter:   a,
		ThreadID:  act.threadID(),
		MessageID: firstNonEmpty(act.ReplyToID, act.ID),
		User:      a.author(act),
		Raw:       act,
	}
	actionID, _ := data["actionId"].(string)
	if actionID != AutoSubmitActionID {
		e.ActionID = actionID
		e.Value, _ = submitValue(data["value"])
		e.MultiValues = cardMultiValues(data)
		e.Values = singleValues(cardInputValues(data, buttonSubmitKeys), e.MultiValues)
		host.ProcessAction(ctx, e)
		return
	}
	e.MultiValues = cardMultiValues(data)
	e.Values = singleValues(cardInputValues(data, autoSubmitKeys), e.MultiValues)
	for key, v := range data {
		if slices.Contains(autoSubmitKeys, key) {
			continue
		}
		each := e
		each.ActionID = key
		each.Value, _ = submitValue(v)
		host.ProcessAction(ctx, each)
	}
}

// feedback delivers a press of Teams' thumbs-up or thumbs-down buttons as
// the action "message_feedback", valued "positive" or "negative", with any
// comment as the input "feedback".
func (a *Adapter) feedback(ctx context.Context, host chat.Host, act *Activity, value map[string]any) {
	actionValue, _ := value["actionValue"].(map[string]any)
	var v string
	switch actionValue["reaction"] {
	case "like":
		v = "positive"
	case "dislike":
		v = "negative"
	default:
		host.Logger().WarnContext(ctx, "teams: feedback with an unknown reaction")
		return
	}
	e := chat.ActionEvent{
		Adapter:   a,
		ThreadID:  act.threadID(),
		MessageID: act.ReplyToID,
		ActionID:  FeedbackActionID,
		Value:     v,
		User:      a.author(act),
		Raw:       act,
	}
	if raw, ok := actionValue["feedback"].(string); ok && raw != "" {
		var f struct {
			FeedbackText *string `json:"feedbackText"`
		}
		if json.Unmarshal([]byte(raw), &f) == nil && f.FeedbackText != nil {
			if strings.TrimSpace(*f.FeedbackText) != "" {
				e.Values = map[string]string{"feedback": *f.FeedbackText}
			}
		} else {
			host.Logger().WarnContext(ctx, "teams: feedback comment in an unknown format", "length", len(raw))
		}
	}
	host.ProcessAction(ctx, e)
}

// FeedbackActionID is the action ID of presses of Teams' feedback buttons.
const FeedbackActionID = "message_feedback"

// dialogOpen answers a dialog button: it delivers the press as an action
// and waits for a handler to open a dialog with OpenModal.
func (a *Adapter) dialogOpen(ctx context.Context, host chat.Host, act *Activity, data map[string]any) any {
	triggerID := rand.Text()
	opened := make(chan openedDialog, 1)
	a.dialogs.Store(triggerID, opened)
	defer a.dialogs.Delete(triggerID)

	actionID, _ := data["actionId"].(string)
	value, _ := submitValue(data["value"])
	host.ProcessAction(ctx, chat.ActionEvent{
		Adapter:     a,
		ThreadID:    act.threadID(),
		MessageID:   firstNonEmpty(act.ReplyToID, act.ID),
		ActionID:    firstNonEmpty(actionID, "dialog.open"),
		Value:       value,
		Values:      cardInputValues(data, buttonSubmitKeys),
		MultiValues: cardMultiValues(data),
		TriggerID:   triggerID,
		User:        a.author(act),
		Raw:         act,
	})
	timeout := a.cfg.DialogOpenTimeout
	if timeout <= 0 {
		timeout = defaultDialogOpenTimeout
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case d := <-opened:
		return continueResponse(firstNonEmpty(d.modal.Title, "Dialog"), ModalToAdaptiveCard(d.modal, d.contextID, a.emoji))
	case <-timer.C:
		host.Logger().WarnContext(ctx, "teams: no dialog opened for a dialog button", "action", actionID, "timeout", timeout)
	case <-ctx.Done():
	}
	return nil
}

const defaultDialogOpenTimeout = 5 * time.Second

// dialogSubmit delivers a dialog's submission and returns what the dialog
// shows next.
func (a *Adapter) dialogSubmit(ctx context.Context, host chat.Host, act *Activity, data map[string]any) (any, error) {
	s := parseDialogSubmit(data)
	res, err := host.ProcessModalSubmit(ctx, chat.ModalSubmitEvent{
		Adapter:    a,
		CallbackID: s.callbackID,
		ViewID:     act.ID,
		ContextID:  s.contextID,
		Values:     s.values,
		User:       a.author(act),
		Raw:        act,
	})
	if err != nil {
		return nil, err
	}
	if r := taskModuleResponse(res, s.contextID, a.emoji, host.Logger()); r != nil {
		return r, nil
	}
	return nil, nil
}

// search answers an Adaptive Card typeahead with the options of the
// select's handler, found by the select's ID, within 2.5 seconds.
func (a *Adapter) search(ctx context.Context, host chat.Host, act *Activity, value map[string]any) any {
	dataset, _ := value["dataset"].(string)
	query, _ := value["queryText"].(string)
	limit := maxSearchResults
	if opts, ok := value["queryOptions"].(map[string]any); ok {
		if top, ok := opts["top"].(float64); ok && top > 0 && top == float64(int(top)) {
			limit = min(int(top), maxSearchResults)
		}
	}
	results := []Object{}
	if dataset != "" {
		ctx, cancel := context.WithTimeout(ctx, searchTimeout)
		defer cancel()
		groups, err := host.ProcessOptionsLoad(ctx, chat.OptionsLoadEvent{Adapter: a, ActionID: dataset, Query: query, User: a.author(act), Raw: act})
		if err != nil {
			host.Logger().WarnContext(ctx, "teams: loading search options", "action", dataset, "error", err)
		}
		seen := map[string]bool{}
		for _, g := range groups {
			for _, o := range g.Options {
				if len(results) < limit && !seen[o.Value] {
					seen[o.Value] = true
					results = append(results, Object{"title": unicodeEmoji(o.Label, a.emoji), "value": o.Value})
				}
			}
		}
	}
	return Object{"statusCode": 200, "type": "application/vnd.microsoft.search.searchResponse", "value": Object{"results": results}}
}

const (
	searchTimeout    = 2500 * time.Millisecond
	maxSearchResults = 100
)

// reactions delivers the reactions added and removed in an activity.
func (a *Adapter) reactions(ctx context.Context, host chat.Host, act *Activity) {
	threadID := act.threadID()
	user := a.author(act)
	messageID := act.ReplyToID
	if messageID == "" {
		// A reaction to a channel thread's first message names it only in
		// the conversation ID.
		_, messageID, _ = strings.Cut(act.Conversation.ID, ";messageid=")
	}
	deliver := func(rs []Reaction, added bool) {
		for _, r := range rs {
			host.ProcessReaction(ctx, chat.ReactionEvent{
				Adapter:   a,
				ThreadID:  threadID,
				MessageID: messageID,
				Emoji:     a.emoji.FromTeams(r.Type),
				RawEmoji:  r.Type,
				Added:     added,
				User:      user,
				Raw:       act,
			})
		}
	}
	deliver(act.ReactionsAdded, true)
	deliver(act.ReactionsRemoved, false)
}

// conversationUpdate delivers the bot being added to a channel or group
// chat as a MemberJoinedChannelEvent.
func (a *Adapter) conversationUpdate(ctx context.Context, host chat.Host, act *Activity) {
	if !a.isBot(act.Recipient.ID) || act.Conversation.ID == "" || act.ServiceURL == "" {
		return
	}
	added := false
	for _, m := range act.MembersAdded {
		added = added || m.ID == act.Recipient.ID
	}
	t := ThreadID{ConversationID: act.Conversation.ID, ServiceURL: act.ServiceURL, ConversationType: act.conversationType()}
	if !added || t.isPersonal() {
		return
	}
	host.ProcessEvent(ctx, &chat.MemberJoinedChannelEvent{
		Adapter:   a,
		ChannelID: t.String(),
		UserID:    a.BotUserID(),
		InviterID: act.From.ID,
	})
}

// installationUpdate delivers the app being added to or removed from a
// team or chat.
func (a *Adapter) installationUpdate(ctx context.Context, host chat.Host, act *Activity) {
	action := chat.InstallationAction(act.Action)
	switch action {
	case chat.Installed, chat.InstalledByUpgrade, chat.Uninstalled, chat.UninstalledByUpgrade:
	default:
		return
	}
	if !a.isBot(act.Recipient.ID) || act.Conversation.ID == "" {
		return
	}
	e := &chat.InstallationEvent{
		Adapter:        a,
		Action:         action,
		ID:             act.ID,
		ConversationID: act.Conversation.ID,
		TenantID:       act.tenantID(),
		UserID:         act.From.ID,
		Locale:         act.Locale,
		Raw:            act,
	}
	if act.ServiceURL != "" {
		e.ChannelID = ThreadID{ConversationID: act.Conversation.ID, ServiceURL: act.ServiceURL, ConversationType: act.conversationType()}.String()
	}
	host.ProcessEvent(ctx, e)
}

// message builds a chat message from a message activity.
func (a *Adapter) message(act *Activity, threadID string) *chat.Message {
	text := strings.TrimSpace(act.Text)
	formatted := ParseMessage(text)
	m := &chat.Message{
		ID:        act.ID,
		ThreadID:  threadID,
		Text:      markdown.PlainText(formatted),
		Formatted: formatted,
		Raw:       act,
		Author:    a.author(act),
		Metadata:  chat.MessageMetadata{DateSent: act.timestamp()},
		// Teams names the bot's mentions in entities, so the Chat need not
		// guess from "@name", which would also match other bots whose names
		// start with the bot's.
		MentionChecked: true,
	}
	for _, e := range act.Entities {
		if e.Type == "mention" && e.Mentioned != nil && a.isBot(e.Mentioned.ID) {
			m.IsMention = true
		}
	}
	for _, att := range act.Attachments {
		if att.ContentType == adaptiveCardType || att.ContentType == "text/html" && att.ContentURL == "" {
			continue
		}
		m.Attachments = append(m.Attachments, a.attachment(att))
	}
	return m
}

// author describes an activity's sender.
func (a *Adapter) author(act *Activity) chat.Author {
	author := chat.Author{
		UserID:   firstNonEmpty(act.From.ID, "unknown"),
		UserName: firstNonEmpty(act.From.Name, "unknown"),
		FullName: firstNonEmpty(act.From.Name, "unknown"),
		IsMe:     a.isBot(act.From.ID),
	}
	if strings.EqualFold(act.From.Role, "bot") || strings.HasPrefix(act.From.ID, botIDPrefix) || author.IsMe {
		author.IsBot = chat.Bot
	}
	return author
}

// attachment describes a file sent with a message. Teams file links are
// public download URLs or need the bot's token, so Fetch sends the token
// only to Bot Framework hosts.
func (a *Adapter) attachment(att ActivityAttachment) chat.Attachment {
	c := chat.Attachment{
		Type:     attachmentType(att.ContentType),
		URL:      att.ContentURL,
		Name:     att.Name,
		MIMEType: att.ContentType,
	}
	if att.ContentType == "application/vnd.microsoft.teams.file.download.info" {
		var info struct {
			DownloadURL string `json:"downloadUrl"`
			FileType    string `json:"fileType"`
		}
		if json.Unmarshal(att.Content, &info) == nil && info.DownloadURL != "" {
			c.URL, c.Type, c.MIMEType = info.DownloadURL, chat.AttachmentFile, fileTypeMIME(info.FileType)
			if strings.HasPrefix(c.MIMEType, "image/") {
				c.Type = chat.AttachmentImage
			}
		}
	}
	if c.URL != "" {
		url := c.URL
		c.Fetch = func(ctx context.Context) (io.ReadCloser, error) { return a.download(ctx, url) }
	}
	return c
}

// fileTypeMIME returns the MIME type of a Teams file type, which is a file
// name extension such as "pdf", or "" when it is not known.
func fileTypeMIME(fileType string) string {
	if fileType == "" {
		return ""
	}
	t := mime.TypeByExtension("." + strings.ToLower(fileType))
	t, _, _ = strings.Cut(t, ";")
	return t
}

// rememberContext stores what later calls need to know about the sender:
// the service URL and tenant to open a DM with them. Like the other caches
// of the adapter, a failure is logged, not returned: the message itself is
// still delivered.
func (a *Adapter) rememberContext(ctx context.Context, host chat.Host, act *Activity) {
	if act.From.ID == "" {
		return
	}
	set := func(key, value string) {
		if value == "" {
			return
		}
		raw, _ := json.Marshal(value)
		if err := host.State().Set(ctx, key, raw, contextTTL); err != nil {
			host.Logger().WarnContext(ctx, "teams: caching user context", "key", key, "error", err)
		}
	}
	set(serviceURLKey(act.From.ID), act.ServiceURL)
	set(tenantKey(act.From.ID), act.tenantID())
	set("teams:aadObjectId:"+act.From.ID, act.From.AADObjectID)
}

// contextTTL is how long a user's service URL and tenant are remembered.
const contextTTL = 30 * 24 * time.Hour

func serviceURLKey(userID string) string { return "teams:serviceUrl:" + userID }
func tenantKey(userID string) string     { return "teams:tenantId:" + userID }

// stateString reads a JSON string from the state store; a missing key is "".
func stateString(ctx context.Context, s chat.StateStore, key string) (string, error) {
	raw, err := s.Get(ctx, key)
	if err != nil || raw == nil {
		return "", err
	}
	var v string
	if err := json.Unmarshal(raw, &v); err != nil {
		return "", err
	}
	return v, nil
}

// maxRequestSize caps a webhook request's body.
const maxRequestSize = 4 << 20
