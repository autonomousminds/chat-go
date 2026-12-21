package chat

import (
	"context"
	"errors"
	"iter"
	"strings"
	"sync"
	"time"

	"github.com/autonomousminds/chat-go/markdown"
)

// A StreamChunk is a piece of a streamed reply: text, a reasoning delta, a
// task update or a plan title. Exactly one of the chunk kinds is set; Text
// returns a text chunk.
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
	// RecipientUserID and RecipientTeamID address the stream to a user, on
	// platforms whose streaming API needs one (Slack).
	RecipientUserID string
	RecipientTeamID string
	// TaskDisplay chooses how task updates are drawn, on platforms that draw
	// them.
	TaskDisplay TaskDisplay
	// EndWith is content in the platform's own format added to the message
	// when the stream ends, such as Slack blocks with buttons. Platforms
	// that cannot add it, or streams that fall back to post-and-edit,
	// leave it out.
	EndWith any
	// SessionStatus is the state an agent session is left in when the
	// stream ends, on platforms with agent sessions (Slack's agent view).
	// Empty means SessionActive.
	SessionStatus SessionStatus
}

// SessionStatus is the lifecycle state of an agent session, such as a
// conversation in Slack's agent view.
type SessionStatus string

// Session states.
const (
	// SessionActive is a session waiting for the user.
	SessionActive SessionStatus = "active"
	// SessionProcessing is a session whose agent is working.
	SessionProcessing SessionStatus = "processing"
	// SessionSuspended is a session paused until something resumes it.
	SessionSuspended SessionStatus = "suspended"
	// SessionClosed is a finished session.
	SessionClosed SessionStatus = "closed"
)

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

// fallbackStream streams by posting a placeholder and editing it as text
// arrives, for adapters without native streaming. It returns the sent message
// and its final content.
func (t *Thread) fallbackStream(ctx context.Context, chunks iter.Seq2[StreamChunk, error], opts StreamOptions) (*SentMessage, PostableMessage, error) {
	flags := func(m PostableMessage) PostableMessage {
		m.AIGenerated = opts.AIGenerated
		return m
	}
	placeholder := "..."
	if opts.Placeholder != nil {
		placeholder = *opts.Placeholder
	}

	var (
		mu       sync.Mutex // guards msg and lastEdit against the ticker
		msg      *SentMessage
		lastEdit string
		renderer markdown.StreamRenderer
	)
	if placeholder != "" {
		sent, err := t.adapter.PostMessage(ctx, t.id, Text(placeholder))
		if err != nil {
			return nil, PostableMessage{}, err
		}
		msg, lastEdit = sent, placeholder
	}
	editThread := func() string {
		if msg.ThreadID != "" {
			return msg.ThreadID
		}
		return t.id
	}

	// Edit the message on a timer while chunks arrive.
	stop := make(chan struct{})
	edits := make(chan string, 1)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		tick := time.NewTicker(opts.UpdateInterval)
		defer tick.Stop()
		pending := ""
		for {
			select {
			case <-stop:
				return
			case pending = <-edits:
				continue
			case <-tick.C:
			}
			mu.Lock()
			target, last := msg, lastEdit
			mu.Unlock()
			if target == nil || strings.TrimSpace(pending) == "" || pending == last {
				continue
			}
			if _, err := t.adapter.EditMessage(ctx, editThread(), target.ID, flags(Markdown(pending))); err != nil {
				t.chat.log.WarnContext(ctx, "chat: streaming edit failed", "thread", t.id, "error", err)
				continue
			}
			mu.Lock()
			lastEdit = pending
			mu.Unlock()
		}
	}()
	publish := func(s string) {
		select {
		case edits <- s:
		default:
			select {
			case <-edits:
			default:
			}
			edits <- s
		}
	}

	var streamErr error
	for c, err := range chunks {
		if err != nil {
			streamErr = err
			break
		}
		renderer.Push(c.Markdown)
		content := renderer.Render()
		mu.Lock()
		needFirst := msg == nil && strings.TrimSpace(content) != ""
		mu.Unlock()
		if needFirst {
			sent, err := t.adapter.PostMessage(ctx, t.id, flags(Markdown(content)))
			if err != nil {
				streamErr = err
				break
			}
			mu.Lock()
			msg, lastEdit = sent, content
			mu.Unlock()
			continue
		}
		publish(content)
	}
	close(stop)
	wg.Wait()

	// Write the final text even when the stream failed part-way, so the
	// reader sees what arrived; the error is still returned.
	ctx = context.WithoutCancel(ctx)
	text := renderer.Text()
	final := renderer.Finish()
	result := PostableMessage{Markdown: text, AIGenerated: opts.AIGenerated, FeedbackButtons: opts.FeedbackButtons}
	if strings.TrimSpace(text) == "" {
		result.Markdown = " "
	}
	if msg == nil {
		sent, err := t.adapter.PostMessage(ctx, t.id, result)
		return sent, result, errors.Join(streamErr, err)
	}
	if strings.TrimSpace(final) != "" && (final != lastEdit || opts.FeedbackButtons) {
		if _, err := t.adapter.EditMessage(ctx, editThread(), msg.ID, result); err != nil {
			return msg, result, errors.Join(streamErr, err)
		}
	}
	return msg, result, streamErr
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
// as the stream's error.
func untilDone(ctx context.Context, chunks iter.Seq2[StreamChunk, error]) iter.Seq2[StreamChunk, error] {
	return func(yield func(StreamChunk, error) bool) {
		for c, err := range chunks {
			if ctx.Err() != nil {
				yield(StreamChunk{}, context.Cause(ctx))
				return
			}
			if !yield(c, err) || err != nil {
				return
			}
		}
	}
}
