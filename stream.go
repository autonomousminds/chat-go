package chat

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"strings"
	"sync"
	"time"

	"github.com/autonomousminds/chat-go/internal/oneshot"
	"github.com/autonomousminds/chat-go/internal/pause"
	"github.com/autonomousminds/chat-go/markdown"
)

// A StreamChunk is a piece of a streamed reply: text, a reasoning delta, a
// task update or a plan title. Exactly one of the chunk kinds is set;
// TextChunk returns a text chunk.
type StreamChunk struct {
	// Markdown is reply text, in Markdown.
	Markdown string
	// Reasoning is a delta of the model's reasoning. Consecutive reasoning
	// chunks form one block; text ends it.
	Reasoning string
	// Task is an update to one task of an agent's plan.
	Task *TaskUpdate
	// PlanTitle sets the title of the agent's plan.
	PlanTitle string
}

// TextChunk returns a chunk of reply text.
func TextChunk(markdown string) StreamChunk { return StreamChunk{Markdown: markdown} }

// TaskUpdate is the state of one task in a streamed plan.
type TaskUpdate struct {
	ID      string
	Title   string
	Status  TaskStatus
	Details string
	Output  string
}

// TaskStatus is the state of a task.
type TaskStatus string

// Task statuses.
const (
	TaskPending    TaskStatus = "pending"
	TaskInProgress TaskStatus = "in_progress"
	TaskComplete   TaskStatus = "complete"
	TaskError      TaskStatus = "error"
)

// StreamOptions changes how a reply is streamed.
type StreamOptions struct {
	// UpdateInterval is how often the post-and-edit fallback edits the
	// message; zero means the Chat's default.
	UpdateInterval time.Duration
	// Placeholder is posted before the first text arrives, on adapters
	// without native streaming. Nil means the Chat's default; a pointer to ""
	// posts nothing until there is text.
	Placeholder *string
	// AIGenerated and FeedbackButtons are as in PostableMessage.
	AIGenerated     bool
	FeedbackButtons bool
	// TaskDisplay chooses how task updates are drawn, on platforms that draw
	// them.
	TaskDisplay TaskDisplay
	// Platform holds options that only one platform has, such as
	// slack.StreamOptions or teams.StreamOptions, or is nil. Adapters ignore
	// another platform's.
	Platform PlatformOptions
}

// PlatformOptions are options that only one platform has. Its adapter defines
// them as a type with this method, which does nothing.
type PlatformOptions interface{ PlatformOptions() }

// TaskDisplay chooses how task updates are drawn.
type TaskDisplay string

// Task displays.
const (
	// TaskTimeline draws each task inline with the text.
	TaskTimeline TaskDisplay = "timeline"
	// TaskPlan groups all tasks in one plan block.
	TaskPlan TaskDisplay = "plan"
)

// TextChunks turns a stream of text, such as a model's token stream, into
// stream chunks for Thread.Stream.
func TextChunks(text iter.Seq2[string, error]) iter.Seq2[StreamChunk, error] {
	return func(yield func(StreamChunk, error) bool) {
		for s, err := range text {
			if !yield(StreamChunk{Markdown: s}, err) {
				return
			}
		}
	}
}

// fallbackStream streams by posting a message and editing it as text
// arrives, for adapters without native streaming. Where messages cannot be
// edited, it posts the reply once it is complete. It returns the message and
// its final content; the message is nil when nothing was left in the thread.
func (t *Thread) fallbackStream(ctx context.Context, chunks iter.Seq2[StreamChunk, error], opts StreamOptions) (*SentMessage, PostableMessage, error) {
	_, canEdit := t.adapter.(MessageEditor)
	s := &editedStream{thread: t, opts: opts, canEdit: canEdit}
	placeholder := "..."
	if opts.Placeholder != nil {
		placeholder = *opts.Placeholder
	}
	if placeholder != "" && canEdit {
		if err := s.post(ctx, Text(placeholder)); err != nil {
			return nil, PostableMessage{}, err
		}
	}
	err := s.consume(ctx, chunks)
	if s.failed != nil {
		err = errors.Join(err, s.failed)
	}
	if err == nil && ctx.Err() != nil && !canEdit {
		err = context.Cause(ctx)
	}
	switch {
	case err != nil:
		// Write the text even when the stream failed or was cancelled
		// part-way, so the reader sees what arrived; the error is still
		// returned.
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.WithoutCancel(ctx), abandonTimeout)
		defer cancel()
	case canEdit:
		// Part of the reply is showing, so it must be completed.
		ctx = context.WithoutCancel(ctx)
	}
	return s.finish(ctx, err)
}

