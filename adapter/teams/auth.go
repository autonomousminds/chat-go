package teams

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/internal/jwt"
	"github.com/autonomousminds/chat-go/internal/retry"
)

// tokenSource gets and caches the app's access tokens for outbound calls,
// with the OAuth client credentials grant.
type tokenSource struct {
	cfg   Config
	cloud Cloud
	http  *http.Client
	now   func() time.Time

	// lock guards tokens. It is a channel, not a mutex, so that a caller
	// waiting while another gets a token can give up when its context ends.
	lock   chan struct{}
	tokens map[string]accessToken // by scope
}

func newTokenSource(cfg Config, cloud Cloud, httpClient *http.Client, now func() time.Time) *tokenSource {
	return &tokenSource{cfg: cfg, cloud: cloud, http: httpClient, now: now, lock: make(chan struct{}, 1), tokens: map[string]accessToken{}}
}

type accessToken struct {
	value   string
	expires time.Time
}

// tokenRefreshMargin renews a token this long before it expires.
const tokenRefreshMargin = 5 * time.Minute

// token returns an access token for scope.
func (s *tokenSource) token(ctx context.Context, scope string) (string, error) {
	if s.cfg.Token != nil {
		t, err := s.cfg.Token(ctx, scope, s.cfg.AppTenantID)
		if err != nil {
			return "", fmt.Errorf("teams: getting a token for %s: %w", scope, err)
		}
		return t, nil
	}
	return retry.Token(ctx, func(ctx context.Context) (string, error) { return s.cached(ctx, scope) })
}

// cached returns the token kept for scope, or fetches one when it is about to
// expire.
func (s *tokenSource) cached(ctx context.Context, scope string) (string, error) {
	select {
	case s.lock <- struct{}{}:
		defer func() { <-s.lock }()
	case <-ctx.Done():
		return "", ctx.Err()
	}
	old := s.tokens[scope]
	if s.now().Before(old.expires.Add(-tokenRefreshMargin)) {
		return old.value, nil
	}
	t, err := s.fetch(ctx, scope)
	if err != nil && s.now().Before(old.expires) {
		return old.value, nil // it is still good, and the next call tries again
	}
	if err != nil {
		return "", err
	}
	s.tokens[scope] = t
	return t.value, nil
}

// fetch gets a new access token for scope.
func (s *tokenSource) fetch(ctx context.Context, scope string) (accessToken, error) {
	tenant := s.cfg.AppTenantID
	if tenant == "" {
		tenant = s.cloud.LoginTenant
	}
	form := url.Values{
		"grant_type":    {"client_credentials"},
		"client_id":     {s.cfg.AppID},
		"client_secret": {s.cfg.AppPassword},
		"scope":         {scope},
	}
	endpoint := s.cloud.LoginEndpoint + "/" + url.PathEscape(tenant) + "/oauth2/v2.0/token"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return accessToken{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := s.http.Do(req)
	if err != nil {
		return accessToken{}, &chat.PlatformError{Adapter: "teams", Op: "token", Err: err}
	}
	defer resp.Body.Close()
	var body struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
		Error       string `json:"error"`
		Description string `json:"error_description"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&body); err != nil {
		return accessToken{}, &chat.PlatformError{Adapter: "teams", Op: "token", StatusCode: resp.StatusCode, Err: err}
	}
	if resp.StatusCode != http.StatusOK || body.AccessToken == "" {
		return accessToken{}, &chat.PlatformError{Adapter: "teams", Op: "token", Code: body.Error, StatusCode: resp.StatusCode, Err: errors.New(body.Description)}
	}
	return accessToken{value: body.AccessToken, expires: s.now().Add(time.Duration(body.ExpiresIn) * time.Second)}, nil
}

// tokenVerifier checks the JSON Web Tokens Bot Framework signs inbound
// activities with.
type tokenVerifier struct {
	appID string
	cloud Cloud
	keys  *jwt.KeySet
	now   func() time.Time
}

func newTokenVerifier(appID string, cloud Cloud, httpClient *http.Client, now func() time.Time) *tokenVerifier {
	// The key set's URL sits next to the OpenID metadata, as the Teams SDK
	// finds it.
	keysURL := strings.TrimSuffix(cloud.OpenIDMetadataURL, "/openidconfiguration") + "/keys"
	return &tokenVerifier{
		appID: appID,
		cloud: cloud,
		keys:  &jwt.KeySet{URL: keysURL, Adapter: "teams", HTTP: httpClient, Now: now},
		now:   now,
	}
}

// verify checks the bearer token of an inbound activity: its RS256
// signature against Bot Framework's keys, that the key is endorsed for the
// activity's channel, its issuer, its audience (the app), its lifetime, and
// that it was issued for the activity's service URL. A bad token gives an
// error wrapping chat.ErrUnauthorized; not being able to fetch the keys does
// not.
//
// See https://learn.microsoft.com/azure/bot-service/rest-api/bot-framework-rest-connector-authentication#connector-to-bot
func (v *tokenVerifier) verify(ctx context.Context, authorization, serviceURL, channelID string) error {
	raw, ok := strings.CutPrefix(authorization, "Bearer ")
	if !ok || raw == "" {
		return fmt.Errorf("%w: no bearer token", chat.ErrUnauthorized)
	}
	var claims struct {
		Iss        string       `json:"iss"`
		Aud        jwt.Audience `json:"aud"`
		Exp        int64        `json:"exp"`
		Nbf        int64        `json:"nbf"`
		ServiceURL string       `json:"serviceurl"`
	}
	key, err := jwt.Verify(ctx, raw, v.keys, &claims)
	if err != nil {
		return err
	}
	switch {
	case channelID != "" && !slices.Contains(key.Endorsements, channelID):
		return fmt.Errorf("%w: signing key is not endorsed for channel %q", chat.ErrUnauthorized, channelID)
	case claims.Iss != v.cloud.TokenIssuer:
		return fmt.Errorf("%w: token issuer %q", chat.ErrUnauthorized, claims.Iss)
	case !slices.ContainsFunc(claims.Aud, v.isAudience):
		return fmt.Errorf("%w: token audience %q", chat.ErrUnauthorized, claims.Aud)
	case serviceURL != "" && normalizeServiceURL(claims.ServiceURL) != normalizeServiceURL(serviceURL):
		return fmt.Errorf("%w: token issued for service URL %q, not %q", chat.ErrUnauthorized, claims.ServiceURL, serviceURL)
	}
	return jwt.CheckLifetime(v.now(), claims.Exp, claims.Nbf)
}

func (v *tokenVerifier) isAudience(aud string) bool {
	return aud == v.appID || aud == "api://botid-"+v.appID || aud == "api://"+v.appID
}

// normalizeServiceURL compares service URLs without case or a trailing
// slash.
func normalizeServiceURL(s string) string {
	return strings.ToLower(strings.TrimRight(s, "/"))
}
