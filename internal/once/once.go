// Package once records in a state store that something happened, for work that
// must be done once however often a platform reports it.
package once

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"time"

	"github.com/autonomousminds/chat-go/internal/pause"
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
	if written, rerr := get(ctx, s, key); rerr == nil && bytes.Equal(written, own) {
		return true, nil
	}
	return false, err
}

// get reads key. What kept a write from being answered may last a moment, so it
// tries a read that fails again, twice.
func get(ctx context.Context, s Store, key string) (json.RawMessage, error) {
	for _, d := range []time.Duration{200 * time.Millisecond, time.Second} {
		value, err := s.Get(ctx, key)
		if err == nil || pause.For(ctx, d) != nil {
			return value, err
		}
	}
	return s.Get(ctx, key)
}

// ConfirmTimeout is how long Record looks for what it wrote.
const ConfirmTimeout = 5 * time.Second