// abandonTimeout bounds showing the text of a stream that failed.
const abandonTimeout = 30 * time.Second

// editedStream is a reply streamed by editing one message.
type editedStream struct {
	thread  *Thread
	opts    StreamOptions
	canEdit bool

	mu       sync.Mutex // guards renderer while the edit loop runs
	renderer markdown.StreamRenderer

	msg     *SentMessage // nil until something is posted
	shown   string       // what msg shows; the edit loop's while it runs
	cut     bool         // msg is the last part of a post that failed half-way
	late    bool         // the first text could not be posted, so finish posts it all
	stop    chan struct{}
	stopped chan struct{}
	failed  error // the edit loop's panic, set before stopped is closed
}

// consume reads chunks and posts the first text if there was no
// placeholder. The edit loop shows the rest, until consume returns.
func (s *editedStream) consume(ctx context.Context, chunks iter.Seq2[StreamChunk, error]) error {
	defer s.stopEditing()
	for c, err := range chunks {
		if err != nil {
			return err
		}
		s.mu.Lock()
		s.renderer.Push(c.Markdown)
		s.mu.Unlock()
		if s.msg != nil || !s.canEdit || s.late {
			continue
		}
		// A lone "#" or "```" is markup that shows nothing yet, which
		// platforms refuse as an empty message.
		if content := s.render(); strings.TrimSpace(markdown.PlainText(markdown.Parse(content))) != "" {
			if err := s.post(ctx, s.message(content)); err != nil {
				if s.cut || ctx.Err() != nil {
					return err
				}
				// The reader is not to be left with these first words.
				s.late = true
				s.thread.chat.log.WarnContext(ctx, "chat: posting the start of a stream failed; the reply will be posted once complete", "thread", s.thread.id, "error", err)
			}
		}
	}
	return nil
}

// post sends the message that the edit loop, which it starts, then edits.
func (s *editedStream) post(ctx context.Context, m PostableMessage) error {
	var sent *SentMessage
	err := pause.Finish(ctx, func(ctx context.Context) (err error) {
		sent, err = s.thread.adapter.PostMessage(ctx, s.thread.id, m)
		return err
	})
	if err != nil {
		s.msg, s.cut = sent, sent != nil
		return err
	}
	s.msg, s.stop, s.stopped = sent, make(chan struct{}), make(chan struct{})
	if b, ok := m.Body.(MarkdownBody); ok {
		s.shown = string(b)
	}
	go s.editLoop(oneshot.Context(ctx))
	return nil
}

