package slack

import (
	"cmp"
	"context"
	"encoding/json"
	"io"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/internal/once"
	"github.com/autonomousminds/chat-go/markdown"
)

// event is the inner event of an Events API request. It holds the fields
// of every event type the adapter handles.
type event struct {
	Type        string `json:"type"`
	Subtype     string `json:"subtype"`
	Channel     string `json:"channel"`
	ChannelType string `json:"channel_type"`
	User        string `json:"user"`
	Username    string `json:"username"`
	BotID       string `json:"bot_id"`
	BotProfile  *struct {
		UserID string `json:"user_id"`
		Name   string `json:"name"`
	} `json:"bot_profile"`
	Text     string `json:"text"`
	TS       string `json:"ts"`
	ThreadTS string `json:"thread_ts"`
	EventTS  string `json:"event_ts"`
	Team     string `json:"team"`
	TeamID   string `json:"team_id"`
	Edited   *struct {
		TS string `json:"ts"`
	} `json:"edited"`
	Files []file `json:"files"`

	// What the message shows, as plain JSON: Slack has many kinds of block,
	// and one of an unexpected shape should not lose the message.
	Blocks      []Block `json:"blocks"`
	Attachments []Block `json:"attachments"`

	// Thread parents in conversations.history
	ReplyCount  int    `json:"reply_count"`
	LatestReply string `json:"latest_reply"`

	// message_changed and message_deleted. Hidden marks an update Slack
	// does not show as an edit.
	Hidden          bool   `json:"hidden"`
	Message         *event `json:"message"`
	PreviousMessage *event `json:"previous_message"`
	DeletedTS       string `json:"deleted_ts"`

	// reaction_added and reaction_removed
	Reaction string `json:"reaction"`
	Item     *struct {
		Type    string `json:"type"`
		Channel string `json:"channel"`
		TS      string `json:"ts"`
	} `json:"item"`

	// assistant_thread_started and assistant_thread_context_changed
	AssistantThread *struct {
		UserID    string `json:"user_id"`
		ChannelID string `json:"channel_id"`
		ThreadTS  string `json:"thread_ts"`
		Context   struct {
			ChannelID        string `json:"channel_id"`
			TeamID           string `json:"team_id"`
			EnterpriseID     string `json:"enterprise_id"`
			ThreadEntryPoint string `json:"thread_entry_point"`
			ForceSearch      bool   `json:"force_search"`
		} `json:"context"`
	} `json:"assistant_thread"`

	// app_home_opened and app_context_changed
	Tab     string          `json:"tab"`
	Context json.RawMessage `json:"context"` // see contextEntities

	// member_joined_channel
	Inviter string `json:"inviter"`

	// agent_session_stopped and agent_session_title_changed
	StreamingMessageTS []string `json:"streaming_message_ts"`
	Title              string   `json:"title"`
	PreviousTitle      string   `json:"previous_title"`

	raw        json.RawMessage // the event as Slack sent it
	deliveryID string          // the ID of the request that brought it
}

// UnmarshalJSON implements json.Unmarshaler. It keeps the event's JSON, which
// becomes the Raw of what the event turns into.
func (ev *event) UnmarshalJSON(data []byte) error {
	type fields event
	if err := json.Unmarshal(data, (*fields)(ev)); err != nil {
		return err
	}
	ev.raw = slices.Clone(data)
	return nil
}

// isEdit reports whether a message_changed event is someone editing the
// message. Slack also sends one when it unfurls a link, detects the
// language, or updates the thread a message starts; then neither what the
// author wrote nor the time of the last edit differs. An app's edit has no
// time, and may change its blocks alone.
func (ev *event) isEdit() bool {
	before, after := ev.PreviousMessage, ev.Message
	if before == nil {
		return !ev.Hidden
	}
	return after.Text != before.Text || after.editedTS() != before.editedTS() ||
		!reflect.DeepEqual(authorParts(after, bodyParts(after)), authorParts(before, bodyParts(before)))
}

