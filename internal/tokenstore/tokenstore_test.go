package tokenstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/state/memory"
)

func TestRefreshesOnceAndShares(t *testing.T) {
	state := memory.New()
	r := &refresher{}
	s := newStore(state, r)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if got, err := s.AccessToken(t.Context()); got != "access-1" || err != nil {
				t.Errorf("AccessToken = %q, %v", got, err)
			}
		})
	}
	wg.Wait()
	if r.calls != 1 || r.seen[0] != "initial" {
		t.Errorf("refreshes %v", r.seen)
	}
	// A second instance uses the saved token.
	idle := &refresher{}
	if got, err := newStore(state, idle).AccessToken(t.Context()); got != "access-1" || err != nil || idle.calls != 0 {
		t.Errorf("other instance = %q, %v (%d refreshes)", got, err, idle.calls)
	}
}

func TestUsesTheStoredRefreshToken(t *testing.T) {
	state := memory.New()
	save(t, state, `{"accessToken":"old","expiresAt":0,"refreshToken":"rotated"}`)
	r := &refresher{}
	if _, err := newStore(state, r).AccessToken(t.Context()); err != nil {
		t.Fatal(err)
	}
	if r.seen[0] != "rotated" {
		t.Errorf("refreshed with %q", r.seen[0])
	}
	var saved map[string]any
	raw, _ := state.Get(t.Context(), "key")
	_ = json.Unmarshal(raw, &saved)
	if saved["accessToken"] != "access-1" || saved["refreshToken"] != "refresh-1" {
		t.Errorf("saved %s", raw)
	}
}

func TestSeedAndInvalidate(t *testing.T) {
	state := memory.New()
	save(t, state, fmt.Sprintf(`{"accessToken":"other-bot","expiresAt":%d,"refreshToken":"x","seed":"old"}`, time.Now().Add(time.Hour).UnixMilli()))
	r := &refresher{}
	s := newStore(state, r)
	s.Seed = "new"
	if got, _ := s.AccessToken(t.Context()); got != "access-1" {
		t.Errorf("used a token of another seed: %q", got)
	}
	s.Invalidate("access-1")
	if got, _ := s.AccessToken(t.Context()); got != "access-2" || r.calls != 2 {
		t.Errorf("after Invalidate = %q (%d refreshes)", got, r.calls)
	}
	s.Invalidate("access-1") // an older token's refusal changes nothing
	if got, _ := s.AccessToken(t.Context()); got != "access-2" {
		t.Errorf("older refusal = %q", got)
	}
}

func TestInitialAccessToken(t *testing.T) {
	r := &refresher{}
	s := newStore(memory.New(), r)
	s.Initial = Token{AccessToken: "configured", RefreshToken: "initial", ExpiresAt: time.Now().Add(100 * 365 * 24 * time.Hour)}
	if got, _ := s.AccessToken(t.Context()); got != "configured" || r.calls != 0 {
		t.Errorf("AccessToken = %q", got)
	}
}

func TestEncryptionAndExpiry(t *testing.T) {
	state := memory.New()
	s := newStore(state, &refresher{})
	s.EncryptionKey = make([]byte, 32)
	s.Expire = true
	if _, err := s.AccessToken(t.Context()); err != nil {
		t.Fatal(err)
	}
	raw, _ := state.Get(t.Context(), "key")
	if strings.Contains(string(raw), "access-1") {
		t.Fatalf("saved in the clear: %s", raw)
	}
	plain := newStore(state, &refresher{})
	if _, err := plain.AccessToken(t.Context()); err == nil {
		t.Error("read an encrypted token without the key")
	}
}

func TestAnotherInstanceReadsTheEncryptedToken(t *testing.T) {
	state := memory.New()
	key := make([]byte, 32)
	first := newStore(state, &refresher{})
	first.EncryptionKey = key
	if _, err := first.AccessToken(t.Context()); err != nil {
		t.Fatal(err)
	}
	r := &refresher{}
	second := newStore(state, r)
	second.EncryptionKey = key
	if got, err := second.AccessToken(t.Context()); got != "access-1" || err != nil || r.calls != 0 {
		t.Errorf("AccessToken = %q, %v (%d refreshes)", got, err, r.calls)
	}
	for name, key := range map[string][]byte{"wrong key": append(make([]byte, 31), 1), "impossible key": {1}} {
		s := newStore(state, &refresher{})
		s.EncryptionKey = key
		if got, err := s.AccessToken(t.Context()); err == nil {
			t.Errorf("%s: AccessToken = %q", name, got)
		}
	}
	unsealable := newStore(memory.New(), &refresher{})
	unsealable.EncryptionKey = []byte{1}
	if got, err := unsealable.AccessToken(t.Context()); err == nil {
		t.Errorf("AccessToken = %q with a token that could not be saved", got)
	}
}

