package chat

import (
	"context"
	"encoding/json"
	"time"
)

// storeTimeout is how long one call to the state store may take.
const storeTimeout = 5 * time.Second

// limitedStore is a StateStore whose calls fail when they take too long. A
// connection that goes silent can hang for many minutes, and a thread's messages
// would wait behind the call, past their time to live, without anybody hearing
// of it. A call that fails is reported, and made again where it matters.
//
// It is no QueueRestorer, even when the store is.
type limitedStore struct{ store StateStore }

func (s limitedStore) Subscribe(ctx context.Context, threadID string) error {
	ctx, cancel := context.WithTimeout(ctx, storeTimeout)
	defer cancel()
	return s.store.Subscribe(ctx, threadID)
}

func (s limitedStore) Unsubscribe(ctx context.Context, threadID string) error {
	ctx, cancel := context.WithTimeout(ctx, storeTimeout)
	defer cancel()
	return s.store.Unsubscribe(ctx, threadID)
}

func (s limitedStore) IsSubscribed(ctx context.Context, threadID string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, storeTimeout)
	defer cancel()
	return s.store.IsSubscribed(ctx, threadID)
}

func (s limitedStore) AcquireLock(ctx context.Context, id string, ttl time.Duration) (*Lock, error) {
	ctx, cancel := context.WithTimeout(ctx, storeTimeout)
	defer cancel()
	return s.store.AcquireLock(ctx, id, ttl)
}

func (s limitedStore) ExtendLock(ctx context.Context, lock *Lock, ttl time.Duration) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, storeTimeout)
	defer cancel()
	return s.store.ExtendLock(ctx, lock, ttl)
}

func (s limitedStore) ReleaseLock(ctx context.Context, lock *Lock) error {
	ctx, cancel := context.WithTimeout(ctx, storeTimeout)
	defer cancel()
	return s.store.ReleaseLock(ctx, lock)
}

func (s limitedStore) ForceReleaseLock(ctx context.Context, id string) error {
	ctx, cancel := context.WithTimeout(ctx, storeTimeout)
	defer cancel()
	return s.store.ForceReleaseLock(ctx, id)
}

func (s limitedStore) Get(ctx context.Context, key string) (json.RawMessage, error) {
	ctx, cancel := context.WithTimeout(ctx, storeTimeout)
	defer cancel()
	return s.store.Get(ctx, key)
}

func (s limitedStore) Set(ctx context.Context, key string, value json.RawMessage, ttl time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, storeTimeout)
	defer cancel()
	return s.store.Set(ctx, key, value, ttl)
}

func (s limitedStore) SetIfNotExists(ctx context.Context, key string, value json.RawMessage, ttl time.Duration) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, storeTimeout)
	defer cancel()
	return s.store.SetIfNotExists(ctx, key, value, ttl)
}

func (s limitedStore) SetMax(ctx context.Context, key string, value float64, ttl time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, storeTimeout)
	defer cancel()
	return s.store.SetMax(ctx, key, value, ttl)
}

func (s limitedStore) Delete(ctx context.Context, key string) error {
	ctx, cancel := context.WithTimeout(ctx, storeTimeout)
	defer cancel()
	return s.store.Delete(ctx, key)
}

func (s limitedStore) AppendToList(ctx context.Context, key string, value json.RawMessage, maxLength int, ttl time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, storeTimeout)
	defer cancel()
	return s.store.AppendToList(ctx, key, value, maxLength, ttl)
}

func (s limitedStore) List(ctx context.Context, key string) ([]json.RawMessage, error) {
	ctx, cancel := context.WithTimeout(ctx, storeTimeout)
	defer cancel()
	return s.store.List(ctx, key)
}

func (s limitedStore) Enqueue(ctx context.Context, id string, entry QueueEntry, maxSize int) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, storeTimeout)
	defer cancel()
	return s.store.Enqueue(ctx, id, entry, maxSize)
}

func (s limitedStore) Dequeue(ctx context.Context, id string) (*QueueEntry, error) {
	ctx, cancel := context.WithTimeout(ctx, storeTimeout)
	defer cancel()
	return s.store.Dequeue(ctx, id)
}

func (s limitedStore) QueueDepth(ctx context.Context, id string) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, storeTimeout)
	defer cancel()
	return s.store.QueueDepth(ctx, id)
}
