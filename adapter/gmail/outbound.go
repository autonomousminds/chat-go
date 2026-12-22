package gmail

import (
	"context"
	"fmt"
	"iter"
	"slices"
	"strings"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/card"
)

// privateNotice opens a private email, so it reads as one if forwarded.
const privateNotice = "(private only)\n\n"

// PostMessage sends m as an email. In a Gmail thread it replies to the
// email being handled, or else to the newest email in the thread from
// someone else; on a recipient route it starts a new email. Files are
// attached; attachments by URL are not supported. The SentMessage carries
// Gmail's message and thread IDs, and its Raw is the *Reference.
func (a *Adapter) PostMessage(ctx context.Context, threadID string, m chat.PostableMessage) (*chat.SentMessage, error) {
	t, err := a.DecodeThreadID(threadID)
	if err != nil {
		return nil, err
	}
	if t.Recipient != "" {
		return a.send(ctx, Outgoing{To: []Address{{Address: t.Recipient}}, Subject: "Private message"}, m, false)
	}
	c, err := a.continuation(ctx, t.ThreadID)
	if err != nil {
		return nil, err
	}
	return a.send(ctx, Outgoing{Continuation: c}, m, false)
}

// Reply sends m as a reply to the message messageID, to its sender, or
// with Config.ReplyAll to everyone on it. A reply to an email the mailbox
// sent goes to the people that email went to. After a private exchange, Reply
// is the way back to the original group.
func (a *Adapter) Reply(ctx context.Context, threadID, messageID string, m chat.PostableMessage) (*chat.SentMessage, error) {
	e, err := a.fetchEmail(ctx, threadID, messageID)
	if err != nil {
		return nil, err
	}
	c, err := ExtractContinuation(e, a.mailbox, a.cfg.ReplyAll)
	if err != nil {
		return nil, err
	}
	return a.send(ctx, Outgoing{Continuation: c}, m, false)
}

// PostPrivate sends m to the email address to only, with no Cc or Bcc, in
// the Gmail thread threadID when it is one, keeping its subject and reply
// headers. The body opens with "(private only)". Gmail has no private
// messages: this is a permanent email, and nothing stops it being
// forwarded. On a recipient route, or the mailbox's channel, it starts a
// new email with the subject "Private message".
func (a *Adapter) PostPrivate(ctx context.Context, threadID, to string, m chat.PostableMessage) (*chat.SentMessage, error) {
	if !validEmail(to) {
		return nil, fmt.Errorf("gmail: %q is not a single email address", to)
	}
	out := Outgoing{To: []Address{{Address: to}}, Cc: []Address{}, Subject: "Private message"}
	if threadID != a.channel() {
		t, err := a.DecodeThreadID(threadID)
		if err != nil {
			return nil, err
		}
		if t.ThreadID != "" {
			if out.Continuation, err = a.continuation(ctx, t.ThreadID); err != nil {
				return nil, err
			}
		}
	}
	return a.send(ctx, out, m, true)
}

// Stream sends a streamed reply once it is complete: email cannot be
// edited after it is sent. A stream without text sends nothing. The text is
// capped at 1 MiB.
func (a *Adapter) Stream(ctx context.Context, threadID string, chunks iter.Seq2[chat.StreamChunk, error], _ chat.StreamOptions) (*chat.SentMessage, error) {
	var text strings.Builder
	for c, err := range chunks {
		if err != nil {
			// Half an email cannot be taken back or completed.
			return nil, err
		}
		text.WriteString(c.Markdown)
		if text.Len() > maxStreamText {
			return nil, fmt.Errorf("%w: the streamed email is over 1 MiB", ErrTooLarge)
		}
	}
	if strings.TrimSpace(text.String()) == "" {
		return &chat.SentMessage{ThreadID: threadID}, nil
	}
	return a.PostMessage(ctx, threadID, chat.Text(text.String()))
}

// EditMessage returns an error wrapping chat.ErrNotSupported: sent email
// cannot be edited. Client.CreateDraft saves a draft to edit instead.
func (a *Adapter) EditMessage(context.Context, string, string, chat.PostableMessage) (*chat.SentMessage, error) {
	return nil, chat.NotSupported("gmail", "editing sent email")
}

