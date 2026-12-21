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
// whole reply. Task, plan and reasoning chunks are not shown.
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
	edit := func(content string) error {
		if content == "" || content == shown {
			return nil
		}
		dt, err := DecodeThreadID(sent.ThreadID)
		if err != nil {
			return err
		}
		if _, err := a.updateComment(ctx, dt, sent.ThreadID, sent.ID, a.renderStream(content)); err != nil {
			return err
		}
		shown, editedAt = content, a.now()
		return nil
	}
	for c, err := range chunks {
		if err != nil {
			return nil, err
		}
		renderer.Push(c.Markdown)
		if sent == nil {
			shown = renderer.Render()
			if shown == "" {
				shown = "…"
			}
			if sent, err = a.PostMessage(ctx, t.String(), chat.Markdown(shown)); err != nil {
				return nil, err
			}
			editedAt = a.now()
			continue
		}
		if a.now().Sub(editedAt) >= interval {
			if err := edit(renderer.Render()); err != nil {
				return nil, err
			}
		}
	}
	final := renderer.Finish()
	if sent == nil {
		if final == "" {
			final = "…"
		}
		return a.PostMessage(ctx, t.String(), chat.Markdown(final))
	}
	if err := edit(final); err != nil {
		return nil, err
	}
	return sent, nil
}

// renderStream renders streamed Markdown as a comment body.
func (a *Adapter) renderStream(md string) string {
	return chat.ReplaceEmojiPlaceholders(a.RenderMarkdown(markdown.Parse(md)), a.emoji.Unicode)
}
