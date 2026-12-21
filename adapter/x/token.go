package x

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/autonomousminds/chat-go/internal/secret"
)

// Managed refresh timing.
const (
	// refreshMargin is how long before expiry a token is renewed.
	refreshMargin = time.Minute
	// defaultTokenLifetime is used when X does not say.
	defaultTokenLifetime = 2 * time.Hour
	// refreshLockTTL bounds how long one instance holds the refresh.
	refreshLockTTL = 30 * time.Second
	// refreshWait is how long an instance waits for another's refresh.
	refreshWait = 10 * time.Second
	refreshPoll = 200 * time.Millisecond
)

// tokenCache is the managed token in memory. Its mutex is held through a
// refresh, so concurrent calls share one: X rotates the refresh token on
// each refresh, and a second refresh with the old one would fail.
type tokenCache struct {
	mu    sync.Mutex
	token *managedToken
	// unsaved is set when a rotated token could not be saved; the next
	// call saves it again.
	unsaved bool
}

type managedToken struct {
	AccessToken  string
	RefreshToken string
	ExpiresAt    time.Time
}

func (t *managedToken) fresh(now time.Time) bool {
	return t != nil && t.AccessToken != "" && t.ExpiresAt.Sub(now) > refreshMargin
}

// accessToken returns the token for the next API call.
func (a *Adapter) accessToken(ctx context.Context) (string, error) {
	switch {
	case a.cfg.Token != nil:
		token, err := a.cfg.Token(ctx)
		if err != nil {
			return "", fmt.Errorf("x: getting an access token: %w", err)
		}
		return token, nil
	case a.cfg.ClientID != "":
		return a.managedAccessToken(ctx)
	}
	return a.cfg.AccessToken, nil
}

// managedAccessToken returns the managed token, renewing it when it is
// about to expire. The token lives in the Chat's state store, so every
// instance shares it; a state lock lets one instance refresh at a time
// while the others wait for its result.
func (a *Adapter) managedAccessToken(ctx context.Context) (string, error) {
	c := &a.tokens
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.token.fresh(time.Now()) {
		if c.unsaved {
			if err := a.saveToken(ctx, c.token); err != nil {
				return "", err
			}
			c.unsaved = false
		}
		return c.token.AccessToken, nil
	}
	host, err := a.hostOf()
	if err != nil {
		return "", err
	}
	state := host.State()
	deadline := time.Now().Add(refreshWait)
	for {
		stored, err := a.loadToken(ctx)
		if err != nil {
			return "", err
		}
		if stored.fresh(time.Now()) {
			c.token = stored
			return stored.AccessToken, nil
		}
		lock, err := state.AcquireLock(ctx, a.tokenKey(), refreshLockTTL)
		if err != nil {
			return "", fmt.Errorf("x: locking the token refresh: %w", err)
		}
		if lock != nil {
			// A lock that fails to release expires after refreshLockTTL.
			defer func() { _ = state.ReleaseLock(context.WithoutCancel(ctx), lock) }()
			// Another instance may have finished just before the lock.
			if stored, err = a.loadToken(ctx); err != nil {
				return "", err
			}
			if stored.fresh(time.Now()) {
				c.token = stored
				return stored.AccessToken, nil
			}
			refreshToken := a.cfg.RefreshToken
			if stored != nil && stored.RefreshToken != "" {
				refreshToken = stored.RefreshToken
			}
			token, err := a.refresh(ctx, refreshToken)
			if err != nil {
				return "", err
			}
			c.token = token
			if err := a.saveToken(ctx, token); err != nil {
				c.unsaved = true
				return "", err
			}
			c.unsaved = false
			return token.AccessToken, nil
		}
		if time.Now().After(deadline) {
			return "", fmt.Errorf("x: another instance is still refreshing the access token: %w", context.DeadlineExceeded)
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(refreshPoll):
		}
	}
}

