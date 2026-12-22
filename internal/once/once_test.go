package once_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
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
		calls  string // to the store, in turn: x fails, h hangs
		first  bool
	}{
		{"written, no answer", true, "x", true},
		{"written, back after a moment", true, "xxxx", true},
		{"written, and the store fails now and then", true, "xx.x", true},
		{"written on the last try, back after a moment", true, "xxxxxxx", true},
		{"refused", false, "x", true},
		{"refused, back after a moment", false, "xxxx", true},
		{"down for longer", false, "xxxxxxxx", false},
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
				if took := time.Since(start); took > 2400*time.Millisecond {
					t.Errorf("Record took %v", took)
				}
			})
		})
	}
}

// Once ctx is done Record writes no more, but a write that was made before that
// still counts, also when the store is not back at once.
func TestRecordStopsWithItsContext(t *testing.T) {
	tests := []struct {
		name   string
		writes bool
		calls  string
		after  time.Duration // when ctx ends
		first  bool
	}{
		{"during the write", true, "xxx", 0, true},
		{"before the next try", true, "xxxx", 100 * time.Millisecond, true},
		{"refused", false, "x", 0, false},
		{"refused, before the next try", false, "xx", 100 * time.Millisecond, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), tt.after)
				defer cancel()
				s := &failingStore{Store: memory.New(), writes: tt.writes, calls: tt.calls}
				first, err := once.Record(ctx, s, "k", time.Hour, func(error) {})
				if first != tt.first || (err == nil) != tt.first {
					t.Errorf("Record = %v, %v; want %v", first, err, tt.first)
				}
			})
		})
	}
}

// A read that hangs does not take the time for the next try.
func TestRecordTriesAgainAfterAReadThatHangs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		s := &failingStore{Store: memory.New(), calls: "xh"}
		if first, err := once.Record(ctx, s, "k", time.Hour, func(error) {}); !first || err != nil {
			t.Errorf("Record = %v, %v; want true", first, err)
		}
	})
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
	if strings.HasPrefix(s.calls, "h") {
		s.calls = s.calls[1:]
		<-ctx.Done()
		return nil, ctx.Err()
	}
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
