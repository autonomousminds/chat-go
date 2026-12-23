package telegram

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"regexp"
	"strconv"
	"strings"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/card"
	"github.com/autonomousminds/chat-go/internal/cardmap"
	"github.com/autonomousminds/chat-go/internal/oneshot"
	"github.com/autonomousminds/chat-go/internal/plaintext"
	iutf16 "github.com/autonomousminds/chat-go/internal/utf16"
	"github.com/autonomousminds/chat-go/markdown"
)

const (
	// Split long messages are paced to Telegram's per-chat limits: about a
	// message a second in private chats and 20 a minute in groups.
	privateInterval = 1100 * time.Millisecond
	groupInterval   = 3100 * time.Millisecond

	// maxUpload is the largest file a bot can upload.
	maxUpload = 50 << 20
)

// PostMessage implements chat.Adapter.
//
// Markdown, AST and plain text messages are sent as rich messages when the
// Bot API offers them, and otherwise as MarkdownV2; text sent with
// chat.Text goes as written. A card's buttons become an inline keyboard
// under its text. One file is sent with the text as its caption; several
// (2 to 10) as an album.
func (a *Adapter) PostMessage(ctx context.Context, threadID string, m chat.PostableMessage) (*chat.SentMessage, error) {
	return a.post(ctx, threadID, m, "")
}

// Reply implements chat.Replier: the message is a Telegram reply to
// msgID. When that message is gone, it is sent without the reply.
func (a *Adapter) Reply(ctx context.Context, threadID, msgID string, m chat.PostableMessage) (*chat.SentMessage, error) {
	return a.post(ctx, threadID, m, msgID)
}

// PostChannelMessage implements chat.ChannelPoster. channelID may be a
// thread ID or a bare chat ID.
func (a *Adapter) PostChannelMessage(ctx context.Context, channelID string, m chat.PostableMessage) (*chat.SentMessage, error) {
	return a.post(ctx, channelID, m, "")
}

func (a *Adapter) post(ctx context.Context, threadID string, m chat.PostableMessage, replyTo string) (*chat.SentMessage, error) {
	if _, ok := m.Body.(chat.NativeBody); ok {
		return nil, chat.NotSupported("telegram", "native messages")
	}
	if a.cfg.LongMessages != LongMessagesSplit {
		return a.send(ctx, threadID, m, replyTo, nil)
	}
	s := &splitState{}
	parts := a.splitLong(m, !a.richOff.Load())
	if parts == nil {
		parts = []chat.PostableMessage{m}
	}
	var sent *chat.SentMessage
	for i, part := range parts {
		r := ""
		if i == 0 {
			r = replyTo
		}
		last, err := a.send(ctx, threadID, part, r, s)
		if last != nil {
			sent = last
		}
		if err != nil {
			if s.delivered > 0 {
				err = fmt.Errorf("telegram: only %d messages of a split post were sent: %w", s.delivered, err)
				sent.Delivered = new(strings.Join(s.sent, "\n\n"))
			}
			return sent, err
		}
	}
	return sent, nil
}

// replyParameters makes a message a reply. allow_sending_without_reply
// sends it anyway when the target is gone.
type replyParameters struct {
	MessageID                int64 `json:"message_id"`
	AllowSendingWithoutReply bool  `json:"allow_sending_without_reply"`
}

// bodies are a message's text in its parse mode and its plain-text
// fallback, sent when Telegram cannot parse the text.
type bodies struct{ text, plain string }

// send sends one message. s is set in split mode: text that a rich
// fallback leaves too long is split again, and every text send is paced
// through sendPart. When a later part fails, send returns the last one sent
// with the error.
func (a *Adapter) send(ctx context.Context, threadID string, m chat.PostableMessage, replyTo string, s *splitState) (*chat.SentMessage, error) {
	thread, err := resolveThreadID(threadID)
	if err != nil {
		return nil, err
	}
	if len(m.Files) > 0 && len(m.Attachments) > 0 {
		return nil, fmt.Errorf("%w: a message cannot have both files and attachments", ErrMediaGroup)
	}
	o, err := a.prepare(thread, m)
	if err != nil {
		return nil, err
	}
	if replyTo != "" {
		id, err := decodeMessageID(replyTo, thread.ChatID)
		if err != nil {
			return nil, err
		}
		o.reply = &replyParameters{MessageID: id, AllowSendingWithoutReply: true}
	}
	msgs, err := a.sendContent(ctx, o, m, s)
	if len(msgs) == 0 {
		if err != nil {
			return nil, err
		}
		return nil, &chat.PlatformError{Adapter: "telegram", Op: "send", Err: errors.New("no message in the response")}
	}
	var content *sentContent
	// The whole message's content describes only a single sent message.
	if o.rich != nil && len(msgs) == 1 {
		content = &sentContent{text: o.rich.text, formatted: o.rich.formatted}
	}
	var last *chat.Message
	for _, raw := range msgs {
		last = a.parseMessage(raw, threadOf(raw, &thread).String(), content)
		a.cache.put(last)
		if s != nil {
			s.sent = append(s.sent, strings.TrimSpace(markdown.String(last.Formatted)))
		}
	}
	return &chat.SentMessage{ID: last.ID, ThreadID: last.ThreadID, Raw: last.Raw}, err
}

