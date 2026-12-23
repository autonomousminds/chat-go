package gchat

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/autonomousminds/chat-go/internal/oneshot"
)

// Tokens are renewed early. When that fails, the old one still works.
func TestFailedRenewalKeepsAValidToken(t *testing.T) {
	down := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if down {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		_, _ = io.WriteString(w, `{"access_token":"bot-token","expires_in":3600}`)
	}))
	defer srv.Close()
	now := time.Now()
	tokens := newTokenSource(Config{}, srv.Client(), func() time.Time { return now })
	if err := tokens.load(serviceAccount(t, srv.URL)); err != nil {
		t.Fatal(err)
	}
	if _, err := tokens.token(t.Context(), botScopes, ""); err != nil {
		t.Fatal(err)
	}
	down = true
	now = now.Add(time.Hour - time.Minute)
	if token, err := tokens.token(t.Context(), botScopes, ""); err != nil || token != "bot-token" {
		t.Errorf("a minute before it expires: %q, %v", token, err)
	}
	now = now.Add(2 * time.Minute)
	if _, err := tokens.token(oneshot.Context(t.Context()), botScopes, ""); err == nil {
		t.Error("an expired token was used")
	}
}

// serviceAccount returns a service account key file whose tokens come from
// tokenURL.
func serviceAccount(t *testing.T, tokenURL string) []byte {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	file, err := json.Marshal(map[string]string{
		"client_email": "bot@proj.iam.gserviceaccount.com",
		"private_key":  string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})),
		"token_uri":    tokenURL,
	})
	if err != nil {
		t.Fatal(err)
	}
	return file
}
