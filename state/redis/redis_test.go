package redis_test

import (
	"context"
	"crypto/rand"
	"os"
	"testing"

	goredis "github.com/redis/go-redis/v9"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/state/redis"
	"github.com/autonomousminds/chat-go/state/statetest"
)

// TestStore runs the conformance suite against the Redis at REDIS_URL, and
// is skipped when it is unset. Each store gets its own key prefix.
func TestStore(t *testing.T) {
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
	statetest.Run(t, func(*testing.T) chat.StateStore {
		return redis.New(client, redis.Options{Prefix: "chat-go-test-" + rand.Text()})
	})
}
