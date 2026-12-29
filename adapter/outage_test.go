package adapter_test

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/state/memory"
)

// A message that arrives while the state store is down is not acknowledged,
// so the platform sends it again, and then it is handled once.
func TestStateStoreOutage(t *testing.T) {
	outages := map[string]func() func(key string) bool{
		"store_down": func() func(string) bool { return func(string) bool { return true } },
		// The store goes down between the adapter's own records and the
		// Chat's, so the adapter cannot take its records back.
		"store_dies": func() func(string) bool {
			var down atomic.Bool
			return func(key string) bool {
				if strings.HasPrefix(key, "dedupe:") {
					down.Store(true)
				}
				return down.Load()
			}
		},
	}
	for name := range signedReceivers() {
		if name == "web" || name == "gmail" || name == "outlook" {
			continue // the reply is the response, and the webhook only says that there is mail
		}
		for outage, fails := range outages {
			t.Run(name+"/"+outage, func(t *testing.T) {
				t.Parallel()
				if name == "slack" && outage == "store_dies" {
					t.Skip("looks up the author first, so it acknowledges the event once its own record is written")
				}
				testOutage(t, signedReceivers()[name], fails())
			})
		}
	}
}

func testOutage(t *testing.T, r *receiver, fails func(key string) bool) {
	state := &failingStore{StateStore: memory.New()}
	bot, err := chat.New(t.Context(), chat.Config{
		UserName: "bot", Adapters: []chat.Adapter{r.adapter}, State: state, Logger: slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatal(err)
	}
	var handled atomic.Int32
	count := func(context.Context, *chat.Thread, *chat.Message) error { handled.Add(1); return nil }
	bot.OnMessage(nil, count)
	bot.OnMention(count)
	event := slices.Sorted(maps.Keys(r.seeds))[0]
	if r.adapter.Name() == "discord" {
		event = "forwarded" // the others are no messages
	}
	send := func() int {
		body := r.seeds[event][0]
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if r.sign != nil {
			r.sign(req.Header, event, []byte(body))
		}
		w := httptest.NewRecorder()
		r.adapter.ServeHTTP(w, req)
		return w.Code
	}

	state.fails.Store(&fails)
	if code := send(); code < 500 {
		t.Errorf("status %d during the outage", code)
	}
	state.fails.Store(nil)
	for range 2 {
		if code := send(); code < 200 || code >= 300 {
			t.Errorf("status %d after the outage", code)
		}
	}
	if err := bot.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
	if n := handled.Load(); n != 1 {
		t.Errorf("message handled %d times", n)
	}
}

// failingStore is a store whose operations on some keys fail.
type failingStore struct {
	chat.StateStore
	fails atomic.Pointer[func(key string) bool]
}

func (s *failingStore) check(key string) error {
	if fails := s.fails.Load(); fails != nil && (*fails)(key) {
		return errors.New("connection refused")
	}
	return nil
}

func (s *failingStore) Get(ctx context.Context, key string) (json.RawMessage, error) {
	if err := s.check(key); err != nil {
		return nil, err
	}
	return s.StateStore.Get(ctx, key)
}

func (s *failingStore) Set(ctx context.Context, key string, value json.RawMessage, ttl time.Duration) error {
	if err := s.check(key); err != nil {
		return err
	}
	return s.StateStore.Set(ctx, key, value, ttl)
}

func (s *failingStore) SetIfNotExists(ctx context.Context, key string, value json.RawMessage, ttl time.Duration) (bool, error) {
	if err := s.check(key); err != nil {
		return false, err
	}
	return s.StateStore.SetIfNotExists(ctx, key, value, ttl)
}

func (s *failingStore) Delete(ctx context.Context, key string) error {
	if err := s.check(key); err != nil {
		return err
	}
	return s.StateStore.Delete(ctx, key)
}

func (s *failingStore) AcquireLock(ctx context.Context, key string, ttl time.Duration) (*chat.Lock, error) {
	if err := s.check(key); err != nil {
		return nil, err
	}
	return s.StateStore.AcquireLock(ctx, key, ttl)
}
