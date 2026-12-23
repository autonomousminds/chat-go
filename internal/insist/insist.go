// Package insist makes calls to a state store or a platform again when they fail,
// for work that nobody starts again.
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

// Persist calls op, and while it fails with an error that again accepts, calls
// it up to three times more, after one, two and four seconds. It is for a call
// without which the reader would lose the rest of a reply. The platform may
// have done its part of a call that failed, so op must be one that is better
// done twice than not at all. sleep is pause.For, but for tests.
func Persist(ctx context.Context, sleep func(context.Context, time.Duration) error, again func(error) bool, op func() error) error {
	err := op()
	for wait := time.Second; wait <= 4*time.Second && err != nil && again(err) && ctx.Err() == nil; wait *= 2 {
		if sleep(ctx, wait) != nil {
			return err
		}
		err = op()
	}
	return err
}
