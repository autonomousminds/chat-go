package twitch

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"net/http"
	"strings"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/markdown"
)

// PostMessage sends m to a chat room as the bot, or whispers it. It is
// flattened to one line of plain text and cut to the limit: 500
// characters in chat and to a person who has not whispered the bot,
// 10,000 otherwise. Whitespace-only text, which the Chat posts for an
// empty reply, is not sent. The SentMessage's Raw is a *RawMessage.
func (a *Adapter) PostMessage(ctx context.Context, threadID string, m chat.PostableMessage) (*chat.SentMessage, error) {
	return a.post(ctx, threadID, m, "")
}

// Reply answers a chat message, which Twitch shows as a reply to it.
// Whispers have no replies, and are sent as they are.
func (a *Adapter) Reply(ctx context.Context, threadID, messageID string, m chat.PostableMessage) (*chat.SentMessage, error) {
	return a.post(ctx, threadID, m, messageID)
}

// PostChannelMessage posts to a chat room: its channel is its thread.
func (a *Adapter) PostChannelMessage(ctx context.Context, channelID string, m chat.PostableMessage) (*chat.SentMessage, error) {
	return a.post(ctx, channelID, m, "")
}

// EditMessage returns an error wrapping chat.ErrNotSupported: Twitch
// messages cannot be edited.
func (a *Adapter) EditMessage(context.Context, string, string, chat.PostableMessage) (*chat.SentMessage, error) {
	return nil, chat.NotSupported("twitch", "editing messages")
}

// DeleteMessage deletes a chat message as a moderator. The bot must be the
// broadcaster or a moderator, the app needs moderator:manage:chat_messages
// for the bot, and Twitch deletes only messages under 6 hours old that are
// not the broadcaster's or another moderator's. Whispers cannot be
// deleted.
func (a *Adapter) DeleteMessage(ctx context.Context, threadID, messageID string) error {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return err
	}
	if t.Whisper {
		return chat.NotSupported("twitch", "deleting whispers")
	}
	// Without a message ID, Twitch clears the whole room.
	if strings.TrimSpace(messageID) == "" {
		return errors.New("twitch: deleting a chat message needs its ID")
	}
	botID, _ := a.identity()
	_, err = helix[struct{}](ctx, a, appToken, http.MethodDelete, "/moderation/chat", map[string]string{
		"broadcaster_id": t.BroadcasterID,
		"moderator_id":   botID,
		"message_id":     messageID,
	}, nil)
	return err
}

// AddReaction returns an error wrapping chat.ErrNotSupported: Twitch has no
// reactions.
func (a *Adapter) AddReaction(context.Context, string, string, chat.Emoji) error {
	return chat.NotSupported("twitch", "reactions")
}

// RemoveReaction returns an error wrapping chat.ErrNotSupported.
func (a *Adapter) RemoveReaction(context.Context, string, string, chat.Emoji) error {
	return chat.NotSupported("twitch", "reactions")
}

// StartTyping does nothing: Twitch has no typing indicator.
func (a *Adapter) StartTyping(context.Context, string, chat.TypingOptions) error { return nil }

// Stream posts a streamed reply once it is complete: Twitch messages
// cannot be edited as text arrives. A stream that fails posts nothing; its
// error is returned.
func (a *Adapter) Stream(ctx context.Context, threadID string, chunks iter.Seq2[chat.StreamChunk, error], _ chat.StreamOptions) (*chat.SentMessage, error) {
	var text strings.Builder
	for c, err := range chunks {
		if err != nil {
			return nil, err
		}
		text.WriteString(c.Markdown)
	}
	return a.PostMessage(ctx, threadID, chat.Markdown(text.String()))
}

// SubscribeToChat subscribes callbackURL, the adapter's webhook, to a
// broadcaster's chat room, read as the bot. The bot must have authorized
// the app with user:read:chat and user:bot, and the broadcaster granted
// channel:bot or made the bot a moderator.
func (a *Adapter) SubscribeToChat(ctx context.Context, broadcasterID, callbackURL string) (*Subscription, error) {
	botID, _ := a.identity()
	return a.subscribe(ctx, "channel.chat.message", map[string]string{"broadcaster_user_id": broadcasterID, "user_id": botID}, callbackURL)
}

// SubscribeToWhispers subscribes callbackURL to whispers sent to the bot,
// which must have authorized the app with user:read:whispers or
// user:manage:whispers.
func (a *Adapter) SubscribeToWhispers(ctx context.Context, callbackURL string) (*Subscription, error) {
	botID, _ := a.identity()
	return a.subscribe(ctx, "user.whisper.message", map[string]string{"user_id": botID}, callbackURL)
}

func (a *Adapter) subscribe(ctx context.Context, kind string, condition map[string]string, callbackURL string) (*Subscription, error) {
	r, err := helix[Subscription](ctx, a, appToken, http.MethodPost, "/eventsub/subscriptions", nil, map[string]any{
		"type":      kind,
		"version":   "1",
		"condition": condition,
		"transport": map[string]string{"method": "webhook", "callback": callbackURL, "secret": a.cfg.WebhookSecret},
	})
	if err != nil {
		return nil, err
	}
	if len(r.Data) == 0 {
		return nil, fmt.Errorf("twitch: Twitch returned no subscription for %s", kind)
	}
	return &r.Data[0], nil
}

