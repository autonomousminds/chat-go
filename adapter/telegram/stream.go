package telegram

import (
	"cmp"
	"context"
	"errors"
	"iter"
	"strings"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/internal/insist"
	"github.com/autonomousminds/chat-go/internal/oneshot"
	"github.com/autonomousminds/chat-go/internal/pause"
	"github.com/autonomousminds/chat-go/internal/retry"
	"github.com/autonomousminds/chat-go/markdown"
)

const (
	// draftInterval is how often a native draft is updated.
	draftInterval = 250 * time.Millisecond
	// finalEditMaxWait is the longest wait, left over from a rate limited
	// edit, that the last edit of a stream sits out before giving up.
	finalEditMaxWait = 2 * time.Minute
	// streamPlaceholder is posted before the first text arrives.
	streamPlaceholder = "..."
)

// Stream implements chat.Streamer. With Config.NativeStreaming, a private
// chat sees the reply grow as a Telegram draft, then sent as one message.
// Otherwise the adapter posts a message and edits it as text arrives, no
// more often than Telegram's per-chat rate limit allows. So does a chat of a
// connected business account, for which Telegram has no drafts. Only text
// chunks are shown.
func (a *Adapter) Stream(ctx context.Context, threadID string, chunks iter.Seq2[chat.StreamChunk, error], opts chat.StreamOptions) (*chat.SentMessage, error) {
	if a.cfg.NativeStreaming && a.IsDM(threadID) {
		thread, err := resolveThreadID(threadID)
		if err != nil {
			return nil, err
		}
		if thread.BusinessConnectionID == "" {
			return a.draftStream(ctx, thread, chunks, opts)
		}
	}
	return a.editStream(ctx, threadID, chunks, opts)
}

// editInterval is the least time between edits of a streamed message.
func (a *Adapter) editInterval(threadID string, opts chat.StreamOptions) time.Duration {
	floor := groupInterval
	if a.IsDM(threadID) {
		floor = privateInterval
	}
	switch {
	case a.cfg.StreamingEditInterval > 0:
		floor = a.cfg.StreamingEditInterval
	case a.cfg.StreamingEditInterval < 0:
		floor = 0
	}
	return max(opts.UpdateInterval, floor)
}

// editStream posts a message and edits it as text arrives. An edit that
// fails mid-stream is skipped, as the next one carries its text; one that
// is rate limited holds edits back until Telegram's wait is over. The last
// edit waits for the pacing interval and for a rate limit, and its failure
// is returned. When chunks end in an error or ctx is cancelled, the text that
// did arrive is still written. When there is none, the placeholder is deleted.
func (a *Adapter) editStream(ctx context.Context, threadID string, chunks iter.Seq2[chat.StreamChunk, error], opts chat.StreamOptions) (*chat.SentMessage, error) {
	e := &editedStream{a: a, threadID: threadID, interval: a.editInterval(threadID, opts)}
	placeholder := streamPlaceholder
	if opts.Placeholder != nil {
		placeholder = *opts.Placeholder
	}
	if placeholder != "" {
		if err := e.post(ctx, chat.Text(placeholder), placeholder); err != nil {
			return nil, err
		}
	}
	var text strings.Builder
	var streamErr error
	for chunk, err := range chunks {
		if err != nil {
			streamErr = err
			break
		}
		if chunk.Markdown == "" {
			continue
		}
		text.WriteString(chunk.Markdown)
		e.text.Push(chunk.Markdown)
		if err := e.update(ctx); err != nil {
			if ctx.Err() != nil {
				return nil, err
			}
			e.late = true
			if host := a.hostOrNil(); host != nil {
				host.Logger().WarnContext(ctx, "telegram: posting the start of a stream failed; the reply will be posted once complete", "thread", threadID, "error", err)
			}
		}
	}
	return e.finish(context.WithoutCancel(ctx), text.String(), streamErr)
}

