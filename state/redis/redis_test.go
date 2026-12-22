package redis_test

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"sync/atomic"
	"testing"
	"time"

	goredis "github.com/redis/go-redis/v9"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/state/redis"
	"github.com/autonomousminds/chat-go/state/statetest"
)

// The tests use the Redis at REDIS_URL and are skipped when it is unset. Each
// store gets its own key prefix.

func TestStore(t *testing.T) {
	client := connect(t)
	statetest.Run(t, func(*testing.T) chat.StateStore {
		return redis.New(client, redis.Options{Prefix: "chat-go-test-" + rand.Text()})
	})
}

// The connection breaks after Redis has done what it was asked. The client asks
// again by itself, which must neither do it twice nor find it done by another.
func TestCallsWhoseAnswerIsLost(t *testing.T) {
	entry := func(id string) chat.QueueEntry {
		now := time.Now()
		return chat.QueueEntry{Message: &chat.Message{ID: id}, EnqueuedAt: now, ExpiresAt: now.Add(time.Minute)}
	}
	// Each makes a call on id and says what came of it.
	calls := map[string]struct {
		call func(ctx context.Context, s *redis.Store, id string) (string, error)
		want string
	}{
		"AcquireLock": {func(ctx context.Context, s *redis.Store, id string) (string, error) {
			lock, err := s.AcquireLock(ctx, id, time.Minute)
			if err != nil {
				return "", err
			}
			other, err := s.AcquireLock(ctx, id, time.Minute)
			return fmt.Sprint(lock != nil, other != nil), err
		}, "true false"},
		"SetIfNotExists": {func(ctx context.Context, s *redis.Store, id string) (string, error) {
			first, err := s.SetIfNotExists(ctx, id, json.RawMessage("true"), time.Minute)
			if err != nil {
				return "", err
			}
			second, err := s.SetIfNotExists(ctx, id, json.RawMessage("true"), time.Minute)
			return fmt.Sprint(first, second), err
		}, "true false"},
		"AppendToList": {func(ctx context.Context, s *redis.Store, id string) (string, error) {
			if err := s.AppendToList(ctx, id, json.RawMessage("1"), 0, time.Minute); err != nil {
				return "", err
			}
			list, err := s.List(ctx, id)
			return fmt.Sprintf("%s", list), err
		}, "[1]"},
		"Enqueue": {func(ctx context.Context, s *redis.Store, id string) (string, error) {
			// Once more, and it would push the other message out.
			if err := s.RestoreQueue(ctx, id, []chat.QueueEntry{entry("1")}); err != nil {
				return "", err
			}
			if _, err := s.Enqueue(ctx, id, entry("2"), 2); err != nil {
				return "", err
			}
			return drain(ctx, s, id)
		}, "12"},
		"RestoreQueue": {func(ctx context.Context, s *redis.Store, id string) (string, error) {
			if err := s.RestoreQueue(ctx, id, []chat.QueueEntry{entry("1"), entry("2")}); err != nil {
				return "", err
			}
			return drain(ctx, s, id)
		}, "12"},
	}
	for name, tt := range calls {
		t.Run(name, func(t *testing.T) {
			// The first run makes Redis know the scripts. Each of the next loses
			// the answer to another call.
			for lose := range 6 {
				store, cut := cuttable(t, 0)
				if _, err := tt.call(t.Context(), store, "warm-up"); err != nil {
					t.Fatal(err)
				}
				cut.Store(int32(lose))
				got, err := tt.call(t.Context(), store, "thread")
				if err != nil || got != tt.want {
					t.Errorf("with answer %d lost: %s, %v; want %s", lose, got, err, tt.want)
				}
			}
		})
	}
}

// The answer to one call is lost, and before the client makes it again the store
// makes another on the same key. Neither is done twice.
func TestAppendAgainAfterAnother(t *testing.T) {
	ctx := t.Context()
	store, cut := cuttable(t, 0)
	// The first makes Redis know the script.
	if err := store.AppendToList(ctx, "warm-up", json.RawMessage("0"), 0, time.Minute); err != nil {
		t.Fatal(err)
	}
	cut.onCut = func() {
		if err := store.AppendToList(ctx, "thread", json.RawMessage("2"), 0, time.Minute); err != nil {
			t.Error(err)
		}
	}
	cut.Store(1)
	if err := store.AppendToList(ctx, "thread", json.RawMessage("1"), 0, time.Minute); err != nil {
		t.Fatal(err)
	}
	if list, err := store.List(ctx, "thread"); err != nil || fmt.Sprintf("%s", list) != "[1 2]" {
		t.Errorf("List = %s, %v; want [1 2]", list, err)
	}
}