func (a *Adapter) post(ctx context.Context, threadID string, m chat.PostableMessage, replyTo string) (*chat.SentMessage, error) {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return nil, err
	}
	switch {
	case len(m.Files) > 0 || len(m.Attachments) > 0:
		return nil, chat.NotSupported("twitch", "files and attachments")
	case m.Native != nil:
		return nil, chat.NotSupported("twitch", "native messages")
	case m.Card == nil && m.AST == nil && strings.TrimSpace(m.Text) == "" && strings.TrimSpace(m.Markdown) == "":
		// The Chat posts blank text for an empty reply; Twitch refuses it.
		return a.blank(threadID, t), nil
	}
	text := a.render(m)
	if text == "" {
		return nil, ErrEmptyMessage
	}
	if t.Whisper {
		return a.whisper(ctx, threadID, t.UserID, text)
	}
	return a.sendChat(ctx, threadID, t.BroadcasterID, truncate(text, ChatMessageLimit), replyTo)
}

// render renders m as one line of plain text, with emoji placeholders
// replaced.
func (a *Adapter) render(m chat.PostableMessage) string {
	var text string
	switch {
	case m.Card != nil:
		text = CardText(m.Card)
	case m.Text != "":
		text = m.Text
	case m.Markdown != "":
		text = RenderMarkdown(markdown.Parse(m.Markdown))
	case m.AST != nil:
		text = RenderMarkdown(m.AST)
	}
	return SingleLine(chat.ReplaceEmojiPlaceholders(text, a.emoji.Unicode))
}

// sendChat sends a chat message as the bot, with the app access token.
func (a *Adapter) sendChat(ctx context.Context, threadID, broadcasterID, text, replyTo string) (*chat.SentMessage, error) {
	botID, _ := a.identity()
	body := map[string]string{"broadcaster_id": broadcasterID, "sender_id": botID, "message": text}
	if replyTo != "" {
		body["reply_parent_message_id"] = replyTo
	}
	r, err := helix[struct {
		MessageID  string `json:"message_id"`
		IsSent     bool   `json:"is_sent"`
		DropReason *struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"drop_reason"`
	}](ctx, a, appToken, http.MethodPost, "/chat/messages", nil, body)
	if err != nil {
		return nil, err
	}
	if len(r.Data) == 0 {
		return nil, errors.New("twitch: Twitch returned no result for the chat message")
	}
	sent := r.Data[0]
	if !sent.IsSent {
		// Twitch answers 200 for a message AutoMod held, a duplicate, or
		// one the room's modes forbid.
		e := &DroppedError{}
		if sent.DropReason != nil {
			e.Code, e.Message = sent.DropReason.Code, sent.DropReason.Message
		}
		return nil, e
	}
	_, userName := a.identity()
	e := &ChatMessageEvent{
		BroadcasterUserID: broadcasterID,
		ChatterUserID:     botID,
		ChatterUserLogin:  userName,
		ChatterUserName:   userName,
		MessageID:         sent.MessageID,
		MessageType:       "text",
	}
	e.Message.Text = text
	e.Message.Fragments = []Fragment{{Type: "text", Text: text}}
	return &chat.SentMessage{ID: sent.MessageID, ThreadID: threadID, Raw: &RawMessage{Chat: e, ReceivedAt: time.Now()}}, nil
}

// whisper sends a whisper with the bot's user access token.
func (a *Adapter) whisper(ctx context.Context, threadID, userID, text string) (*chat.SentMessage, error) {
	limit, err := a.whisperLimit(ctx, userID)
	if err != nil {
		return nil, err
	}
	text = truncate(text, limit)
	botID, userName := a.identity()
	_, err = helix[struct{}](ctx, a, userToken, http.MethodPost, "/whispers",
		map[string]string{"from_user_id": botID, "to_user_id": userID}, map[string]string{"message": text})
	if err != nil {
		return nil, err
	}
	// Twitch answers 204 with no whisper ID.
	e := &WhisperEvent{FromUserID: botID, FromUserLogin: userName, FromUserName: userName, ToUserID: userID, WhisperID: rand.Text()}
	e.Whisper.Text = text
	return &chat.SentMessage{ID: e.WhisperID, ThreadID: threadID, Raw: &RawMessage{Whisper: e, ReceivedAt: time.Now()}}, nil
}

// whisperLimit is WhisperLimit for a person who has whispered the bot, and
// FirstWhisperLimit for anyone else.
func (a *Adapter) whisperLimit(ctx context.Context, userID string) (int, error) {
	host, err := a.hostOf()
	if err != nil {
		return 0, err
	}
	raw, err := host.State().Get(ctx, a.whispererKey(userID))
	if err != nil {
		return 0, fmt.Errorf("twitch: reading whisper history: %w", err)
	}
	var whispered bool
	if raw != nil && json.Unmarshal(raw, &whispered) == nil && whispered {
		return WhisperLimit, nil
	}
	return FirstWhisperLimit, nil
}

// blank is the record of a blank message, which is not sent.
func (a *Adapter) blank(threadID string, t ThreadID) *chat.SentMessage {
	botID, userName := a.identity()
	id := rand.Text()
	raw := &RawMessage{ReceivedAt: time.Now()}
	if t.Whisper {
		raw.Whisper = &WhisperEvent{FromUserID: botID, FromUserLogin: userName, FromUserName: userName, ToUserID: t.UserID, WhisperID: id}
	} else {
		raw.Chat = &ChatMessageEvent{BroadcasterUserID: t.BroadcasterID, ChatterUserID: botID, ChatterUserLogin: userName, ChatterUserName: userName, MessageID: id, MessageType: "text"}
	}
	return &chat.SentMessage{ID: id, ThreadID: threadID, Raw: raw}
}
