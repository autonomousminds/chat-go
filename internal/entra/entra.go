// Package entra gets access tokens from Microsoft Entra ID for an app that acts
// as itself, with the OAuth client credentials grant.
package entra

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/internal/retry"
)

// DefaultLoginURL is Entra ID's token endpoint for the global cloud.
const DefaultLoginURL = "https://login.microsoftonline.com"

// Source gets and caches an app's access tokens. Create one with New.
type Source struct {
	cfg Config

	// lock guards tokens. It is a channel, not a mutex, so that a caller
	// waiting while another gets a token can give up when its context ends.
	lock   chan struct{}
	tokens map[string]accessToken // by scope
}

// Config describes the app.
type Config struct {
	// Adapter names the adapter in errors, such as "teams".
	Adapter string
	// LoginURL is the token endpoint's origin, such as DefaultLoginURL.
	LoginURL     string
	TenantID     string
	ClientID     string
	ClientSecret string
	HTTP         *http.Client
	Now          func() time.Time
}

// New returns a Source for the app cfg describes.
func New(cfg Config) *Source {
	return &Source{cfg: cfg, lock: make(chan struct{}, 1), tokens: map[string]accessToken{}}
}

// Token returns an access token for scope.
func (s *Source) Token(ctx context.Context, scope string) (string, error) {
	return retry.Token(ctx, func(ctx context.Context) (string, error) { return s.cached(ctx, scope) })
}

type accessToken struct {
	value   string
	expires time.Time
}

// refreshMargin renews a token this long before it expires.
const refreshMargin = 5 * time.Minute

// cached returns the token kept for scope, or fetches one when it is about to
// expire.
func (s *Source) cached(ctx context.Context, scope string) (string, error) {
	select {
	case s.lock <- struct{}{}:
		defer func() { <-s.lock }()
	case <-ctx.Done():
		return "", ctx.Err()
	}
	old := s.tokens[scope]
	if s.cfg.Now().Before(old.expires.Add(-refreshMargin)) {
		return old.value, nil
	}
	t, err := s.fetch(ctx, scope)
	if err != nil && s.cfg.Now().Before(old.expires) {
		return old.value, nil // it is still good, and the next call tries again
	}
	if err != nil {
		return "", err
	}
	s.tokens[scope] = t
	return t.value, nil
}

// fetch gets a new access token for scope.
func (s *Source) fetch(ctx context.Context, scope string) (accessToken, error) {
	form := url.Values{
		"grant_type":    {"client_credentials"},
		"client_id":     {s.cfg.ClientID},
		"client_secret": {s.cfg.ClientSecret},
		"scope":         {scope},
	}
	endpoint := s.cfg.LoginURL + "/" + url.PathEscape(s.cfg.TenantID) + "/oauth2/v2.0/token"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return accessToken{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := s.cfg.HTTP.Do(req)
	if err != nil {
		return accessToken{}, &chat.PlatformError{Adapter: s.cfg.Adapter, Op: "token", Err: err}
	}
	defer resp.Body.Close()
	var body struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
		Error       string `json:"error"`
		Description string `json:"error_description"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&body); err != nil {
		return accessToken{}, &chat.PlatformError{Adapter: s.cfg.Adapter, Op: "token", StatusCode: resp.StatusCode, Err: err}
	}
	if resp.StatusCode != http.StatusOK || body.AccessToken == "" {
		return accessToken{}, &chat.PlatformError{Adapter: s.cfg.Adapter, Op: "token", Code: body.Error, StatusCode: resp.StatusCode, Err: errors.New(body.Description)}
	}
	return accessToken{value: body.AccessToken, expires: s.cfg.Now().Add(time.Duration(body.ExpiresIn) * time.Second)}, nil
}