func (ev *event) editedTS() string {
	if ev.Edited == nil {
		return ""
	}
	return ev.Edited.TS
}

type file struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Mimetype   string `json:"mimetype"`
	URLPrivate string `json:"url_private"`
	Size       int64  `json:"size"`
	OriginalW  int    `json:"original_w"`
	OriginalH  int    `json:"original_h"`
}

// dispatchEvent hands an event to the Chat. An error means that the Chat did
// not take it. handlesEvent lists the types it knows.
func (a *Adapter) dispatchEvent(ctx context.Context, host chat.Host, ev *event) error {
	switch ev.Type {
	case "message", "app_mention":
		return a.messageEvent(ctx, host, ev)
	case "reaction_added", "reaction_removed":
		return a.reactionEvent(ctx, host, ev)
	}
	if isNew, err := claimEvent(ctx, host, ev.deliveryID); err != nil || !isNew {
		return err
	}
	switch ev.Type {
	case "assistant_thread_started", "assistant_thread_context_changed":
		a.assistantEvent(ctx, host, ev)
	case "agent_session_stopped":
		host.Go(ctx, func(ctx context.Context) error { return a.sessionStopped(ctx, host, ev) })
	case "agent_session_title_changed":
		if ev.ThreadTS != "" {
			host.ProcessEvent(ctx, &AgentSessionTitleChangedEvent{
				Adapter: a, ThreadID: ThreadID{Channel: ev.Channel, ThreadTS: ev.ThreadTS}.String(),
				ChannelID: ev.Channel, ThreadTS: ev.ThreadTS, UserID: ev.User, Title: ev.Title, PreviousTitle: ev.PreviousTitle,
			})
		}
	case "app_home_opened":
		if ev.Tab == "home" || a.cfg.AgentView {
			host.ProcessEvent(ctx, &AppHomeOpenedEvent{
				Adapter: a, ChannelID: ev.Channel, UserID: ev.User, Tab: ev.Tab, Entities: contextEntities(ev.Context),
			})
		}
	case "app_context_changed":
		host.ProcessEvent(ctx, &AppContextChangedEvent{
			Adapter: a, ChannelID: ev.Channel, UserID: ev.User, Entities: contextEntities(ev.Context), Raw: ev.raw,
		})
	case "member_joined_channel":
		host.ProcessEvent(ctx, &chat.MemberJoinedChannelEvent{
			Adapter: a, ChannelID: "slack:" + ev.Channel, UserID: ev.User, InviterID: ev.Inviter,
		})
	}
	return nil
}

// handlesEvent reports whether dispatchEvent does anything with events of
// type typ. The others are not decoded, as Slack gives some of them other
// kinds of value under the same names.
func handlesEvent(typ string) bool {
	switch typ {
	case "message", "app_mention",
		"reaction_added", "reaction_removed",
		"assistant_thread_started", "assistant_thread_context_changed",
		"agent_session_stopped", "agent_session_title_changed",
		"app_home_opened", "app_context_changed",
		"member_joined_channel":
		return true
	}
	return false
}

// ignoredSubtypes are message subtypes that nobody wrote: joins,
// topic changes, pins and the like.
var ignoredSubtypes = map[string]bool{
	"message_replied": true, "channel_join": true, "channel_leave": true,
	"channel_topic": true, "channel_purpose": true, "channel_name": true,
	"channel_archive": true, "channel_unarchive": true, "group_join": true,
	"group_leave": true, "group_topic": true, "group_purpose": true,
	"group_name": true, "group_archive": true, "group_unarchive": true,
	"channel_convert_to_private": true, "channel_convert_to_public": true,
	"channel_posting_permissions": true, "pinned_item": true, "unpinned_item": true,
	"reminder_add": true, "ekm_access_denied": true, "tombstone": true,
}

