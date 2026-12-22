// Package memory is a chat.StateStore held in process memory.
//
// It suits tests and bots that run as a single process. State is lost when
// the process exits, and is not shared between instances: use state/redis or
// state/pg for that.
package memory

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strconv"
	"sync"
	"time"

	chat "github.com/autonomousminds/chat-go"
)

// Store is an in-memory chat.StateStore. The zero value is ready to use.
type Store struct {
	// Now returns the current time. Tests set it to control expiry; nil
	// means time.Now.
	Now func() time.Time

	mu     sync.Mutex
	subs   map[string]struct{}
	locks  map[string]chat.Lock
	values map[string]entry
	lists  map[string]listEntry
	queues map[string][]chat.QueueEntry

	// writes counts the writes since the last sweep of expired keys, and
	// kept is the number of keys that sweep kept.
	writes, kept int
}

type entry struct {
	value   json.RawMessage
	expires time.Time // zero: never
}

type listEntry struct {
	values  []json.RawMessage
	expires time.Time
}

var (
	_ chat.StateStore    = (*Store)(nil)
	_ chat.QueueRestorer = (*Store)(nil)
)

// New returns an empty Store.
func New() *Store { return &Store{} }

// Subscribe implements chat.StateStore.
func (s *Store) Subscribe(_ context.Context, threadID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.subs == nil {
		s.subs = make(map[string]struct{})
	}
	s.subs[threadID] = struct{}{}
	return nil
}

// Unsubscribe implements chat.StateStore.
func (s *Store) Unsubscribe(_ context.Context, threadID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.subs, threadID)
	return nil
}

// IsSubscribed implements chat.StateStore.
func (s *Store) IsSubscribed(_ context.Context, threadID string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.subs[threadID]
	return ok, nil
}

// AcquireLock implements chat.StateStore.
func (s *Store) AcquireLock(_ context.Context, id string, ttl time.Duration) (*chat.Lock, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	if held, ok := s.locks[id]; ok && held.ExpiresAt.After(now) {
		return nil, nil
	}
	if s.locks == nil {
		s.locks = make(map[string]chat.Lock)
	}
	lock := chat.Lock{ID: id, Token: newToken(), ExpiresAt: now.Add(ttl)}
	s.locks[id] = lock
	s.maybeSweep()
	return &lock, nil
}

// ExtendLock implements chat.StateStore.
func (s *Store) ExtendLock(_ context.Context, lock *chat.Lock, ttl time.Duration) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	held, ok := s.locks[lock.ID]
	if !ok || held.Token != lock.Token || !held.ExpiresAt.After(now) {
		return false, nil
	}
	held.ExpiresAt = now.Add(ttl)
	s.locks[lock.ID] = held
	lock.ExpiresAt = held.ExpiresAt
	return true, nil
}

// ReleaseLock implements chat.StateStore.
func (s *Store) ReleaseLock(_ context.Context, lock *chat.Lock) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if held, ok := s.locks[lock.ID]; ok && held.Token == lock.Token {
		delete(s.locks, lock.ID)
	}
	return nil
}

// ForceReleaseLock implements chat.StateStore.
func (s *Store) ForceReleaseLock(_ context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.locks, id)
	return nil
}

// Get implements chat.StateStore.
func (s *Store) Get(_ context.Context, key string) (json.RawMessage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.live(key)
	if !ok {
		return nil, nil
	}
	return clone(e.value), nil
}

// Set implements chat.StateStore.
func (s *Store) Set(_ context.Context, key string, value json.RawMessage, ttl time.Duration) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.put(key, value, ttl)
	return nil
}

// SetIfNotExists implements chat.StateStore.
func (s *Store) SetIfNotExists(_ context.Context, key string, value json.RawMessage, ttl time.Duration) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.live(key); ok {
		return false, nil
	}
	s.put(key, value, ttl)
	return true, nil
}

// SetMax implements chat.StateStore. It returns an error for NaN and
// infinities, which JSON cannot hold.
func (s *Store) SetMax(_ context.Context, key string, value float64, ttl time.Duration) error {
	if math.IsNaN(value) || math.IsInf(value, 0) {
		return fmt.Errorf("memory: SetMax of %v: value must be finite", value)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if e, ok := s.live(key); ok {
		if current, err := strconv.ParseFloat(string(e.value), 64); err == nil && current >= value {
			return nil
		}
	}
	s.put(key, json.RawMessage(strconv.FormatFloat(value, 'f', -1, 64)), ttl)
	return nil
}

// Delete implements chat.StateStore.
func (s *Store) Delete(_ context.Context, key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.values, key)
	return nil
}