// outgoing is a message as the Bot API takes it.
type outgoing struct {
	thread ThreadID
	text   bodies // cut to what one message holds
	cut    bool   // whether the whole text is over MessageLimit
	mode   parseMode
	rich   *richContent // nil when the message has no rich form
	// keyboard and reply are nil when the message has none.
	keyboard *InlineKeyboard
	reply    *replyParameters
}

// prepare renders m, to be sent to thread or to replace a message there.
func (a *Adapter) prepare(thread ThreadID, m chat.PostableMessage) (outgoing, error) {
	keyboard, err := a.keyboard(m)
	if err != nil {
		return outgoing{}, err
	}
	limit := MessageLimit
	if len(m.Files) > 0 || len(m.Attachments) > 0 {
		limit = CaptionLimit
	}
	full := a.bodies(m)
	return outgoing{
		thread:   thread,
		text:     bodies{a.cutText(m, limit), truncatePlain(full.plain, limit)},
		cut:      !fitsRegular(full),
		mode:     modeOf(m),
		rich:     a.richContent(m),
		keyboard: keyboard,
	}, nil
}

// addOptions sets the fields of a request for o's keyboard and reply.
func (o *outgoing) addOptions(fields map[string]any) {
	if o.keyboard != nil {
		fields["reply_markup"] = o.keyboard
	}
	if o.reply != nil {
		fields["reply_parameters"] = o.reply
	}
}

// sendContent sends o with the files of m, or as text when it has none. It
// returns the messages sent before an error with it.
func (a *Adapter) sendContent(ctx context.Context, o outgoing, m chat.PostableMessage, s *splitState) ([]*Message, error) {
	switch {
	case len(m.Files) == 1:
		return one(a.sendDocument(ctx, o, m.Files[0]))
	case len(m.Files) > 1:
		return a.sendDocumentGroup(ctx, o, m.Files)
	case len(m.Attachments) == 1:
		return one(a.sendAttachment(ctx, o, m.Attachments[0]))
	case len(m.Attachments) > 1:
		return a.sendAttachmentGroup(ctx, o, m.Attachments)
	case strings.TrimSpace(o.text.text) == "":
		return nil, ErrEmptyMessage
	}
	regular := func() ([]*Message, error) { return a.sendRegular(ctx, o, m, s) }
	if o.rich == nil {
		return regular()
	}
	return a.withRichFallback("sendRichMessage", func() ([]*Message, error) { return one(a.sendRich(ctx, o, s)) }, regular)
}

// one is the list of the message sent, for a call that sends only one.
func one(m *Message, err error) ([]*Message, error) {
	if err != nil {
		return nil, err
	}
	return []*Message{m}, nil
}

// sendRich sends o as a rich message.
func (a *Adapter) sendRich(ctx context.Context, o outgoing, s *splitState) (*Message, error) {
	return a.sendPart(ctx, o.thread, s, func() (*Message, error) {
		p := o.thread.target()
		p["rich_message"] = map[string]any{"markdown": o.rich.markdown}
		o.addOptions(p)
		var out Message
		return &out, a.call(ctx, "sendRichMessage", p, &out)
	})
}

// sendRegular sends o, the rendered m, as a regular message. In split mode,
// text sized for a rich message, or sent after rich messages became
// unavailable, can be over the regular limit; it is split again rather than
// cut. The messages sent before an error are returned with it.
func (a *Adapter) sendRegular(ctx context.Context, o outgoing, m chat.PostableMessage, s *splitState) ([]*Message, error) {
	var parts []chat.PostableMessage
	if s != nil && o.cut {
		parts = a.splitLong(m, false)
	}
	if parts == nil {
		return one(a.sendPart(ctx, o.thread, s, func() (*Message, error) { return a.sendText(ctx, o) }))
	}
	var out []*Message
	for i, part := range parts {
		p, err := a.prepare(o.thread, part)
		if err != nil {
			return out, err
		}
		if i == 0 {
			p.reply = o.reply
		}
		msg, err := a.sendPart(ctx, o.thread, s, func() (*Message, error) { return a.sendText(ctx, p) })
		if err != nil {
			return out, err
		}
		out = append(out, msg)
	}
	return out, nil
}