func (a *Adapter) messageEvent(ctx context.Context, host chat.Host, ev *event) error {
	switch {
	case ev.Subtype == "message_changed":
		return a.messageChanged(ctx, host, ev)
	case ev.Subtype == "message_deleted":
		return a.messageDeleted(ctx, host, ev)
	case ignoredSubtypes[ev.Subtype], ev.Channel == "", ev.TS == "":
		return nil
	}
	threadID, err := a.threadOf(ctx, host, ev)
	if err != nil {
		return err
	}
	m, err := a.parseMessage(ctx, host, ev, threadID)
	if err != nil {
		return err
	}
	delivery, err := a.aliasMention(ctx, host, ev, threadID)
	if err != nil {
		return err
	}
	switch delivery {
	case deliverAgain:
		// aliasMention has recorded it, so it does not come again.
		host.Go(ctx, func(ctx context.Context) error { return host.HandleMessage(ctx, a, threadID, m) })
	case deliverOnce:
		titled := *m // the Chat owns m from here on
		if err := host.ProcessMessage(ctx, a, threadID, m); err != nil {
			return err
		}
		if a.cfg.AgentView && ev.ChannelType == "im" && ev.ThreadTS == "" {
			host.Go(ctx, func(ctx context.Context) error { return a.titleSession(ctx, ev, &titled) })
		}
	}
	markDelivered(ctx, host, ev.deliveryID)
	return nil
}

func (a *Adapter) messageChanged(ctx context.Context, host chat.Host, ev *event) error {
	inner := ev.Message
	if inner == nil || ev.Channel == "" || inner.Subtype == "tombstone" || !ev.isEdit() {
		return nil
	}
	inner.Channel = cmp.Or(inner.Channel, ev.Channel)
	inner.ChannelType = cmp.Or(inner.ChannelType, ev.ChannelType)
	inner.TeamID = cmp.Or(inner.TeamID, ev.TeamID)
	inner.raw = ev.raw
	threadID, err := a.threadOf(ctx, host, inner)
	if err != nil {
		return err
	}
	m, err := a.parseMessage(ctx, host, inner, threadID)
	if err != nil {
		return err
	}
	var previous *chat.Message
	if p := ev.PreviousMessage; p != nil {
		p.Channel = cmp.Or(p.Channel, ev.Channel)
		p.TeamID = cmp.Or(p.TeamID, ev.TeamID)
		if previous, err = a.parseMessage(ctx, host, p, threadID); err != nil {
			return err
		}
	}
	if isNew, err := claimEvent(ctx, host, ev.deliveryID); err != nil || !isNew {
		return err
	}
	host.ProcessMessageUpdated(ctx, a, threadID, m, previous)
	return nil
}

func (a *Adapter) messageDeleted(ctx context.Context, host chat.Host, ev *event) error {
	deleted := ev.DeletedTS
	if deleted == "" && ev.PreviousMessage != nil {
		deleted = ev.PreviousMessage.TS
	}
	if deleted == "" || ev.Channel == "" {
		return nil
	}
	ref := &event{Channel: ev.Channel, ChannelType: ev.ChannelType, TS: deleted}
	if p := ev.PreviousMessage; p != nil {
		ref.ThreadTS = p.ThreadTS
		ref.ChannelType = cmp.Or(p.ChannelType, ev.ChannelType)
	}
	threadID, err := a.threadOf(ctx, host, ref)
	if err != nil {
		return err
	}
	if isNew, err := claimEvent(ctx, host, ev.deliveryID); err != nil || !isNew {
		return err
	}
	e := chat.MessageDeletedEvent{
		Adapter: a, ThreadID: threadID, ChannelID: "slack:" + ev.Channel,
		MessageID: deleted, DeletedAt: parseTS(cmp.Or(ev.EventTS, ev.TS)), Raw: ev.raw,
	}
	if p := ev.PreviousMessage; p != nil {
		p.Channel = cmp.Or(p.Channel, ev.Channel)
		e.PreviousMessage = a.messageFromEvent(ctx, p, threadID, nil, func(s string) string { return s })
	}
	host.ProcessMessageDeleted(ctx, e)
	return nil
}

