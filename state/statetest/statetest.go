// Package statetest checks that a chat.StateStore behaves as the Chat
// expects. Every store in this module runs it, and so should third-party
// stores:
//
//	func TestStore(t *testing.T) {
//		statetest.Run(t, func(t *testing.T) chat.StateStore { return newStore(t) })
//	}
package statetest

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	chat "github.com/autonomousminds/chat-go"
)

// Run runs the conformance tests. newStore must return an empty store for
// each call.
func Run(t *testing.T, newStore func(t *testing.T) chat.StateStore) {
	tests := []struct {
		name string
		fn   func(t *testing.T, s chat.StateStore)
	}{
		{"Subscriptions", testSubscriptions},
		{"LockExcludes", testLockExcludes},
		{"LockExpires", testLockExpires},
		{"LockTokens", testLockTokens},
		{"LockIsMutuallyExclusiveUnderContention", testLockContention},
		{"Values", testValues},
		{"ValueExpiry", testValueExpiry},
		{"SetIfNotExists", testSetIfNotExists},
		{"SetMax", testSetMax},
		{"Lists", testLists},
		{"Queues", testQueues},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) { tt.fn(t, newStore(t)) })
	}
}

func testSubscriptions(t *testing.T, s chat.StateStore) {
	ctx := context.Background()
	must(t, s.Subscribe(ctx, "slack:C1:1"))
	expectBool(t, "subscribed", val(s.IsSubscribed(ctx, "slack:C1:1"))(t), true)
	expectBool(t, "other thread subscribed", val(s.IsSubscribed(ctx, "slack:C1:2"))(t), false)
	must(t, s.Subscribe(ctx, "slack:C1:1")) // idempotent
	must(t, s.Unsubscribe(ctx, "slack:C1:1"))
	expectBool(t, "subscribed after unsubscribe", val(s.IsSubscribed(ctx, "slack:C1:1"))(t), false)
	must(t, s.Unsubscribe(ctx, "slack:C1:1")) // idempotent
}

func testLockExcludes(t *testing.T, s chat.StateStore) {
	ctx := context.Background()
	lock := val(s.AcquireLock(ctx, "t", time.Minute))(t)
	if lock == nil {
		t.Fatal("first AcquireLock returned nil")
	}
	if again := val(s.AcquireLock(ctx, "t", time.Minute))(t); again != nil {
		t.Fatal("second AcquireLock succeeded while the first is held")
	}
	if other := val(s.AcquireLock(ctx, "u", time.Minute))(t); other == nil {
		t.Fatal("lock on another ID was refused")
	}
	must(t, s.ReleaseLock(ctx, lock))
	if again := val(s.AcquireLock(ctx, "t", time.Minute))(t); again == nil {
		t.Fatal("AcquireLock failed after release")
	}
}

func testLockExpires(t *testing.T, s chat.StateStore) {
	ctx := context.Background()
	if val(s.AcquireLock(ctx, "t", 50*time.Millisecond))(t) == nil {
		t.Fatal("AcquireLock returned nil")
	}
	time.Sleep(120 * time.Millisecond)
	if val(s.AcquireLock(ctx, "t", time.Minute))(t) == nil {
		t.Fatal("expired lock was not released")
	}
}

func testLockTokens(t *testing.T, s chat.StateStore) {
	ctx := context.Background()
	first := val(s.AcquireLock(ctx, "t", time.Minute))(t)
	must(t, s.ForceReleaseLock(ctx, "t"))
	second := val(s.AcquireLock(ctx, "t", time.Minute))(t)
	if second == nil {
		t.Fatal("AcquireLock failed after ForceReleaseLock")
	}
	// The first holder lost the lock: it can neither extend nor release it.
	expectBool(t, "stale ExtendLock", val(s.ExtendLock(ctx, first, time.Minute))(t), false)
	must(t, s.ReleaseLock(ctx, first))
	if val(s.AcquireLock(ctx, "t", time.Minute))(t) != nil {
		t.Fatal("stale ReleaseLock released the new holder's lock")
	}
	expectBool(t, "ExtendLock", val(s.ExtendLock(ctx, second, time.Minute))(t), true)
}

func testLockContention(t *testing.T, s chat.StateStore) {
	ctx := context.Background()
	var holders, maxHolders atomic.Int32
	var wg sync.WaitGroup
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 10 {
				lock, err := s.AcquireLock(ctx, "contended", time.Minute)
				if err != nil {
					t.Error(err)
					return
				}
				if lock == nil {
					continue
				}
				n := holders.Add(1)
				for {
					m := maxHolders.Load()
					if n <= m || maxHolders.CompareAndSwap(m, n) {
						break
					}
				}
				time.Sleep(time.Millisecond)
				holders.Add(-1)
				if err := s.ReleaseLock(ctx, lock); err != nil {
					t.Error(err)
				}
			}
		}()
	}
	wg.Wait()
	if m := maxHolders.Load(); m != 1 {
		t.Fatalf("%d goroutines held the lock at once", m)
	}
}