// refresh trades a refresh token for a new access token and, as X rotates
// them, a new refresh token.
func (a *Adapter) refresh(ctx context.Context, refreshToken string) (*managedToken, error) {
	form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refreshToken}}
	if a.cfg.ClientSecret == "" {
		form.Set("client_id", a.cfg.ClientID)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.apiURL+"/2/oauth2/token", strings.NewReader(form.Encode()))
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrRefreshFailed, err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if a.cfg.ClientSecret != "" {
		req.SetBasicAuth(url.QueryEscape(a.cfg.ClientID), url.QueryEscape(a.cfg.ClientSecret))
	}
	now := time.Now()
	res, err := a.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrRefreshFailed, err)
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, maxResponseSize))
	if err != nil {
		return nil, fmt.Errorf("%w: reading response: %w", ErrRefreshFailed, err)
	}
	if res.StatusCode >= 300 {
		var e struct {
			Error       string `json:"error"`
			Description string `json:"error_description"`
		}
		_ = json.Unmarshal(data, &e) // the status is the error; the body only describes it
		return nil, fmt.Errorf("%w: HTTP %d %s (the refresh token may have been revoked or already rotated)", ErrRefreshFailed, res.StatusCode, firstNonEmpty(e.Description, e.Error))
	}
	var tok struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int64  `json:"expires_in"`
	}
	if err := json.Unmarshal(data, &tok); err != nil {
		return nil, fmt.Errorf("%w: decoding response: %w", ErrRefreshFailed, err)
	}
	if tok.AccessToken == "" {
		return nil, fmt.Errorf("%w: the response has no access token", ErrRefreshFailed)
	}
	lifetime := defaultTokenLifetime
	if tok.ExpiresIn > 0 {
		lifetime = time.Duration(tok.ExpiresIn) * time.Second
	}
	return &managedToken{
		AccessToken:  tok.AccessToken,
		RefreshToken: firstNonEmpty(tok.RefreshToken, refreshToken),
		ExpiresAt:    now.Add(lifetime),
	}, nil
}

// storedToken is the managed token as the TypeScript SDK stores it. The
// tokens are JSON strings, or sealed objects when encrypted.
type storedToken struct {
	AccessToken  json.RawMessage `json:"accessToken"`
	ExpiresAt    int64           `json:"expiresAt"` // Unix milliseconds
	RefreshToken json.RawMessage `json:"refreshToken"`
}

func (a *Adapter) tokenKey() string { return "x:oauth:" + a.cfg.ClientID }

// loadToken reads the managed token from the state store, or returns nil
// when none is saved.
func (a *Adapter) loadToken(ctx context.Context) (*managedToken, error) {
	host, err := a.hostOf()
	if err != nil {
		return nil, err
	}
	raw, err := host.State().Get(ctx, a.tokenKey())
	if err != nil {
		return nil, fmt.Errorf("x: reading the saved token: %w", err)
	}
	if raw == nil {
		return nil, nil
	}
	var s storedToken
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil, fmt.Errorf("x: decoding the saved token: %w", err)
	}
	t := &managedToken{ExpiresAt: time.UnixMilli(s.ExpiresAt)}
	if t.AccessToken, err = a.open(s.AccessToken); err != nil {
		return nil, err
	}
	if t.RefreshToken, err = a.open(s.RefreshToken); err != nil {
		return nil, err
	}
	return t, nil
}

// saveToken writes the managed token to the state store.
func (a *Adapter) saveToken(ctx context.Context, t *managedToken) error {
	host, err := a.hostOf()
	if err != nil {
		return err
	}
	s := storedToken{ExpiresAt: t.ExpiresAt.UnixMilli()}
	if s.AccessToken, err = a.seal(t.AccessToken); err != nil {
		return err
	}
	if s.RefreshToken, err = a.seal(t.RefreshToken); err != nil {
		return err
	}
	raw, err := json.Marshal(s)
	if err != nil {
		return err
	}
	if err := host.State().Set(ctx, a.tokenKey(), raw, 0); err != nil {
		return fmt.Errorf("x: saving the rotated token: %w", err)
	}
	return nil
}

// seal encodes a token for the state store, encrypted when there is a key.
func (a *Adapter) seal(token string) (json.RawMessage, error) {
	if a.key == nil {
		return json.Marshal(token)
	}
	sealed, err := secret.Seal(token, a.key)
	if err != nil {
		return nil, fmt.Errorf("x: encrypting a token: %w", err)
	}
	return json.Marshal(sealed)
}

// open decodes a token from the state store.
func (a *Adapter) open(raw json.RawMessage) (string, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return "", nil
	}
	if !secret.IsSealed(raw) {
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return "", fmt.Errorf("x: decoding a saved token: %w", err)
		}
		return s, nil
	}
	if a.key == nil {
		return "", errors.New("x: the saved token is encrypted but Config.EncryptionKey is not set")
	}
	var sealed secret.Sealed
	if err := json.Unmarshal(raw, &sealed); err != nil {
		return "", fmt.Errorf("x: decoding a saved token: %w", err)
	}
	s, err := secret.Open(sealed, a.key)
	if err != nil {
		return "", fmt.Errorf("x: decrypting a saved token: %w", err)
	}
	return s, nil
}