func TestDamagedSavedTokens(t *testing.T) {
	for _, raw := range []string{`[]`, `{"accessToken":1}`, `{"accessToken":"a","refreshToken":{}}`} {
		state := memory.New()
		save(t, state, raw)
		if got, err := newStore(state, &refresher{}).AccessToken(t.Context()); err == nil {
			t.Errorf("%s: AccessToken = %q", raw, got)
		}
	}
	down := errors.New("no state")
	s := newStore(nil, &refresher{})
	s.State = func() (chat.StateStore, error) { return nil, down }
	if _, err := s.AccessToken(t.Context()); !errors.Is(err, down) {
		t.Errorf("without a state store: %v", err)
	}
}

// While one instance refreshes the token, the others wait for the result and
// give up after a while.
func TestWaitsForAnotherInstance(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		state := memory.New()
		r := &refresher{}
		s := newStore(state, r)
		if _, err := state.AcquireLock(t.Context(), "key:refresh", time.Hour); err != nil {
			t.Fatal(err)
		}
		if _, err := s.AccessToken(t.Context()); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("the other instance hangs: %v", err)
		}
		time.AfterFunc(time.Second, func() {
			save(t, state, fmt.Sprintf(`{"accessToken":"theirs","expiresAt":%d}`, time.Now().Add(time.Hour).UnixMilli()))
		})
		if got, err := s.AccessToken(t.Context()); got != "theirs" || err != nil || r.calls != 0 {
			t.Errorf("AccessToken = %q, %v (%d refreshes)", got, err, r.calls)
		}
	})
}

func TestFailures(t *testing.T) {
	refuse := errors.New("refused")
	s := newStore(memory.New(), &refresher{err: refuse})
	if _, err := s.AccessToken(t.Context()); !errors.Is(err, refuse) {
		t.Errorf("refresh error: %v", err)
	}

	state := &failingSet{StateStore: memory.New()}
	r := &refresher{}
	s = newStore(state, r)
	if _, err := s.AccessToken(t.Context()); err == nil {
		t.Fatal("an unsaved rotation succeeded")
	}
	state.ok = true
	if got, err := s.AccessToken(t.Context()); got != "access-1" || err != nil || r.calls != 1 {
		t.Errorf("retry = %q, %v (%d refreshes)", got, err, r.calls)
	}
	if raw, _ := state.Get(t.Context(), "key"); raw == nil {
		t.Error("the token was not saved on the retry")
	}
}

// A rotated refresh token that could not be saved is still the one to use
// when its access token expires: the stored one is spent.
func TestAnUnsavedTokenRefreshesItself(t *testing.T) {
	state := &failingSet{StateStore: memory.New()}
	state.ok = true
	save(t, state, `{"accessToken":"old","expiresAt":0,"refreshToken":"stored"}`)
	state.ok = false
	r := &refresher{}
	s := newStore(state, r)
	if _, err := s.AccessToken(t.Context()); err == nil {
		t.Fatal("an unsaved rotation succeeded")
	}
	state.ok = true
	s.Invalidate("access-1")
	if _, err := s.AccessToken(t.Context()); err != nil {
		t.Fatal(err)
	}
	if want := []string{"stored", "refresh-1"}; !slices.Equal(r.seen, want) {
		t.Errorf("refreshed with %q, want %q", r.seen, want)
	}
}

// A caller that gives up must not cost the bot the rotated refresh token.
func TestACancelledCallerKeepsTheRotatedToken(t *testing.T) {
	state := memory.New()
	ctx, cancel := context.WithCancel(t.Context())
	r := &refresher{}
	s := newStore(state, r)
	s.Refresh = func(refreshCtx context.Context, current Token) (Token, error) {
		cancel() // the provider has rotated the token; its answer is on the way
		if err := refreshCtx.Err(); err != nil {
			return Token{}, err
		}
		if _, ok := refreshCtx.Deadline(); !ok {
			t.Error("the refresh is unbounded")
		}
		return r.refresh(refreshCtx, current)
	}
	if _, err := s.AccessToken(ctx); err != nil && !errors.Is(err, context.Canceled) {
		t.Errorf("the cancelled caller got %v", err)
	}
	if got, err := s.AccessToken(t.Context()); got != "access-1" || err != nil || r.calls != 1 {
		t.Errorf("AccessToken = %q, %v after %d refreshes", got, err, r.calls)
	}
	if raw, _ := state.Get(t.Context(), "key"); !strings.Contains(string(raw), "refresh-1") {
		t.Errorf("saved %s", raw)
	}
}