// editLoop shows the text so far once per update interval. A failed edit is
// only logged, since the next one makes up for it; a rate limit pauses the
// edits for as long as the platform asks, and a panic ends them.
func (s *editedStream) editLoop(ctx context.Context) {
	defer close(s.stopped)
	tick := time.NewTicker(s.opts.UpdateInterval)
	defer tick.Stop()
	var resume time.Time
	for {
		select {
		case <-s.stop:
			return
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		if time.Now().Before(resume) {
			continue
		}
		if err := guard(ctx, s.update); err != nil {
			if p, ok := errors.AsType[*PanicError](err); ok {
				s.failed = p
				return
			}
			if limited, ok := errors.AsType[*RateLimitError](err); ok {
				resume = time.Now().Add(limited.RetryAfter)
			}
			s.thread.chat.log.WarnContext(ctx, "chat: streaming edit failed", "thread", s.thread.id, "error", err)
		}
	}
}

// update shows the text so far, if it is not shown already.
func (s *editedStream) update(ctx context.Context) error {
	content := s.render()
	if content == s.shown || strings.TrimSpace(content) == "" {
		return nil
	}
	if err := s.edit(ctx, s.message(content)); err != nil {
		return err
	}
	s.shown = content
	return nil
}

func (s *editedStream) stopEditing() {
	if s.stop != nil {
		close(s.stop)
		<-s.stopped
	}
}

// finish leaves the whole reply in the thread. streamErr is what ended the
// stream early, if anything. When the platform refuses to blank the
// placeholder of a reply without text, finish deletes it and returns a
// message without an ID.
func (s *editedStream) finish(ctx context.Context, streamErr error) (*SentMessage, PostableMessage, error) {
	t := s.thread
	text := s.renderer.Text()
	m := s.message(text)
	m.FeedbackButtons = s.opts.FeedbackButtons
	empty := strings.TrimSpace(text) == ""
	switch {
	case s.cut:
		return s.msg, m, streamErr // sending the text again would repeat what arrived
	case empty && streamErr != nil:
		// Nothing arrived. A placeholder left behind would look like a
		// reply that never comes.
		if s.msg != nil {
			if err := s.remove(ctx); err != nil {
				streamErr = errors.Join(streamErr, fmt.Errorf("chat: deleting the stream placeholder: %w", err))
			}
		}
		return nil, PostableMessage{}, streamErr
	case empty:
		if s.msg == nil {
			return &SentMessage{ThreadID: t.id}, m, nil // there is no placeholder to replace
		}
		text = " "
		m.Body = MarkdownBody(text)
	}
	if s.msg == nil {
		var sent *SentMessage
		err := pause.Finish(ctx, func(ctx context.Context) (err error) {
			sent, err = t.adapter.PostMessage(ctx, t.id, m)
			return err
		})
		return sent, m, errors.Join(streamErr, err)
	}
	if text == s.shown && !m.FeedbackButtons {
		return s.msg, m, streamErr // some platforms refuse an edit that changes nothing
	}
	err := persist(ctx, func() error {
		return guard(ctx, func(ctx context.Context) error { return s.edit(ctx, m) })
	})
	if err != nil {
		if text == s.shown {
			// Only the buttons are missing, which is no reason to answer again.
			t.chat.reportError(ctx, fmt.Errorf("chat: adding feedback buttons in %s: %w", t.id, err))
			return s.msg, m, streamErr
		}
		if empty {
			if derr := s.remove(ctx); derr != nil {
				return s.msg, m, errors.Join(err, fmt.Errorf("chat: deleting the stream placeholder: %w", derr))
			}
			return &SentMessage{ThreadID: s.threadID()}, m, nil
		}
		if !errors.Is(err, ErrRateLimited) {
			sent, rerr := s.repost(ctx, m)
			if sent != nil {
				t.chat.log.WarnContext(ctx, "chat: posted a streamed reply again because its last edit failed", "thread", t.id, "error", err)
				return sent, m, errors.Join(streamErr, rerr)
			}
			err = errors.Join(err, rerr)
		}
		sent := *s.msg
		sent.Delivered = new(s.shown)
		return &sent, m, errors.Join(streamErr, err)
	}
	return s.msg, m, streamErr
}

// remove deletes the message.
func (s *editedStream) remove(ctx context.Context) error {
	return persist(ctx, func() error { return deleteMessage(ctx, s.thread.adapter, s.threadID(), s.msg.ID) })
}

// persist calls op, a call to the platform that can be repeated, and after one,
// two and four seconds again while it fails in passing. Nothing later would make
// up for it, so the reader would be left with an unfinished message.
func persist(ctx context.Context, op func() error) error {
	err := op()
	for wait := time.Second; wait <= 4*time.Second && inPassing(err) && pause.For(ctx, wait) == nil; wait *= 2 {
		err = op()
	}
	return err
}

// inPassing reports whether err is a platform's failure to answer, or an answer
// that it could not do its part, rather than a refusal.
func inPassing(err error) bool {
	pe, ok := errors.AsType[*PlatformError](err)
	return ok && pe.StatusCode/100 != 4 && !errors.Is(err, ErrRateLimited)
}

// repost replaces the streamed message with a new one, for a reply that the
// platform does not take as an edit, such as one longer than a message:
// PostMessage splits those. If that fails it returns nil and leaves the
// streamed message, unless that shows no text and part of m was posted.
func (s *editedStream) repost(ctx context.Context, m PostableMessage) (sent *SentMessage, err error) {
	a := s.thread.adapter
	err = guard(ctx, func(ctx context.Context) (err error) {
		sent, err = a.PostMessage(ctx, s.threadID(), m)
		return err
	})
	if sent == nil || err != nil && s.shown != "" {
		return nil, err
	}
	if derr := s.remove(ctx); derr != nil {
		s.thread.chat.reportError(ctx, fmt.Errorf("chat: deleting the unfinished stream %s: %w", s.msg.ID, derr))
	}
	return sent, err
}

func (s *editedStream) edit(ctx context.Context, m PostableMessage) error {
	sent, err := editMessage(ctx, s.thread.adapter, s.threadID(), s.msg.ID, m)
	if err != nil {
		return err
	}
	s.msg.ThreadID, s.msg.ID = afterEdit(sent, s.msg.ThreadID, s.msg.ID)
	return nil
}

// threadID is where the message was posted, which on some platforms is a
// thread the post opened.
func (s *editedStream) threadID() string {
	if s.msg.ThreadID != "" {
		return s.msg.ThreadID
	}
	return s.thread.id
}

func (s *editedStream) render() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.renderer.Render()
}