func (a *Adapter) reactionEvent(ctx context.Context, host chat.Host, ev *event) error {
	if ev.Item == nil || ev.Item.Type != "message" {
		return nil
	}
	// The reacted-to message may be a reply: its thread is its parent's.
	parent := ev.Item.TS
	var replies struct {
		Response
		Messages []struct {
			ThreadTS string `json:"thread_ts"`
		} `json:"messages"`
	}
	err := a.client.Call(ctx, "conversations.replies", Args{"channel": ev.Item.Channel, "ts": ev.Item.TS, "limit": 1}, &replies)
	if err != nil {
		host.Logger().WarnContext(ctx, "slack: finding a reaction's thread; using the message", "error", err)
	} else if len(replies.Messages) > 0 && replies.Messages[0].ThreadTS != "" {
		parent = replies.Messages[0].ThreadTS
	}
	botUserID, botID := a.botIdentity(ctx)
	user := chat.Author{
		UserID: ev.User, UserName: ev.User, FullName: ev.User, IsBot: chat.BotUnknown,
		IsMe: ev.User != "" && (ev.User == botUserID || ev.User == botID),
	}
	if u := a.lookupUser(ctx, host, ev.User); u != nil {
		user.UserName, user.FullName, user.IsBot = u.DisplayName, u.RealName, chat.NotBot
		if u.IsBot {
			user.IsBot = chat.Bot
		}
	}
	err = host.ProcessReaction(ctx, chat.ReactionEvent{
		Adapter:    a,
		ThreadID:   ThreadID{Channel: ev.Item.Channel, ThreadTS: parent}.String(),
		MessageID:  ev.Item.TS,
		Emoji:      a.emoji.FromSlack(ev.Reaction),
		RawEmoji:   ev.Reaction,
		Added:      ev.Type == "reaction_added",
		User:       user,
		Raw:        ev.raw,
		DeliveryID: ev.deliveryID,
	})
	if err != nil {
		return err
	}
	markDelivered(ctx, host, ev.deliveryID)
	return nil
}

func (a *Adapter) assistantEvent(ctx context.Context, host chat.Host, ev *event) {
	t := ev.AssistantThread
	if t == nil {
		return
	}
	threadID := ThreadID{Channel: t.ChannelID, ThreadTS: t.ThreadTS}.String()
	actx := AssistantContext{
		ChannelID: t.Context.ChannelID, TeamID: t.Context.TeamID, EnterpriseID: t.Context.EnterpriseID,
		ThreadEntryPoint: t.Context.ThreadEntryPoint, ForceSearch: t.Context.ForceSearch,
	}
	if ev.Type == "assistant_thread_started" {
		host.ProcessEvent(ctx, &AssistantThreadStartedEvent{
			Adapter: a, ThreadID: threadID, ChannelID: t.ChannelID, ThreadTS: t.ThreadTS, UserID: t.UserID, Context: actx,
		})
		return
	}
	host.ProcessEvent(ctx, &AssistantContextChangedEvent{
		Adapter: a, ThreadID: threadID, ChannelID: t.ChannelID, ThreadTS: t.ThreadTS, UserID: t.UserID, Context: actx,
	})
}

// threadOf maps a message, edit or delete onto its thread; all three must
// agree. A top-level DM message belongs to the conversation, so that a
// subscription on the DM (see OpenDM) catches it; a reply belongs to its
// thread. In channels every message is its own thread until replied to, and so
// it is in DMs under Config.AgentView, unless the app subscribed to the whole
// conversation: then the message goes there, so that a conversation the bot
// started keeps receiving the user's messages.
func (a *Adapter) threadOf(ctx context.Context, host chat.Services, ev *event) (string, error) {
	thread := ThreadID{Channel: ev.Channel, ThreadTS: cmp.Or(ev.ThreadTS, ev.TS)}
	// Once a message has replies, edits of it name it as their thread.
	if ev.ChannelType != "im" || thread.ThreadTS != ev.TS {
		return thread.String(), nil
	}
	conversation := ThreadID{Channel: ev.Channel}.String()
	if a.cfg.AgentView {
		subscribed, err := host.State().IsSubscribed(ctx, conversation)
		if err != nil {
			return "", err
		}
		if !subscribed {
			return thread.String(), nil
		}
	}
	return conversation, nil
}

