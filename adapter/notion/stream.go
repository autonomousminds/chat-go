package notion

import (
	"context"
	"errors"
	"iter"
	"net/http"
	"strings"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/internal/insist"
	"github.com/autonomousminds/chat-go/internal/oneshot"
	"github.com/autonomousminds/chat-go/internal/pause"
	"github.com/autonomousminds/chat-go/internal/retry"
	"github.com/autonomousminds/chat-go/markdown"
)

// defaultEditInterval is the least time between edits of a streamed reply,
// to stay within Notion's three requests a second.
const defaultEditInterval = 1500 * time.Millisecond

// abandonTimeout bounds finishing a reply whose stream failed.
const abandonTimeout = 30 * time.Second

// Stream implements chat.Streamer. The reply is posted when the first
// chunk arrives ("…" until there is text) and edited as text arrives, at
// most once per Config.StreamingEditInterval, then a last time with the
// whole reply. A reply too long for one comment stays at the first while it
// streams, and the rest is posted in the discussion at the end. Task, plan
// and reasoning chunks are not shown, and a reply without text leaves no
// comment.
//
// An edit that fails along the way is logged and made up for by the next
// one; a failure of the last is returned. When chunks fails, the reply ends
// with the text that arrived, or is deleted when there was none.
func (a *Adapter) Stream(ctx context.Context, threadID string, chunks iter.Seq2[chat.StreamChunk, error], opts chat.StreamOptions) (*chat.SentMessage, error) {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return nil, err
	}
	interval := max(opts.UpdateInterval, a.cfg.StreamingEditInterval)
	if a.cfg.StreamingEditInterval <= 0 {
		interval = max(opts.UpdateInterval, defaultEditInterval)
	}
	s := &stream{a: a, thread: t}
	for c, err := range chunks {
		if err != nil {
			return s.abandon(ctx, err)
		}
		s.renderer.Push(c.Markdown)
		if s.late {
			continue
		}
		if s.sent == nil {
			if err := s.post(ctx, a.streamedBodies(s.renderer.Render())[:1]); err != nil {
				if ctx.Err() != nil {
					return nil, err
				}
				s.late = true
				a.warn(ctx, "notion: posting the start of a stream failed; the reply will be posted once complete", "thread", threadID, "error", err)
			}
			continue
		}
		if a.now().Sub(s.editedAt) < interval {
			continue
		}
		// The next edit makes up for this one, so it is not repeated.
		if err := s.edit(oneshot.Context(ctx), a.streamedBodies(s.renderer.Render())[0]); err != nil {
			if ctx.Err() != nil {
				return s.abandon(ctx, err)
			}
			a.warn(ctx, "notion: streaming edit failed", "thread", s.sent.ThreadID, "error", err)
		}
	}
	// Part of the reply is showing, or will be once its first comment is posted,
	// so it must be completed.
	return s.finish(context.WithoutCancel(ctx))
}

// stream is a reply being streamed.
type stream struct {
	a        *Adapter
	thread   ThreadID
	renderer markdown.StreamRenderer
	sent     *chat.SentMessage // the first comment, nil until it is posted
	shown    string            // what sent shows
	editedAt time.Time
	late     bool // the first comment could not be posted, so finish posts it all
}

// finish shows the whole reply. When only part of it could be, finish
// returns the last comment of that part with the error.
func (s *stream) finish(ctx context.Context) (*chat.SentMessage, error) {
	if s.blank() {
		if err := s.remove(ctx); err != nil {
			return nil, err
		}
		return &chat.SentMessage{ThreadID: s.thread.String()}, nil
	}
	bodies := s.a.streamedBodies(s.renderer.Finish())
	if s.sent == nil {
		err := s.post(ctx, bodies)
		return s.sent, err
	}
	// No later edit makes up for this one.
	if err := insist.Persist(ctx, s.a.sleep, retry.InPassing, func() error { return s.edit(ctx, bodies[0]) }); err != nil {
		s.sent.Delivered = new(s.shown)
		return s.sent, err
	}
	if len(bodies) == 1 {
		return s.sent, nil
	}
	discussion, err := DecodeThreadID(s.sent.ThreadID)
	if err != nil {
		return s.sent, err
	}
	rest, err := s.a.post(ctx, discussion, bodies[1:], nil)
	switch {
	case err == nil:
		return s.sent, nil
	case rest == nil:
		s.sent.Delivered = new(s.shown)
		return s.sent, err
	}
	rest.Delivered = new(s.shown + "\n\n" + *rest.Delivered)
	return rest, err
}

// abandon ends a reply that cause cut short, and returns what is left of it
// with cause.
func (s *stream) abandon(ctx context.Context, cause error) (*chat.SentMessage, error) {
	if s.sent == nil && !s.late {
		return nil, cause
	}
	// cause is often that ctx was cancelled.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), abandonTimeout)
	defer cancel()
	if s.blank() {
		return nil, errors.Join(cause, s.remove(ctx))
	}
	sent, err := s.finish(ctx)
	if err == nil {
		// The Chat may have taken a chunk more from the stream.
		sent.Delivered = new(s.renderer.Finish())
	}
	return sent, errors.Join(cause, err)
}

// blank reports whether the reply has no text so far.
func (s *stream) blank() bool { return strings.TrimSpace(s.renderer.Text()) == "" }

// remove deletes the first comment, if it was posted.
func (s *stream) remove(ctx context.Context) error {
	if s.sent == nil {
		return nil
	}
	return insist.Persist(ctx, s.a.sleep, retry.InPassing, func() error {
		return s.a.request(ctx, http.MethodDelete, "/comments/"+s.sent.ID, nil, nil)
	})
}

// post posts the first comment, and more when bodies has them.
func (s *stream) post(ctx context.Context, bodies []string) error {
	if err := s.a.checkTarget(ctx, s.thread); err != nil {
		return err
	}
	err := pause.Finish(ctx, func(ctx context.Context) (err error) {
		s.sent, err = s.a.post(ctx, s.thread, bodies, nil)
		return err
	})
	s.shown, s.editedAt = bodies[0], s.a.now()
	return err
}

// edit replaces the text of the first comment, unless it shows body.
func (s *stream) edit(ctx context.Context, body string) error {
	if body == s.shown {
		return nil
	}
	s.editedAt = s.a.now()
	edited, err := s.a.updateComment(ctx, s.thread, s.sent.ThreadID, s.sent.ID, body)
	if err != nil {
		return err
	}
	s.sent, s.shown = edited, body
	return nil
}

// streamedBodies renders streamed Markdown as the bodies of one or more
// comments, "…" when there is no text.
func (a *Adapter) streamedBodies(md string) []string {
	body := chat.ReplaceEmojiPlaceholders(a.renderSource(md), a.emoji.Unicode)
	if bodies := splitComment(body, maxCommentLength); len(bodies) > 0 {
		return bodies
	}
	return []string{"…"}
}
