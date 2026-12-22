package redis_test

import (
	"context"
	"crypto/rand"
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

// The connection breaks after Redis has given out the lock. The client asks
// again by itself, which must not find the lock taken.
func TestLockWhenTheAnswerIsLost(t *testing.T) {
	opts := *connect(t).Options()
	var cut atomic.Bool
	opts.Dialer = func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := (&net.Dialer{}).DialContext(ctx, network, addr)
		return &cutConn{Conn: conn, cut: &cut}, err
	}
	client := goredis.NewClient(&opts)
	defer client.Close()
	store := redis.New(client, redis.Options{Prefix: "chat-go-test-" + rand.Text()})
	// The first lock makes Redis know the script.
	if lock, err := store.AcquireLock(t.Context(), "warm-up", time.Minute); err != nil || lock == nil {
		t.Fatalf("AcquireLock = %v, %v", lock, err)
	}
	cut.Store(true)
	lock, err := store.AcquireLock(t.Context(), "thread", time.Minute)
	if err != nil || lock == nil {
		t.Fatalf("AcquireLock = %v, %v; want the lock", lock, err)
	}
	if cut.Load() {
		t.Error("the connection was not cut")
	}
	if other, err := store.AcquireLock(t.Context(), "thread", time.Minute); err != nil || other != nil {
		t.Errorf("another AcquireLock = %v, %v; want none", other, err)
	}
}

// cutConn is a connection that, once cut is set, loses the next answer and
// ends.
type cutConn struct {
	net.Conn
	cut *atomic.Bool
}

func (c *cutConn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	if n > 0 && c.cut.CompareAndSwap(true, false) {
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