// Redis takes a message out of the queue, but the connection breaks before it
// arrives and the client gives up. The message is not lost.
func TestDequeueReturnsWhatAFailedOneTook(t *testing.T) {
	for _, id := range []string{"thread", "{tagged}:thread", "stray{brace"} {
		t.Run(id, func(t *testing.T) {
			ctx := t.Context()
			store, cut := cuttable(t, -1)
			now := time.Now()
			for _, m := range []string{"0", "1", "2"} {
				if _, err := store.Enqueue(ctx, id, chat.QueueEntry{Message: &chat.Message{ID: m}, EnqueuedAt: now, ExpiresAt: now.Add(time.Minute)}, 10); err != nil {
					t.Fatal(err)
				}
			}
			if e, err := store.Dequeue(ctx, id); err != nil || e == nil || e.Message.ID != "0" {
				t.Fatalf("Dequeue = %v, %v; want message 0", e, err)
			}
			for range 2 {
				cut.Store(1)
				if e, err := store.Dequeue(ctx, id); err == nil {
					t.Fatalf("Dequeue = %v without an error", e)
				}
			}
			if n, err := store.QueueDepth(ctx, id); err != nil || n != 2 {
				t.Errorf("QueueDepth = %d, %v; want 2", n, err)
			}
			if got, err := drain(ctx, store, id); err != nil || got != "12" {
				t.Errorf("drained %q, %v; want 12", got, err)
			}
			if n, err := store.QueueDepth(ctx, id); err != nil || n != 0 {
				t.Errorf("QueueDepth after draining = %d, %v; want 0", n, err)
			}
		})
	}
}

// The connection breaks just as Shutdown cancels the context. The process is
// about to end, so its next Dequeue would come too late for the message.
func TestDequeueWhenCancelled(t *testing.T) {
	store, cut := cuttable(t, 0)
	now := time.Now()
	for _, id := range []string{"0", "1"} {
		if _, err := store.Enqueue(t.Context(), "thread", chat.QueueEntry{Message: &chat.Message{ID: id}, EnqueuedAt: now, ExpiresAt: now.Add(time.Minute)}, 10); err != nil {
			t.Fatal(err)
		}
	}
	// The first makes Redis know the script.
	if e, err := store.Dequeue(t.Context(), "thread"); err != nil || e == nil {
		t.Fatalf("Dequeue = %v, %v; want an entry", e, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cut.onCut = cancel
	cut.Store(1)
	if e, err := store.Dequeue(ctx, "thread"); err != nil || e == nil || e.Message.ID != "1" {
		t.Errorf("Dequeue = %v, %v; want message 1", e, err)
	}
	if e, err := store.Dequeue(ctx, "thread"); err == nil {
		t.Errorf("Dequeue under a cancelled context = %v without an error", e)
	}
}

// A failed Enqueue is made again with the same entry, which somebody may have
// taken out of the queue and handled meanwhile.
func TestEnqueueKnowsAnEntryAgain(t *testing.T) {
	ctx := t.Context()
	store, _ := cuttable(t, 0)
	now := time.Now()
	entry := chat.QueueEntry{Message: &chat.Message{ID: "1"}, EnqueuedAt: now, ExpiresAt: now.Add(time.Minute)}
	for _, want := range []string{"1", ""} {
		if _, err := store.Enqueue(ctx, "thread", entry, 10); err != nil {
			t.Fatal(err)
		}
		if got, err := drain(ctx, store, "thread"); err != nil || got != want {
			t.Errorf("drained %q, %v; want %q", got, err, want)
		}
	}
	entry.EnqueuedAt = now.Add(time.Millisecond)
	if n, err := store.Enqueue(ctx, "thread", entry, 10); err != nil || n != 1 {
		t.Errorf("Enqueue of a new entry = %d, %v; want 1", n, err)
	}
}

// drain takes everything out of a queue and returns the message IDs.
func drain(ctx context.Context, s *redis.Store, id string) (ids string, err error) {
	for {
		e, err := s.Dequeue(ctx, id)
		if err != nil || e == nil {
			return ids, err
		}
		ids += e.Message.ID
	}
}

// cuttable returns a store whose connection breaks, once cut is set to n, in
// place of the n-th answer after that.
func cuttable(t *testing.T, maxRetries int) (_ *redis.Store, cut *cutter) {
	t.Helper()
	opts := *connect(t).Options()
	opts.MaxRetries = maxRetries
	cut = new(cutter)
	opts.Dialer = func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := (&net.Dialer{}).DialContext(ctx, network, addr)
		return &cutConn{Conn: conn, cut: cut}, err
	}
	client := goredis.NewClient(&opts)
	t.Cleanup(func() { client.Close() })
	return redis.New(client, redis.Options{Prefix: "chat-go-test-" + rand.Text()}), cut
}

// cutConn is a connection that counts cut down with each answer, and loses the
// one that brings it to zero and ends.
type cutConn struct {
	net.Conn
	cut *cutter
}

type cutter struct {
	atomic.Int32
	onCut func() // called when an answer is lost, if not nil
}

func (c *cutConn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	if n > 0 && c.cut.Load() > 0 && c.cut.Add(-1) == 0 {
		if c.cut.onCut != nil {
			c.cut.onCut()
		}
		c.Close()
		return 0, io.EOF
	}
	return n, err
}

func BenchmarkStore(b *testing.B) {
	client := connect(b)
	statetest.Benchmark(b, func(*testing.B) chat.StateStore {
		return redis.New(client, redis.Options{Prefix: "chat-go-test-" + rand.Text()})
	})
}

func connect(t testing.TB) *goredis.Client {
	t.Helper()
	url := os.Getenv("REDIS_URL")
	if url == "" {
		t.Skip("REDIS_URL is not set")
	}
	opts, err := goredis.ParseURL(url)
	if err != nil {
		t.Fatal(err)
	}
	client := goredis.NewClient(opts)
	t.Cleanup(func() { client.Close() })
	if err := client.Ping(context.Background()).Err(); err != nil {
		t.Fatal(err)
	}
	return client
}