// sendText sends the text of o once, again as plain text when Telegram
// cannot parse its MarkdownV2.
func (a *Adapter) sendText(ctx context.Context, o outgoing) (*Message, error) {
	var out Message
	err := withMarkdownFallback(o.mode, o.text, func(mode parseMode, text string) error {
		p := o.thread.target()
		p["text"] = text
		if pm := mode.botAPI(); pm != "" {
			p["parse_mode"] = pm
		}
		o.addOptions(p)
		return a.call(ctx, "sendMessage", p, &out)
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// withMarkdownFallback runs op with the text in its parse mode, and again
// with the plain text when Telegram cannot parse the MarkdownV2.
func withMarkdownFallback(mode parseMode, b bodies, op func(mode parseMode, text string) error) error {
	err := op(mode, b.text)
	if err == nil || mode != modeMarkdownV2 || !parseError(err) {
		return err
	}
	fallback := b.plain
	if strings.TrimSpace(fallback) == "" {
		fallback = b.text
	}
	return op(modePlain, fallback)
}

// withRichFallback runs op, and fallback when the rich message it sends
// cannot be sent. When the Bot API has no rich messages, the adapter stops
// trying them.
func (a *Adapter) withRichFallback(method string, op, fallback func() ([]*Message, error)) ([]*Message, error) {
	msgs, err := op()
	if err == nil || !richFallback(err, method) {
		return msgs, err
	}
	if richUnavailable(err, method) {
		a.richOff.Store(true)
	}
	return fallback()
}

// splitState is the progress of one split post.
type splitState struct {
	delivered int
	lastAt    time.Time
	sent      []string // the Markdown of each message delivered
}

// sendPart sends one message with op. When it is one of a split post, after
// the first, sendPart waits out the chat's pacing interval. s is nil for a
// message that is not split.
func (a *Adapter) sendPart(ctx context.Context, thread ThreadID, s *splitState, op func() (*Message, error)) (*Message, error) {
	if s == nil {
		return op()
	}
	if s.delivered > 0 {
		interval := groupInterval
		if a.IsDM(thread.String()) {
			interval = privateInterval
		}
		if err := a.sleep(ctx, interval-a.now().Sub(s.lastAt)); err != nil {
			return nil, err
		}
	}
	msg, err := op()
	if err != nil {
		return nil, err
	}
	s.delivered++
	s.lastAt = a.now()
	return msg, nil
}

// splitLong splits a text message too long for one Telegram message into
// parts that each fit: sized for a rich message when rich is set, else for
// a regular message and its plain-text fallback. It returns nil when the
// message fits as it would be sent, or is not text.
func (a *Adapter) splitLong(m chat.PostableMessage, rich bool) []chat.PostableMessage {
	if len(m.Files) > 0 || len(m.Attachments) > 0 {
		return nil
	}
	var ast *markdown.Root
	switch body := m.Body.(type) {
	case chat.TextBody:
		// Placeholders are resolved first, so a break can't land inside one
		// and each part's length is its length as sent.
		source := a.unicode(string(body))
		if iutf16.Len(source) <= MessageLimit {
			return nil
		}
		var parts []chat.PostableMessage
		for _, p := range splitPlain(source, func(s string) bool { return iutf16.Len(s) <= MessageLimit }) {
			// Telegram refuses a whitespace-only message.
			if strings.TrimSpace(p) != "" {
				parts = append(parts, chat.Text(p))
			}
		}
		return parts
	case chat.MarkdownBody:
		// Re-rendering parts would escape the underscores of a placeholder
		// such as {{emoji:thumbs_up}}, so they are resolved in the source.
		ast = markdown.Parse(a.unicode(string(body)))
	case chat.ASTBody:
		ast = body.Root
	default:
		return nil
	}
	if rich && fitsRich(a.richMarkdown(m)) || !rich && fitsRegular(a.bodies(m)) {
		return nil
	}
	fits := func(r *markdown.Root) bool { return fitsRegular(a.bodies(chat.FromAST(r))) }
	if rich {
		fits = func(r *markdown.Root) bool { return fitsRich(a.richMarkdown(chat.FromAST(r))) }
	}
	var parts []chat.PostableMessage
	for _, p := range splitMarkdown(ast, fits) {
		if strings.TrimSpace(RenderMarkdown(p)) != "" {
			parts = append(parts, chat.FromAST(p))
		}
	}
	// A regular message that splits into one part failed the check only
	// for its plain-text fallback; sending it as it is keeps that fallback.
	if len(parts) == 0 || len(parts) == 1 && !rich {
		return nil
	}
	return parts
}

// fitsRegular reports whether a regular message and its plain-text
// fallback both fit without truncation.
func fitsRegular(b bodies) bool {
	return iutf16.Len(b.text) <= MessageLimit && iutf16.Len(b.plain) <= MessageLimit
}

// modeOf is how a message's text is sent: chat.Text as written, anything
// rendered by the adapter as MarkdownV2.
func modeOf(m chat.PostableMessage) parseMode {
	if _, ok := m.Body.(chat.TextBody); ok {
		return modePlain
	}
	return modeMarkdownV2
}

// bodies renders a message's text and plain-text fallback, untruncated,
// with emoji placeholders resolved.
func (a *Adapter) bodies(m chat.PostableMessage) bodies { return a.bodiesWith(m, plaintext.DrawTables) }

// cutText renders a message's text, cut to limit. The addresses of a table's
// links are left out when the text would be cut because of them.
func (a *Adapter) cutText(m chat.PostableMessage, limit int) string {
	text, mode := a.bodies(m).text, modeOf(m)
	if !fits(text, limit, mode) {
		text = a.bodiesWith(m, plaintext.DrawTablesAlone).text
	}
	return truncate(text, limit, mode)
}

// drawTables is plaintext.DrawTables or plaintext.DrawTablesAlone.
type drawTables func(root *markdown.Root, replace func(string) string) *markdown.Root

func (a *Adapter) bodiesWith(m chat.PostableMessage, draw drawTables) bodies {
	var b bodies
	switch body := m.Body.(type) {
	case chat.CardBody:
		c := cardmap.Text(body.Card, a.unicode)
		b = bodies{
			a.markdownV2(markdown.Parse(cmp.Or(body.FallbackText, cardMarkdown(c))), draw),
			cmp.Or(body.FallbackText, card.FallbackText(c)),
		}
	case chat.TextBody:
		b = bodies{string(body), string(body)}
	case chat.MarkdownBody:
		plain := plainWithLinks(markdown.Parse(string(body)))
		if strings.TrimSpace(plain) == "" {
			plain = string(body)
		}
		b = bodies{a.markdownV2(markdown.Parse(string(body)), draw), plain}
	case chat.ASTBody:
		b = bodies{a.markdownV2(body.Root, draw), plainWithLinks(body.Root)}
	case chat.NativeBody: // post and EditMessage refuse it
	}
	return bodies{a.unicode(b.text), a.unicode(b.plain)}
}

// markdownV2 renders a tree as MarkdownV2 with its emoji placeholders
// resolved: in tables first, as they are drawn to the width of their text.
func (a *Adapter) markdownV2(root *markdown.Root, draw drawTables) string {
	return a.unicode(escapedPlaceholder.ReplaceAllStringFunc(RenderMarkdown(draw(root, a.unicode)), func(s string) string {
		return EscapeMarkdownV2(a.unicode(markdownV2Escape.ReplaceAllString(s, "$1")))
	}))
}

var markdownV2Escape = regexp.MustCompile(`\\(.)`)

// escapedPlaceholder is an emoji placeholder with MarkdownV2's escapes.
var escapedPlaceholder = regexp.MustCompile(`(?i)\\\{\\\{emoji:(?:[^{}\s\\]|\\[^{}\s])+\\\}\\\}`)

func (a *Adapter) unicode(s string) string { return chat.ReplaceEmojiPlaceholders(s, a.emoji.Unicode) }

// richContent is a message as a rich message, with the content it
// describes.
type richContent struct {
	markdown  string
	text      string
	formatted *markdown.Root
}

// richContent returns m as a rich message, or nil when it is not sent as
// one: rich messages are unavailable, or m is a card, has files or is text
// to send as written.
func (a *Adapter) richContent(m chat.PostableMessage) *richContent {
	if a.richOff.Load() || len(m.Files) > 0 || len(m.Attachments) > 0 {
		return nil
	}
	switch body := m.Body.(type) {
	case chat.MarkdownBody:
		f := markdown.Parse(string(body))
		return &richContent{truncateRich(a.richMarkdown(m)), markdown.PlainText(f), f}
	case chat.ASTBody:
		return &richContent{truncateRich(a.richMarkdown(m)), markdown.PlainText(body.Root), body.Root}
	default:
		return nil
	}
}

// richMarkdown is the untruncated Markdown of a rich message, with emoji
// placeholders resolved.
func (a *Adapter) richMarkdown(m chat.PostableMessage) string {
	switch body := m.Body.(type) {
	case chat.MarkdownBody:
		return a.unicode(string(body))
	case chat.ASTBody:
		return a.unicode(markdown.String(body.Root))
	default:
		return ""
	}
}

// keyboard renders the buttons of a card message.
func (a *Adapter) keyboard(m chat.PostableMessage) (*InlineKeyboard, error) {
	body, ok := m.Body.(chat.CardBody)
	if !ok {
		return nil, nil
	}
	return RenderKeyboard(body.Card, a.unicode)
}

// EditMessage implements chat.MessageEditor. Editing a card replaces its
// buttons; editing anything else removes them. A message sent with a file has
// its caption replaced and keeps the file.
func (a *Adapter) EditMessage(ctx context.Context, threadID, msgID string, m chat.PostableMessage) (*chat.SentMessage, error) {
	sent, _, err := a.editMessage(ctx, threadID, msgID, m)
	return sent, err
}

// editMessage edits a message as EditMessage does. It also reports whether the
// text was cut, as it is over the limit of a regular message and was not
// accepted as a rich one.
func (a *Adapter) editMessage(ctx context.Context, threadID, msgID string, m chat.PostableMessage) (_ *chat.SentMessage, cut bool, _ error) {
	if _, ok := m.Body.(chat.NativeBody); ok {
		return nil, false, chat.NotSupported("telegram", "native messages")
	}
	if len(m.Files) > 0 || len(m.Attachments) > 0 {
		return nil, false, chat.NotSupported("telegram", "files in edits")
	}
	thread, err := resolveThreadID(threadID)
	if err != nil {
		return nil, false, err
	}
	id, err := decodeMessageID(msgID, thread.ChatID)
	if err != nil {
		return nil, false, err
	}
	o, err := a.prepare(thread, m)
	if err != nil {
		return nil, false, err
	}
	if o.keyboard == nil {
		o.keyboard = &InlineKeyboard{Rows: [][]InlineButton{}}
	}
	if strings.TrimSpace(o.text.text) == "" {
		return nil, false, ErrEmptyMessage
	}
	e := &edit{a: a, outgoing: o, m: m, id: id}
	if err := e.send(ctx); err != nil {
		return nil, false, err
	}
	sent, err := e.sent()
	return sent, e.cut && !e.asRich, err
}

// edit is the edit of one message.
type edit struct {
	a *Adapter
	outgoing
	m  chat.PostableMessage
	id int64

	asRich    bool            // whether Telegram took the rich message
	unchanged bool            // whether the message had this content already
	result    json.RawMessage // the edited message, or true
}

// send replaces the message's text, or its caption when it has no text.
func (e *edit) send(ctx context.Context) error {
	err := e.sendText(ctx)
	if !noText(err) {
		return err
	}
	e.asRich, e.rich = false, nil
	e.text = bodies{e.a.cutText(e.m, CaptionLimit), truncatePlain(e.text.plain, CaptionLimit)}
	return withMarkdownFallback(e.mode, e.text, func(mode parseMode, text string) error {
		fields := map[string]any{}
		addCaption(fields, text, mode)
		return e.call(ctx, "editMessageCaption", fields)
	})
}

// sendText replaces the text with the rich message, when there is one, or
// else with the regular text.
func (e *edit) sendText(ctx context.Context) error {
	regular := func() ([]*Message, error) {
		e.asRich = false
		return nil, withMarkdownFallback(e.mode, e.text, func(mode parseMode, text string) error {
			fields := map[string]any{"text": text}
			if pm := mode.botAPI(); pm != "" {
				fields["parse_mode"] = pm
			}
			return e.call(ctx, "editMessageText", fields)
		})
	}
	if e.rich == nil {
		_, err := regular()
		return err
	}
	e.asRich = true
	_, err := e.a.withRichFallback("editMessageText", func() ([]*Message, error) {
		return nil, e.call(ctx, "editMessageText", map[string]any{"rich_message": map[string]any{"markdown": e.rich.markdown}})
	}, regular)
	return err
}

// call makes one edit request.
func (e *edit) call(ctx context.Context, method string, fields map[string]any) error {
	p := e.thread.target()
	p["message_id"] = e.id
	e.addOptions(p)
	maps.Copy(p, fields)
	err := e.a.call(ctx, method, p, &e.result)
	if notModified(err) {
		e.unchanged = true // as good as edited
		return nil
	}
	return err
}

// sent returns the message as edited and updates the cached copy.
func (e *edit) sent() (*chat.SentMessage, error) {
	var content *sentContent
	if e.rich != nil {
		content = &sentContent{text: e.rich.text, formatted: e.rich.formatted}
	}
	if e.unchanged {
		return e.a.editCached(e.thread, e.id, nil), nil
	}
	if string(e.result) == "true" { // Telegram did not return the message
		plain := e.text.plain
		switch {
		case content != nil:
		case e.mode == modePlain:
			content = &sentContent{text: plain, formatted: markdown.Doc(markdown.P(markdown.T(plain)))}
		default:
			content = &sentContent{text: plain, formatted: parseIncoming(plain)}
		}
		return e.a.editCached(e.thread, e.id, content), nil
	}
	var raw Message
	if err := json.Unmarshal(e.result, &raw); err != nil {
		return nil, &chat.PlatformError{Adapter: "telegram", Op: "editMessageText", Err: err}
	}
	return e.a.sent(&raw, e.thread, content), nil
}

// editCached gives the cached copy of an edited message its new content, or
// leaves it as it is when content is nil, and returns the message.
func (a *Adapter) editCached(thread ThreadID, id int64, content *sentContent) *chat.SentMessage {
	composite := messageID(thread.ChatID, id)
	m := a.cache.get(thread.String(), composite)
	if m == nil {
		return &chat.SentMessage{ID: composite, ThreadID: thread.String()}
	}
	if content != nil {
		m.Text, m.Formatted = content.text, content.formatted
		m.Metadata.Edited, m.Metadata.EditedAt = true, a.now()
		a.cache.put(m)
	}
	return &chat.SentMessage{ID: m.ID, ThreadID: m.ThreadID, Raw: m.Raw}
}

// DeleteMessage implements chat.MessageDeleter. In a business chat it needs the
// right to delete sent messages.
func (a *Adapter) DeleteMessage(ctx context.Context, threadID, msgID string) error {
	thread, err := resolveThreadID(threadID)
	if err != nil {
		return err
	}
	id, err := decodeMessageID(msgID, thread.ChatID)
	if err != nil {
		return err
	}
	if thread.BusinessConnectionID != "" {
		// The bot is not in the owner's chat with the customer, so
		// deleteMessage cannot reach it.
		err = a.call(ctx, "deleteBusinessMessages", map[string]any{
			"business_connection_id": thread.BusinessConnectionID,
			"message_ids":            []int64{id},
		}, nil)
	} else {
		err = a.call(ctx, "deleteMessage", map[string]any{"chat_id": thread.ChatID, "message_id": id}, nil)
	}
	if err != nil {
		return err
	}
	a.cache.remove(thread.String(), messageID(thread.ChatID, id))
	return nil
}

// AddReaction implements chat.Reactor. Bots can set one reaction per
// message, from Telegram's fixed set of emoji, or a custom emoji written
// as "custom:{id}".
func (a *Adapter) AddReaction(ctx context.Context, threadID, msgID string, e chat.Emoji) error {
	return a.setReaction(ctx, threadID, msgID, []ReactionType{a.reactionType(e)})
}

// RemoveReaction implements chat.Reactor. It removes the bot's reaction,
// whichever emoji it is.
func (a *Adapter) RemoveReaction(ctx context.Context, threadID, msgID string, _ chat.Emoji) error {
	return a.setReaction(ctx, threadID, msgID, []ReactionType{})
}

func (a *Adapter) setReaction(ctx context.Context, threadID, msgID string, reaction []ReactionType) error {
	thread, err := resolveThreadID(threadID)
	if err != nil {
		return err
	}
	if thread.BusinessConnectionID != "" {
		// setMessageReaction cannot act for a business account.
		return chat.NotSupported("telegram", "reactions in business chats")
	}
	id, err := decodeMessageID(msgID, thread.ChatID)
	if err != nil {
		return err
	}
	return a.call(ctx, "setMessageReaction", map[string]any{"chat_id": thread.ChatID, "message_id": id, "reaction": reaction}, nil)
}

func (a *Adapter) reactionType(e chat.Emoji) ReactionType {
	if id, ok := strings.CutPrefix(string(e), "custom:"); ok {
		return ReactionType{Type: "custom_emoji", CustomEmojiID: id}
	}
	emoji := a.emoji.Unicode(chat.Emoji(strings.ToLower(string(e))))
	if !strings.Contains(emoji, zeroWidthJoiner) {
		// Telegram's reactions are written without it: its heart is U+2764.
		emoji = strings.TrimSuffix(emoji, variationSelector)
	}
	return ReactionType{Type: "emoji", Emoji: emoji}
}

const (
	// variationSelector asks for the coloured form of the character before it.
	variationSelector = "\ufe0f"
	// zeroWidthJoiner makes one emoji of several.
	zeroWidthJoiner = "\u200d"
)

// StartTyping implements chat.TypingStarter. The indicator lasts five seconds or
// until the bot's next message.
func (a *Adapter) StartTyping(ctx context.Context, threadID string, _ chat.TypingOptions) error {
	thread, err := resolveThreadID(threadID)
	if err != nil {
		return err
	}
	p := thread.target()
	p["action"] = "typing"
	return a.call(oneshot.Context(ctx), "sendChatAction", p, nil)
}

// uploadMethods are the Bot API method and field that send an attachment
// of each type.
var uploadMethods = map[chat.AttachmentType][2]string{
	chat.AttachmentAudio: {"sendAudio", "audio"},
	chat.AttachmentFile:  {"sendDocument", "document"},
	chat.AttachmentImage: {"sendPhoto", "photo"},
	chat.AttachmentVideo: {"sendVideo", "video"},
}

// sendDocument uploads a file as a document, with the text as its caption.
func (a *Adapter) sendDocument(ctx context.Context, o outgoing, f chat.FileUpload) (*Message, error) {
	if len(f.Data) > maxUpload {
		return nil, fmt.Errorf("telegram: file %q is over the 50 MiB upload limit", f.Filename)
	}
	var out Message
	err := withMarkdownFallback(o.mode, o.text, func(mode parseMode, text string) error {
		fields := formTarget(o.thread)
		addCaption(fields, text, mode)
		o.addOptions(fields)
		return a.callForm(ctx, "sendDocument", fields, []formFile{{"document", cmp.Or(f.Filename, "file"), f.MIMEType, f.Data}}, &out)
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// sendAttachment sends an attachment by its type: uploaded when it can be
// downloaded, else by URL, which Telegram fetches itself.
func (a *Adapter) sendAttachment(ctx context.Context, o outgoing, att chat.Attachment) (*Message, error) {
	upload, ok := uploadMethods[att.Type]
	if !ok {
		upload = uploadMethods[chat.AttachmentFile]
	}
	method, field := upload[0], upload[1]
	data, err := readAttachment(ctx, att)
	if err != nil {
		return nil, err
	}
	var out Message
	err = withMarkdownFallback(o.mode, o.text, func(mode parseMode, text string) error {
		fields := formTarget(o.thread)
		addCaption(fields, text, mode)
		if att.Type == chat.AttachmentVideo {
			if att.Width > 0 {
				fields["width"] = att.Width
			}
			if att.Height > 0 {
				fields["height"] = att.Height
			}
		}
		o.addOptions(fields)
		if data == nil {
			fields[field] = att.URL
			return a.call(ctx, method, fields, &out)
		}
		return a.callForm(ctx, method, fields, []formFile{{field, cmp.Or(att.Name, "attachment"), att.MIMEType, data}}, &out)
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// groupItem is one file of an album.
type groupItem struct {
	kind          string // "photo", "video", "audio" or "document"
	media         string // "attach://mediaN" or a URL
	file          *formFile
	width, height int
}

// sendDocumentGroup sends 2 to 10 files as an album of documents.
func (a *Adapter) sendDocumentGroup(ctx context.Context, o outgoing, files []chat.FileUpload) ([]*Message, error) {
	items := make([]groupItem, len(files))
	for i, f := range files {
		if len(f.Data) > maxUpload {
			return nil, fmt.Errorf("telegram: file %q is over the 50 MiB upload limit", f.Filename)
		}
		name := "media" + strconv.Itoa(i)
		items[i] = groupItem{kind: "document", media: "attach://" + name, file: &formFile{name, cmp.Or(f.Filename, "file-"+strconv.Itoa(i)), f.MIMEType, f.Data}}
	}
	return a.sendGroup(ctx, o, items)
}

// sendAttachmentGroup sends 2 to 10 attachments as an album. Photos and
// videos mix; documents and audio only go with their own kind.
func (a *Adapter) sendAttachmentGroup(ctx context.Context, o outgoing, atts []chat.Attachment) ([]*Message, error) {
	category := func(t chat.AttachmentType) string {
		switch t {
		case chat.AttachmentFile, chat.AttachmentAudio:
			return string(t)
		}
		return "visual"
	}
	for _, att := range atts[1:] {
		if category(att.Type) != category(atts[0].Type) {
			return nil, fmt.Errorf("%w: albums mix photos and videos, but documents and audio only go with their own kind", ErrMediaGroup)
		}
	}
	if len(atts) > maxMediaGroup {
		return nil, fmt.Errorf("%w: %d files is over 10", ErrMediaGroup, len(atts))
	}
	items := make([]groupItem, len(atts))
	for i, att := range atts {
		data, err := readAttachment(ctx, att)
		if err != nil {
			return nil, err
		}
		kind := uploadMethods[att.Type][1]
		if kind == "" {
			kind = "document"
		}
		item := groupItem{kind: kind, media: att.URL, width: att.Width, height: att.Height}
		if data != nil {
			name := "media" + strconv.Itoa(i)
			item.media = "attach://" + name
			item.file = &formFile{name, cmp.Or(att.Name, "attachment-"+strconv.Itoa(i)), att.MIMEType, data}
		}
		items[i] = item
	}
	return a.sendGroup(ctx, o, items)
}

// sendGroup sends an album, with the text as the caption of its first item,
// which Telegram shows for the whole album.
func (a *Adapter) sendGroup(ctx context.Context, o outgoing, items []groupItem) ([]*Message, error) {
	if len(items) < 2 || len(items) > maxMediaGroup {
		return nil, fmt.Errorf("%w: albums hold 2 to 10 files, not %d", ErrMediaGroup, len(items))
	}
	if o.keyboard != nil {
		return nil, fmt.Errorf("%w: albums cannot have buttons", ErrMediaGroup)
	}
	var out []*Message
	err := withMarkdownFallback(o.mode, o.text, func(mode parseMode, text string) error {
		media := make([]map[string]any, len(items))
		var files []formFile
		for i, it := range items {
			m := map[string]any{"type": it.kind, "media": it.media}
			if i == 0 {
				addCaption(m, text, mode)
			}
			if it.kind == "video" {
				if it.width > 0 {
					m["width"] = it.width
				}
				if it.height > 0 {
					m["height"] = it.height
				}
			}
			media[i] = m
			if it.file != nil {
				files = append(files, *it.file)
			}
		}
		fields := formTarget(o.thread)
		fields["media"] = media
		o.addOptions(fields)
		return a.callForm(ctx, "sendMediaGroup", fields, files, &out)
	})
	return out, err
}

// formTarget returns the fields that address the thread. callForm sends
// values that are not strings as JSON, which for numbers is their digits.
func formTarget(t ThreadID) map[string]any {
	fields := map[string]any{"chat_id": t.ChatID}
	if t.TopicID != 0 {
		fields["message_thread_id"] = t.TopicID
	}
	if t.BusinessConnectionID != "" {
		fields["business_connection_id"] = t.BusinessConnectionID
	}
	return fields
}

// addCaption sets a caption, cut to Telegram's caption limit.
func addCaption(fields map[string]any, text string, mode parseMode) {
	if strings.TrimSpace(text) == "" {
		return
	}
	fields["caption"] = truncate(text, CaptionLimit, mode)
	if pm := mode.botAPI(); pm != "" {
		fields["parse_mode"] = pm
	}
}

// readAttachment downloads an attachment to upload it, or returns nil when
// it has only a URL.
func readAttachment(ctx context.Context, att chat.Attachment) ([]byte, error) {
	if att.Fetch == nil {
		if att.URL == "" {
			return nil, fmt.Errorf("telegram: attachment %q has neither data nor a URL", att.Name)
		}
		return nil, nil
	}
	rc, err := att.Fetch(ctx)
	if err != nil {
		return nil, fmt.Errorf("telegram: downloading attachment %q: %w", att.Name, err)
	}
	defer rc.Close()
	data, err := io.ReadAll(io.LimitReader(rc, maxUpload+1))
	if err != nil {
		return nil, fmt.Errorf("telegram: downloading attachment %q: %w", att.Name, err)
	}
	if len(data) > maxUpload {
		return nil, fmt.Errorf("telegram: attachment %q is over the 50 MiB upload limit", att.Name)
	}
	return data, nil
}
