package chat

import (
	"context"
	"encoding/json"
	"time"
)

// A StateStore holds the state a Chat shares between handlers and between
// instances of a bot: thread subscriptions, handler locks, message queues,
// deduplication keys, thread state and cached history.
//
// Values are opaque JSON documents; a store keeps them byte for byte.
// Implementations are in the state subpackages: state/memory for tests and
// single-process bots, state/redis and state/pg for production. Their key
// layout matches the TypeScript SDK's, so a Go and a TypeScript bot can share
// one store.
//
// StateStore methods must be safe for concurrent use and return when their
// context is done: a Chat gives each call five seconds. Code that needs only
// some of them, such as an adapter that keeps tokens, takes the smaller
// interface.
type StateStore interface {
	SubscriptionStore
	LockStore
	ValueStore
	ListStore
	QueueStore
}

// A SubscriptionStore remembers the threads a bot follows.
type SubscriptionStore interface {
	// Subscribe marks the thread as subscribed.
	Subscribe(ctx context.Context, threadID string) error
	// Unsubscribe removes the thread's subscription.
	Unsubscribe(ctx context.Context, threadID string) error
	// IsSubscribed reports whether the thread is subscribed.
	IsSubscribed(ctx context.Context, threadID string) (bool, error)
}

// A LockStore holds locks that expire.
type LockStore interface {
	// AcquireLock takes the lock on id for ttl. It returns nil and no error
	// when another holder has it.
	AcquireLock(ctx context.Context, id string, ttl time.Duration) (*Lock, error)
	// ExtendLock pushes the lock's expiry to ttl from now. It reports false
	// when the lock was lost.
	ExtendLock(ctx context.Context, lock *Lock, ttl time.Duration) (bool, error)
	// ReleaseLock releases the lock if lock still holds it.
	ReleaseLock(ctx context.Context, lock *Lock) error
	// ForceReleaseLock releases the lock on id whoever holds it.
	ForceReleaseLock(ctx context.Context, id string) error
}

// A ValueStore keeps values by key.
type ValueStore interface {
	// Get returns the value at key, or nil when there is none.
	Get(ctx context.Context, key string) (json.RawMessage, error)
	// Set stores value at key. A ttl of zero keeps it until deleted; one that
	// is negative or below the store's resolution expires at once. The same
	// holds for every method with a ttl, except that a lock always expires.
	Set(ctx context.Context, key string, value json.RawMessage, ttl time.Duration) error
	// SetIfNotExists stores value at key unless key holds a value, and
	// reports whether it stored it.
	SetIfNotExists(ctx context.Context, key string, value json.RawMessage, ttl time.Duration) (bool, error)
	// SetMax stores value at key unless key holds a number at least as
	// large.
	SetMax(ctx context.Context, key string, value float64, ttl time.Duration) error
	// Delete removes key.
	Delete(ctx context.Context, key string) error
}

// A ListStore keeps lists of values by key.
type ListStore interface {
	// AppendToList appends value to the list at key, keeping at most
	// maxLength newest entries (zero for no limit) and resetting the list's
	// expiry to ttl (zero for none).
	AppendToList(ctx context.Context, key string, value json.RawMessage, maxLength int, ttl time.Duration) error
	// List returns the list at key, oldest first.
	List(ctx context.Context, key string) ([]json.RawMessage, error)
}

// A QueueStore keeps the messages that wait for a handler.
type QueueStore interface {
	// Enqueue appends entry to the queue for id, dropping the oldest entries
	// beyond maxSize, and returns the queue's new depth. A Chat calls it again
	// with the same entry when it failed. A store that can tell that it had
	// appended the entry then, even if it has been dequeued since, does not
	// append it again.
	Enqueue(ctx context.Context, id string, entry QueueEntry, maxSize int) (int, error)
	// Dequeue removes and returns the oldest entry of the queue for id, or
	// nil when the queue is empty.
	Dequeue(ctx context.Context, id string) (*QueueEntry, error)
	// QueueDepth returns the number of entries in the queue for id.
	QueueDepth(ctx context.Context, id string) (int, error)
}

// A QueueRestorer is a StateStore that can put messages back at the front of a
// queue. A Chat uses it when Shutdown gives up on messages it had already taken
// from a queue; with a store that is not a QueueRestorer they go to the end.
type QueueRestorer interface {
	// RestoreQueue puts entries before those in the queue for id, in the
	// order given and in one step. It drops none, whatever limit Enqueue was
	// given before.
	RestoreQueue(ctx context.Context, id string, entries []QueueEntry) error
}

// A Lock is a held handler lock.
type Lock struct {
	// ID is what is locked: a thread or channel ID.
	ID string
	// Token identifies this holder; only it can release or extend the lock.
	Token     string
	ExpiresAt time.Time
}

// A QueueEntry is a message waiting for a thread's handler to finish.
type QueueEntry struct {
	Message *Message
	// EnqueuedAt is the Unix epoch for a message that was put back.
	EnqueuedAt time.Time
	ExpiresAt  time.Time
}

// MarshalJSON encodes e as the TypeScript SDK's QueueEntry, with times in
// Unix milliseconds.
func (e QueueEntry) MarshalJSON() ([]byte, error) {
	return json.Marshal(queueEntryJSON{e.Message, e.EnqueuedAt.UnixMilli(), e.ExpiresAt.UnixMilli()})
}

// UnmarshalJSON decodes the TypeScript SDK's QueueEntry.
func (e *QueueEntry) UnmarshalJSON(data []byte) error {
	var j queueEntryJSON
	if err := json.Unmarshal(data, &j); err != nil {
		return err
	}
	*e = QueueEntry{j.Message, time.UnixMilli(j.EnqueuedAt), time.UnixMilli(j.ExpiresAt)}
	return nil
}

type queueEntryJSON struct {
	Message    *Message `json:"message"`
	EnqueuedAt int64    `json:"enqueuedAt"`
	ExpiresAt  int64    `json:"expiresAt"`
}
