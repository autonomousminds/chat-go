package messenger

import (
	"context"
	"fmt"
	"iter"
	"strings"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/internal/cardmap"
	"github.com/autonomousminds/chat-go/internal/plaintext"
	"github.com/autonomousminds/chat-go/internal/poststream"
	"github.com/autonomousminds/chat-go/internal/retry"
	"github.com/autonomousminds/chat-go/internal/textsplit"
	"github.com/autonomousminds/chat-go/markdown"
)

// PostMessage sends m. Text over MessageLimit is sent as several messages,
// split at paragraph breaks, line breaks or spaces where possible. A card
// becomes a template when one can show it, after a message with its text when
// the template would leave some out, and text otherwise. Files and
// attachments are not supported.
//
// The last message sent is returned, its Raw the *SendResponse. When one of
// several fails, the last one that was sent is returned with the error, or
// nil when none was.
func (a *Adapter) PostMessage(ctx context.Context, threadID string, m chat.PostableMessage) (*chat.SentMessage, error) {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return nil, err
	}
	messages, err := a.messages(m)
	if err != nil {
		return nil, err
	}
	var last *chat.SentMessage
	for i, message := range messages {
		sent, err := a.send(ctx, t, message)
		if err != nil {
			if len(messages) > 1 {
				err = fmt.Errorf("messenger: message %d of %d: %w", i+1, len(messages), err)
			}
			if i > 0 {
				last.Delivered = new(plaintext.ToMarkdown(texts(messages[:i])...))
			}
			return last, err
		}
		last = sent
	}
	return last, nil
}

// SendResponse is the Send API's answer.
type SendResponse struct {
	RecipientID string `json:"recipient_id"`
	MessageID   string `json:"message_id"`
}

// Stream sends a streamed reply once it is complete: Messenger messages
// cannot be edited as text arrives. When the stream fails or the turn is
// stopped, the text that had arrived is sent and the SentMessage is returned
// with the error.
func (a *Adapter) Stream(ctx context.Context, threadID string, chunks iter.Seq2[chat.StreamChunk, error], _ chat.StreamOptions) (*chat.SentMessage, error) {
	return poststream.Post(ctx, threadID, chunks, a.PostMessage)
}

// StartTyping shows the typing indicator. Messenger hides it after 20
// seconds or when the Page's next message arrives.
func (a *Adapter) StartTyping(ctx context.Context, threadID string, _ chat.TypingOptions) error {
	return a.senderAction(ctx, threadID, "typing_on")
}

// MarkAsRead marks the conversation as seen; Messenger marks everything up
// to now, not one message.
func (a *Adapter) MarkAsRead(ctx context.Context, threadID, _ string) error {
	return a.senderAction(ctx, threadID, "mark_seen")
}

func (a *Adapter) senderAction(ctx context.Context, threadID, action string) error {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return err
	}
	body := map[string]any{"recipient": map[string]string{"id": t.PSID}, "sender_action": action}
	return a.graph.PostJSON(ctx, action, "/me/messages", body, nil)
}

// messages returns the message objects of the Send API that carry m.
func (a *Adapter) messages(m chat.PostableMessage) ([]map[string]any, error) {
	if len(m.Files) > 0 || len(m.Attachments) > 0 {
		return nil, chat.NotSupported("messenger", "files and attachments")
	}
	var messages []map[string]any
	switch b := m.Body.(type) {
	case chat.NativeBody:
		tmpl, ok := b.Message.(*Template)
		if !ok {
			return nil, chat.NotSupported("messenger", "native messages other than *messenger.Template")
		}
		return []map[string]any{templateMessage(tmpl)}, nil
	case chat.CardBody:
		c := cardmap.Text(b.Card, a.unicodeEmoji)
		if tmpl, ok := CardToTemplate(c); ok {
			return append(textMessages(overflowText(c, tmpl)), templateMessage(tmpl)), nil
		}
		messages = textMessages(CardToText(c))
	default:
		messages = textMessages(a.unicodeEmoji(a.renderText(m)))
	}
	if len(messages) == 0 {
		return nil, ErrEmptyMessage
	}
	return messages, nil
}

func (a *Adapter) send(ctx context.Context, t ThreadID, message map[string]any) (*chat.SentMessage, error) {
	var res SendResponse
	body := map[string]any{"recipient": map[string]string{"id": t.PSID}, "message": message, "messaging_type": "RESPONSE"}
	err := retry.Do(ctx, func(ctx context.Context) error {
		return a.graph.PostJSON(ctx, "send message", "/me/messages", body, &res)
	})
	if err != nil {
		return nil, err
	}
	return &chat.SentMessage{ID: res.MessageID, ThreadID: t.String(), Raw: &res}, nil
}

// textMessages returns the message objects of text, split at MessageLimit,
// or none when text is blank.
func textMessages(text string) []map[string]any {
	if strings.TrimSpace(text) == "" {
		return nil
	}
	var out []map[string]any
	for _, piece := range textsplit.UTF16(text, MessageLimit) {
		out = append(out, map[string]any{"text": piece})
	}
	return out
}

// texts returns the texts of the messages that have one.
func texts(messages []map[string]any) []string {
	var out []string
	for _, m := range messages {
		if text, ok := m["text"].(string); ok {
			out = append(out, text)
		}
	}
	return out
}

func templateMessage(t *Template) map[string]any {
	return map[string]any{"attachment": map[string]any{"type": "template", "payload": t}}
}

func (a *Adapter) renderText(m chat.PostableMessage) string {
	switch b := m.Body.(type) {
	case chat.TextBody:
		return string(b)
	case chat.MarkdownBody:
		// Converted first, as a table is drawn to the width of its text.
		return a.RenderMarkdown(markdown.Parse(a.unicodeEmoji(string(b))))
	case chat.ASTBody:
		return a.RenderMarkdown(plaintext.ReplaceInTables(b.Root, a.unicodeEmoji))
	default: // not text
		return ""
	}
}

func (a *Adapter) unicodeEmoji(s string) string {
	return chat.ReplaceEmojiPlaceholders(s, a.emoji.Unicode)
}