// editedStream is a streamed reply that is edited as text arrives.
type editedStream struct {
	a        *Adapter
	threadID string
	interval time.Duration // the least time between edits
	text     markdown.StreamRenderer

	posted  *chat.SentMessage // nil until there is something to show
	content string            // what the message shows
	at      time.Time         // when it was last written
	cut     bool              // whether the last edit cut the text
	late    bool              // the first text could not be posted, so finish posts it all

	// A rate limit, rateErr, holds edits back until blockedUntil.
	blockedUntil time.Time
	rateErr      error
}

// update shows the text that has arrived, unless it is too early for the next
// edit.
func (e *editedStream) update(ctx context.Context) error {
	if e.late {
		return nil
	}
	if e.posted == nil {
		initial := e.text.Render()
		if !showsText(initial) || e.a.splits(initial) {
			// A reply that is several messages already is posted by finish:
			// an edit would write all of it into the last one.
			return nil
		}
		return e.post(ctx, chat.Markdown(initial), initial)
	}
	now := e.a.now()
	if now.Before(e.blockedUntil) || now.Sub(e.at) < e.interval {
		return nil
	}
	if content := e.text.Render(); showsText(content) && e.changes(content) {
		_ = e.edit(oneshot.Context(ctx), chat.Markdown(content), content) // skipped: the next edit carries this text
	}
	return nil
}

// finish leaves the whole reply in the thread. source is the Markdown that
// arrived, and streamErr what ended the stream early, if anything.
func (e *editedStream) finish(ctx context.Context, source string, streamErr error) (*chat.SentMessage, error) {
	final := e.text.Finish()
	switch {
	case e.posted == nil && strings.TrimSpace(source) == "":
		return nil, cmp.Or(streamErr, ErrEmptyMessage)
	case e.posted == nil:
		sent, err := e.a.PostMessage(ctx, e.threadID, chat.Markdown(source))
		return sent, errors.Join(streamErr, err)
	case strings.TrimSpace(final) == "":
		err := insist.Persist(ctx, e.a.sleep, retry.InPassing, func() error { return e.a.DeleteMessage(ctx, e.posted.ThreadID, e.posted.ID) })
		return nil, errors.Join(cmp.Or(streamErr, ErrEmptyMessage), err)
	case !e.changes(final) && !e.a.splits(final):
		return e.posted, streamErr
	}
	sent, err := e.write(ctx, final, !e.a.richOff.Load())
	return sent, errors.Join(streamErr, err)
}

// write makes the message show the whole reply, or its first part, with the
// others in messages of their own, when it is to be split. It returns the last
// message of the reply. rich is whether to size the parts for rich messages.
func (e *editedStream) write(ctx context.Context, final string, rich bool) (*chat.SentMessage, error) {
	var parts []chat.PostableMessage
	if e.a.splits(final) {
		parts = e.a.splitLong(chat.Markdown(final), rich)
	}
	if len(parts) < 2 {
		err := e.lastEdit(ctx, chat.Markdown(final), final)
		if err == nil && rich && e.cut && e.a.splits(final) {
			return e.write(ctx, final, false)
		}
		return e.posted, err
	}
	var shown []string
	rest := markdown.Doc()
	for i, p := range parts {
		root := p.Body.(chat.ASTBody).Root // as splitLong makes of Markdown
		if i == 0 {
			shown = append(shown, strings.TrimSpace(markdown.String(root)))
		} else {
			rest.Children = append(rest.Children, root.Children...)
		}
	}
	if err := e.lastEdit(ctx, parts[0], shown[0]); err != nil {
		return e.posted, err
	}
	if rich && e.cut {
		return e.write(ctx, final, false)
	}
	sent, err := e.a.PostMessage(ctx, e.threadID, chat.FromAST(rest))
	if err == nil {
		return sent, nil
	}
	if sent == nil {
		sent = e.posted
	} else if sent.Delivered != nil {
		shown = append(shown, *sent.Delivered)
	}
	sent.Delivered = new(strings.Join(shown, "\n\n"))
	return sent, err
}

