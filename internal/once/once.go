// Package once records in a state store that something happened, for work that
// must be done once however often a platform reports it.
package once

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"time"
)

// Store is the part of a chat.ValueStore that Record needs.
type Store interface {
	Get(ctx context.Context, key string) (json.RawMessage, error)
	SetIfNotExists(ctx context.Context, key string, value json.RawMessage, ttl time.Duration) (bool, error)
}

// Record writes key, which expires after ttl, and reports whether it was absent.
//
// A write can fail after the store has made it, when the connection drops or
// the store answers too late. What key stands for would then count as done on
// the platform's next try, so Record looks whether the key is its own. It does
// so for a duplicate too: the store's client may have tried again by itself,
// and found the key it had just written.
func Record(ctx context.Context, s Store, key string, ttl time.Duration) (bool, error) {
	own, err := json.Marshal(rand.Text())
	if err != nil {
		return false, err
	}
	first, err := s.SetIfNotExists(ctx, key, own, ttl)
	if first && err == nil {
		return true, nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), ConfirmTimeout)
	defer cancel()
	if written, rerr := s.Get(ctx, key); rerr == nil && bytes.Equal(written, own) {
		return true, nil
	}
	return false, err
}

// ConfirmTimeout is how long Record looks for what it wrote.
const ConfirmTimeout = 5 * time.Second
