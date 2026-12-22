// Package once records in a state store that something happened, for work that
// must be done once however often a platform reports it.
package once

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"time"

	"github.com/autonomousminds/chat-go/internal/pause"
)

// Store is the part of a chat.ValueStore that Record needs.
type Store interface {
	Get(ctx context.Context, key string) (json.RawMessage, error)
	SetIfNotExists(ctx context.Context, key string, value json.RawMessage, ttl time.Duration) (bool, error)
}

// Record writes key, which expires after ttl, and reports whether it was absent.
// Not every platform reports a thing again that could not be recorded, so a try
// that fails is made again, twice, unless ctx is done. Record tells retrying of
// each error that it does not return.
//
// A write can fail after the store has made it, when the connection drops or
// the store answers too late. What key stands for would then count as done on
// the next try, so Record looks whether the key is its own. It does so for a
// duplicate too: the store's client may have tried again by itself, and found
// the key it had just written.
func Record(ctx context.Context, s Store, key string, ttl time.Duration, retrying func(err error)) (bool, error) {
	own, err := json.Marshal(rand.Text())
	if err != nil {
		return false, err
	}
	for _, d := range []time.Duration{200 * time.Millisecond, time.Second} {
		first, err := record(ctx, s, key, own, ttl)
		if err == nil || ctx.Err() != nil {
			return first, err
		}
		retrying(fmt.Errorf("trying to record %s again: %w", key, err))
		if pause.For(ctx, d) != nil {
			return false, err
		}
	}
	return record(ctx, s, key, own, ttl)
}

// record is one try of Record, with own as the value. It fails when it cannot
// tell whose the key is, as an earlier try may have written it.
func record(ctx context.Context, s Store, key string, own json.RawMessage, ttl time.Duration) (bool, error) {
	first, err := s.SetIfNotExists(ctx, key, own, ttl)
	if first && err == nil {
		return true, nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), ConfirmTimeout)
	defer cancel()
	written, readErr := s.Get(ctx, key)
	if readErr == nil && bytes.Equal(written, own) {
		return true, nil
	}
	return false, cmp.Or(err, readErr)
}

// ConfirmTimeout is how long Record looks for what it wrote, after each try.
const ConfirmTimeout = 5 * time.Second