// lastEdit edits the message once its interval and any rate limit are over. No
// later edit makes up for this one, so it is made again if it fails in passing.
func (e *editedStream) lastEdit(ctx context.Context, m chat.PostableMessage, content string) error {
	blocked := e.blockedUntil.Sub(e.a.now())
	if blocked > finalEditMaxWait && e.rateErr != nil {
		return e.rateErr
	}
	if err := e.a.sleep(ctx, max(blocked, e.interval-e.a.now().Sub(e.at))); err != nil {
		return err
	}
	return insist.Persist(ctx, e.a.sleep, retry.InPassing, func() error { return e.edit(ctx, m, content) })
}

func (e *editedStream) post(ctx context.Context, m chat.PostableMessage, content string) error {
	var sent *chat.SentMessage
	err := pause.Finish(ctx, func(ctx context.Context) (err error) {
		sent, err = e.a.PostMessage(ctx, e.threadID, m)
		return err
	})
	if err != nil {
		return err
	}
	e.posted, e.content, e.at = sent, content, e.a.now()
	return nil
}

func (e *editedStream) edit(ctx context.Context, m chat.PostableMessage, content string) error {
	sent, cut, err := e.a.editMessage(ctx, e.posted.ThreadID, e.posted.ID, m)
	if rl, ok := errors.AsType[*chat.RateLimitError](err); ok {
		e.blockedUntil = laterOf(e.blockedUntil, e.a.now().Add(max(rl.RetryAfter, time.Second)))
		e.rateErr = err
	}
	if err != nil {
		return err
	}
	e.posted, e.content, e.at, e.cut = sent, content, e.a.now(), cut
	e.blockedUntil, e.rateErr = time.Time{}, nil
	return nil
}

// splits reports whether PostMessage may send md as several messages: it does
// when md is too long for a regular one and Telegram refuses a rich one.
func (a *Adapter) splits(md string) bool {
	return a.cfg.LongMessages == LongMessagesSplit && a.splitLong(chat.Markdown(md), false) != nil
}

// changes reports whether content shows something else than the message does.
func (e *editedStream) changes(content string) bool {
	return strings.TrimSpace(content) != "" && content != e.content
}

// showsText reports whether md, the start of a reply, shows any text yet:
// Telegram refuses a message that is only markup, such as "#" or "```".
func showsText(md string) bool {
	return strings.TrimSpace(plainWithLinks(markdown.Parse(md))) != ""
}