// aliasDelivery is what aliasMention found.
type aliasDelivery int

const (
	deliverOnce  aliasDelivery = iota // like any message
	deliverAgain                      // even if the message was delivered before
	deliverNever                      // the message was delivered as a mention
)

// aliasMention decides how to deliver a message that may mention the bot by an
// ID other than the one the adapter knows, as Enterprise Grid organisations
// have. Slack sends a mention as a message event and as an app_mention, in
// either order, and only the second tells that such an ID is the bot's. So the
// first app_mention with an ID must not be dropped as a repeat, although a
// handler for ordinary messages may have seen the message by then. From then
// on parseMessage knows the ID, and both events are the same mention.
func (a *Adapter) aliasMention(ctx context.Context, host chat.Host, ev *event, threadID string) (aliasDelivery, error) {
	botUserID, _ := a.botIdentity(ctx)
	found := mentionsIn(ev)
	if botUserID == "" || len(found.shown) == 0 || found.all[strings.ToUpper(botUserID)] {
		return deliverOnce, nil
	}
	key := "slack:alias-mention:" + cacheScope(ctx) + ev.Channel + ":" + ev.TS
	if seen, err := host.State().Get(ctx, key); err != nil {
		return deliverOnce, err
	} else if seen != nil {
		return deliverNever, nil
	}
	if ev.Type != "app_mention" {
		return deliverOnce, nil
	}
	known, err := a.showsAlias(ctx, host, found)
	if err != nil {
		return deliverOnce, err
	}
	delivery := deliverOnce
	if !known {
		if delivery, err = a.firstAliasMention(ctx, host, key, threadID); err != nil {
			return deliverOnce, err
		}
	}
	if err := a.learnAlias(ctx, host, found); err != nil {
		// Not for the caller: once firstAliasMention has recorded the mention,
		// an error would have it dropped when it comes again.
		host.Go(ctx, func(context.Context) error { return err })
	}
	return delivery, nil
}

// firstAliasMention decides how to deliver an app_mention with an ID that was
// not known to be the bot's, and records under key that it was delivered.
func (a *Adapter) firstAliasMention(ctx context.Context, host chat.Services, key, threadID string) (aliasDelivery, error) {
	// In a subscribed thread either event reaches the same handlers.
	if subscribed, err := host.State().IsSubscribed(ctx, threadID); err != nil || subscribed {
		return deliverOnce, err
	}
	first, err := once.Record(ctx, host.State(), key, eventDedupeTTL, func(err error) {
		host.Logger().WarnContext(ctx, "slack: the state store failed", "error", err)
	})
	if err != nil || first {
		return deliverAgain, err
	}
	return deliverNever, nil
}

// learnAlias records the ID by which an app_mention names the bot, if there is
// no doubt which it is: the only one in the message, and a bot's.
func (a *Adapter) learnAlias(ctx context.Context, host chat.Services, found userMentions) error {
	if len(found.all) != 1 {
		return nil
	}
	for id := range found.shown {
		if u := a.lookupUser(ctx, host, id); u != nil && u.IsBot {
			return host.State().Set(ctx, aliasKey(ctx, id), json.RawMessage("true"), userCacheTTL)
		}
	}
	return nil
}

// showsAlias reports whether one of the users mentioned is the bot under
// another ID, as learnAlias recorded.
func (a *Adapter) showsAlias(ctx context.Context, host chat.Services, found userMentions) (bool, error) {
	for id := range found.shown {
		if alias, err := host.State().Get(ctx, aliasKey(ctx, id)); err != nil || alias != nil {
			return alias != nil, err
		}
	}
	return false, nil
}

// aliasKey is the state key that marks userID as another ID of the bot's.
func aliasKey(ctx context.Context, userID string) string {
	return "slack:bot-alias:" + cacheScope(ctx) + userID
}

