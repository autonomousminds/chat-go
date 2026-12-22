// Package retry repeats platform calls that were refused because of a rate
// limit.
package retry

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"net/http"
	"strconv"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/internal/oneshot"
)

const (
	// maxAttempts is how often a call is made in all.
	maxAttempts = 6
	// maxWait bounds the time one call spends waiting. A handler holds its
	// thread for as long, so a longer wait is the caller's to decide.
	maxWait = 2 * time.Minute
	// firstBackoff is the first wait when the platform names none. It
	// doubles from there.
	firstBackoff = time.Second
)

// Do calls op. While op returns a *chat.RateLimitError, Do waits as long as
// the platform asked and calls it again. A refused call had no effect, so
// repeating it is safe for any operation; op must build its request anew
// each time.
//
// Do returns the rate limit error when the wait would be too long, would
// outlast ctx's deadline, or when ctx is done or marked by package oneshot.
func Do(ctx context.Context, op func(ctx context.Context) error) error {
	var waited time.Duration
	backoff := firstBackoff
	for attempt := 1; ; attempt++ {
		err := op(ctx)
		limited, ok := errors.AsType[*chat.RateLimitError](err)
		if !ok || attempt == maxAttempts || oneshot.Is(ctx) {
			return err
		}
		wait := limited.RetryAfter
		if wait <= 0 {
			wait = backoff
			backoff *= 2
		}
		// Callers that were refused together should not come back together.
		wait += rand.N(wait/10 + 1)
		if waited += wait; waited > maxWait {
			return err
		}
		if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < wait {
			return err
		}
		timer := time.NewTimer(wait)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return fmt.Errorf("%w; stopped waiting: %w", err, context.Cause(ctx))
		}
	}
}

// After returns how long a Retry-After header asks to wait from now on: a
// number of seconds or an HTTP date. It is 0 when the header says neither.
func After(header string, now time.Time) time.Duration {
	if s, err := strconv.ParseFloat(header, 64); err == nil && s >= 0 && s < maxSeconds {
		return time.Duration(s * float64(time.Second))
	}
	if t, err := http.ParseTime(header); err == nil {
		return max(t.Sub(now), 0)
	}
	return 0
}

// maxSeconds is about what a time.Duration can hold.
const maxSeconds = float64(math.MaxInt64 / int64(time.Second))
