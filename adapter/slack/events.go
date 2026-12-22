package slack

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/internal/mention"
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

	raw json.RawMessage // the event as Slack sent it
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
// language, or updates the thread a message starts; then neither the text nor
// the time of the last edit differs.
func (ev *event) isEdit() bool {
	before, after := ev.PreviousMessage, ev.Message
	if before == nil {
		return !ev.Hidden
	}
	return after.Text != before.Text || after.editedTS() != before.editedTS()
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

// dispatchEvent hands an event to the Chat. Work that needs the Web API
// runs in the background. handlesEvent lists the types it knows.
func (a *Adapter) dispatchEvent(ctx context.Context, host chat.Host, ev *event) {
	switch ev.Type {
	case "message", "app_mention":
		a.messageEvent(ctx, host, ev)
	case "reaction_added", "reaction_removed":
		host.Go(ctx, func(ctx context.Context) error { return a.reactionEvent(ctx, host, ev) })
	case "assistant_thread_started", "assistant_thread_context_changed":
		a.assistantEvent(ctx, host, ev)
	case "agent_session_stopped":
		host.Go(ctx, func(ctx context.Context) error { return a.sessionStopped(ctx, host, ev) })
	case "agent_session_title_changed":
		if ev.ThreadTS != "" {
			host.ProcessEvent(ctx, &chat.AgentSessionTitleChangedEvent{
				Adapter: a, ThreadID: ThreadID{Channel: ev.Channel, ThreadTS: ev.ThreadTS}.String(),
				ChannelID: ev.Channel, ThreadTS: ev.ThreadTS, UserID: ev.User, Title: ev.Title, PreviousTitle: ev.PreviousTitle,
			})
		}
	case "app_home_opened":
		if ev.Tab == "home" || a.cfg.AgentView {
			host.ProcessEvent(ctx, &chat.AppHomeOpenedEvent{
				Adapter: a, ChannelID: ev.Channel, UserID: ev.User, Tab: ev.Tab, Entities: contextEntities(ev.Context),
			})
		}
	case "app_context_changed":
		host.ProcessEvent(ctx, &chat.AppContextChangedEvent{
			Adapter: a, ChannelID: ev.Channel, UserID: ev.User, Entities: contextEntities(ev.Context), Raw: ev.raw,
		})
	case "member_joined_channel":
		host.ProcessEvent(ctx, &chat.MemberJoinedChannelEvent{
			Adapter: a, ChannelID: "slack:" + ev.Channel, UserID: ev.User, InviterID: ev.Inviter,
		})
	}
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

// ignoredSubtypes are message subtypes that carry no content: joins,
// topic changes and the like.
var ignoredSubtypes = map[string]bool{
	"message_replied": true, "channel_join": true, "channel_leave": true,
	"channel_topic": true, "channel_purpose": true, "channel_name": true,
	"channel_archive": true, "channel_unarchive": true, "group_join": true,
	"group_leave": true, "group_topic": true, "group_purpose": true,
	"group_name": true, "group_archive": true, "group_unarchive": true,
	"ekm_access_denied": true, "tombstone": true,
}

func (a *Adapter) messageEvent(ctx context.Context, host chat.Host, ev *event) {
	switch {
	case ev.Subtype == "message_changed":
		a.messageChanged(ctx, host, ev)
		return
	case ev.Subtype == "message_deleted":
		a.messageDeleted(ctx, host, ev)
		return
	case ignoredSubtypes[ev.Subtype], ev.Channel == "", ev.TS == "":
		return
	}
	threadID := a.threadIDFor(ev)
	host.Go(ctx, func(ctx context.Context) error {
		newSession := a.cfg.AgentView && ev.ChannelType == "im" && ev.ThreadTS == ""
		if newSession {
			var err error
			if threadID, err = a.sessionThread(ctx, host, ev, threadID); err != nil {
				return err
			}
		}
		m, err := a.parseMessage(ctx, host, ev, threadID)
		if err != nil {
			return err
		}
		host.ProcessMessage(ctx, a, threadID, m)
		if newSession {
			return a.titleSession(ctx, ev, m)
		}
		return nil
	})
}

func (a *Adapter) messageChanged(ctx context.Context, host chat.Host, ev *event) {
	inner := ev.Message
	if inner == nil || ev.Channel == "" || inner.Subtype == "tombstone" || !ev.isEdit() {
		return
	}
	inner.Channel = firstNonEmpty(inner.Channel, ev.Channel)
	inner.ChannelType = firstNonEmpty(inner.ChannelType, ev.ChannelType)
	inner.TeamID = firstNonEmpty(inner.TeamID, ev.TeamID)
	inner.raw = ev.raw
	threadID := a.threadIDFor(inner)
	host.Go(ctx, func(ctx context.Context) error {
		m, err := a.parseMessage(ctx, host, inner, threadID)
		if err != nil {
			return err
		}
		var previous *chat.Message
		if p := ev.PreviousMessage; p != nil {
			p.Channel = firstNonEmpty(p.Channel, ev.Channel)
			p.TeamID = firstNonEmpty(p.TeamID, ev.TeamID)
			if previous, err = a.parseMessage(ctx, host, p, threadID); err != nil {
				return err
			}
		}
		host.ProcessMessageUpdated(ctx, a, threadID, m, previous)
		return nil
	})
}

func (a *Adapter) messageDeleted(ctx context.Context, host chat.Host, ev *event) {
	deleted := ev.DeletedTS
	if deleted == "" && ev.PreviousMessage != nil {
		deleted = ev.PreviousMessage.TS
	}
	if deleted == "" || ev.Channel == "" {
		return
	}
	ref := &event{Channel: ev.Channel, ChannelType: ev.ChannelType, TS: deleted}
	if p := ev.PreviousMessage; p != nil {
		ref.ThreadTS = p.ThreadTS
		ref.ChannelType = firstNonEmpty(p.ChannelType, ev.ChannelType)
	}
	threadID := a.threadIDFor(ref)
	e := chat.MessageDeletedEvent{
		Adapter: a, ThreadID: threadID, ChannelID: "slack:" + ev.Channel,
		MessageID: deleted, DeletedAt: parseTS(firstNonEmpty(ev.EventTS, ev.TS)), Raw: ev.raw,
	}
	if p := ev.PreviousMessage; p != nil {
		p.Channel = firstNonEmpty(p.Channel, ev.Channel)
		e.PreviousMessage = a.messageFromEvent(ctx, p, threadID, nil)
	}
	host.ProcessMessageDeleted(ctx, e)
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
		UserID: ev.User, UserName: ev.User, FullName: ev.User, IsBot: chat.NotBot,
		IsMe: ev.User != "" && (ev.User == botUserID || ev.User == botID),
	}
	if u := a.lookupUser(ctx, host, ev.User); u != nil {
		user.UserName, user.FullName = u.DisplayName, u.RealName
		if u.IsBot {
			user.IsBot = chat.Bot
		}
	}
	host.ProcessReaction(ctx, chat.ReactionEvent{
		Adapter:   a,
		ThreadID:  ThreadID{Channel: ev.Item.Channel, ThreadTS: parent}.String(),
		MessageID: ev.Item.TS,
		Emoji:     a.emoji.FromSlack(ev.Reaction),
		RawEmoji:  ev.Reaction,
		Added:     ev.Type == "reaction_added",
		User:      user,
		Raw:       ev.raw,
	})
	return nil
}

func (a *Adapter) assistantEvent(ctx context.Context, host chat.Host, ev *event) {
	t := ev.AssistantThread
	if t == nil {
		return
	}
	threadID := ThreadID{Channel: t.ChannelID, ThreadTS: t.ThreadTS}.String()
	actx := chat.AssistantContext{
		ChannelID: t.Context.ChannelID, TeamID: t.Context.TeamID, EnterpriseID: t.Context.EnterpriseID,
		ThreadEntryPoint: t.Context.ThreadEntryPoint, ForceSearch: t.Context.ForceSearch,
	}
	if ev.Type == "assistant_thread_started" {
		host.ProcessEvent(ctx, &chat.AssistantThreadStartedEvent{
			Adapter: a, ThreadID: threadID, ChannelID: t.ChannelID, ThreadTS: t.ThreadTS, UserID: t.UserID, Context: actx,
		})
		return
	}
	host.ProcessEvent(ctx, &chat.AssistantContextChangedEvent{
		Adapter: a, ThreadID: threadID, ChannelID: t.ChannelID, ThreadTS: t.ThreadTS, UserID: t.UserID, Context: actx,
	})
}

// threadIDFor maps a message, edit or delete onto its thread; all three
// must agree. A top-level DM message belongs to the conversation, so that a
// subscription on the DM (see OpenDM) catches it; a reply belongs to its
// thread. In channels, and in DMs under Config.AgentView, every message is
// its own thread until replied to.
func (a *Adapter) threadIDFor(ev *event) string {
	ts := firstNonEmpty(ev.ThreadTS, ev.TS)
	if ev.ChannelType == "im" && !a.cfg.AgentView {
		ts = ev.ThreadTS
	}
	return ThreadID{Channel: ev.Channel, ThreadTS: ts}.String()
}

// parseMessage builds a chat message from a message event, looking up the
// author's name.
func (a *Adapter) parseMessage(ctx context.Context, host chat.Host, ev *event, threadID string) (*chat.Message, error) {
	var u *cachedUser
	if ev.User != "" && ev.Username == "" {
		u = a.lookupUser(ctx, host, ev.User)
	}
	if ev.User != "" {
		a.trackParticipant(ctx, host, threadID, ev.User)
	}
	m := a.messageFromEvent(ctx, ev, threadID, u)
	if named := a.nameUserMentions(ctx, host, ev.Text); named != ev.Text {
		m.Formatted = ParseMrkdwn(named)
		m.Text = markdown.PlainText(m.Formatted)
	}
	return m, nil
}

// trackParticipant records that userID wrote in the thread, so an @name
// shared by several users resolves to the one taking part. Like user names,
// participants are a nicety: a failure is logged, not returned.
func (a *Adapter) trackParticipant(ctx context.Context, host chat.Host, threadID, userID string) {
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
// author's profile, if known.
func (a *Adapter) messageFromEvent(ctx context.Context, ev *event, threadID string, u *cachedUser) *chat.Message {
	botUserID, botID := a.botIdentity(ctx)
	userID := ev.User
	if userID == "" && ev.BotProfile != nil {
		userID = ev.BotProfile.UserID
	}
	author := chat.Author{
		UserID:   firstNonEmpty(userID, ev.BotID, "unknown"),
		UserName: firstNonEmpty(ev.Username, ev.User, "unknown"),
		FullName: firstNonEmpty(ev.Username, ev.User, "unknown"),
		IsSystem: ev.User == slackSystemUser,
		IsMe:     userID != "" && userID == botUserID || botID != "" && ev.BotID == botID,
	}
	if ev.BotID != "" {
		author.IsBot = chat.Bot
	}
	if u != nil {
		author.UserName, author.FullName, author.Email = u.DisplayName, u.RealName, u.Email
	}
	formatted := ParseMrkdwn(ev.Text)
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
		Links: extractLinks(ev.Text),
	}
	if ev.Edited != nil {
		m.Metadata.Edited = true
		m.Metadata.EditedAt = parseTS(ev.Edited.TS)
	}
	m.IsMention, m.MentionChecked = mentionsBot(ev, botUserID)
	for _, f := range ev.Files {
		m.Attachments = append(m.Attachments, a.attachment(ctx, f, firstNonEmpty(ev.TeamID, ev.Team)))
	}
	return m
}

// mentionsBot reports whether a message addresses the bot, and whether
// that could be decided. Slack fires app_mention even for the bot's ID
// inside code, so the decision reads the text: a mention outside code
// counts, one inside code does not.
//
// An app_mention that does not name the ID the adapter knows is about
// another ID of the bot's, as an Enterprise Grid organisation has, so there
// any mention counts.
func mentionsBot(ev *event, botUserID string) (mentioned, checked bool) {
	shown := mentionedUsers(mention.MaskCode(ev.Text, " "))
	isBot := func(id string) bool { return strings.EqualFold(id, botUserID) }
	switch {
	case botUserID == "" && ev.Type != "app_mention":
		return false, false
	case botUserID != "" && slices.ContainsFunc(shown, isBot):
		return true, true
	case ev.Type == "app_mention" && !slices.ContainsFunc(mentionedUsers(ev.Text), isBot):
		return len(shown) > 0, true
	}
	return false, true
}

// mentionedUsers returns the user IDs mentioned in mrkdwn text.
func mentionedUsers(text string) []string {
	var ids []string
	for _, m := range userMention.FindAllStringSubmatch(text, -1) {
		ids = append(ids, m[1])
	}
	return ids
}

var userMention = regexp.MustCompile(`<@!?([A-Za-z0-9_]+)(?:\|[^<>]*)?>`)

// attachment describes a file shared in a message. Fetch downloads it with
// the token of the workspace the message came from.
func (a *Adapter) attachment(ctx context.Context, f file, teamID string) chat.Attachment {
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
	if teamID != "" {
		meta["teamId"] = teamID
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
		att.Fetch = a.fetcher(f.URLPrivate, func(ctx context.Context) (context.Context, error) {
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
	fileURL := firstNonEmpty(meta["url"], att.URL)
	if fileURL == "" {
		return att
	}
	enterprise := meta["isEnterpriseInstall"] == "true"
	att.Fetch = a.fetcher(fileURL, func(ctx context.Context) (context.Context, error) {
		if meta["teamId"] == "" && !enterprise {
			return ctx, nil
		}
		return a.forInstallation(ctx, meta["teamId"], meta["enterpriseId"], enterprise)
	})
	return att
}

// fetcher returns an Attachment.Fetch that downloads fileURL with the token
// of the context authorize returns.
func (a *Adapter) fetcher(fileURL string, authorize func(context.Context) (context.Context, error)) func(context.Context) (io.ReadCloser, error) {
	return func(ctx context.Context) (io.ReadCloser, error) {
		ctx, err := authorize(ctx)
		if err != nil {
			return nil, err
		}
		data, err := a.client.fetchFile(ctx, fileURL)
		if err != nil {
			return nil, err
		}
		return io.NopCloser(bytes.NewReader(data)), nil
	}
}

var linkPattern = regexp.MustCompile(`<(https?://[^|>]+)(?:\|[^>]*)?>`)

// extractLinks returns the links in mrkdwn text, in order and without
// repeats.
func extractLinks(text string) []chat.LinkPreview {
	var links []chat.LinkPreview
	seen := map[string]bool{}
	for _, m := range linkPattern.FindAllStringSubmatch(text, -1) {
		url := Unescape(m[1])
		if !seen[url] {
			seen[url] = true
			links = append(links, chat.LinkPreview{URL: url})
		}
	}
	return links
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
