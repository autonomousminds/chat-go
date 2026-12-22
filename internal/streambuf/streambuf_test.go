package streambuf

import (
	"context"
	"errors"
	"iter"
	"testing"

	chat "github.com/autonomousminds/chat-go"
)

func TestPost(t *testing.T) {
	errModel, errSend := errors.New("model"), errors.New("send")
	tests := []struct {
		name     string
		texts    []string
		err      error // ends the stream
		sendErr  error
		want     string // posted
		wantErrs []error
	}{
		{name: "whole reply", texts: []string{"Hel", "lo"}, want: "Hello"},
		{name: "blank reply", texts: []string{" \n"}},
		{name: "failed stream", texts: []string{"Hel"}, err: errModel, want: "Hel", wantErrs: []error{errModel}},
		{name: "failed before any text", err: errModel, wantErrs: []error{errModel}},
		{name: "failed stream and send", texts: []string{"Hel"}, err: errModel, sendErr: errSend, want: "Hel", wantErrs: []error{errModel, errSend}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var posted string
			post := func(_ context.Context, threadID string, m chat.PostableMessage) (*chat.SentMessage, error) {
				posted = m.Markdown
				return &chat.SentMessage{ID: "1", ThreadID: threadID}, tt.sendErr
			}
			sent, err := Post(t.Context(), "T", stream(tt.texts, tt.err), post)
			if posted != tt.want {
				t.Errorf("posted %q, want %q", posted, tt.want)
			}
			if tt.want != "" && (sent == nil || sent.ID != "1") {
				t.Errorf("sent = %+v", sent)
			}
			if len(tt.wantErrs) == 0 && err != nil {
				t.Errorf("error = %v", err)
			}
			for _, want := range tt.wantErrs {
				if !errors.Is(err, want) {
					t.Errorf("error %v does not wrap %v", err, want)
				}
			}
		})
	}
}

func TestPostSendsNothingOnceCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	post := func(context.Context, string, chat.PostableMessage) (*chat.SentMessage, error) {
		t.Error("posted after the turn was cancelled")
		return nil, nil
	}
	if _, err := Post(ctx, "T", stream([]string{"Hel"}, nil), post); !errors.Is(err, context.Canceled) {
		t.Errorf("error = %v", err)
	}
}

func stream(texts []string, err error) iter.Seq2[chat.StreamChunk, error] {
	return func(yield func(chat.StreamChunk, error) bool) {
		for _, s := range texts {
			if !yield(chat.TextChunk(s), nil) {
				return
			}
		}
		if err != nil {
			yield(chat.StreamChunk{}, err)
		}
	}
}
