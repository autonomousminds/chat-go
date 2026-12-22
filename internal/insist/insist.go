// Package insist makes calls to a state store again when they fail, for work
// that nobody starts again.
package insist

import (
	"context"
	"time"

	"github.com/autonomousminds/chat-go/internal/pause"
)

// On returns what call returns. While call fails and ctx is not done, On makes
// it again, twice within 1.2 seconds, and tells retrying of each error that it
// does not return. The store may have done its part of a call that fails, so
// call must be one that can be repeated.
func On[T any](ctx context.Context, retrying func(err error), call func() (T, error)) (T, error) {
	for _, d := range []time.Duration{200 * time.Millisecond, time.Second} {
		v, err := call()
		if err == nil || ctx.Err() != nil {
			return v, err
		}
		retrying(err)
		if pause.For(ctx, d) != nil {
			return v, err
		}
	}
	return call()
}