// parseMessage builds a chat message from a message event, looking up the
// author's name.
func (a *Adapter) parseMessage(ctx context.Context, host chat.Services, ev *event, threadID string) (*chat.Message, error) {
	var u *cachedUser
	if ev.User != "" && ev.Username == "" {
		u = a.lookupUser(ctx, host, ev.User)
	}
	if ev.User != "" {
		a.trackParticipant(ctx, host, threadID, ev.User)
	}
	m := a.messageFromEvent(ctx, ev, threadID, u, a.mentionNamer(ctx, host))
	if m.MentionChecked && !m.IsMention {
		var err error
		if m.IsMention, err = a.showsAlias(ctx, host, mentionsIn(ev)); err != nil {
			return nil, err
		}
	}
	return m, nil
}

// trackParticipant records that userID wrote in the thread, so an @name
// shared by several users resolves to the one taking part. Like user names,
// participants are a nicety: a failure is logged, not returned.
func (a *Adapter) trackParticipant(ctx context.Context, host chat.Services, threadID, userID string) {
	key := "slack:thread-participants:" + threadID
	err := func() error {
		ids, err := stringList(ctx, host.State(), key)
		if err != nil || slices.Contains(ids, userID) {
			return err
		}
		v, err := json.Marshal(userID)
		if err != nil {
			return err
		}
		return host.State().AppendToList(ctx, key, v, maxThreadParticipants, userCacheTTL)
	}()
	if err != nil {
		host.Logger().WarnContext(ctx, "slack: tracking a thread participant", "thread", threadID, "user", userID, "error", err)
	}
}

// maxThreadParticipants is how many users a thread's participant list keeps.
const maxThreadParticipants = 100

// messageFromEvent builds a chat message from a message event. u is the
// author's profile, if known, and named labels mentions with names.
func (a *Adapter) messageFromEvent(ctx context.Context, ev *event, threadID string, u *cachedUser, named func(string) string) *chat.Message {
	botUserID, botID := a.botIdentity(ctx)
	userID, name := ev.User, cmp.Or(ev.Username, ev.User)
	if userID == "" && ev.BotProfile != nil {
		userID, name = ev.BotProfile.UserID, cmp.Or(name, ev.BotProfile.Name)
	}
	author := chat.Author{
		UserID:   cmp.Or(userID, ev.BotID, "unknown"),
		UserName: cmp.Or(name, "unknown"),
		FullName: cmp.Or(name, "unknown"),
		IsSystem: ev.User == slackSystemUser,
		IsMe:     userID != "" && userID == botUserID || botID != "" && ev.BotID == botID,
	}
	if ev.BotID != "" {
		author.IsBot = chat.Bot
	}
	if u != nil {
		author.UserName, author.FullName, author.Email = u.DisplayName, u.RealName, u.Email
	}
	formatted := messageContent(ev, named)
	m := &chat.Message{
		ID:        ev.TS,
		ThreadID:  threadID,
		Text:      markdown.PlainText(formatted),
		Formatted: formatted,
		Raw:       ev.raw,
		Author:    author,
		Metadata: chat.MessageMetadata{
			DateSent: parseTS(ev.TS),
		},
		Links: a.links(ev),
	}
	if ev.Edited != nil {
		m.Metadata.Edited = true
		m.Metadata.EditedAt = parseTS(ev.Edited.TS)
	}
	m.IsMention, m.MentionChecked = mentionsBot(ev, botUserID)
	for _, f := range append(slices.Clone(ev.Files), sharedFiles(ev)...) {
		m.Attachments = append(m.Attachments, a.attachment(ctx, f, ev))
	}
	return m
}

// sharedFiles returns the files of the messages that this one forwards, but
// those that it has itself.
func sharedFiles(ev *event) []file {
	var files []file
	for _, att := range ev.Attachments {
		if !isShare(att) {
			continue
		}
		for _, v := range list(att["files"]) {
			var f file
			raw, _ := json.Marshal(v) // was JSON
			if json.Unmarshal(raw, &f) == nil && f.ID != "" && !slices.ContainsFunc(append(files, ev.Files...), func(g file) bool { return g.ID == f.ID }) {
				files = append(files, f)
			}
		}
	}
	return files
}