// DeleteMessage returns an error wrapping chat.ErrNotSupported: deleting
// the mailbox's copy would not call back a delivered email.
func (a *Adapter) DeleteMessage(context.Context, string, string) error {
	return chat.NotSupported("gmail", "deleting sent email")
}

// AddReaction returns an error wrapping chat.ErrNotSupported.
func (a *Adapter) AddReaction(context.Context, string, string, chat.Emoji) error {
	return chat.NotSupported("gmail", "reactions")
}

// RemoveReaction returns an error wrapping chat.ErrNotSupported.
func (a *Adapter) RemoveReaction(context.Context, string, string, chat.Emoji) error {
	return chat.NotSupported("gmail", "reactions")
}

// StartTyping does nothing: email has no typing indicator.
func (a *Adapter) StartTyping(context.Context, string, chat.TypingOptions) error { return nil }

// continuation returns the reply context in a Gmail thread: the email
// being handled when it is in the thread, or else the newest email in it
// that the mailbox did not send. Spam and trash are passed over: a reply
// to a spammer would only confirm the address.
func (a *Adapter) continuation(ctx context.Context, threadID string) (*Continuation, error) {
	if m := chat.MessageFrom(ctx); m != nil && m.ThreadID == a.encode(ThreadID{ThreadID: threadID}) {
		e, ok := m.Raw.(*Email)
		if !ok {
			// A message that was queued in the state store comes back
			// without its email.
			var err error
			if e, err = a.fetchEmail(ctx, m.ThreadID, m.ID); err != nil {
				return nil, err
			}
		}
		return ExtractContinuation(e, a.mailbox, a.cfg.ReplyAll)
	}
	th, err := a.client.Thread(ctx, threadID)
	if err != nil {
		return nil, err
	}
	for _, r := range slices.Backward(th.Messages) {
		if r.hasLabel(excludedLabels) {
			continue
		}
		e, err := a.load(ctx, r.ID)
		if err != nil {
			return nil, err
		}
		return ExtractContinuation(e, a.mailbox, a.cfg.ReplyAll)
	}
	return nil, fmt.Errorf("gmail: thread %s: %w", threadID, ErrNoIncomingMessage)
}

// send composes m into out and sends it.
func (a *Adapter) send(ctx context.Context, out Outgoing, m chat.PostableMessage, private bool) (*chat.SentMessage, error) {
	if len(m.Attachments) > 0 {
		return nil, chat.NotSupported("gmail", "attachments by URL; send Files with their data")
	}
	if m.Native != nil {
		return nil, chat.NotSupported("gmail", "native messages")
	}
	out.Text = a.render(m)
	if private {
		out.Text = privateNotice + out.Text
	}
	for _, f := range m.Files {
		out.Attachments = append(out.Attachments, File{Filename: f.Filename, MIMEType: f.MIMEType, Data: f.Data})
	}
	ref, err := a.client.Send(ctx, out)
	if err != nil {
		return nil, err
	}
	return &chat.SentMessage{ID: a.encodeMessageID(ref.ID), ThreadID: a.encode(ThreadID{ThreadID: ref.ThreadID}), Raw: ref}, nil
}

// render returns the email body of m: Text and Markdown as written, and a card as its fallback text, all with emoji for the
// placeholders.
func (a *Adapter) render(m chat.PostableMessage) string {
	var text string
	switch {
	case m.Card != nil:
		text = m.FallbackText
		if text == "" {
			text = card.FallbackText(m.Card)
		}
	case m.Text != "":
		text = m.Text
	case m.Markdown != "":
		// Rendering it again would add escapes, such as "5 \* 3", which
		// the reader of a plain text email sees.
		text = strings.TrimRight(m.Markdown, " \t\r\n")
	case m.AST != nil:
		text = a.RenderMarkdown(m.AST)
	}
	return chat.ReplaceEmojiPlaceholders(text, a.emoji.Unicode)
}
