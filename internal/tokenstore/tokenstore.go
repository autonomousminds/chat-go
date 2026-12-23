// Package tokenstore keeps an OAuth access token in a Chat's state store,
// shared by every instance of a bot, and renews it before it expires.
//
// One instance refreshes at a time, under a state lock, while the others
// wait for its result: providers that rotate refresh tokens, such as X and
// Twitch, invalidate the old one on each refresh, so two concurrent
// refreshes would leave one instance with a dead token. The stored JSON is
// the TypeScript SDK's, so both SDKs can share a token.
package tokenstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"runtime/debug"
	"sync"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/internal/pause"
	"github.com/autonomousminds/chat-go/internal/retry"
	"github.com/autonomousminds/chat-go/internal/secret"
)

// ErrRejected is wrapped by an error of Store.Refresh that means the provider
// refused the refresh token for good, such as one that was revoked.
var ErrRejected = errors.New("the refresh token was refused")

// Token is an access token, with the refresh token that renews it.
type Token struct {
	AccessToken  string
	RefreshToken string
	// ExpiresAt is when AccessToken expires.
	ExpiresAt time.Time
}

// Store is one token in a state store. Its zero value is not usable: set
// Key, State and Refresh. A Store is safe for concurrent use.
type Store struct {
	// Key is the token's state key.
	Key string
	// State returns the state store. It is called on each use, so the
	// Store can be built before the adapter is initialized.
	State func() (chat.StateStore, error)
	// Go, when set, runs a background task that the Chat waits for when it
	// shuts down, as chat.Host's Go does. A caller that gives up leaves such
	// a task behind, so that the program does not exit before the new token
	// is saved.
	Go func(ctx context.Context, task func(context.Context) error)
	// Refresh obtains a new token. current is the latest known token, whose
	// RefreshToken it can use. Its context outlives the caller's.
	Refresh func(ctx context.Context, current Token) (Token, error)

	// Initial is the token to start from when none is stored, such as a
	// configured refresh token. Its refresh token is also tried when the
	// provider rejects the stored one: the bot was authorized again.
	Initial Token
	// Seed, when set, is saved with the token, and a stored token with
	// another seed is ignored: a token minted from an old refresh token is
	// not used after the bot is authorized again.
	Seed string
	// EncryptionKey, when set, encrypts the saved tokens (AES-256-GCM).
	EncryptionKey []byte
	// Expire saves the token with a time to live that ends when it expires.
	Expire bool

	// mu guards the fields below. It is never held during a refresh or a
	// call to the state store.
	mu     sync.Mutex
	token  Token
	loaded bool
	// rejected is the access token the provider last refused, so a stored
	// copy of it is not used again.
	rejected string
	// unsaved is set when a new token could not be saved; the next call
	// saves it again.
	unsaved bool
	// renewal is the one in progress, if any.
	renewal *renewal
}

// Timing of refreshes.
const (
	// Margin is how long before expiry a token is renewed.
	Margin  = time.Minute
	lockTTL = 30 * time.Second
	// refreshTime bounds a refresh, to end while the lock is held.
	refreshTime = 25 * time.Second
	waitTime    = 10 * time.Second
	poll        = 200 * time.Millisecond
)

// AccessToken returns a usable access token, from memory, the state store
// or a refresh. Callers share the work of getting one, which goes on when a
// caller's context ends: a refresh that is cut off loses the refresh token
// the provider rotated. A refresh that failed in passing is repeated.
func (s *Store) AccessToken(ctx context.Context) (string, error) {
	return retry.Token(ctx, s.accessToken)
}

// accessToken is AccessToken without repeating a refresh that failed.
func (s *Store) accessToken(ctx context.Context) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	s.mu.Lock()
	if s.usable(s.token) && s.loaded && !s.unsaved {
		defer s.mu.Unlock()
		return s.token.AccessToken, nil
	}
	c := s.renewal
	if c == nil {
		c = &renewal{done: make(chan struct{})}
		s.renewal = c
		go s.renew(context.WithoutCancel(ctx), c)
	}
	s.mu.Unlock()
	select {
	case <-c.done:
		return c.token, c.err
	case <-ctx.Done():
		if s.Go != nil {
			s.Go(ctx, c.wait)
		}
		return "", ctx.Err()
	}
}

