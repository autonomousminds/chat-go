// Package streambuf posts streamed replies on platforms whose messages
// cannot be edited as text arrives.
package streambuf

import (
	"context"
	"errors"
	"iter"
	"strings"

	chat "github.com/autonomousminds/chat-go"
)

// Post collects a streamed reply and posts it with post once it is
// complete. A reply without text posts nothing and returns a SentMessage
// with only the thread ID.
//
// When the stream fails, what had arrived is posted, so the person is not
// left without the part a streaming platform would have shown, and the
// SentMessage is returned with the stream's error. Nothing is posted once
// ctx is cancelled.
func Post(ctx context.Context, threadID string, chunks iter.Seq2[chat.StreamChunk, error], post func(context.Context, string, chat.PostableMessage) (*chat.SentMessage, error)) (*chat.SentMessage, error) {
	var text strings.Builder
	var streamErr error
	for c, err := range chunks {
		if err != nil {
			streamErr = err
			break
		}
		text.WriteString(c.Markdown)
	}
	if ctx.Err() != nil {
		if streamErr == nil {
			streamErr = context.Cause(ctx)
		}
		return nil, streamErr
	}
	if strings.TrimSpace(text.String()) == "" {
		if streamErr != nil {
			return nil, streamErr
		}
		return &chat.SentMessage{ThreadID: threadID}, nil
	}
	sent, err := post(ctx, threadID, chat.Markdown(text.String()))
	return sent, errors.Join(streamErr, err)
}
