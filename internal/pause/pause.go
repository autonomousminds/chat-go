// Package pause waits for a time that a context can cut short.
package pause

import (
	"context"
	"time"
)

// For returns after d. When ctx is done first, or is done already, it returns
// ctx's error.
func For(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
