// Package lease runs work that only one instance of a bot may do at a time,
// such as reading a mailbox's changes, under a lock that is renewed while the
// work lasts.
package lease

import (
	"context"
	"errors"
	"fmt"
	"time"

	chat "github.com/autonomousminds/chat-go"
)

const (
	// TTL is how long the lock outlives an instance that dies.
	TTL = time.Minute
	// renewEvery is how often the lock is renewed.
	renewEvery = 15 * time.Second
)

// A Lease is a lock on ID and the errors it is reported with.
type Lease struct {
	Store chat.LockStore
	ID    string
	// ErrHeld is returned when somebody else holds the lock.
	ErrHeld error
	// ErrLost is wrapped by the error of work whose lock could not be renewed.
	ErrLost error
}

// Run runs work while it holds the lock. If a renewal fails, work's context is
// canceled and the error wraps ErrLost.
func (l Lease) Run(ctx context.Context, work func(ctx context.Context) error) (err error) {
	lock, err := l.Store.AcquireLock(ctx, l.ID, TTL)
	if err != nil {
		return err
	}
	if lock == nil {
		return l.ErrHeld
	}
	runCtx, cancel := context.WithCancelCause(ctx)
	done := make(chan struct{})
	// Deferred so that a panic does not leave the lock renewed forever.
	defer func() {
		cancel(nil)
		<-done
		if cause := context.Cause(runCtx); err != nil && errors.Is(cause, l.ErrLost) && !errors.Is(err, l.ErrLost) {
			err = fmt.Errorf("%w: %w", cause, err)
		}
		// Release even when ctx is done, so the next run need not wait out
		// the lock.
		if rerr := l.Store.ReleaseLock(context.WithoutCancel(ctx), lock); err == nil {
			err = rerr
		}
	}()
	go func() {
		defer close(done)
		l.renew(runCtx, lock, cancel)
	}()
	return work(runCtx)
}

// Check returns the reason work must stop: its lock was lost or its context
// ended.
func Check(ctx context.Context) error {
	if ctx.Err() == nil {
		return nil
	}
	return context.Cause(ctx)
}

// renew extends lock until ctx is done, and cancels it with lost if it can't.
func (l Lease) renew(ctx context.Context, lock *chat.Lock, lost context.CancelCauseFunc) {
	t := time.NewTicker(renewEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			// A store that does not answer must not hide that the lock has
			// lapsed.
			extendCtx, stop := context.WithTimeout(ctx, renewEvery)
			ok, err := l.Store.ExtendLock(extendCtx, lock, TTL)
			stop()
			if err != nil || !ok {
				lost(errors.Join(l.ErrLost, err))
				return
			}
		}
	}
}
