package insist

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"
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
