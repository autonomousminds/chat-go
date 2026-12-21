package teams

import (
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	chat "github.com/autonomousminds/chat-go"
)

// tokenSource gets and caches the app's access tokens for outbound calls,
// with the OAuth client credentials grant.
type tokenSource struct {
	cfg   Config
	cloud Cloud
	http  *http.Client
	now   func() time.Time

	mu     sync.Mutex
	tokens map[string]accessToken // by scope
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
	s.mu.Lock()
	defer s.mu.Unlock()
	if t, ok := s.tokens[scope]; ok && s.now().Before(t.expires.Add(-tokenRefreshMargin)) {
		return t.value, nil
	}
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
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := s.http.Do(req)
	if err != nil {
		return "", &chat.PlatformError{Adapter: "teams", Op: "token", Err: err}
	}
	defer resp.Body.Close()
	var body struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
		Error       string `json:"error"`
		Description string `json:"error_description"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&body); err != nil {
		return "", &chat.PlatformError{Adapter: "teams", Op: "token", StatusCode: resp.StatusCode, Err: err}
	}
	if resp.StatusCode != http.StatusOK || body.AccessToken == "" {
		return "", &chat.PlatformError{Adapter: "teams", Op: "token", Code: body.Error, StatusCode: resp.StatusCode, Err: errors.New(body.Description)}
	}
	if s.tokens == nil {
		s.tokens = map[string]accessToken{}
	}
	s.tokens[scope] = accessToken{value: body.AccessToken, expires: s.now().Add(time.Duration(body.ExpiresIn) * time.Second)}
	return body.AccessToken, nil
}

// tokenVerifier checks the JSON Web Tokens Bot Framework signs inbound
// activities with.
type tokenVerifier struct {
	appID string
	cloud Cloud
	http  *http.Client
	now   func() time.Time

	mu      sync.Mutex
	keys    map[string]*rsa.PublicKey // by key ID
	fetched time.Time
}

// Key refresh: signing keys are refetched daily, and when a token names an
// unknown key, at most once per keyRefetchInterval.
const (
	keyMaxAge          = 24 * time.Hour
	keyRefetchInterval = 5 * time.Minute
	clockSkew          = 5 * time.Minute
)

// verify checks the bearer token of an inbound activity: its RS256
// signature against Bot Framework's keys, its issuer, its audience (the
// app), its lifetime, and that it was issued for the activity's service
// URL. Failures wrap chat.ErrUnauthorized.
func (v *tokenVerifier) verify(ctx context.Context, authorization, serviceURL string) error {
	raw, ok := strings.CutPrefix(authorization, "Bearer ")
	if !ok || raw == "" {
		return fmt.Errorf("%w: no bearer token", chat.ErrUnauthorized)
	}
	parts := strings.Split(raw, ".")
	if len(parts) != 3 {
		return fmt.Errorf("%w: malformed token", chat.ErrUnauthorized)
	}
	var header struct {
		Alg string `json:"alg"`
		Kid string `json:"kid"`
	}
	if err := decodeSegment(parts[0], &header); err != nil {
		return fmt.Errorf("%w: token header: %v", chat.ErrUnauthorized, err)
	}
	if header.Alg != "RS256" {
		return fmt.Errorf("%w: token algorithm %q", chat.ErrUnauthorized, header.Alg)
	}
	key, err := v.key(ctx, header.Kid)
	if err != nil {
		return err
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return fmt.Errorf("%w: token signature: %v", chat.ErrUnauthorized, err)
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(key, crypto.SHA256, digest[:], sig); err != nil {
		return fmt.Errorf("%w: token signature: %v", chat.ErrUnauthorized, err)
	}
	var claims struct {
		Iss        string   `json:"iss"`
		Aud        audience `json:"aud"`
		Exp        int64    `json:"exp"`
		Nbf        int64    `json:"nbf"`
		ServiceURL string   `json:"serviceurl"`
	}
	if err := decodeSegment(parts[1], &claims); err != nil {
		return fmt.Errorf("%w: token claims: %v", chat.ErrUnauthorized, err)
	}
	now := v.now()
	switch {
	case claims.Iss != v.cloud.TokenIssuer:
		return fmt.Errorf("%w: token issuer %q", chat.ErrUnauthorized, claims.Iss)
	case !slices.ContainsFunc(claims.Aud, v.isAudience):
		return fmt.Errorf("%w: token audience %q", chat.ErrUnauthorized, claims.Aud)
	case claims.Exp == 0 || now.After(time.Unix(claims.Exp, 0).Add(clockSkew)):
		return fmt.Errorf("%w: token expired", chat.ErrUnauthorized)
	case claims.Nbf != 0 && now.Add(clockSkew).Before(time.Unix(claims.Nbf, 0)):
		return fmt.Errorf("%w: token not yet valid", chat.ErrUnauthorized)
	case serviceURL != "" && normalizeServiceURL(claims.ServiceURL) != normalizeServiceURL(serviceURL):
		return fmt.Errorf("%w: token issued for service URL %q, not %q", chat.ErrUnauthorized, claims.ServiceURL, serviceURL)
	}
	return nil
}

func (v *tokenVerifier) isAudience(aud string) bool {
	return aud == v.appID || aud == "api://botid-"+v.appID || aud == "api://"+v.appID
}

// key returns the signing key with the given ID, fetching the key set when
// it is old or lacks the key.
func (v *tokenVerifier) key(ctx context.Context, kid string) (*rsa.PublicKey, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	now := v.now()
	key, ok := v.keys[kid]
	stale := now.Sub(v.fetched) > keyMaxAge
	if ok && !stale {
		return key, nil
	}
	if !stale && now.Sub(v.fetched) < keyRefetchInterval {
		return nil, fmt.Errorf("%w: unknown signing key %q", chat.ErrUnauthorized, kid)
	}
	keys, err := v.fetchKeys(ctx)
	if err != nil {
		if ok {
			return key, nil // keep using a known key while the endpoint is down
		}
		return nil, err
	}
	v.keys, v.fetched = keys, now
	if key, ok = keys[kid]; !ok {
		return nil, fmt.Errorf("%w: unknown signing key %q", chat.ErrUnauthorized, kid)
	}
	return key, nil
}

// fetchKeys downloads Bot Framework's signing keys. Their URL sits next to
// the OpenID metadata, as the Teams SDK finds it.
func (v *tokenVerifier) fetchKeys(ctx context.Context) (map[string]*rsa.PublicKey, error) {
	keysURL := strings.TrimSuffix(v.cloud.OpenIDMetadataURL, "/openidconfiguration") + "/keys"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, keysURL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := v.http.Do(req)
	if err != nil {
		return nil, &chat.PlatformError{Adapter: "teams", Op: "signing keys", Err: err}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, &chat.PlatformError{Adapter: "teams", Op: "signing keys", StatusCode: resp.StatusCode}
	}
	var set struct {
		Keys []struct {
			Kty string `json:"kty"`
			Kid string `json:"kid"`
			N   string `json:"n"`
			E   string `json:"e"`
		} `json:"keys"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&set); err != nil {
		return nil, &chat.PlatformError{Adapter: "teams", Op: "signing keys", Err: err}
	}
	keys := map[string]*rsa.PublicKey{}
	for _, k := range set.Keys {
		if k.Kty != "RSA" {
			continue
		}
		n, err1 := base64.RawURLEncoding.DecodeString(k.N)
		e, err2 := base64.RawURLEncoding.DecodeString(k.E)
		if err1 != nil || err2 != nil || len(e) > 4 {
			continue
		}
		keys[k.Kid] = &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: int(new(big.Int).SetBytes(e).Int64())}
	}
	return keys, nil
}

// audience is a JWT aud claim, a string or a list of strings.
type audience []string

func (a *audience) UnmarshalJSON(b []byte) error {
	var one string
	if err := json.Unmarshal(b, &one); err == nil {
		*a = audience{one}
		return nil
	}
	var many []string
	err := json.Unmarshal(b, &many)
	*a = many
	return err
}

func decodeSegment(seg string, v any) error {
	b, err := base64.RawURLEncoding.DecodeString(seg)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

// normalizeServiceURL compares service URLs without case or a trailing
// slash.
func normalizeServiceURL(s string) string {
	return strings.ToLower(strings.TrimRight(s, "/"))
}
