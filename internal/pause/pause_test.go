package pause

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"
)

func TestFor(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		if err := For(t.Context(), time.Minute); err != nil || time.Since(start) != time.Minute {
			t.Errorf("For = %v after %v", err, time.Since(start))
		}
		if err := For(t.Context(), -time.Second); err != nil {
			t.Errorf("no wait: %v", err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		for _, d := range []time.Duration{time.Minute, 0} { // cut short, then over before it starts
			if err := For(ctx, d); !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("For(%v) = %v", d, err)
			}
		}
	})
}

func TestFinish(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		// The answer is on its way when ctx ends.
		err := Finish(ctx, func(ctx context.Context) error {
			cancel()
			return For(ctx, 900*time.Millisecond)
		})
		if err != nil {
			t.Errorf("a call that was nearly done: %v", err)
		}
		if err := Finish(ctx, func(context.Context) error { t.Error("called"); return nil }); !errors.Is(err, context.Canceled) {
			t.Errorf("a context that is done: %v", err)
		}
		ctx, cancel = context.WithCancel(t.Context())
		start := time.Now()
		err = Finish(ctx, func(ctx context.Context) error {
			cancel()
			return For(ctx, time.Hour)
		})
		if took := time.Since(start); !errors.Is(err, context.Canceled) || took != time.Second {
			t.Errorf("a call that hangs: %v after %v", err, took)
		}
	})
}

func TestLinger(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeoutCause(t.Context(), time.Minute, errors.New("shutdown"))
		defer cancel()
		start := time.Now()
		lingering, stop := Linger(ctx, time.Second)
		// Whoever has to wait for longer than that gives up at once.
		if end, ok := lingering.Deadline(); !ok || end.Sub(start) != time.Minute+time.Second {
			t.Errorf("deadline %v, %v", end, ok)
		}
		<-lingering.Done()
		if d := time.Since(start); d != time.Minute+time.Second {
			t.Errorf("ended after %v", d)
		}
		if err := context.Cause(lingering); err == nil || err.Error() != "shutdown" {
			t.Errorf("cause = %v", err)
		}
		stop()
		lingering, stop = Linger(t.Context(), time.Second)
		if stop(); lingering.Err() == nil {
			t.Error("not over after stop")
		}
	})
}
