package memory

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"
)

func TestExpiredKeysAreSweptWithoutBeingRead(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(0, 0)
	s := &Store{Now: func() time.Time { return now }}
	for i := range 1000 {
		if err := s.Set(ctx, fmt.Sprint("dedupe:", i), json.RawMessage(`true`), time.Minute); err != nil {
			t.Fatal(err)
		}
		if err := s.AppendToList(ctx, fmt.Sprint("list:", i), json.RawMessage(`1`), 10, time.Minute); err != nil {
			t.Fatal(err)
		}
	}
	now = now.Add(time.Hour)
	// A sweep is due once the writes reach the number of keys held.
	for i := range 2100 {
		if err := s.Set(ctx, fmt.Sprint("fresh:", i), json.RawMessage(`true`), time.Minute); err != nil {
			t.Fatal(err)
		}
	}
	if n := len(s.values) + len(s.lists); n > 2100 {
		t.Errorf("store holds %d keys; want only the 2100 live ones", n)
	}
	for k := range s.values {
		if k[:5] != "fresh" {
			t.Fatalf("expired key %q was kept", k)
		}
	}
}
