package notion

import (
	"context"
	"iter"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/markdown"
)

// defaultEditInterval is the least time between edits of a streamed reply,
// to stay within Notion's three requests a second.
const defaultEditInterval = 1500 * time.Millisecond

// Stream implements chat.Streamer. The reply is posted when the first
// chunk arrives ("…" until there is text) and edited as text arrives, at
// most once per Config.StreamingEditInterval, then a last time with the
// whole reply. A reply too long for one comment stays at the first while it
// streams, and the rest is posted in the discussion at the end. Task, plan
// and reasoning chunks are not shown.
//
// An edit that fails along the way is logged and made up for by the next
// one; a failure of the last is returned.
func (a *Adapter) Stream(ctx context.Context, threadID string, chunks iter.Seq2[chat.StreamChunk, error], opts chat.StreamOptions) (*chat.SentMessage, error) {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return nil, err
	}
	interval := max(opts.UpdateInterval, a.cfg.StreamingEditInterval)
	if a.cfg.StreamingEditInterval <= 0 {
		interval = max(opts.UpdateInterval, defaultEditInterval)
	}
	var (
		renderer markdown.StreamRenderer
		sent     *chat.SentMessage
		shown    string
		editedAt time.Time
	)
	edit := func(body string) error {
		if body == shown {
			return nil
		}
		editedAt = a.now()
		edited, err := a.updateComment(ctx, t, sent.ThreadID, sent.ID, body)
		if err != nil {
			return err
		}
		sent, shown = edited, body
		return nil
	}
	for c, err := range chunks {
		if err != nil {
			return nil, err
		}
		renderer.Push(c.Markdown)
		if sent == nil {
			if err := a.checkTarget(ctx, t); err != nil {
				return nil, err
			}
			shown = a.streamedBodies(renderer.Render())[0]
			if sent, err = a.post(ctx, t, []string{shown}, nil); err != nil {
				return nil, err
			}
			editedAt = a.now()
			continue
		}
		if a.now().Sub(editedAt) < interval {
			continue
		}
		if err := edit(a.streamedBodies(renderer.Render())[0]); err != nil {
			if ctx.Err() != nil {
				return nil, err
			}
			a.warn(ctx, "notion: streaming edit failed", "thread", sent.ThreadID, "error", err)
		}
	}
	bodies := a.streamedBodies(renderer.Finish())
	if sent == nil {
		if err := a.checkTarget(ctx, t); err != nil {
			return nil, err
		}
		return a.post(ctx, t, bodies, nil)
	}
	if err := edit(bodies[0]); err != nil {
		return nil, err
	}
	if len(bodies) > 1 {
		discussion, err := DecodeThreadID(sent.ThreadID)
		if err != nil {
			return nil, err
		}
		if _, err := a.post(ctx, discussion, bodies[1:], nil); err != nil {
			return nil, err
		}
	}
	return sent, nil
}

// streamedBodies renders streamed Markdown as the bodies of one or more
// comments, "…" when there is no text.
func (a *Adapter) streamedBodies(md string) []string {
	body := chat.ReplaceEmojiPlaceholders(a.RenderMarkdown(markdown.Parse(md)), a.emoji.Unicode)
	if bodies := splitComment(body, maxCommentLength); len(bodies) > 0 {
		return bodies
	}
	return []string{"…"}
}
