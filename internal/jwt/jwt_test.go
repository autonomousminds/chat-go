package jwt

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	chat "github.com/autonomousminds/chat-go"
)

func TestVerify(t *testing.T) {
	key := newKey(t)
	keys := fixedKeys{"k1": {Public: &key.PublicKey}}
	token, err := Sign(key, "k1", map[string]any{"iss": "me"})
	if err != nil {
		t.Fatal(err)
	}
	var claims struct{ Iss string }
	if _, err := Verify(t.Context(), token, keys, &claims); err != nil || claims.Iss != "me" {
		t.Fatalf("Verify = %v, claims %+v", err, claims)
	}
	parts := strings.Split(token, ".")
	forged := base64.RawURLEncoding.EncodeToString([]byte(`{"iss":"you"}`))
	other, err := Sign(newKey(t), "k1", map[string]any{"iss": "me"})
	if err != nil {
		t.Fatal(err)
	}
	unsigned := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none","kid":"k1"}`))
	symmetric := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","kid":"k1"}`))
	for name, bad := range map[string]string{
		"empty":              "",
		"two parts":          parts[0] + "." + parts[1],
		"header not base64":  "!." + parts[1] + "." + parts[2],
		"changed claims":     parts[0] + "." + forged + "." + parts[2],
		"no signature":       parts[0] + "." + parts[1] + ".",
		"another key":        other,
		"algorithm none":     unsigned + "." + parts[1] + ".",
		"algorithm HS256":    symmetric + "." + parts[1] + "." + parts[2],
		"signature not text": parts[0] + "." + parts[1] + ".!",
	} {
		if _, err := Verify(t.Context(), bad, keys, &claims); !errors.Is(err, chat.ErrUnauthorized) {
			t.Errorf("%s: error = %v, want ErrUnauthorized", name, err)
		}
	}
}

func TestCheckLifetime(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	at := func(d time.Duration) int64 { return now.Add(d).Unix() }
	for _, tt := range []struct {
		name     string
		exp, nbf int64
		ok       bool
	}{
		{"valid", at(time.Hour), at(-time.Hour), true},
		{"no nbf", at(time.Hour), 0, true},
		{"expired within the skew", at(-ClockSkew), 0, true},
		{"expired", at(-ClockSkew - time.Second), 0, false},
		{"no exp", 0, 0, false},
		{"early within the skew", at(time.Hour), at(ClockSkew), true},
		{"too early", at(time.Hour), at(ClockSkew + time.Second), false},
	} {
		if err := CheckLifetime(now, tt.exp, tt.nbf); (err == nil) != tt.ok {
			t.Errorf("%s: %v", tt.name, err)
		}
	}
}

func TestKeySetSharesOneDownload(t *testing.T) {
	srv := newKeyServer(t)
	set := &KeySet{URL: srv.URL}
	var wg sync.WaitGroup
	// The caller that starts the download gives up; the others still get it.
	ctx, cancel := context.WithCancel(t.Context())
	wg.Go(func() {
		if _, err := set.Key(ctx, "k1"); !errors.Is(err, context.Canceled) {
			t.Errorf("caller that gave up: %v", err)
		}
	})
	<-srv.asked
	cancel()
	for range 5 {
		wg.Go(func() {
			if key, err := set.Key(t.Context(), "k1"); err != nil || key.Public == nil {
				t.Errorf("Key = %v, %v", key, err)
			}
		})
	}
	time.Sleep(10 * time.Millisecond)
	close(srv.release)
	wg.Wait()
	if n := srv.requests.Load(); n != 1 {
		t.Errorf("%d downloads, want 1", n)
	}
}

func TestKeySetRefetching(t *testing.T) {
	srv := newKeyServer(t)
	close(srv.release)
	now := time.Unix(1_000_000, 0)
	set := &KeySet{URL: srv.URL, Adapter: "test", Now: func() time.Time { return now }}
	step := func(name string, wait time.Duration, kid string, down bool, want error, requests int32) {
		t.Helper()
		now = now.Add(wait)
		srv.down.Store(down)
		before := srv.requests.Load()
		_, err := set.Key(t.Context(), kid)
		if (want == nil) != (err == nil) || !errors.Is(err, want) {
			t.Errorf("%s: error = %v, want %v", name, err, want)
		}
		if got := srv.requests.Load() - before; got != requests {
			t.Errorf("%s: %d downloads, want %d", name, got, requests)
		}
	}
	unavailable := &chat.PlatformError{}
	if _, err := func() (*Key, error) { srv.down.Store(true); return set.Key(t.Context(), "k1") }(); !errors.As(err, &unavailable) || unavailable.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("no keys yet: %v", err)
	}
	if _, err := set.Key(t.Context(), "k1"); err == nil || srv.requests.Load() != 1 {
		t.Errorf("right after a failure: %v after %d downloads, want the error again without another", err, srv.requests.Load())
	}
	step("the failure is over", retryInterval, "k1", false, nil, 1)
	step("cached", time.Hour, "k1", false, nil, 0)
	step("unknown key", 0, "k9", false, chat.ErrUnauthorized, 1)
	step("unknown key again", time.Minute, "k9", false, chat.ErrUnauthorized, 0)
	step("old keys, server down", 25*time.Hour, "k1", true, nil, 1)
	step("old keys, server back", retryInterval, "k1", false, nil, 1)
}

