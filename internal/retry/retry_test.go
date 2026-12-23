package retry

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/internal/oneshot"
	"github.com/autonomousminds/chat-go/internal/pause"
)

func TestDo(t *testing.T) {
	refused := errors.New("refused")
	limited := func(after time.Duration) error { return &chat.RateLimitError{RetryAfter: after} }
	tests := []struct {
		name    string
		ctx     func(context.Context) (context.Context, context.CancelFunc)
		results []error // of each call; the last one repeats
		calls   int
		atLeast time.Duration
		atMost  time.Duration
		want    error
	}{
		{name: "success is not repeated", results: []error{nil}, calls: 1},
		{name: "other errors are not repeated", results: []error{refused}, calls: 1, want: refused},
		{name: "waits as long as asked", results: []error{limited(7 * time.Second), nil}, calls: 2, atLeast: 7 * time.Second, atMost: 8 * time.Second},
		{name: "backs off when no wait is named", results: []error{limited(0), limited(0), limited(0), nil}, calls: 4, atLeast: 7 * time.Second, atMost: 8 * time.Second},
		{name: "gives up in the end", results: []error{limited(time.Second)}, calls: maxAttempts, atLeast: 5 * time.Second, atMost: 6 * time.Second, want: chat.ErrRateLimited},
		{name: "does not start a wait that is too long", results: []error{limited(time.Hour)}, calls: 1, want: chat.ErrRateLimited},
		{name: "does not wait past the deadline", results: []error{limited(time.Minute)}, calls: 1, want: chat.ErrRateLimited,
			ctx: func(ctx context.Context) (context.Context, context.CancelFunc) {
				return context.WithTimeout(ctx, 10*time.Second)
			}},
		{name: "stops waiting when cancelled", results: []error{limited(time.Minute)}, calls: 1, atLeast: 3 * time.Second, atMost: 3 * time.Second, want: context.Canceled,
			ctx: func(ctx context.Context) (context.Context, context.CancelFunc) {
				ctx, cancel := context.WithCancel(ctx)
				time.AfterFunc(3*time.Second, cancel)
				return ctx, cancel
			}},
		{name: "calls marked oneshot are made once", results: []error{limited(time.Second)}, calls: 1, want: chat.ErrRateLimited,
			ctx: func(ctx context.Context) (context.Context, context.CancelFunc) {
				return oneshot.Context(ctx), func() {}
			}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()
				if tt.ctx != nil {
					var cancel context.CancelFunc
					ctx, cancel = tt.ctx(ctx)
					defer cancel()
				}
				calls, started := 0, time.Now()
				err := Do(ctx, func(context.Context) error {
					calls++
					return tt.results[min(calls, len(tt.results))-1]
				})
				if !errors.Is(err, tt.want) {
					t.Errorf("error = %v, want %v", err, tt.want)
				}
				if calls != tt.calls {
					t.Errorf("made %d calls, want %d", calls, tt.calls)
				}
				if took := time.Since(started); took < tt.atLeast || took > tt.atMost {
					t.Errorf("took %v, want between %v and %v", took, tt.atLeast, tt.atMost)
				}
			})
		})
	}
}

func TestPersist(t *testing.T) {
	down := &chat.PlatformError{StatusCode: 502}
	refused := &chat.PlatformError{StatusCode: 403}
	limited := &chat.RateLimitError{}
	tests := []struct {
		name    string
		results []error // of each call; the last one repeats
		calls   int
		took    time.Duration
		want    error
	}{
		{"success is not repeated", []error{nil}, 1, 0, nil},
		{"a refusal is not repeated", []error{refused}, 1, 0, refused},
		{"a rate limit is left to Do", []error{limited}, 1, 0, limited},
		{"a short outage is outlasted", []error{down, down, nil}, 3, 3 * time.Second, nil},
		{"no answer counts as one", []error{&chat.PlatformError{Err: errors.New("connection reset")}, nil}, 2, time.Second, nil},
		{"gives up in the end", []error{down}, 4, 7 * time.Second, down},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				calls, started := 0, time.Now()
				err := Persist(t.Context(), pause.For, InPassing, func() error {
					calls++
					return tt.results[min(calls, len(tt.results))-1]
				})
				if !errors.Is(err, tt.want) {
					t.Errorf("error = %v, want %v", err, tt.want)
				}
				if took := time.Since(started); calls != tt.calls || took != tt.took {
					t.Errorf("%d calls in %v, want %d in %v", calls, took, tt.calls, tt.took)
				}
			})
		})
	}
}

func TestToken(t *testing.T) {
	failure := func(status int) error { return &chat.PlatformError{StatusCode: status} }
	tests := []struct {
		name  string
		err   error // of the first call
		once  bool  // the context's calls are not worth repeating
		calls int
	}{
		{"no answer", failure(0), false, 2},
		{"an outage", failure(503), false, 2},
		{"too many requests", failure(429), false, 2},
		{"too many requests, already waited for", &chat.RateLimitError{Err: failure(429)}, false, 1},
		{"wrong credentials", failure(401), false, 1},
		{"not worth repeating", failure(503), true, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, calls := t.Context(), 0
				if tt.once {
					ctx = oneshot.Context(ctx)
				}
				token, err := Token(ctx, func(context.Context) (string, error) {
					if calls++; calls == 1 {
						return "", tt.err
					}
					return "token", nil
				})
				if calls != tt.calls {
					t.Errorf("%d calls, want %d", calls, tt.calls)
				}
				if repeated := tt.calls > 1; (err == nil) != repeated || (token == "token") != repeated {
					t.Errorf("token %q, error %v", token, err)
				}
			})
		})
	}
}

func TestPersistStopsWithItsContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 1500*time.Millisecond)
		defer cancel()
		calls, down := 0, &chat.PlatformError{StatusCode: 503}
		err := Persist(ctx, pause.For, InPassing, func() error { calls++; return down })
		if !errors.Is(err, down) || calls != 2 {
			t.Errorf("%d calls, error %v; want 2 and the platform's error", calls, err)
		}
	})
}

func TestAfter(t *testing.T) {
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	tests := []struct {
		header string
		want   time.Duration
	}{
		{"3", 3 * time.Second},
		{"0.5", 500 * time.Millisecond},
		{"Tue, 22 Dec 2026 10:01:00 GMT", time.Minute},
		{"Tue, 22 Dec 2026 09:00:00 GMT", 0},
		{"", 0},
		{"-1", 0},
		{"soon", 0},
		{"1e300", 0},
		{"NaN", 0},
	}
	for _, tt := range tests {
		if got := After(tt.header, now); got != tt.want {
			t.Errorf("After(%q) = %v, want %v", tt.header, got, tt.want)
		}
	}
}