// Invalidate drops an access token the provider refused, so the next call
// refreshes it. A refusal of an older token leaves a newer one in place.
func (s *Store) Invalidate(accessToken string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rejected = accessToken
	if s.token.AccessToken == accessToken {
		s.token.AccessToken, s.token.ExpiresAt = "", time.Time{}
	}
}

// renewal is the work of getting a usable token, shared by the callers that
// wait for it. token and err are set before done is closed.
type renewal struct {
	done  chan struct{}
	token string
	err   error
}

// wait returns when the renewal is over or ctx ends.
func (c *renewal) wait(ctx context.Context) error {
	select {
	case <-c.done: // its error went to the callers
	case <-ctx.Done():
	}
	return nil
}

// renew gets a usable token for the callers waiting on c. It runs on a
// goroutine of its own, so a panic, such as one in Refresh, becomes their
// error instead of ending the program.
func (s *Store) renew(ctx context.Context, c *renewal) {
	ctx, cancel := context.WithTimeout(ctx, waitTime+refreshTime)
	defer cancel()
	defer func() {
		if v := recover(); v != nil {
			c.token, c.err = "", &chat.PanicError{Value: v, Stack: debug.Stack()}
		}
		s.mu.Lock()
		s.renewal = nil
		s.mu.Unlock()
		close(c.done)
	}()
	c.token, c.err = s.obtain(ctx)
}

// obtain returns a usable token from memory, the state store or a refresh.
func (s *Store) obtain(ctx context.Context) (string, error) {
	token, err := s.current(ctx)
	if token != "" || err != nil {
		return token, err
	}
	state, err := s.State()
	if err != nil {
		return "", err
	}
	deadline := time.Now().Add(waitTime)
	for {
		if token, ok, err := s.adoptStored(ctx); err != nil || ok {
			return token, err
		}
		lock, err := state.AcquireLock(ctx, s.Key+":refresh", lockTTL)
		if err != nil {
			return "", fmt.Errorf("locking the token refresh: %w", err)
		}
		if lock != nil {
			defer func() {
				// A lock that fails to release expires after lockTTL.
				_ = state.ReleaseLock(context.WithoutCancel(ctx), lock)
			}()
			return s.refreshLocked(ctx)
		}
		if time.Now().After(deadline) {
			return "", fmt.Errorf("another instance is still refreshing the token: %w", context.DeadlineExceeded)
		}
		if err := pause.For(ctx, poll); err != nil {
			return "", err
		}
	}
}

// current returns the token in memory, read from the state store the first
// time, or "" when it is not usable. A token that could not be saved is
// saved first.
func (s *Store) current(ctx context.Context) (string, error) {
	s.mu.Lock()
	loaded := s.loaded
	s.mu.Unlock()
	if !loaded {
		stored, err := s.load(ctx)
		if err != nil {
			return "", err
		}
		token := s.Initial
		if stored != nil {
			token = *stored
		}
		s.mu.Lock()
		s.token, s.loaded = token, true
		s.mu.Unlock()
	}
	s.mu.Lock()
	token, usable, unsaved := s.token, s.usable(s.token), s.unsaved
	s.mu.Unlock()
	if !usable {
		return "", nil
	}
	if unsaved {
		if err := s.save(ctx, token); err != nil {
			return "", err
		}
		s.setUnsaved(false)
	}
	return token.AccessToken, nil
}

// refreshLocked refreshes the token while holding the state lock.
func (s *Store) refreshLocked(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, refreshTime)
	defer cancel()
	// Another instance may have finished just before the lock.
	if token, ok, err := s.adoptStored(ctx); err != nil || ok {
		return token, err
	}
	stored, err := s.load(ctx)
	if err != nil {
		return "", err
	}
	s.mu.Lock()
	current := s.token
	// The refresh that could not be saved used up the stored refresh token.
	if stored != nil && stored.RefreshToken != "" && !s.unsaved {
		current = *stored
	}
	s.mu.Unlock()
	token, err := s.Refresh(ctx, current)
	if err != nil {
		// An instance that does not take the lock, such as one running the
		// TypeScript SDK, may have rotated the refresh token meanwhile.
		if latest, ok, lerr := s.adoptStored(ctx); lerr == nil && ok {
			return latest, nil
		}
		if !errors.Is(err, ErrRejected) || s.Initial.RefreshToken == "" || s.Initial.RefreshToken == current.RefreshToken {
			return "", err
		}
		current = s.Initial
		if token, err = s.Refresh(ctx, current); err != nil {
			return "", err
		}
	}
	if token.RefreshToken == "" {
		token.RefreshToken = current.RefreshToken
	}
	s.mu.Lock()
	s.token, s.rejected, s.unsaved = token, "", true
	s.mu.Unlock()
	if err := s.save(ctx, token); err != nil {
		return "", err
	}
	s.setUnsaved(false)
	return token.AccessToken, nil
}

