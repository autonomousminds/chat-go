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
	return RecordValue(ctx, s, key, own, ttl, retrying)
}

// RecordValue is Record for a key with a value that is of use to others. No
// other call may write the same value, or both would count as the first.
func RecordValue(ctx context.Context, s Store, key string, own json.RawMessage, ttl time.Duration, retrying func(err error)) (bool, error) {
	for _, d := range []time.Duration{200 * time.Millisecond, time.Second} {
		first, err := s.SetIfNotExists(ctx, key, own, ttl)
		if first && err == nil {
			return true, nil
		}
		if ctx.Err() != nil {
			return confirm(ctx, s, key, own, err)
		}
		// When the read fails nobody can tell whose the key is, as an earlier
		// try may have written it.
		written, readErr := look(ctx, s, key)
		if readErr == nil && bytes.Equal(written, own) {
			return true, nil
		}
		if err = cmp.Or(err, readErr); err == nil {
			return false, nil
		}
		retrying(fmt.Errorf("trying to record %s again: %w", key, err))
		if pause.For(ctx, d) != nil {
			return confirm(ctx, s, key, own, err)
		}
	}
	first, err := s.SetIfNotExists(ctx, key, own, ttl)
	if first && err == nil {
		return true, nil
	}
	return confirm(ctx, s, key, own, err)
}

// confirm looks whether key is own when there is no try left, although ctx may
// be done. What failed the write, with err, may last a moment longer, so confirm
// looks up to three times. If key is not own, it returns err, or the error of
// the last look.
func confirm(ctx context.Context, s Store, key string, own json.RawMessage, err error) (bool, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), ConfirmTimeout)
	defer cancel()
	written, readErr := s.Get(ctx, key)
	for _, d := range []time.Duration{200 * time.Millisecond, time.Second} {
		if readErr == nil || pause.For(ctx, d) != nil {
			break
		}
		written, readErr = s.Get(ctx, key)
	}
	if readErr == nil && bytes.Equal(written, own) {
		return true, nil
	}
	return false, cmp.Or(err, readErr)
}

// look reads key, for no longer than ConfirmTimeout: a read that hangs must not
// take the time for the next try.
func look(ctx context.Context, s Store, key string) (json.RawMessage, error) {
	ctx, cancel := context.WithTimeout(ctx, ConfirmTimeout)
	defer cancel()
	return s.Get(ctx, key)
}

// ConfirmTimeout is how long Record looks for what it wrote after a try, and
// again once ctx is done or it has no try left.
const ConfirmTimeout = 5 * time.Second
