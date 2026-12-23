// Package poststream streams a reply on a platform where it can only be
// posted once, when it is complete.
package poststream

import (
	"context"
	"errors"
	"iter"
	"strings"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/internal/pause"
	"github.com/autonomousminds/chat-go/markdown"
)

// abandonTimeout bounds posting the text of a stream that failed.
const abandonTimeout = 30 * time.Second

// Post collects the Markdown of chunks and posts it with post. A reply
// without text posts nothing and returns a SentMessage with only the thread
// ID.
//
// When chunks fails or ctx is done, such as when the turn is stopped, Post
// posts the text that arrived, if any, and returns that message together with
// the error, as chat.Streamer asks. That post has a time limit of its own,
// and not the cancellation of ctx. A complete reply is posted as Whole does.
func Post(ctx context.Context, threadID string, chunks iter.Seq2[chat.StreamChunk, error], post func(context.Context, string, chat.PostableMessage) (*chat.SentMessage, error)) (*chat.SentMessage, error) {
	var text markdown.StreamRenderer
	var streamErr error
	for chunk, err := range chunks {
		if err != nil {
			streamErr = err
			break
		}
		text.Push(chunk.Markdown)
	}
	if streamErr == nil && ctx.Err() != nil {
		streamErr = context.Cause(ctx)
	}
	blank := strings.TrimSpace(text.Text()) == ""
	switch {
	case streamErr != nil && blank:
		return nil, streamErr
	case streamErr != nil:
		// Finish closes what the text left open.
		return postPartial(ctx, threadID, text.Finish(), streamErr, post)
	case blank:
		return &chat.SentMessage{ThreadID: threadID}, nil
	}
	return Whole(ctx, threadID, chat.Markdown(text.Text()), post)
}

// Whole posts m, a complete reply, with post. When ctx is done meanwhile, such
// as when the turn is stopped, post gets a second to finish: the platform would
// do its part of a call that is cut off, and nobody would know of the message.
func Whole(ctx context.Context, threadID string, m chat.PostableMessage, post func(context.Context, string, chat.PostableMessage) (*chat.SentMessage, error)) (sent *chat.SentMessage, err error) {
	err = pause.Finish(ctx, func(ctx context.Context) error {
		sent, err = post(ctx, threadID, m)
		return err
	})
	return sent, err
}

// postPartial posts the text of a stream that ended with streamErr.
func postPartial(ctx context.Context, threadID, text string, streamErr error, post func(context.Context, string, chat.PostableMessage) (*chat.SentMessage, error)) (*chat.SentMessage, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), abandonTimeout)
	defer cancel()
	sent, err := post(ctx, threadID, chat.Markdown(text))
	if sent != nil && err == nil {
		// The Chat may have taken a chunk more from the stream.
		sent.Delivered = &text
	}
	return sent, errors.Join(streamErr, err)
}