func TestCallersWaitNoLongerThanTheirContext(t *testing.T) {
	r := &refresher{}
	s := newStore(memory.New(), r)
	started, release := make(chan struct{}), make(chan struct{})
	s.Refresh = func(ctx context.Context, current Token) (Token, error) {
		close(started) // panics if a second refresh starts
		<-release
		return r.refresh(ctx, current)
	}
	first := make(chan error, 1)
	go func() {
		_, err := s.AccessToken(t.Context())
		first <- err
	}()
	<-started

	returned := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
		defer cancel()
		s.Invalidate("another token")
		_, err := s.AccessToken(ctx)
		returned <- err
	}()
	select {
	case err := <-returned:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("a caller out of time got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Error("a caller out of time still waits for the refresh")
	}
	close(release)
	if err := <-first; err != nil {
		t.Errorf("the caller that waited: %v", err)
	}
	if got, err := s.AccessToken(t.Context()); got != "access-1" || err != nil {
		t.Errorf("AccessToken = %q, %v", got, err)
	}
}

func TestAPanicInARefreshIsAnError(t *testing.T) {
	r := &refresher{}
	s := newStore(memory.New(), r)
	s.Refresh = func(context.Context, Token) (Token, error) { panic("broken client") }
	if _, err := s.AccessToken(t.Context()); err == nil || !strings.Contains(err.Error(), "broken client") {
		t.Errorf("error %v", err)
	}
	s.Refresh = r.refresh
	if got, err := s.AccessToken(t.Context()); got != "access-1" || err != nil {
		t.Errorf("after the panic: %q, %v", got, err)
	}
}

func TestFallsBackToTheConfiguredRefreshToken(t *testing.T) {
	for _, tt := range []struct {
		name string
		err  error
		want bool
	}{
		{"rejected", fmt.Errorf("HTTP 400: %w", ErrRejected), true},
		// The stored token may still work, and using an old one can revoke it.
		{"unreachable", errors.New("connection reset"), false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			state := memory.New()
			save(t, state, `{"accessToken":"old","expiresAt":0,"refreshToken":"stored"}`)
			r := &refresher{}
			s := newStore(state, r)
			s.Refresh = func(ctx context.Context, current Token) (Token, error) {
				if current.RefreshToken == "stored" {
					return Token{}, tt.err
				}
				return r.refresh(ctx, current)
			}
			_, err := s.AccessToken(t.Context())
			if (err == nil) != tt.want || (r.calls == 1) != tt.want {
				t.Errorf("error %v after %d refreshes", err, r.calls)
			}
		})
	}
}

// refresher mints access-N and refresh-N, recording the refresh tokens it
// was given.
type refresher struct {
	err   error
	mu    sync.Mutex
	calls int
	seen  []string
}

func (r *refresher) refresh(_ context.Context, current Token) (Token, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.err != nil {
		return Token{}, r.err
	}
	r.calls++
	r.seen = append(r.seen, current.RefreshToken)
	return Token{
		AccessToken:  fmt.Sprintf("access-%d", r.calls),
		RefreshToken: fmt.Sprintf("refresh-%d", r.calls),
		ExpiresAt:    time.Now().Add(time.Hour),
	}, nil
}

func newStore(state chat.StateStore, r *refresher) *Store {
	return &Store{
		Key:     "key",
		State:   func() (chat.StateStore, error) { return state, nil },
		Refresh: r.refresh,
		Initial: Token{RefreshToken: "initial"},
	}
}

func save(t *testing.T, state chat.StateStore, raw string) {
	t.Helper()
	if err := state.Set(t.Context(), "key", json.RawMessage(raw), 0); err != nil {
		t.Fatal(err)
	}
}

// failingSet fails every Set until ok.
type failingSet struct {
	chat.StateStore
	ok bool
}

func (f *failingSet) Set(ctx context.Context, key string, value json.RawMessage, ttl time.Duration) error {
	if !f.ok {
		return errors.New("store down")
	}
	return f.StateStore.Set(ctx, key, value, ttl)
}
