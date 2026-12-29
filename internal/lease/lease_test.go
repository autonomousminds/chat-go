package lease

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/autonomousminds/chat-go/state/memory"
)

var (
	errHeld = errors.New("held")
	errLost = errors.New("lost")
)

func TestLeaseIsRenewedWhileWorkLasts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := Lease{Store: memory.New(), ID: "l", ErrHeld: errHeld, ErrLost: errLost}
		err := l.Run(t.Context(), func(ctx context.Context) error {
			time.Sleep(5 * TTL)
			if err := l.Run(ctx, func(context.Context) error { return nil }); !errors.Is(err, errHeld) {
				t.Errorf("a second run: %v", err)
			}
			return Check(ctx)
		})
		if err != nil {
			t.Error(err)
		}
		if err := l.Run(t.Context(), func(context.Context) error { return nil }); err != nil {
			t.Errorf("after the first ended: %v", err)
		}
	})
}

func TestLostLeaseStopsWork(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := memory.New()
		l := Lease{Store: store, ID: "l", ErrHeld: errHeld, ErrLost: errLost}
		err := l.Run(t.Context(), func(ctx context.Context) error {
			if err := store.ForceReleaseLock(ctx, "l"); err != nil {
				t.Fatal(err)
			}
			<-ctx.Done()
			if err := Check(ctx); !errors.Is(err, errLost) {
				t.Errorf("Check = %v", err)
			}
			return ctx.Err()
		})
		if !errors.Is(err, errLost) || !errors.Is(err, context.Canceled) {
			t.Errorf("err = %v", err)
		}
	})
}
