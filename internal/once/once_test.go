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

// A write whose answer is lost still counts as the first, also when the store
// is not back at once.
func TestRecordWithoutAnAnswer(t *testing.T) {
	tests := []struct {
		name     string
		writes   bool // the store makes the write that fails
		badReads int  // how many reads fail after that
		first    bool
	}{
		{"written", true, 0, true},
		{"written, back after a moment", true, 2, true},
		{"written, down for longer", true, 100, false},
		{"not written", false, 0, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := &silentStore{Store: memory.New(), writes: tt.writes, badReads: tt.badReads}
				start := time.Now()
				first, err := once.Record(t.Context(), s, "k", time.Hour)
				if first != tt.first || (err == nil) != tt.first {
					t.Errorf("Record = %v, %v; want %v", first, err, tt.first)
				}
				if took := time.Since(start); took > once.ConfirmTimeout {
					t.Errorf("Record took %v, more than ConfirmTimeout", took)
				}
			})
		})
	}
}

func TestRecordTellsTheFirst(t *testing.T) {
	s := memory.New()
	for i, want := range []bool{true, false} {
		if first, err := once.Record(t.Context(), s, "k", time.Hour); first != want || err != nil {
			t.Errorf("Record %d = %v, %v; want %v", i+1, first, err, want)
		}
	}
}

// silentStore answers no write, and fails the next badReads reads.
type silentStore struct {
	*memory.Store
	writes   bool
	badReads int
}

func (s *silentStore) SetIfNotExists(ctx context.Context, key string, value json.RawMessage, ttl time.Duration) (bool, error) {
	if s.writes {
		_, _ = s.Store.SetIfNotExists(ctx, key, value, ttl)
	}
	return false, errSilent
}

func (s *silentStore) Get(ctx context.Context, key string) (json.RawMessage, error) {
	if s.badReads > 0 {
		s.badReads--
		return nil, errSilent
	}
	return s.Store.Get(ctx, key)
}

var errSilent = errors.New("the connection broke")
