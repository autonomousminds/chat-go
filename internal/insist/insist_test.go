package insist

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/autonomousminds/chat-go/internal/pause"
)

func TestOn(t *testing.T) {
	down := errors.New("down")
	tests := []struct {
		name            string
		failures        int
		cancelled       bool
		calls, reported int
		took            time.Duration
		err             error
	}{
		{name: "works", calls: 1},
		{name: "fails once", failures: 1, calls: 2, reported: 1, took: 200 * time.Millisecond},
		{name: "fails twice", failures: 2, calls: 3, reported: 2, took: 1200 * time.Millisecond},
		{name: "keeps failing", failures: 9, calls: 3, reported: 2, took: 1200 * time.Millisecond, err: down},
		{name: "context is done", failures: 9, cancelled: true, calls: 1, err: down},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if tt.cancelled {
					cancel()
				}
				calls, reported, start := 0, 0, time.Now()
				v, err := On(ctx, func(error) { reported++ }, func() (int, error) {
					if calls++; calls <= tt.failures {
						return 0, down
					}
					return 7, nil
				})
				if !errors.Is(err, tt.err) || err == nil && v != 7 {
					t.Errorf("On = %d, %v; want error %v", v, err, tt.err)
				}
				if took := time.Since(start); calls != tt.calls || reported != tt.reported || took != tt.took {
					t.Errorf("%d calls, %d errors reported in %v; want %d, %d in %v", calls, reported, took, tt.calls, tt.reported, tt.took)
				}
			})
		})
	}
}

func TestPersist(t *testing.T) {
	down, refused := errors.New("down"), errors.New("refused")
	tests := []struct {
		name    string
		results []error // of each call; the last one repeats
		calls   int
		took    time.Duration
		want    error
	}{
		{"success is not repeated", []error{nil}, 1, 0, nil},
		{"a refusal is not repeated", []error{refused}, 1, 0, refused},
		{"a short outage is outlasted", []error{down, down, nil}, 3, 3 * time.Second, nil},
		{"gives up in the end", []error{down}, 4, 7 * time.Second, down},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				calls, started := 0, time.Now()
				err := Persist(t.Context(), pause.For, func(err error) bool { return errors.Is(err, down) }, func() error {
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

func TestPersistStopsWithItsContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 1500*time.Millisecond)
		defer cancel()
		calls, down := 0, errors.New("down")
		err := Persist(ctx, pause.For, func(error) bool { return true }, func() error { calls++; return down })
		if !errors.Is(err, down) || calls != 2 {
			t.Errorf("%d calls, error %v; want 2 and the error of op", calls, err)
		}
	})
}
