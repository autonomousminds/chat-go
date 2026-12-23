package poststream

import (
	"context"
	"errors"
	"testing"

	chat "github.com/autonomousminds/chat-go"
)

func TestPost(t *testing.T) {
	errModel, errPost := errors.New("model failed"), errors.New("post failed")
	tests := []struct {
		name    string
		chunks  []string
		fail    error // after chunks
		postErr error
		want    string // the text posted, "" for no post
	}{
		{"complete", []string{"a ", "**b"}, nil, nil, "a **b"},
		{"blank", []string{" \n"}, nil, nil, ""},
		{"post fails", []string{"a"}, nil, errPost, "a"},
		{"fails before any text", []string{" "}, errModel, nil, ""},
		{"fails with text", []string{"a ", "**b"}, errModel, nil, "a **b**"},
		{"both fail", []string{"a"}, errModel, errPost, "a"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			chunks := func(yield func(chat.StreamChunk, error) bool) {
				for _, s := range tt.chunks {
					if !yield(chat.TextChunk(s), nil) {
						return
					}
				}
				if tt.fail != nil {
					cancel()
					yield(chat.StreamChunk{}, tt.fail)
				}
			}
			posted := ""
			sent, err := Post(ctx, "t", chunks, func(ctx context.Context, threadID string, m chat.PostableMessage) (*chat.SentMessage, error) {
				posted = string(m.Body.(chat.MarkdownBody))
				if ctx.Err() != nil {
					t.Error("posting with a cancelled context")
				}
				if tt.postErr != nil {
					return nil, tt.postErr
				}
				return &chat.SentMessage{ID: "1", ThreadID: threadID}, nil
			})
			blank := tt.want == "" && tt.fail == nil
			if blank && (sent == nil || *sent != chat.SentMessage{ThreadID: "t"}) {
				t.Errorf("a blank reply returned %+v", sent)
			}
			if posted != tt.want || (sent != nil) != (blank || tt.want != "" && tt.postErr == nil) {
				t.Errorf("posted %q, returned %+v", posted, sent)
			}
			if sent != nil && tt.fail != nil && (sent.Delivered == nil || *sent.Delivered != tt.want) {
				t.Errorf("delivered %v, want %q", sent.Delivered, tt.want)
			}
			for _, want := range []error{tt.fail, tt.postErr} {
				if want != nil && !errors.Is(err, want) {
					t.Errorf("error %v, want %v", err, want)
				}
			}
			if tt.fail == nil && tt.postErr == nil && err != nil {
				t.Error(err)
			}
		})
	}
}

func TestPostKeepsTheTextOfAStoppedTurn(t *testing.T) {
	errStopped := errors.New("stopped by the user")
	for _, arrived := range []string{"Half an", ""} {
		ctx, cancel := context.WithCancelCause(t.Context())
		// The producer sees the cancellation and just ends.
		chunks := func(yield func(chat.StreamChunk, error) bool) {
			yield(chat.TextChunk(arrived), nil)
			cancel(errStopped)
		}
		posted := ""
		sent, err := Post(ctx, "t", chunks, func(ctx context.Context, threadID string, m chat.PostableMessage) (*chat.SentMessage, error) {
			posted = string(m.Body.(chat.MarkdownBody))
			if _, limited := ctx.Deadline(); ctx.Err() != nil || !limited {
				t.Errorf("posting with error %v, time limit %v", ctx.Err(), limited)
			}
			return &chat.SentMessage{ID: "1", ThreadID: threadID}, nil
		})
		if posted != arrived || (sent != nil) != (arrived != "") || !errors.Is(err, errStopped) {
			t.Errorf("posted %q, returned %+v, error %v", posted, sent, err)
		}
	}
}

// The caller learns what was posted from the message, so one that was sent only
// in part does not claim the whole text.
func TestPostOfAStoppedTurnThatFails(t *testing.T) {
	errStopped, errPost := errors.New("stopped by the user"), errors.New("refused")
	for _, partial := range []*chat.SentMessage{nil, {ID: "1"}} {
		chunks := func(yield func(chat.StreamChunk, error) bool) {
			_ = yield(chat.TextChunk("Half an"), nil) && yield(chat.StreamChunk{}, errStopped)
		}
		sent, err := Post(t.Context(), "t", chunks, func(context.Context, string, chat.PostableMessage) (*chat.SentMessage, error) {
			return partial, errPost
		})
		if sent != partial || sent != nil && sent.Delivered != nil || !errors.Is(err, errStopped) || !errors.Is(err, errPost) {
			t.Errorf("returned %+v, error %v", sent, err)
		}
	}
}
