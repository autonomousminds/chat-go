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
	"github.com/autonomousminds/chat-go/markdown"
)

// abandonTimeout bounds posting the text of a stream that failed.
const abandonTimeout = 30 * time.Second

// Post collects the Markdown of chunks and posts it with post. When chunks
// fails, Post posts the text that arrived, if any, even if ctx is done, and
// returns that message together with the error, as chat.Streamer asks.
func Post(ctx context.Context, threadID string, chunks iter.Seq2[chat.StreamChunk, error], post func(context.Context, string, chat.PostableMessage) (*chat.SentMessage, error)) (*chat.SentMessage, error) {
	var text markdown.StreamRenderer
	for chunk, err := range chunks {
		if err != nil {
			if strings.TrimSpace(text.Text()) == "" {
				return nil, err
			}
			ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), abandonTimeout)
			defer cancel()
			// Finish closes what the text left open.
			shown := text.Finish()
			sent, postErr := post(ctx, threadID, chat.Markdown(shown))
			if sent != nil && postErr == nil {
				// The Chat may have taken a chunk more from the stream.
				sent.Delivered = new(shown)
			}
			return sent, errors.Join(err, postErr)
		}
		text.Push(chunk.Markdown)
	}
	return post(ctx, threadID, chat.Markdown(text.Text()))
}
