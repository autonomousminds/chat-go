package telegram

import (
	"cmp"
	"context"
	"errors"
	"iter"
	"strings"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/internal/oneshot"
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
	interval := a.editInterval(threadID, opts)
	placeholder := streamPlaceholder
	if opts.Placeholder != nil {
		placeholder = *opts.Placeholder
	}

	var (
		r            markdown.StreamRenderer
		accumulated  strings.Builder
		posted       *chat.SentMessage
		lastContent  string
		lastAt       time.Time
		blockedUntil time.Time
		rateErr      error
	)
	if placeholder != "" {
		var err error
		if posted, err = a.PostMessage(ctx, threadID, chat.Text(placeholder)); err != nil {
			return nil, err
		}
		lastContent, lastAt = placeholder, a.now()
	}
	apply := func(ctx context.Context, content string) error {
		sent, err := a.EditMessage(ctx, posted.ThreadID, posted.ID, chat.Markdown(content))
		if err != nil {
			var rl *chat.RateLimitError
			if errors.As(err, &rl) {
				blockedUntil = laterOf(blockedUntil, a.now().Add(max(rl.RetryAfter, time.Second)))
				rateErr = err
			}
			return err
		}
		posted, lastContent, lastAt = sent, content, a.now()
		blockedUntil, rateErr = time.Time{}, nil
		return nil
	}
	changed := func(content string) bool {
		return posted != nil && strings.TrimSpace(content) != "" && content != lastContent
	}

	var streamErr error
	for chunk, err := range chunks {
		if err != nil {
			streamErr = err
			break
		}
		if chunk.Markdown == "" {
			continue
		}
		accumulated.WriteString(chunk.Markdown)
		r.Push(chunk.Markdown)
		if posted == nil {
			if initial := r.Render(); showsText(initial) {
				if posted, err = a.PostMessage(ctx, threadID, chat.Markdown(initial)); err != nil {
					return nil, err
				}
				lastContent, lastAt = initial, a.now()
			}
			continue
		}
		now := a.now()
		if !now.Before(blockedUntil) && now.Sub(lastAt) >= interval {
			if content := r.Render(); changed(content) {
				_ = apply(oneshot.Context(ctx), content) // skipped: the next edit carries this text
			}
		}
	}

	ctx = context.WithoutCancel(ctx)
	final := r.Finish()
	if posted == nil {
		if strings.TrimSpace(accumulated.String()) == "" {
			return nil, cmp.Or(streamErr, ErrEmptyMessage)
		}
		sent, err := a.PostMessage(ctx, threadID, chat.Markdown(accumulated.String()))
		return sent, errors.Join(streamErr, err)
	}
	if strings.TrimSpace(final) == "" {
		return nil, errors.Join(cmp.Or(streamErr, ErrEmptyMessage), a.DeleteMessage(ctx, posted.ThreadID, posted.ID))
	}
	if !changed(final) {
		return posted, streamErr
	}
	lastEdit := func() error {
		blocked := blockedUntil.Sub(a.now())
		if blocked > finalEditMaxWait && rateErr != nil {
			return rateErr
		}
		if err := a.sleep(ctx, max(blocked, interval-a.now().Sub(lastAt))); err != nil {
			return err
		}
		return apply(ctx, final)
	}
	err := lastEdit()
	return posted, errors.Join(streamErr, err)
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

// send sends the finished reply as a message.
func (d *draft) send(ctx context.Context) (*chat.SentMessage, error) {
	a, thread, text := d.a, d.thread, d.accumulated.String()
	final := d.r.Finish()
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
	b, mode := bodies{plain, plain}, modePlain
	if d.mode != draftPlain {
		b.text, mode = d.markdownV2(final), modeMarkdownV2
	}
	raw, err := a.sendText(ctx, thread, b, mode, nil, nil)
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
	return truncate(d.a.markdownV2(markdown.Parse(md)), MessageLimit, modeMarkdownV2)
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
