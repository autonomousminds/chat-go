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
