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
	"math"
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
		{"SetMaxRefusesNonFinite", testSetMaxRefusesNonFinite},
		{"ShortTTLs", testShortTTLs},
		{"Lists", testLists},
		{"ListExpiry", testListExpiry},
		{"ConcurrentAppends", testConcurrentAppends},
		{"Queues", testQueues},
		{"RestoreQueue", testRestoreQueue},
		{"ConcurrentEnqueues", testConcurrentEnqueues},
		{"ConcurrentDequeues", testConcurrentDequeues},
		{"KeepsValues", testKeepsValues},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) { tt.fn(t, newStore(t)) })
	}
}

// Benchmark measures the operations a Chat does most. newStore must return
// an empty store for each call.
func Benchmark(b *testing.B, newStore func(b *testing.B) chat.StateStore) {
	for _, bm := range []struct {
		name string
		fn   func(ctx context.Context, s chat.StateStore, i int) error
	}{
		{"Turn", benchTurn},
		{"Queue", benchQueue},
		{"History", benchHistory},
	} {
		b.Run(bm.name, func(b *testing.B) {
			s := newStore(b)
			b.ReportAllocs()
			for i := 0; b.Loop(); i++ {
				if err := bm.fn(b.Context(), s, i); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
	b.Run("ParallelTurns", func(b *testing.B) {
		s := newStore(b)
		var workers atomic.Int64
		b.SetParallelism(16) // more messages at once than CPUs, as in a busy bot
		b.ReportAllocs()
		b.RunParallel(func(pb *testing.PB) {
			worker := workers.Add(1)
			for i := 0; pb.Next(); i++ {
				if err := turn(b.Context(), s, fmt.Sprint("slack:C1:", worker), i); err != nil {
					b.Error(err)
					return
				}
			}
		})
	})
}

// benchTurn is what handling one message in a quiet thread asks of the store.
func benchTurn(ctx context.Context, s chat.StateStore, i int) error {
	return turn(ctx, s, "slack:C1:1", i)
}

func turn(ctx context.Context, s chat.StateStore, thread string, i int) error {
	if _, err := s.SetIfNotExists(ctx, fmt.Sprint("dedupe:", thread, ":", i), json.RawMessage("true"), time.Minute); err != nil {
		return err
	}
	lock, err := s.AcquireLock(ctx, thread, time.Minute)
	if err != nil {
		return err
	}
	if _, err := s.IsSubscribed(ctx, thread); err != nil {
		return err
	}
	if _, err := s.QueueDepth(ctx, thread); err != nil {
		return err
	}
	return s.ReleaseLock(ctx, lock)
}

// benchQueue puts a message in a busy thread's queue and takes it out.
func benchQueue(ctx context.Context, s chat.StateStore, _ int) error {
	now := time.Now()
	if _, err := s.Enqueue(ctx, "slack:C1:1", chat.QueueEntry{Message: &chat.Message{ID: "1", Text: "hello"}, EnqueuedAt: now, ExpiresAt: now.Add(time.Minute)}, 10); err != nil {
		return err
	}
	_, err := s.Dequeue(ctx, "slack:C1:1")
	return err
}

// benchHistory adds a message to a list of 50 and reads the list.
func benchHistory(ctx context.Context, s chat.StateStore, _ int) error {
	if err := s.AppendToList(ctx, "history", json.RawMessage(`{"text":"hello"}`), 50, time.Hour); err != nil {
		return err
	}
	_, err := s.List(ctx, "history")
	return err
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

func testSetMaxRefusesNonFinite(t *testing.T, s chat.StateStore) {
	ctx := context.Background()
	for _, v := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
		if err := s.SetMax(ctx, "m", v, 0); err == nil {
			t.Errorf("SetMax(%v) succeeded; JSON cannot hold it", v)
		}
	}
	if v := val(s.Get(ctx, "m"))(t); v != nil {
		t.Errorf("a refused SetMax stored %s", v)
	}
}

// testShortTTLs checks that a TTL a store cannot express is not taken for
// zero, which would keep the value forever.
func testShortTTLs(t *testing.T, s chat.StateStore) {
	ctx := context.Background()
	one := json.RawMessage(`1`)
	for _, ttl := range []time.Duration{time.Microsecond, -1, -time.Minute} {
		must(t, s.Set(ctx, fmt.Sprint("set", ttl), one, ttl))
		val(s.SetIfNotExists(ctx, fmt.Sprint("nx", ttl), one, ttl))(t)
		must(t, s.SetMax(ctx, fmt.Sprint("max", ttl), 1, ttl))
		must(t, s.AppendToList(ctx, fmt.Sprint("list", ttl), one, 0, ttl))
	}
	for _, ttl := range []time.Duration{time.Microsecond, 0, -1} {
		val(s.AcquireLock(ctx, fmt.Sprint("lock", ttl), ttl))(t)
	}
	time.Sleep(50 * time.Millisecond)
	for _, ttl := range []time.Duration{time.Microsecond, -1, -time.Minute} {
		for _, kind := range []string{"set", "nx", "max"} {
			if v := val(s.Get(ctx, fmt.Sprint(kind, ttl)))(t); v != nil {
				t.Errorf("%s with ttl %v never expired", kind, ttl)
			}
		}
		if l := val(s.List(ctx, fmt.Sprint("list", ttl)))(t); len(l) != 0 {
			t.Errorf("list with ttl %v never expired", ttl)
		}
	}
	for _, ttl := range []time.Duration{time.Microsecond, 0, -1} {
		if val(s.AcquireLock(ctx, fmt.Sprint("lock", ttl), time.Minute))(t) == nil {
			t.Errorf("lock with ttl %v never expired", ttl)
		}
	}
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

func testListExpiry(t *testing.T, s chat.StateStore) {
	ctx := context.Background()
	add := func(key, v string, ttl time.Duration) {
		t.Helper()
		must(t, s.AppendToList(ctx, key, json.RawMessage(v), 0, ttl))
	}
	// Long enough for a slow store to make the second append in time.
	const short = time.Second
	add("gone", `1`, short)
	// A later append sets the expiry of the whole list.
	add("renewed", `1`, short)
	add("renewed", `2`, time.Minute)
	add("kept", `1`, short)
	add("kept", `2`, 0)
	add("shortened", `1`, time.Minute)
	add("shortened", `2`, short)
	time.Sleep(short + 100*time.Millisecond)
	add("gone", `2`, time.Minute) // starts a new list
	for key, want := range map[string]string{"gone": "[2]", "renewed": "[1 2]", "kept": "[1 2]", "shortened": "[]"} {
		if got := fmt.Sprint(rawStrings(val(s.List(ctx, key))(t))); got != want {
			t.Errorf("list %q = %s, want %s", key, got, want)
		}
	}
}

func testConcurrentAppends(t *testing.T, s chat.StateStore) {
	ctx := context.Background()
	const workers, each, limit = 8, 25, 10
	parallel(workers, func(w int) {
		for i := range each {
			v := json.RawMessage(fmt.Sprint(w*each + i))
			if err := s.AppendToList(ctx, "all", v, 0, time.Minute); err != nil {
				t.Error(err)
			}
			if err := s.AppendToList(ctx, "trimmed", v, limit, time.Minute); err != nil {
				t.Error(err)
			}
		}
	})
	seen := make(map[string]bool)
	for _, v := range val(s.List(ctx, "all"))(t) {
		seen[string(v)] = true
	}
	if len(seen) != workers*each {
		t.Errorf("the list holds %d of %d appended values", len(seen), workers*each)
	}
	if n := len(val(s.List(ctx, "trimmed"))(t)); n != limit {
		t.Errorf("the trimmed list holds %d values, want %d", n, limit)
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

func testRestoreQueue(t *testing.T, s chat.StateStore) {
	r, ok := s.(chat.QueueRestorer)
	if !ok {
		t.Skip("the store is not a chat.QueueRestorer")
	}
	ctx := context.Background()
	val(s.Enqueue(ctx, "q", queueEntry("5"), 1))(t)
	must(t, r.RestoreQueue(ctx, "q", []chat.QueueEntry{queueEntry("3"), queueEntry("4")}))
	must(t, r.RestoreQueue(ctx, "q", nil))
	must(t, r.RestoreQueue(ctx, "q", []chat.QueueEntry{queueEntry("1"), queueEntry("2")}))
	must(t, r.RestoreQueue(ctx, "empty", []chat.QueueEntry{queueEntry("1"), queueEntry("2")}))
	val(s.Enqueue(ctx, "q", queueEntry("6"), 0))(t)
	val(s.Enqueue(ctx, "empty", queueEntry("3"), 0))(t)
	for id, n := range map[string]int{"q": 6, "empty": 3} {
		if d := val(s.QueueDepth(ctx, id))(t); d != n {
			t.Errorf("QueueDepth(%s) = %d, want %d", id, d, n)
		}
		for i := range n {
			if e := val(s.Dequeue(ctx, id))(t); e == nil || e.Message.ID != fmt.Sprint(i+1) {
				t.Fatalf("Dequeue(%s) = %+v, want message %d", id, e, i+1)
			}
		}
	}
}

func testConcurrentEnqueues(t *testing.T, s chat.StateStore) {
	ctx := context.Background()
	const limit = 5
	parallel(8, func(w int) {
		for i := range 25 {
			depth, err := s.Enqueue(ctx, "q", queueEntry(fmt.Sprint(w, "-", i)), limit)
			if err != nil {
				t.Error(err)
			}
			if depth < 1 || depth > limit {
				t.Errorf("Enqueue returned depth %d, want 1 to %d", depth, limit)
			}
		}
	})
	if n := val(s.QueueDepth(ctx, "q"))(t); n != limit {
		t.Errorf("QueueDepth = %d, want %d", n, limit)
	}
}

func testConcurrentDequeues(t *testing.T, s chat.StateStore) {
	ctx := context.Background()
	const workers, each = 8, 10
	for i := range workers * each {
		val(s.Enqueue(ctx, "q", queueEntry(fmt.Sprint(i)), 0))(t)
	}
	var mu sync.Mutex
	seen := make(map[string]int)
	parallel(workers, func(int) {
		// There is an entry for every call, so none may report an empty queue.
		for range each {
			e, err := s.Dequeue(ctx, "q")
			if err != nil {
				t.Error(err)
				continue
			}
			if e == nil {
				t.Error("Dequeue reported an empty queue while entries were left")
				continue
			}
			mu.Lock()
			seen[e.Message.ID]++
			mu.Unlock()
		}
	})
	for id, n := range seen {
		if n > 1 {
			t.Errorf("entry %s was dequeued %d times", id, n)
		}
	}
}

// testKeepsValues checks that a store neither rewrites values nor shares
// memory with its caller.
func testKeepsValues(t *testing.T, s chat.StateStore) {
	ctx := context.Background()
	for i, v := range []string{`{"b": 1,  "a": [ ]}`, `"\u0000 \ud83d\ude00 é <&>"`, `12345678901234567890.10`, `null`, `""`} {
		key, in := fmt.Sprint("k", i), json.RawMessage(v)
		must(t, s.Set(ctx, key, in, 0))
		must(t, s.AppendToList(ctx, key, in, 0, 0))
		clear(in)
		clear(val(s.Get(ctx, key))(t))
		expectJSON(t, val(s.Get(ctx, key))(t), v)
		l := val(s.List(ctx, key))(t)
		if len(l) != 1 {
			t.Fatalf("List(%s) holds %d values, want 1", key, len(l))
		}
		expectJSON(t, l[0], v)
	}
}

func queueEntry(id string) chat.QueueEntry {
	now := time.Now()
	return chat.QueueEntry{Message: &chat.Message{ID: id, ThreadID: "q"}, EnqueuedAt: now, ExpiresAt: now.Add(time.Minute)}
}

// parallel runs fn(0) to fn(n-1) at once and waits for them.
func parallel(n int, fn func(int)) {
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() { fn(i) })
	}
	wg.Wait()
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