func (s *editedStream) message(content string) PostableMessage {
	return PostableMessage{Body: MarkdownBody(content), AIGenerated: s.opts.AIGenerated}
}

// withoutReasoning drops reasoning chunks, for adapters that cannot show
// them.
func withoutReasoning(chunks iter.Seq2[StreamChunk, error]) iter.Seq2[StreamChunk, error] {
	return func(yield func(StreamChunk, error) bool) {
		for c, err := range chunks {
			if err == nil && c.Reasoning != "" && c.Markdown == "" && c.Task == nil && c.PlanTitle == "" {
				continue
			}
			if !yield(c, err) {
				return
			}
		}
	}
}

// untilDone ends chunks when ctx is cancelled, with the cancellation cause
// as the stream's error, also while chunks is busy producing the next one.
// For that, chunks runs in a goroutine of its own. It takes turns with the
// caller: it goes on only when the caller has dealt with a chunk, and unless
// ctx is cancelled it has ended before the loop over the result does.
func (c *Chat) untilDone(ctx context.Context, chunks iter.Seq2[StreamChunk, error]) iter.Seq2[StreamChunk, error] {
	return func(yield func(StreamChunk, error) bool) {
		if ctx.Err() != nil {
			yield(StreamChunk{}, context.Cause(ctx))
			return
		}
		p := &producer{next: make(chan producedChunk), resume: make(chan struct{}), quit: make(chan struct{}), ended: make(chan struct{})}
		// Shutdown waits for it too, unless it had finished before this.
		_, done, err := c.work.begin(ctx)
		if err != nil {
			done = func() {}
		}
		go func() {
			defer done()
			p.run(ctx, c, chunks)
		}()
		defer func() {
			close(p.quit)
			select {
			case <-p.ended:
			case <-ctx.Done():
			}
		}()
		for {
			select {
			case <-ctx.Done():
				yield(StreamChunk{}, context.Cause(ctx))
				return
			case <-p.ended:
				err := p.err
				if err == nil && ctx.Err() != nil {
					// The source may have ended early because ctx did.
					err = context.Cause(ctx)
				}
				if err != nil {
					yield(StreamChunk{}, err)
				}
				return
			case n := <-p.next:
				if ctx.Err() != nil {
					yield(StreamChunk{}, context.Cause(ctx))
					return
				}
				if !yield(n.chunk, n.err) || n.err != nil {
					return
				}
				p.resume <- struct{}{}
			}
		}
	}
}

// producer runs the source of a stream in its own goroutine.
type producer struct {
	next   chan producedChunk
	resume chan struct{} // receives when the reader wants another chunk
	quit   chan struct{} // closed when the reader wants no more
	ended  chan struct{} // closed when the source has returned
	err    error         // its panic, if any; set before ended is closed
}

type producedChunk struct {
	chunk StreamChunk
	err   error
}

func (p *producer) run(ctx context.Context, c *Chat, chunks iter.Seq2[StreamChunk, error]) {
	defer close(p.ended)
	p.err = guard(ctx, func(context.Context) error {
		for chunk, err := range chunks {
			if !p.send(producedChunk{chunk, err}) {
				break
			}
		}
		return nil
	})
	select {
	case <-p.quit:
		if p.err != nil {
			c.reportError(ctx, p.err) // nobody reads it any more
		}
	default:
	}
}

// send hands n to the reader and reports whether it wants another.
func (p *producer) send(n producedChunk) bool {
	select {
	case p.next <- n:
	case <-p.quit:
		return false
	}
	select {
	case <-p.resume:
		return true
	case <-p.quit:
		return false
	}
}