func TestX509Keys(t *testing.T) {
	keys, err := parseCertificates([]byte(`{"a":"not PEM","b":"-----BEGIN CERTIFICATE-----\nAAAA\n-----END CERTIFICATE-----\n"}`))
	if err != nil || len(keys) != 0 {
		t.Errorf("unreadable certificates: %v, %v", keys, err)
	}
	if _, err := parseCertificates([]byte(`[]`)); err == nil {
		t.Error("an array was accepted")
	}
}

// A key that cannot be read does not take the others with it.
func TestUnreadableKeysAreLeftOut(t *testing.T) {
	keys, err := parseJWKS([]byte(`{"keys":[
		{"kty":"RSA","kid":"good","n":"AQAB","e":"AQAB"},
		{"kty":"EC","kid":"another kind","n":"AQAB","e":"AQAB"},
		{"kty":"RSA","kid":"bad modulus","n":"!","e":"AQAB"},
		{"kty":"RSA","kid":"bad exponent","n":"AQAB","e":"!"},
		{"kty":"RSA","kid":"long exponent","n":"AQAB","e":"AQABAQAB"}]}`))
	if err != nil || len(keys) != 1 || keys["good"] == nil || keys["good"].Public.E != 65537 {
		t.Errorf("keys %v, %v; want only the good one", keys, err)
	}
}

func TestCertificates(t *testing.T) {
	key := newKey(t)
	template := &x509.Certificate{SerialNumber: big.NewInt(1)}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(map[string]string{"k1": string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(body) }))
	t.Cleanup(srv.Close)
	got, err := (&KeySet{URL: srv.URL, Format: X509, Adapter: "test"}).Key(t.Context(), "k1")
	if err != nil || !got.Public.Equal(&key.PublicKey) {
		t.Errorf("Key = %+v, %v", got, err)
	}
	if _, err := (&KeySet{URL: srv.URL + "/\x7f", Adapter: "test"}).Key(t.Context(), "k1"); err == nil {
		t.Error("a key came from an impossible URL")
	}
}

func TestParsePrivateKey(t *testing.T) {
	key := newKey(t)
	pkcs8, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	_, ed, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	other, err := x509.MarshalPKCS8PrivateKey(ed)
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name string
		der  []byte
		ok   bool
	}{
		{"PKCS #1", x509.MarshalPKCS1PrivateKey(key), true},
		{"PKCS #8", pkcs8, true},
		{"not RSA", other, false},
		{"damaged", []byte("x"), false},
	} {
		got, err := ParsePrivateKey(string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: tt.der})))
		if (err == nil) != tt.ok || tt.ok && !got.Equal(key) {
			t.Errorf("%s: %v", tt.name, err)
		}
	}
	if _, err := ParsePrivateKey("not PEM"); err == nil {
		t.Error("read a key that is not PEM")
	}
}

func TestAudience(t *testing.T) {
	for in, want := range map[string]string{`"a"`: "[a]", `["a","b"]`: "[a b]"} {
		var a Audience
		if err := json.Unmarshal([]byte(in), &a); err != nil || fmt.Sprint(a) != want {
			t.Errorf("%s: %v, %v", in, a, err)
		}
	}
	var a Audience
	if err := json.Unmarshal([]byte(`1`), &a); err == nil {
		t.Error("a number was accepted")
	}
}

type fixedKeys map[string]*Key

func (k fixedKeys) Key(_ context.Context, kid string) (*Key, error) { return k[kid], nil }

// keyServer publishes the key "k1" once released.
type keyServer struct {
	*httptest.Server
	asked    chan struct{} // one value per request
	release  chan struct{}
	down     atomic.Bool
	requests atomic.Int32
}

func newKeyServer(t *testing.T) *keyServer {
	s := &keyServer{asked: make(chan struct{}, 100), release: make(chan struct{})}
	public := newKey(t).PublicKey
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		s.requests.Add(1)
		s.asked <- struct{}{}
		<-s.release
		if s.down.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		fmt.Fprintf(w, `{"keys":[{"kty":"RSA","kid":"k1","n":%q,"e":%q},{"kty":"EC","kid":"ec"},{"kty":"RSA","kid":"bad","n":"!"}]}`,
			base64.RawURLEncoding.EncodeToString(public.N.Bytes()), base64.RawURLEncoding.EncodeToString(big.NewInt(int64(public.E)).Bytes()))
	}))
	t.Cleanup(s.Close)
	return s
}

func newKey(t *testing.T) *rsa.PrivateKey {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return key
}