func laterOf(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

// draftStream shows the reply as a draft that grows in the user's chat,
// then sends it as a message. It uses rich drafts while the Bot API offers
// them, then MarkdownV2, then plain text, falling back a step whenever
// Telegram refuses one. A draft update that fails otherwise stops the
// drafts; the final message is still sent. So is the text that arrived when
// chunks end in an error, as the draft would vanish.
func (a *Adapter) draftStream(ctx context.Context, thread ThreadID, chunks iter.Seq2[chat.StreamChunk, error], opts chat.StreamOptions) (*chat.SentMessage, error) {
	interval := draftInterval
	if opts.UpdateInterval > 0 {
		interval = opts.UpdateInterval
	}
	d := &draft{
		a:       a,
		ctx:     ctx,
		thread:  thread,
		id:      a.nextDraftID(),
		enabled: true,
		mode:    draftRich,
	}
	if a.richOff.Load() {
		d.mode = draftMarkdown
	}

	var streamErr error
	for chunk, err := range chunks {
		if err != nil {
			streamErr = err
			d.enabled = false
			break
		}
		if chunk.Markdown == "" {
			continue
		}
		d.accumulated.WriteString(chunk.Markdown)
		d.r.Push(chunk.Markdown)
		if a.now().Sub(d.lastAt) >= interval {
			d.flush()
		}
	}
	text := d.accumulated.String()
	if strings.TrimSpace(text) == "" {
		return nil, cmp.Or(streamErr, ErrEmptyMessage)
	}
	d.flush()
	sent, err := d.send(context.WithoutCancel(ctx))
	return sent, errors.Join(streamErr, err)
}

// send sends the finished reply as a message, or as several when it is to be
// split.
func (d *draft) send(ctx context.Context) (*chat.SentMessage, error) {
	a, thread, text := d.a, d.thread, d.accumulated.String()
	final := d.r.Finish()
	if a.splits(final) {
		return a.PostMessage(ctx, thread.String(), chat.Markdown(final))
	}
	if d.mode == draftRich {
		p := thread.target()
		p["rich_message"] = map[string]any{"markdown": truncateRich(a.unicode(final))}
		var raw Message
		err := a.call(ctx, "sendRichMessage", p, &raw)
		if err == nil {
			formatted := markdown.Parse(text)
			return a.sent(&raw, thread, &sentContent{text: markdown.PlainText(formatted), formatted: formatted}), nil
		}
		if !richFallback(err, "sendRichMessage") {
			return nil, err
		}
		if richUnavailable(err, "sendRichMessage") {
			a.richOff.Store(true)
		}
	}
	plain := d.plain()
	o := outgoing{thread: thread, text: bodies{plain, plain}, mode: modePlain}
	if d.mode != draftPlain {
		o.text.text, o.mode = d.markdownV2(final), modeMarkdownV2
	}
	raw, err := a.sendText(ctx, o)
	if err != nil {
		return nil, err
	}
	return a.sent(raw, thread, nil), nil
}

// sent records a message the bot sent and returns it.
func (a *Adapter) sent(raw *Message, thread ThreadID, content *sentContent) *chat.SentMessage {
	m := a.parseMessage(raw, threadOf(raw, &thread).String(), content)
	a.cache.put(m)
	return &chat.SentMessage{ID: m.ID, ThreadID: m.ThreadID, Raw: raw}
}

// draftMode is the format of a streamed draft.
type draftMode int

const (
	draftRich draftMode = iota
	draftMarkdown
	draftPlain
)

// draft is the state of one native draft stream.
type draft struct {
	a           *Adapter
	ctx         context.Context
	thread      ThreadID
	id          int64
	r           markdown.StreamRenderer
	accumulated strings.Builder
	mode        draftMode
	enabled     bool
	last        string
	lastAt      time.Time
}

func (d *draft) markdownV2(md string) string {
	return d.a.cutText(chat.Markdown(md), MessageLimit)
}

func (d *draft) plain() string {
	md := d.accumulated.String()
	plain := plainWithLinks(markdown.Parse(md))
	if strings.TrimSpace(plain) == "" {
		plain = md
	}
	return truncatePlain(d.a.unicode(plain), MessageLimit)
}

// flush sends the draft as it stands, once it shows any text, stepping down a
// format when Telegram refuses the current one.
func (d *draft) flush() {
	if !d.enabled || !showsText(d.r.Render()) {
		return
	}
	for {
		var text, method string
		p := d.thread.target()
		p["draft_id"] = d.id
		switch d.mode {
		case draftRich:
			text, method = truncateRich(d.a.unicode(d.r.Render())), "sendRichMessageDraft"
			p["rich_message"] = map[string]any{"markdown": text}
		case draftMarkdown:
			text, method = d.markdownV2(d.r.Render()), "sendMessageDraft"
			p["text"], p["parse_mode"] = text, "MarkdownV2"
		default:
			text, method = d.plain(), "sendMessageDraft"
			p["text"] = text
		}
		if text == d.last {
			return
		}
		err := d.a.call(oneshot.Context(d.ctx), method, p, nil)
		switch {
		case err == nil:
			d.last, d.lastAt = text, d.a.now()
			return
		case d.mode == draftRich && richFallback(err, method):
			if richUnavailable(err, method) {
				d.a.richOff.Store(true)
			}
			d.mode = draftMarkdown
		case d.mode == draftMarkdown && parseError(err):
			d.mode = draftPlain
		default:
			// Drafts are a preview; the final message still goes out.
			d.enabled = false
			return
		}
	}
}

// nextDraftID returns a draft ID, unique within the process.
func (a *Adapter) nextDraftID() int64 {
	for {
		old := a.draftID.Load()
		next := old + 1
		if next >= 2147483647 {
			next = 1
		}
		if a.draftID.CompareAndSwap(old, next) {
			return next
		}
	}
}