// adoptStored uses the stored token when it is usable.
func (s *Store) adoptStored(ctx context.Context) (string, bool, error) {
	stored, err := s.load(ctx)
	if err != nil || stored == nil {
		return "", false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.usable(*stored) {
		return "", false, nil
	}
	s.token, s.unsaved = *stored, false
	return stored.AccessToken, true, nil
}

func (s *Store) setUnsaved(unsaved bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.unsaved = unsaved
}

// usable reports whether t can be used. The caller holds mu.
func (s *Store) usable(t Token) bool {
	return t.AccessToken != "" && t.AccessToken != s.rejected && time.Until(t.ExpiresAt) > Margin
}

// stored is a token as the TypeScript SDK stores it. The tokens are JSON
// strings, or sealed objects when encrypted.
type stored struct {
	AccessToken  json.RawMessage `json:"accessToken"`
	ExpiresAt    int64           `json:"expiresAt"` // Unix milliseconds
	RefreshToken json.RawMessage `json:"refreshToken,omitempty"`
	Seed         string          `json:"seed,omitempty"`
}

// load reads the stored token, or returns nil when there is none.
func (s *Store) load(ctx context.Context) (*Token, error) {
	state, err := s.State()
	if err != nil {
		return nil, err
	}
	raw, err := state.Get(ctx, s.Key)
	if err != nil {
		return nil, fmt.Errorf("reading the saved token: %w", err)
	}
	if raw == nil {
		return nil, nil
	}
	var st stored
	if err := json.Unmarshal(raw, &st); err != nil {
		return nil, fmt.Errorf("decoding the saved token: %w", err)
	}
	if st.Seed != s.Seed {
		return nil, nil
	}
	t := &Token{ExpiresAt: time.UnixMilli(st.ExpiresAt)}
	if t.AccessToken, err = s.open(st.AccessToken); err != nil {
		return nil, err
	}
	if t.RefreshToken, err = s.open(st.RefreshToken); err != nil {
		return nil, err
	}
	return t, nil
}

// save writes the token to the state store.
func (s *Store) save(ctx context.Context, t Token) error {
	state, err := s.State()
	if err != nil {
		return err
	}
	st := stored{ExpiresAt: t.ExpiresAt.UnixMilli(), Seed: s.Seed}
	if st.AccessToken, err = s.seal(t.AccessToken); err != nil {
		return err
	}
	if t.RefreshToken != "" {
		if st.RefreshToken, err = s.seal(t.RefreshToken); err != nil {
			return err
		}
	}
	raw, err := json.Marshal(st)
	if err != nil {
		return err
	}
	var ttl time.Duration
	if s.Expire {
		if ttl = time.Until(t.ExpiresAt); ttl <= 0 {
			return nil // already expired: nothing worth sharing
		}
	}
	if err := state.Set(ctx, s.Key, raw, ttl); err != nil {
		return fmt.Errorf("saving the token: %w", err)
	}
	return nil
}

func (s *Store) seal(token string) (json.RawMessage, error) {
	if s.EncryptionKey == nil {
		return json.Marshal(token)
	}
	sealed, err := secret.Seal(token, s.EncryptionKey)
	if err != nil {
		return nil, fmt.Errorf("encrypting a token: %w", err)
	}
	return json.Marshal(sealed)
}

func (s *Store) open(raw json.RawMessage) (string, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return "", nil
	}
	if !secret.IsSealed(raw) {
		var v string
		if err := json.Unmarshal(raw, &v); err != nil {
			return "", fmt.Errorf("decoding a saved token: %w", err)
		}
		return v, nil
	}
	if s.EncryptionKey == nil {
		return "", errors.New("the saved token is encrypted but no encryption key is set")
	}
	var sealed secret.Sealed
	if err := json.Unmarshal(raw, &sealed); err != nil {
		return "", fmt.Errorf("decoding a saved token: %w", err)
	}
	v, err := secret.Open(sealed, s.EncryptionKey)
	if err != nil {
		return "", fmt.Errorf("decrypting a saved token: %w", err)
	}
	return v, nil
}