func testValues(t *testing.T, s chat.StateStore) {
	ctx := context.Background()
	if v := val(s.Get(ctx, "missing"))(t); v != nil {
		t.Fatalf("Get of a missing key = %s, want nil", v)
	}
	must(t, s.Set(ctx, "k", json.RawMessage(`{"a":1}`), 0))
	expectJSON(t, val(s.Get(ctx, "k"))(t), `{"a":1}`)
	must(t, s.Set(ctx, "k", json.RawMessage(`"replaced"`), 0))
	expectJSON(t, val(s.Get(ctx, "k"))(t), `"replaced"`)
	must(t, s.Delete(ctx, "k"))
	if v := val(s.Get(ctx, "k"))(t); v != nil {
		t.Fatalf("Get after Delete = %s", v)
	}
}

func testValueExpiry(t *testing.T, s chat.StateStore) {
	ctx := context.Background()
	must(t, s.Set(ctx, "k", json.RawMessage(`1`), 50*time.Millisecond))
	expectJSON(t, val(s.Get(ctx, "k"))(t), `1`)
	time.Sleep(120 * time.Millisecond)
	if v := val(s.Get(ctx, "k"))(t); v != nil {
		t.Fatalf("value outlived its TTL: %s", v)
	}
}

func testSetIfNotExists(t *testing.T, s chat.StateStore) {
	ctx := context.Background()
	expectBool(t, "first SetIfNotExists", val(s.SetIfNotExists(ctx, "dedupe", json.RawMessage(`true`), time.Minute))(t), true)
	expectBool(t, "second SetIfNotExists", val(s.SetIfNotExists(ctx, "dedupe", json.RawMessage(`false`), time.Minute))(t), false)
	expectJSON(t, val(s.Get(ctx, "dedupe"))(t), `true`)
}

func testSetMax(t *testing.T, s chat.StateStore) {
	ctx := context.Background()
	must(t, s.SetMax(ctx, "m", 5, 0))
	must(t, s.SetMax(ctx, "m", 3, 0))
	expectJSON(t, val(s.Get(ctx, "m"))(t), `5`)
	must(t, s.SetMax(ctx, "m", 7.5, 0))
	expectJSON(t, val(s.Get(ctx, "m"))(t), `7.5`)
}

func testLists(t *testing.T, s chat.StateStore) {
	ctx := context.Background()
	if l := val(s.List(ctx, "l"))(t); len(l) != 0 {
		t.Fatalf("List of a missing key = %v", l)
	}
	for i := range 5 {
		must(t, s.AppendToList(ctx, "l", json.RawMessage(fmt.Sprint(i)), 3, time.Minute))
	}
	l := val(s.List(ctx, "l"))(t)
	if got := fmt.Sprint(rawStrings(l)); got != "[2 3 4]" {
		t.Fatalf("List = %s, want the 3 newest, oldest first: [2 3 4]", got)
	}
}

func testQueues(t *testing.T, s chat.StateStore) {
	ctx := context.Background()
	if e := val(s.Dequeue(ctx, "q"))(t); e != nil {
		t.Fatal("Dequeue of an empty queue returned an entry")
	}
	now := time.UnixMilli(time.Now().UnixMilli())
	for i := range 4 {
		depth := val(s.Enqueue(ctx, "q", chat.QueueEntry{
			Message:    &chat.Message{ID: fmt.Sprint(i), ThreadID: "q"},
			EnqueuedAt: now,
			ExpiresAt:  now.Add(time.Minute),
		}, 3))(t)
		if want := min(i+1, 3); depth != want {
			t.Fatalf("Enqueue %d: depth %d, want %d", i, depth, want)
		}
	}
	if d := val(s.QueueDepth(ctx, "q"))(t); d != 3 {
		t.Fatalf("QueueDepth = %d, want 3", d)
	}
	for _, want := range []string{"1", "2", "3"} {
		e := val(s.Dequeue(ctx, "q"))(t)
		if e == nil || e.Message.ID != want {
			t.Fatalf("Dequeue = %+v, want message %s", e, want)
		}
		if !e.ExpiresAt.Equal(now.Add(time.Minute)) {
			t.Fatalf("ExpiresAt = %v, want %v", e.ExpiresAt, now.Add(time.Minute))
		}
	}
	if d := val(s.QueueDepth(ctx, "q"))(t); d != 0 {
		t.Fatalf("QueueDepth after draining = %d", d)
	}
}

// val checks a call's error and returns its value:
//
//	v := val(s.Get(ctx, key))(t)
func val[T any](v T, err error) func(*testing.T) T {
	return func(t *testing.T) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func expectBool(t *testing.T, what string, got, want bool) {
	t.Helper()
	if got != want {
		t.Fatalf("%s = %v, want %v", what, got, want)
	}
}

func expectJSON(t *testing.T, got json.RawMessage, want string) {
	t.Helper()
	if string(got) != want {
		t.Fatalf("value = %s, want %s", got, want)
	}
}

func rawStrings(l []json.RawMessage) []string {
	out := make([]string, len(l))
	for i, v := range l {
		out[i] = string(v)
	}
	return out
}
