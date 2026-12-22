// Package jwt verifies and signs the RS256 JSON Web Tokens that platforms
// use to authenticate webhooks and service accounts.
//
// It covers only what the adapters need: RS256 signatures, keys published
// as a JSON Web Key Set or as X.509 certificates, and an aud claim that is a
// string or a list. Claims other than the signature are the caller's to
// check, since each platform names its issuers and audiences differently.
package jwt

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"time"

	chat "github.com/autonomousminds/chat-go"
)

// ClockSkew is how far a token's exp and nbf claims may be off from the
// local clock.
const ClockSkew = 5 * time.Minute

// Verify checks raw's RS256 signature against the key its header names and
// decodes its claims into claims. It returns the key that signed the token.
// Token errors wrap chat.ErrUnauthorized; an error fetching keys is returned
// as it is.
func Verify(ctx context.Context, raw string, keys KeySource, claims any) (*Key, error) {
	parts := strings.Split(raw, ".")
	if len(parts) != 3 {
		return nil, fmt.Errorf("%w: malformed token", chat.ErrUnauthorized)
	}
	var header struct {
		Alg string `json:"alg"`
		Kid string `json:"kid"`
	}
	if err := decodeSegment(parts[0], &header); err != nil {
		return nil, fmt.Errorf("%w: token header: %w", chat.ErrUnauthorized, err)
	}
	if header.Alg != "RS256" {
		return nil, fmt.Errorf("%w: token algorithm %q", chat.ErrUnauthorized, header.Alg)
	}
	key, err := keys.Key(ctx, header.Kid)
	if err != nil {
		return nil, err
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return nil, fmt.Errorf("%w: token signature: %w", chat.ErrUnauthorized, err)
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(key.Public, crypto.SHA256, digest[:], sig); err != nil {
		return nil, fmt.Errorf("%w: token signature: %w", chat.ErrUnauthorized, err)
	}
	if err := decodeSegment(parts[1], claims); err != nil {
		return nil, fmt.Errorf("%w: token claims: %w", chat.ErrUnauthorized, err)
	}
	return key, nil
}

// CheckLifetime reports an error wrapping chat.ErrUnauthorized when now is
// after exp or before nbf, allowing ClockSkew either way. A zero exp is an
// error; a zero nbf is not checked.
func CheckLifetime(now time.Time, exp, nbf int64) error {
	switch {
	case exp == 0 || now.After(time.Unix(exp, 0).Add(ClockSkew)):
		return fmt.Errorf("%w: token expired", chat.ErrUnauthorized)
	case nbf != 0 && now.Add(ClockSkew).Before(time.Unix(nbf, 0)):
		return fmt.Errorf("%w: token not yet valid", chat.ErrUnauthorized)
	}
	return nil
}

// Sign returns a compact RS256 token of claims, with kid in its header when
// it is not empty.
func Sign(key *rsa.PrivateKey, kid string, claims any) (string, error) {
	header := map[string]string{"alg": "RS256", "typ": "JWT"}
	if kid != "" {
		header["kid"] = kid
	}
	h, err := json.Marshal(header)
	if err != nil {
		return "", err
	}
	c, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	signed := base64.RawURLEncoding.EncodeToString(h) + "." + base64.RawURLEncoding.EncodeToString(c)
	digest := sha256.Sum256([]byte(signed))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
	if err != nil {
		return "", err
	}
	return signed + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

// ParsePrivateKey reads an RSA private key in PEM form, PKCS #8 or PKCS #1,
// as service account key files hold it.
func ParsePrivateKey(pemKey string) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode([]byte(pemKey))
	if block == nil {
		return nil, errors.New("jwt: private key is not PEM")
	}
	if key, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return key, nil
	}
	key, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("jwt: private key: %w", err)
	}
	rsaKey, ok := key.(*rsa.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("jwt: private key is %T, not RSA", key)
	}
	return rsaKey, nil
}

// Audience is an aud claim, which is a string or a list of strings.
type Audience []string

// UnmarshalJSON accepts a string or a list of strings.
func (a *Audience) UnmarshalJSON(b []byte) error {
	var one string
	if err := json.Unmarshal(b, &one); err == nil {
		*a = Audience{one}
		return nil
	}
	var many []string
	err := json.Unmarshal(b, &many)
	*a = many
	return err
}

// A KeySource finds the public key that signed a token by the token's key
// ID.
type KeySource interface {
	Key(ctx context.Context, kid string) (*Key, error)
}

// Key is a published signing key.
type Key struct {
	Public *rsa.PublicKey
	// Endorsements are what the publisher vouches the key for, from a JWKS
	// key's "endorsements" member, such as the Bot Framework channels
	// ("msteams") whose tokens it may sign.
	Endorsements []string
}

// Format is how a KeySet's URL publishes its keys.
type Format int

const (
	// JWKS is a JSON Web Key Set: {"keys": [{"kid", "kty", "n", "e"}, …]}.
	JWKS Format = iota
	// X509 is a JSON object of key IDs to PEM certificates, as Google
	// publishes service account keys.
	X509
)

