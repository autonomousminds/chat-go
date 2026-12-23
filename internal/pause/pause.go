// Package pause waits for a time that a context can cut short, and puts off the
// end of a context.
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

// Finish makes call, a call to a platform, and lets it take up to a second more
// once ctx is done. The platform is likely to do its part of a call that is cut
// off, but its answer is lost, and whoever writes the rest of a reply would then
// write that part twice. A ctx that is done already makes no call.
func Finish(ctx context.Context, call func(ctx context.Context) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	ctx, stop := Linger(ctx, time.Second)
	defer stop()
	return call(ctx)
}

// Linger returns a copy of ctx that ends d after ctx does, for work that should
// not be cut off half-way. The caller calls stop when the work is done.
func Linger(ctx context.Context, d time.Duration) (_ context.Context, stop context.CancelFunc) {
	lingering, cancel := context.WithCancelCause(context.WithoutCancel(ctx))
	unhook := context.AfterFunc(ctx, func() {
		_ = For(lingering, d) // over early when the work is done
		cancel(context.Cause(ctx))
	})
	return lingering, func() {
		unhook()
		cancel(context.Canceled)
	}
}
