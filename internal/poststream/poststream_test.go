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
				posted = m.Markdown
				if ctx.Err() != nil {
					t.Error("posting with a cancelled context")
				}
				if tt.postErr != nil {
					return nil, tt.postErr
				}
				return &chat.SentMessage{ID: "1", ThreadID: threadID}, nil
			})
			if posted != tt.want || (sent != nil) != (tt.want != "" && tt.postErr == nil) {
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
