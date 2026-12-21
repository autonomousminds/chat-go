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

	// message_changed and message_deleted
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

	// app_home_opened
	Tab string `json:"tab"`

	// agent_session_stopped and agent_session_title_changed
	StreamingMessageTS []string `json:"streaming_message_ts"`
	Title              string   `json:"title"`
	PreviousTitle      string   `json:"previous_title"`

	raw json.RawMessage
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
// runs in the background.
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
		host.ProcessEvent(ctx, &chat.AppHomeOpenedEvent{Adapter: a, ChannelID: ev.Channel, UserID: ev.User, Tab: ev.Tab})
	}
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
	if inner == nil || ev.Channel == "" || inner.Subtype == "tombstone" {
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
			previous = a.messageFromEvent(ctx, p, threadID, nil)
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
func mentionsBot(ev *event, botUserID string) (mentioned, checked bool) {
	text := mention.MaskCode(ev.Text, " ")
	if botUserID == "" {
		if ev.Type != "app_mention" {
			return false, false
		}
		return anyUserMention.MatchString(text), true
	}
	return strings.Contains(text, "<@"+botUserID+">") || strings.Contains(text, "<@"+botUserID+"|"), true
}

var anyUserMention = regexp.MustCompile(`<@[UW][A-Z0-9]+(?:\|[^>]*)?>`)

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
	}
	att.FetchMetadata = nilIfEmpty(meta)
	if f.URLPrivate != "" {
		token, hasToken := TokenFrom(ctx)
		att.Fetch = func(fetchCtx context.Context) (io.ReadCloser, error) {
			if hasToken {
				fetchCtx = WithToken(fetchCtx, token)
			}
			data, err := a.client.fetchFile(fetchCtx, f.URLPrivate)
			if err != nil {
				return nil, err
			}
			return io.NopCloser(bytes.NewReader(data)), nil
		}
	}
	return att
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