// attachment describes a file shared in a message. Fetch downloads it with
// the token of the workspace the message came from.
func (a *Adapter) attachment(ctx context.Context, f file, ev *event) chat.Attachment {
	att := chat.Attachment{
		Type: chat.AttachmentFile, URL: f.URLPrivate, Name: f.Name, MIMEType: f.Mimetype,
		Size: f.Size, Width: f.OriginalW, Height: f.OriginalH,
	}
	switch {
	case strings.HasPrefix(f.Mimetype, "image/"):
		att.Type = chat.AttachmentImage
	case strings.HasPrefix(f.Mimetype, "video/"):
		att.Type = chat.AttachmentVideo
	case strings.HasPrefix(f.Mimetype, "audio/"):
		att.Type = chat.AttachmentAudio
	}
	meta := map[string]string{}
	if f.URLPrivate != "" {
		meta["url"] = f.URLPrivate
	}
	// The app reads the file as the workspace it is installed in. The sender's
	// may be another, in a channel shared between organisations.
	team, _ := TeamFrom(ctx)
	if team = cmp.Or(team, ev.TeamID, ev.Team); team != "" {
		meta["teamId"] = team
	}
	if w, ok := workspaceFrom(ctx); ok && w.enterpriseID != "" {
		meta["enterpriseId"] = w.enterpriseID
		if w.enterprise {
			meta["isEnterpriseInstall"] = "true"
		}
	}
	att.FetchMetadata = nilIfEmpty(meta)
	if f.URLPrivate != "" {
		token, hasToken := TokenFrom(ctx)
		att.Fetch = a.fetcher(f.URLPrivate, f.Mimetype, func(ctx context.Context) (context.Context, error) {
			if hasToken {
				ctx = WithToken(ctx, token)
			}
			return ctx, nil
		})
	}
	return att
}

// RehydrateAttachment implements chat.AttachmentRehydrater: it restores
// Fetch from the file's URL and workspace.
func (a *Adapter) RehydrateAttachment(att chat.Attachment) chat.Attachment {
	meta := att.FetchMetadata
	fileURL := cmp.Or(meta["url"], att.URL)
	if fileURL == "" {
		return att
	}
	enterprise := meta["isEnterpriseInstall"] == "true"
	att.Fetch = a.fetcher(fileURL, att.MIMEType, func(ctx context.Context) (context.Context, error) {
		if meta["teamId"] == "" && !enterprise {
			return ctx, nil
		}
		return a.forInstallation(ctx, meta["teamId"], meta["enterpriseId"], enterprise)
	})
	return att
}

// fetcher returns an Attachment.Fetch that downloads the file of type mimeType
// at fileURL with the token of the context authorize returns.
func (a *Adapter) fetcher(fileURL, mimeType string, authorize func(context.Context) (context.Context, error)) func(context.Context) (io.ReadCloser, error) {
	return func(ctx context.Context) (io.ReadCloser, error) {
		ctx, err := authorize(ctx)
		if err != nil {
			return nil, err
		}
		return a.client.fetchFile(ctx, fileURL, mimeType == "text/html")
	}
}

// parseTS converts a Slack timestamp ("1700000000.000100") to a time.
func parseTS(ts string) time.Time {
	secs, frac, _ := strings.Cut(ts, ".")
	s, err := strconv.ParseInt(secs, 10, 64)
	if err != nil {
		return time.Time{}
	}
	var micros int64
	if frac != "" {
		frac = (frac + "000000")[:6]
		micros, _ = strconv.ParseInt(frac, 10, 64)
	}
	return time.Unix(s, micros*1000)
}

// slackSystemUser is the user ID of Slackbot's system messages.
const slackSystemUser = "USLACK"
