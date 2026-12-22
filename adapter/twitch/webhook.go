package twitch

import (
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	chat "github.com/autonomousminds/chat-go"
)

// maxRequestSize bounds a webhook body.
const maxRequestSize = 1 << 20

// maxAge is how old a notification may be: Twitch advises rejecting older
// ones, which may be replays.
const maxAge = 10 * time.Minute

// ServeHTTP receives EventSub notifications. It checks each one's
// signature and age, answers the challenge that confirms a new
// subscription, and hands chat messages and whispers to the Chat. The
// bot's own messages, and copies of messages from other rooms of a shared
// chat, are dropped.
func (a *Adapter) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	host, err := a.hostOf()
	if err != nil {
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	ctx := r.Context()
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRequestSize))
	if err != nil {
		http.Error(w, "request too large", http.StatusRequestEntityTooLarge)
		return
	}
	id, timestamp := r.Header.Get("Twitch-Eventsub-Message-Id"), r.Header.Get("Twitch-Eventsub-Message-Timestamp")
	if !a.validSignature(id, timestamp, body, r.Header.Get("Twitch-Eventsub-Message-Signature")) {
		host.Logger().WarnContext(ctx, "twitch: rejected webhook", "error", chat.ErrUnauthorized)
		http.Error(w, "invalid signature", http.StatusForbidden)
		return
	}
	sent, err := time.Parse(time.RFC3339Nano, timestamp)
	if err != nil || time.Since(sent) > maxAge {
		host.Logger().WarnContext(ctx, "twitch: rejected a stale webhook", "id", id, "timestamp", timestamp)
		http.Error(w, "stale message", http.StatusForbidden)
		return
	}
	var n Notification
	if err := json.Unmarshal(body, &n); err != nil {
		http.Error(w, "invalid JSON", http.StatusBadRequest)
		return
	}
	switch r.Header.Get("Twitch-Eventsub-Message-Type") {
	case "webhook_callback_verification":
		if n.Challenge == "" {
			http.Error(w, "missing challenge", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = io.WriteString(w, n.Challenge) // the status is sent; a failed write has no one to tell
		return
	case "revocation":
		host.Logger().WarnContext(ctx, "twitch: Twitch revoked an EventSub subscription",
			"type", n.Subscription.Type, "status", n.Subscription.Status, "condition", n.Subscription.Condition)
	case "notification":
		if err := a.dispatch(ctx, host, &n, sent); err != nil {
			// Twitch sends the notification again.
			host.Logger().ErrorContext(ctx, "twitch: handling a notification", "id", id, "error", err)
			http.Error(w, "temporarily unavailable", http.StatusServiceUnavailable)
			return
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

// Notification is the body of an EventSub webhook.
type Notification struct {
	Challenge    string          `json:"challenge,omitempty"`
	Subscription Subscription    `json:"subscription"`
	Event        json.RawMessage `json:"event,omitempty"`
}

// Subscription is an EventSub subscription.
type Subscription struct {
	ID        string            `json:"id"`
	Type      string            `json:"type"`
	Version   string            `json:"version"`
	Status    string            `json:"status"`
	Condition map[string]string `json:"condition"`
	Transport struct {
		Method   string `json:"method"`
		Callback string `json:"callback,omitempty"`
	} `json:"transport"`
	CreatedAt string `json:"created_at"`
	Cost      int    `json:"cost,omitempty"`
}

// ChatMessageEvent is a channel.chat.message event.
type ChatMessageEvent struct {
	BroadcasterUserID    string `json:"broadcaster_user_id"`
	BroadcasterUserLogin string `json:"broadcaster_user_login"`
	BroadcasterUserName  string `json:"broadcaster_user_name"`
	ChatterUserID        string `json:"chatter_user_id"`
	ChatterUserLogin     string `json:"chatter_user_login"`
	ChatterUserName      string `json:"chatter_user_name"`
	MessageID            string `json:"message_id"`
	Message              struct {
		Text      string     `json:"text"`
		Fragments []Fragment `json:"fragments"`
	} `json:"message"`
	MessageType string     `json:"message_type,omitempty"`
	Badges      []Badge    `json:"badges,omitempty"`
	Color       string     `json:"color,omitempty"`
	Reply       *ChatReply `json:"reply"`
	Cheer       *struct {
		Bits int `json:"bits"`
	} `json:"cheer,omitempty"`
	ChannelPointsCustomRewardID string `json:"channel_points_custom_reward_id,omitempty"`
	// SourceBroadcasterUserID is set on messages of a shared chat session:
	// the room the message was sent in.
	SourceBroadcasterUserID    string  `json:"source_broadcaster_user_id,omitempty"`
	SourceBroadcasterUserLogin string  `json:"source_broadcaster_user_login,omitempty"`
	SourceBroadcasterUserName  string  `json:"source_broadcaster_user_name,omitempty"`
	SourceMessageID            string  `json:"source_message_id,omitempty"`
	SourceBadges               []Badge `json:"source_badges,omitempty"`
	IsSourceOnly               *bool   `json:"is_source_only,omitempty"`
}

// Fragment is a part of a chat message: text, an emote, a cheermote or a
// mention.
type Fragment struct {
	Type    string `json:"type"`
	Text    string `json:"text"`
	Mention *struct {
		UserID    string `json:"user_id"`
		UserLogin string `json:"user_login"`
		UserName  string `json:"user_name"`
	} `json:"mention,omitempty"`
	Emote     json.RawMessage `json:"emote,omitempty"`
	Cheermote json.RawMessage `json:"cheermote,omitempty"`
}

// Badge is a chat badge.
type Badge struct {
	SetID string `json:"set_id"`
	ID    string `json:"id"`
	Info  string `json:"info"`
}

// ChatReply tells what a chat message replies to.
type ChatReply struct {
	ParentMessageID   string `json:"parent_message_id"`
	ParentMessageBody string `json:"parent_message_body"`
	ParentUserID      string `json:"parent_user_id"`
	ParentUserLogin   string `json:"parent_user_login"`
	ParentUserName    string `json:"parent_user_name"`
	ThreadMessageID   string `json:"thread_message_id"`
	ThreadUserID      string `json:"thread_user_id"`
	ThreadUserLogin   string `json:"thread_user_login"`
	ThreadUserName    string `json:"thread_user_name"`
}

// WhisperEvent is a user.whisper.message event.
type WhisperEvent struct {
	FromUserID    string `json:"from_user_id"`
	FromUserLogin string `json:"from_user_login"`
	FromUserName  string `json:"from_user_name"`
	ToUserID      string `json:"to_user_id"`
	ToUserLogin   string `json:"to_user_login"`
	ToUserName    string `json:"to_user_name"`
	WhisperID     string `json:"whisper_id"`
	Whisper       struct {
		Text string `json:"text"`
	} `json:"whisper"`
}

// RawMessage is the Raw of every chat.Message from the adapter: a chat
// message or a whisper, and when it arrived, since Twitch's events carry no
// time of their own. Its JSON is the TypeScript SDK's: {"kind", "event",
// "receivedAt"}.
type RawMessage struct {
	Chat       *ChatMessageEvent
	Whisper    *WhisperEvent
	ReceivedAt time.Time
}

type rawJSON struct {
	Kind       string          `json:"kind"`
	Event      json.RawMessage `json:"event"`
	ReceivedAt string          `json:"receivedAt,omitempty"`
}

// MarshalJSON writes the TypeScript SDK's form.
func (m *RawMessage) MarshalJSON() ([]byte, error) {
	r := rawJSON{Kind: "chat"}
	var event any = m.Chat
	if m.Whisper != nil {
		r.Kind, event = "whisper", m.Whisper
	}
	var err error
	if r.Event, err = json.Marshal(event); err != nil {
		return nil, err
	}
	if !m.ReceivedAt.IsZero() {
		r.ReceivedAt = m.ReceivedAt.UTC().Format(time.RFC3339Nano)
	}
	return json.Marshal(r)
}

// UnmarshalJSON reads the TypeScript SDK's form.
func (m *RawMessage) UnmarshalJSON(data []byte) error {
	var r rawJSON
	if err := json.Unmarshal(data, &r); err != nil {
		return err
	}
	*m = RawMessage{}
	if r.ReceivedAt != "" {
		t, err := time.Parse(time.RFC3339Nano, r.ReceivedAt)
		if err != nil {
			return fmt.Errorf("twitch: receivedAt: %w", err)
		}
		m.ReceivedAt = t
	}
	switch r.Kind {
	case "chat":
		m.Chat = &ChatMessageEvent{}
		return json.Unmarshal(r.Event, m.Chat)
	case "whisper":
		m.Whisper = &WhisperEvent{}
		return json.Unmarshal(r.Event, m.Whisper)
	}
	return fmt.Errorf("twitch: raw message of kind %q", r.Kind)
}

// ParseMessage rebuilds the message of a RawMessage, such as one saved
// earlier.
func (a *Adapter) ParseMessage(raw *RawMessage) (*chat.Message, error) {
	switch {
	case raw.Chat != nil:
		return a.chatMessage(raw, ThreadID{BroadcasterID: raw.Chat.BroadcasterUserID}.String()), nil
	case raw.Whisper != nil:
		other := raw.Whisper.FromUserID
		if a.isBot(other) {
			other = raw.Whisper.ToUserID
		}
		return a.whisperMessage(raw, ThreadID{Whisper: true, UserID: other}.String()), nil
	}
	return nil, ErrInvalidRaw
}

// dispatch hands a notification's message to the Chat. Events of other
// types, or of an unknown shape, are dropped.
func (a *Adapter) dispatch(ctx context.Context, host chat.Host, n *Notification, receivedAt time.Time) error {
	switch n.Subscription.Type {
	case "channel.chat.message":
		e, ok := decodeEvent[ChatMessageEvent](n)
		if !ok || e.MessageID == "" || e.BroadcasterUserID == "" || e.ChatterUserID == "" {
			host.Logger().WarnContext(ctx, "twitch: chat message of an unknown shape")
			return nil
		}
		// The room delivers the bot's own messages too. A shared chat
		// copies each message into every room of the session with a new
		// ID; it is answered in the room it was sent in only.
		if a.isBot(e.ChatterUserID) || e.SourceBroadcasterUserID != "" && e.SourceBroadcasterUserID != e.BroadcasterUserID {
			return nil
		}
		threadID := ThreadID{BroadcasterID: e.BroadcasterUserID}.String()
		return host.ProcessMessage(ctx, a, threadID, a.chatMessage(&RawMessage{Chat: &e, ReceivedAt: receivedAt}, threadID))
	case "user.whisper.message":
		e, ok := decodeEvent[WhisperEvent](n)
		if !ok || e.WhisperID == "" || e.FromUserID == "" || e.ToUserID == "" {
			host.Logger().WarnContext(ctx, "twitch: whisper of an unknown shape")
			return nil
		}
		if a.isBot(e.FromUserID) {
			return nil
		}
		// Whispers back to this person may now be long.
		if err := a.rememberWhisperer(ctx, host, e.FromUserID); err != nil {
			return err
		}
		threadID := ThreadID{Whisper: true, UserID: e.FromUserID}.String()
		return host.ProcessMessage(ctx, a, threadID, a.whisperMessage(&RawMessage{Whisper: &e, ReceivedAt: receivedAt}, threadID))
	default:
		host.Logger().DebugContext(ctx, "twitch: ignoring notification", "type", n.Subscription.Type)
	}
	return nil
}

// decodeEvent reads a notification's event as a T, and reports whether it
// could.
func decodeEvent[T any](n *Notification) (T, bool) {
	var e T
	err := json.Unmarshal(n.Event, &e)
	return e, err == nil
}

// chatMessage converts a chat message. A structured mention of the bot, or
// a reply to it, is a mention; otherwise the Chat looks for "@login".
func (a *Adapter) chatMessage(raw *RawMessage, threadID string) *chat.Message {
	e := raw.Chat
	isMe := a.isBot(e.ChatterUserID)
	m := &chat.Message{
		ID:        e.MessageID,
		ThreadID:  threadID,
		Text:      e.Message.Text,
		Formatted: ParseText(e.Message.Text),
		Raw:       raw,
		Author:    a.author(e.ChatterUserID, e.ChatterUserLogin, e.ChatterUserName, isMe),
		Metadata:  chat.MessageMetadata{DateSent: sentAt(raw.ReceivedAt)},
	}
	if !isMe && a.mentionsBot(e) {
		m.IsMention, m.MentionChecked = true, true
	}
	if e.Reply != nil {
		m.ReplyTo = a.replyParent(e, m.Metadata.DateSent, threadID)
	}
	return m
}

// replyParent rebuilds the message a reply answers from the reply's
// details. Twitch does not say when it was sent, so it is dated just
// before the reply.
func (a *Adapter) replyParent(e *ChatMessageEvent, replySent time.Time, threadID string) *chat.Message {
	r := e.Reply
	parent := &ChatMessageEvent{
		BroadcasterUserID:    e.BroadcasterUserID,
		BroadcasterUserLogin: e.BroadcasterUserLogin,
		BroadcasterUserName:  e.BroadcasterUserName,
		ChatterUserID:        r.ParentUserID,
		ChatterUserLogin:     r.ParentUserLogin,
		ChatterUserName:      r.ParentUserName,
		MessageID:            r.ParentMessageID,
	}
	parent.Message.Text = r.ParentMessageBody
	parent.Message.Fragments = []Fragment{{Type: "text", Text: r.ParentMessageBody}}
	return &chat.Message{
		ID:        r.ParentMessageID,
		ThreadID:  threadID,
		Text:      r.ParentMessageBody,
		Formatted: ParseText(r.ParentMessageBody),
		Raw:       &RawMessage{Chat: parent},
		Author:    a.author(r.ParentUserID, r.ParentUserLogin, r.ParentUserName, a.isBot(r.ParentUserID)),
		Metadata:  chat.MessageMetadata{DateSent: replySent.Add(-time.Millisecond)},
	}
}

func (a *Adapter) whisperMessage(raw *RawMessage, threadID string) *chat.Message {
	e := raw.Whisper
	return &chat.Message{
		ID:        e.WhisperID,
		ThreadID:  threadID,
		Text:      e.Whisper.Text,
		Formatted: ParseText(e.Whisper.Text),
		Raw:       raw,
		Author:    a.author(e.FromUserID, e.FromUserLogin, e.FromUserName, a.isBot(e.FromUserID)),
		Metadata:  chat.MessageMetadata{DateSent: sentAt(raw.ReceivedAt)},
	}
}

// mentionsBot reports whether a chat message replies to the bot or has a
// mention fragment naming it.
func (a *Adapter) mentionsBot(e *ChatMessageEvent) bool {
	if e.Reply != nil && a.isBot(e.Reply.ParentUserID) {
		return true
	}
	for _, f := range e.Message.Fragments {
		if f.Type == "mention" && f.Mention != nil && a.isBot(f.Mention.UserID) {
			return true
		}
	}
	return false
}

func (a *Adapter) author(userID, login, displayName string, isMe bool) chat.Author {
	userName := cmp.Or(login, userID)
	bot := chat.BotUnknown
	if isMe {
		_, userName = a.identity()
		bot = chat.Bot
	}
	return chat.Author{
		UserID:   userID,
		UserName: userName,
		FullName: cmp.Or(displayName, userName),
		IsBot:    bot,
		IsMe:     isMe,
	}
}

func (a *Adapter) validSignature(id, timestamp string, body []byte, header string) bool {
	given, ok := strings.CutPrefix(header, "sha256=")
	if !ok || id == "" || timestamp == "" {
		return false
	}
	got, err := hex.DecodeString(given)
	if err != nil {
		return false
	}
	return hmac.Equal(got, a.sign(id, timestamp, body))
}

// sign is the HMAC-SHA256 of the message ID, timestamp and body, keyed by
// the webhook secret.
func (a *Adapter) sign(id, timestamp string, body []byte) []byte {
	h := hmac.New(sha256.New, []byte(a.cfg.WebhookSecret))
	h.Write([]byte(id))
	h.Write([]byte(timestamp))
	h.Write(body)
	return h.Sum(nil)
}

// whispererKey records that a person has whispered the bot.
func (a *Adapter) whispererKey(userID string) string {
	botID, _ := a.identity()
	return "twitch:whispered:" + botID + ":" + userID
}

func (a *Adapter) rememberWhisperer(ctx context.Context, host chat.Host, userID string) error {
	if err := host.State().Set(ctx, a.whispererKey(userID), json.RawMessage("true"), 0); err != nil {
		return fmt.Errorf("twitch: recording a whisper's sender: %w", err)
	}
	return nil
}

func sentAt(t time.Time) time.Time {
	if t.IsZero() {
		return time.Now()
	}
	return t
}
