// Package failstore has a state store for tests that fails when told to.
package failstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/state/memory"
)

// ErrDown is what a call that fails returns.
var ErrDown = errors.New("failstore: the state store is down")

// Store is a state store in memory of which one call fails. Its calls are those
// that an adapter makes to record what it received; the queue never fails.
type Store struct {
	chat.StateStore

	mu     sync.Mutex
	fail   int
	lose   bool
	calls  int
	failed string
}

// New returns a store whose nth call fails. With an n of 0 none does.
func New(n int) *Store { return &Store{StateStore: memory.New(), fail: n} }

// NewLosing returns a store whose nth SetIfNotExists writes the value, and then
// fails as if the answer was lost.
func NewLosing(n int) *Store { return &Store{StateStore: memory.New(), fail: n, lose: true} }

// Failed describes the call that failed, or is empty when there were too few.
func (s *Store) Failed() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.failed
}

// IsSubscribed implements chat.SubscriptionStore.
func (s *Store) IsSubscribed(ctx context.Context, threadID string) (bool, error) {
	if err := s.call("IsSubscribed", threadID); err != nil {
		return false, err
	}
	return s.StateStore.IsSubscribed(ctx, threadID)
}

// AcquireLock implements chat.LockStore.
func (s *Store) AcquireLock(ctx context.Context, id string, ttl time.Duration) (*chat.Lock, error) {
	if err := s.call("AcquireLock", id); err != nil {
		return nil, err
	}
	return s.StateStore.AcquireLock(ctx, id, ttl)
}

// ReleaseLock implements chat.LockStore.
func (s *Store) ReleaseLock(ctx context.Context, lock *chat.Lock) error {
	if err := s.call("ReleaseLock", lock.ID); err != nil {
		return err
	}
	return s.StateStore.ReleaseLock(ctx, lock)
}

// Get implements chat.ValueStore.
func (s *Store) Get(ctx context.Context, key string) (json.RawMessage, error) {
	if err := s.call("Get", key); err != nil {
		return nil, err
	}
	return s.StateStore.Get(ctx, key)
}

// Set implements chat.ValueStore.
func (s *Store) Set(ctx context.Context, key string, value json.RawMessage, ttl time.Duration) error {
	if err := s.call("Set", key); err != nil {
		return err
	}
	return s.StateStore.Set(ctx, key, value, ttl)
}

// SetIfNotExists implements chat.ValueStore.
func (s *Store) SetIfNotExists(ctx context.Context, key string, value json.RawMessage, ttl time.Duration) (bool, error) {
	if err := s.call("SetIfNotExists", key); err != nil {
		if s.lose {
			_, _ = s.StateStore.SetIfNotExists(ctx, key, value, ttl)
		}
		return false, err
	}
	return s.StateStore.SetIfNotExists(ctx, key, value, ttl)
}

// Delete implements chat.ValueStore.
func (s *Store) Delete(ctx context.Context, key string) error {
	if err := s.call("Delete", key); err != nil {
		return err
	}
	return s.StateStore.Delete(ctx, key)
}

func (s *Store) call(op, key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lose && op != "SetIfNotExists" {
		return nil
	}
	s.calls++
	if s.calls != s.fail {
		return nil
	}
	s.failed = op + " " + key
	return fmt.Errorf("%w: %s", ErrDown, s.failed)
}
