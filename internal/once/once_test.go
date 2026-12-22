package once_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/autonomousminds/chat-go/internal/once"
	"github.com/autonomousminds/chat-go/state/memory"
)

// One try that fails does not lose what is recorded, whether the store made the
// write or not, and also when it is not back at once.
func TestRecordTriesAgain(t *testing.T) {
	tests := []struct {
		name   string
		writes bool   // the store makes the writes that fail
		calls  string // to the store, in turn: x fails
		first  bool
	}{
		{"written, no answer", true, "x", true},
		{"written, back after a moment", true, "xxxx", true},
		{"written, and the store fails now and then", true, "xx.x", true},
		{"refused", false, "x", true},
		{"refused, back after a moment", false, "xxxx", true},
		{"down for longer", false, "xxxxxx", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := &failingStore{Store: memory.New(), writes: tt.writes, calls: tt.calls}
				start := time.Now()
				retries := 0
				first, err := once.Record(t.Context(), s, "k", time.Hour, func(err error) {
					retries++
					if !errors.Is(err, errDown) {
						t.Errorf("retrying after %v", err)
					}
				})
				if first != tt.first || (err == nil) != tt.first {
					t.Errorf("Record = %v, %v; want %v", first, err, tt.first)
				}
				if want := min((len(tt.calls)+1)/2, 2); retries < want-1 || retries > want {
					t.Errorf("heard of %d retries", retries)
				}
				if took := time.Since(start); took > 1200*time.Millisecond {
					t.Errorf("Record took %v", took)
				}
			})
		})
	}
}

// Nobody waits for the record any more once ctx is done, but a write that was
// made before that still counts.
func TestRecordStopsWithItsContext(t *testing.T) {
	for _, writes := range []bool{true, false} {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		s := &failingStore{Store: memory.New(), writes: writes, calls: "x"}
		if first, err := once.Record(ctx, s, "k", time.Hour, func(error) {}); first != writes || (err == nil) != writes {
			t.Errorf("Record = %v, %v; want %v", first, err, writes)
		}
	}
}

func TestRecordTellsTheFirst(t *testing.T) {
	s := memory.New()
	for i, want := range []bool{true, false} {
		if first, err := once.Record(t.Context(), s, "k", time.Hour, func(error) {}); first != want || err != nil {
			t.Errorf("Record %d = %v, %v; want %v", i+1, first, err, want)
		}
	}
}

// failingStore fails its next calls.
type failingStore struct {
	*memory.Store
	writes bool   // although it fails
	calls  string // as in TestRecordTriesAgain
}

func (s *failingStore) SetIfNotExists(ctx context.Context, key string, value json.RawMessage, ttl time.Duration) (bool, error) {
	if !s.fails() {
		return s.Store.SetIfNotExists(ctx, key, value, ttl)
	}
	if s.writes {
		_, _ = s.Store.SetIfNotExists(ctx, key, value, ttl)
	}
	return false, errDown
}

func (s *failingStore) Get(ctx context.Context, key string) (json.RawMessage, error) {
	if !s.fails() {
		return s.Store.Get(ctx, key)
	}
	return nil, errDown
}

func (s *failingStore) fails() bool {
	if s.calls == "" {
		return false
	}
	next := s.calls[0]
	s.calls = s.calls[1:]
	return next == 'x'
}

var errDown = errors.New("the connection broke")