// KeySet is a KeySource that downloads keys from URL and caches them. Keys
// are refetched once they are MaxAge old, and when a token names an
// unknown key, at most once per RefetchInterval. A known key stays in use
// while the URL cannot be reached.
//
// Callers that need the keys at the same time share one download, which
// goes on when the caller that started it gives up.
type KeySet struct {
	// URL publishes the keys.
	URL string
	// Format is the URL's format.
	Format Format
	// Adapter names the adapter in fetch errors.
	Adapter string
	// HTTP fetches the keys. Nil means http.DefaultClient.
	HTTP *http.Client
	// MaxAge is how long keys are used before they are refetched. Zero means
	// 24 hours.
	MaxAge time.Duration
	// RefetchInterval limits refetches for unknown keys. Zero means five
	// minutes.
	RefetchInterval time.Duration
	// Now is the clock. Nil means time.Now.
	Now func() time.Time

	mu       sync.Mutex
	keys     map[string]*Key
	fetched  time.Time
	download *download // the running or last one, nil before the first
}

const (
	// fetchTimeout limits one download.
	fetchTimeout = 10 * time.Second
	// retryInterval is how long a failed download's error is returned before
	// the next attempt.
	retryInterval = 5 * time.Second
)

// Key returns the key with ID kid. An unknown key wraps
// chat.ErrUnauthorized.
func (s *KeySet) Key(ctx context.Context, kid string) (*Key, error) {
	s.mu.Lock()
	now := s.now()
	key, ok := s.keys[kid]
	age := now.Sub(s.fetched)
	stale := age > orDefault(s.MaxAge, 24*time.Hour)
	if ok && !stale {
		s.mu.Unlock()
		return key, nil
	}
	if !stale && age < orDefault(s.RefetchInterval, 5*time.Minute) {
		s.mu.Unlock()
		return nil, unknownKey(kid)
	}
	d := s.download
	if d == nil || d.finished() && (d.err == nil || now.Sub(d.started) >= retryInterval) {
		d = &download{started: now, done: make(chan struct{})}
		s.download = d
		go s.run(context.WithoutCancel(ctx), d)
	}
	s.mu.Unlock()

	select {
	case <-d.done:
	case <-ctx.Done():
		return nil, context.Cause(ctx)
	}
	if d.err != nil {
		if ok {
			return key, nil
		}
		return nil, d.err
	}
	if key, ok = d.keys[kid]; !ok {
		return nil, unknownKey(kid)
	}
	return key, nil
}

// download is one download of the keys.
type download struct {
	started time.Time
	done    chan struct{} // closed once keys and err are set
	keys    map[string]*Key
	err     error
}

func (d *download) finished() bool {
	select {
	case <-d.done:
		return true
	default:
		return false
	}
}

func (s *KeySet) run(ctx context.Context, d *download) {
	defer close(d.done)
	ctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()
	if d.keys, d.err = s.fetch(ctx); d.err != nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.keys, s.fetched = d.keys, d.started
}

func unknownKey(kid string) error {
	return fmt.Errorf("%w: unknown signing key %q", chat.ErrUnauthorized, kid)
}

func (s *KeySet) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *KeySet) fetch(ctx context.Context) (map[string]*Key, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.URL, nil)
	if err != nil {
		return nil, err
	}
	client := s.HTTP
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, &chat.PlatformError{Adapter: s.Adapter, Op: "signing keys", Err: err}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, &chat.PlatformError{Adapter: s.Adapter, Op: "signing keys", StatusCode: resp.StatusCode}
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, &chat.PlatformError{Adapter: s.Adapter, Op: "signing keys", Err: err}
	}
	var keys map[string]*Key
	if s.Format == X509 {
		keys, err = parseCertificates(body)
	} else {
		keys, err = parseJWKS(body)
	}
	if err != nil {
		return nil, &chat.PlatformError{Adapter: s.Adapter, Op: "signing keys", Err: err}
	}
	return keys, nil
}

func parseJWKS(body []byte) (map[string]*Key, error) {
	var set struct {
		Keys []struct {
			Kty          string   `json:"kty"`
			Kid          string   `json:"kid"`
			N            string   `json:"n"`
			E            string   `json:"e"`
			Endorsements []string `json:"endorsements"`
		} `json:"keys"`
	}
	if err := json.Unmarshal(body, &set); err != nil {
		return nil, err
	}
	keys := map[string]*Key{}
	for _, k := range set.Keys {
		if k.Kty != "RSA" {
			continue
		}
		n, err1 := base64.RawURLEncoding.DecodeString(k.N)
		e, err2 := base64.RawURLEncoding.DecodeString(k.E)
		if err1 != nil || err2 != nil || len(e) > 4 {
			continue
		}
		public := &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: int(new(big.Int).SetBytes(e).Int64())}
		keys[k.Kid] = &Key{Public: public, Endorsements: k.Endorsements}
	}
	return keys, nil
}

func parseCertificates(body []byte) (map[string]*Key, error) {
	var certs map[string]string
	if err := json.Unmarshal(body, &certs); err != nil {
		return nil, err
	}
	keys := map[string]*Key{}
	for kid, certPEM := range certs {
		block, _ := pem.Decode([]byte(certPEM))
		if block == nil {
			continue
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			continue
		}
		if public, ok := cert.PublicKey.(*rsa.PublicKey); ok {
			keys[kid] = &Key{Public: public}
		}
	}
	return keys, nil
}

func decodeSegment(seg string, v any) error {
	b, err := base64.RawURLEncoding.DecodeString(seg)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

func orDefault(d, fallback time.Duration) time.Duration {
	if d == 0 {
		return fallback
	}
	return d
}
