package messenger

import (
	"context"
	"errors"
	"iter"
	"strings"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/internal/utf16"
	"github.com/autonomousminds/chat-go/markdown"
)

// ErrEmptyMessage means a message has no text to send.
var ErrEmptyMessage = errors.New("messenger: message text is empty")

// PostMessage sends m. A card becomes a template when one can show it, and
// text otherwise; text over MessageLimit is cut. Files and attachments are
// not supported. The SentMessage's Raw is the *SendResponse.
func (a *Adapter) PostMessage(ctx context.Context, threadID string, m chat.PostableMessage) (*chat.SentMessage, error) {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return nil, err
	}
	if len(m.Files) > 0 || len(m.Attachments) > 0 {
		return nil, chat.NotSupported("messenger", "files and attachments")
	}
	var message map[string]any
	switch {
	case m.Native != nil:
		tmpl, ok := m.Native.(*Template)
		if !ok {
			return nil, chat.NotSupported("messenger", "native messages other than *messenger.Template")
		}
		message = templateMessage(tmpl)
	case m.Card != nil:
		if tmpl, ok := CardToTemplate(m.Card); ok {
			message = templateMessage(a.emojiTemplate(tmpl))
			break
		}
		message, err = a.textMessage(CardToText(m.Card))
	default:
		message, err = a.textMessage(a.renderText(m))
	}
	if err != nil {
		return nil, err
	}
	var res SendResponse
	body := map[string]any{"recipient": map[string]string{"id": t.PSID}, "message": message, "messaging_type": "RESPONSE"}
	if err := a.graph.PostJSON(ctx, "send message", "/me/messages", body, &res); err != nil {
		return nil, err
	}
	return &chat.SentMessage{ID: res.MessageID, ThreadID: threadID, Raw: &res}, nil
}

// SendResponse is the Send API's answer.
type SendResponse struct {
	RecipientID string `json:"recipient_id"`
	MessageID   string `json:"message_id"`
}

// Stream sends a streamed reply once it is complete: Messenger messages
// cannot be edited as text arrives.
func (a *Adapter) Stream(ctx context.Context, threadID string, chunks iter.Seq2[chat.StreamChunk, error], _ chat.StreamOptions) (*chat.SentMessage, error) {
	var text strings.Builder
	for c, err := range chunks {
		if err != nil {
			return nil, err
		}
		text.WriteString(c.Markdown)
	}
	if strings.TrimSpace(text.String()) == "" {
		return &chat.SentMessage{ThreadID: threadID}, nil
	}
	return a.PostMessage(ctx, threadID, chat.Markdown(text.String()))
}

// EditMessage returns an error wrapping chat.ErrNotSupported: Messenger
// messages cannot be edited.
func (a *Adapter) EditMessage(context.Context, string, string, chat.PostableMessage) (*chat.SentMessage, error) {
	return nil, chat.NotSupported("messenger", "editing messages")
}

// DeleteMessage returns an error wrapping chat.ErrNotSupported.
func (a *Adapter) DeleteMessage(context.Context, string, string) error {
	return chat.NotSupported("messenger", "deleting messages")
}

// AddReaction returns an error wrapping chat.ErrNotSupported: a Page
// cannot react through the API.
func (a *Adapter) AddReaction(context.Context, string, string, chat.Emoji) error {
	return chat.NotSupported("messenger", "reactions")
}

// RemoveReaction returns an error wrapping chat.ErrNotSupported.
func (a *Adapter) RemoveReaction(context.Context, string, string, chat.Emoji) error {
	return chat.NotSupported("messenger", "reactions")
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

// textMessage is the message object of text, with emoji placeholders
// replaced, cut to MessageLimit.
func (a *Adapter) textMessage(text string) (map[string]any, error) {
	text = utf16.Truncate(a.unicodeEmoji(text), MessageLimit)
	if strings.TrimSpace(text) == "" {
		return nil, ErrEmptyMessage
	}
	return map[string]any{"text": text}, nil
}

func templateMessage(t *Template) map[string]any {
	return map[string]any{"attachment": map[string]any{"type": "template", "payload": t}}
}

// emojiTemplate replaces emoji placeholders in the template's texts.
func (a *Adapter) emojiTemplate(t *Template) *Template {
	t.Text = a.unicodeEmoji(t.Text)
	for i := range t.Elements {
		e := &t.Elements[i]
		e.Title, e.Subtitle = a.unicodeEmoji(e.Title), a.unicodeEmoji(e.Subtitle)
		for j := range e.Buttons {
			e.Buttons[j].Title = a.unicodeEmoji(e.Buttons[j].Title)
		}
	}
	for j := range t.Buttons {
		t.Buttons[j].Title = a.unicodeEmoji(t.Buttons[j].Title)
	}
	return t
}

func (a *Adapter) renderText(m chat.PostableMessage) string {
	switch {
	case m.Text != "":
		return m.Text
	case m.Markdown != "":
		return a.RenderMarkdown(markdown.Parse(m.Markdown))
	case m.AST != nil:
		return a.RenderMarkdown(m.AST)
	}
	return ""
}

func (a *Adapter) unicodeEmoji(s string) string {
	return chat.ReplaceEmojiPlaceholders(s, a.emoji.Unicode)
}