// AppendToList implements chat.StateStore.
func (s *Store) AppendToList(_ context.Context, key string, value json.RawMessage, maxLength int, ttl time.Duration) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lists == nil {
		s.lists = make(map[string]listEntry)
	}
	l, ok := s.lists[key]
	if ok && !l.expires.IsZero() && !l.expires.After(s.now()) {
		l = listEntry{}
	}
	l.values = append(l.values, clone(value))
	if maxLength > 0 && len(l.values) > maxLength {
		// Delete, unlike reslicing, frees the dropped entries.
		l.values = slices.Delete(l.values, 0, len(l.values)-maxLength)
	}
	l.expires = s.expiry(ttl)
	s.lists[key] = l
	s.maybeSweep()
	return nil
}

// List implements chat.StateStore.
func (s *Store) List(_ context.Context, key string) ([]json.RawMessage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	l, ok := s.lists[key]
	if !ok {
		return nil, nil
	}
	if !l.expires.IsZero() && !l.expires.After(s.now()) {
		delete(s.lists, key)
		return nil, nil
	}
	out := make([]json.RawMessage, len(l.values))
	for i, v := range l.values {
		out[i] = clone(v)
	}
	return out, nil
}

// Enqueue implements chat.StateStore.
func (s *Store) Enqueue(_ context.Context, id string, entry chat.QueueEntry, maxSize int) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.queues == nil {
		s.queues = make(map[string][]chat.QueueEntry)
	}
	q := s.queues[id]
	q = append(q, entry)
	if maxSize > 0 && len(q) > maxSize {
		q = slices.Delete(q, 0, len(q)-maxSize)
	}
	s.queues[id] = q
	return len(q), nil
}

// RestoreQueue implements chat.QueueRestorer.
func (s *Store) RestoreQueue(_ context.Context, id string, entries []chat.QueueEntry) error {
	if len(entries) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.queues == nil {
		s.queues = make(map[string][]chat.QueueEntry)
	}
	s.queues[id] = slices.Concat(entries, s.queues[id])
	return nil
}

// Dequeue implements chat.StateStore.
func (s *Store) Dequeue(_ context.Context, id string) (*chat.QueueEntry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	q := s.queues[id]
	if len(q) == 0 {
		return nil, nil
	}
	e := q[0]
	if len(q) == 1 {
		delete(s.queues, id)
	} else {
		s.queues[id] = slices.Delete(q, 0, 1)
	}
	return &e, nil
}

// QueueDepth implements chat.StateStore.
func (s *Store) QueueDepth(_ context.Context, id string) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.queues[id]), nil
}

// live returns the unexpired value at key, deleting it if it has expired.
// s.mu must be held.
func (s *Store) live(key string) (entry, bool) {
	e, ok := s.values[key]
	if !ok {
		return entry{}, false
	}
	if !e.expires.IsZero() && !e.expires.After(s.now()) {
		delete(s.values, key)
		return entry{}, false
	}
	return e, true
}

// put stores value at key. s.mu must be held.
func (s *Store) put(key string, value json.RawMessage, ttl time.Duration) {
	if s.values == nil {
		s.values = make(map[string]entry)
	}
	s.values[key] = entry{value: clone(value), expires: s.expiry(ttl)}
	s.maybeSweep()
}

// maybeSweep drops every expired value, list and lock once the writes since the
// last sweep reach the number of keys that sweep kept, so a key that is
// never read again does not stay in memory, at an amortised constant cost
// per write. s.mu must be held.
func (s *Store) maybeSweep() {
	s.writes++
	if s.writes < max(sweepMin, s.kept) {
		return
	}
	s.writes = 0
	now := s.now()
	for k, e := range s.values {
		if !e.expires.IsZero() && !e.expires.After(now) {
			delete(s.values, k)
		}
	}
	for k, l := range s.lists {
		if !l.expires.IsZero() && !l.expires.After(now) {
			delete(s.lists, k)
		}
	}
	for id, l := range s.locks {
		if !l.ExpiresAt.After(now) {
			delete(s.locks, id)
		}
	}
	s.kept = len(s.values) + len(s.lists) + len(s.locks)
}

// expiry returns when a value stored now with ttl expires: never, the zero
// time, when ttl is zero.
func (s *Store) expiry(ttl time.Duration) time.Time {
	if ttl == 0 {
		return time.Time{}
	}
	return s.now().Add(ttl)
}

// sweepMin is the fewest writes between two sweeps.
const sweepMin = 64

func (s *Store) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func clone(v json.RawMessage) json.RawMessage { return append(json.RawMessage(nil), v...) }

func newToken() string { return "mem_" + rand.Text() }
