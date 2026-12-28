package entra

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/internal/oneshot"
)

func TestTokenIsKeptPerScope(t *testing.T) {
	var forms []string
	s := New(Config{Adapter: "test", LoginURL: "https://login", TenantID: "tenant", ClientID: "id", ClientSecret: "secret", Now: time.Now,
		HTTP: client(func(r *http.Request) (*http.Response, error) {
			body, _ := io.ReadAll(r.Body)
			forms = append(forms, r.URL.Path+"?"+string(body))
			return answer(200, `{"access_token":"token","expires_in":3600}`), nil
		})})
	for _, scope := range []string{"a", "a", "b"} {
		if token, err := s.Token(t.Context(), scope); err != nil || token != "token" {
			t.Fatalf("token %q, %v", token, err)
		}
	}
	const want = "/tenant/oauth2/v2.0/token?client_id=id&client_secret=secret&grant_type=client_credentials&scope="
	if len(forms) != 2 || forms[0] != want+"a" || forms[1] != want+"b" {
		t.Errorf("requests %q", forms)
	}
}

func TestRefusedRequestNamesTheReason(t *testing.T) {
	s := New(Config{Adapter: "test", LoginURL: "https://login", Now: time.Now, HTTP: client(func(*http.Request) (*http.Response, error) {
		return answer(401, `{"error":"invalid_client","error_description":"wrong secret"}`), nil
	})})
	_, err := s.Token(oneshot.Context(t.Context()), "a")
	if e, ok := errors.AsType[*chat.PlatformError](err); !ok || e.Code != "invalid_client" || e.StatusCode != http.StatusUnauthorized {
		t.Errorf("err = %v", err)
	}
}

// Tokens are renewed early. When that fails, the old one still works.
func TestFailedRenewalKeepsAValidToken(t *testing.T) {
	now, down := time.Now(), false
	s := New(Config{Adapter: "test", LoginURL: "https://login", Now: func() time.Time { return now }, HTTP: client(func(*http.Request) (*http.Response, error) {
		if down {
			return nil, errors.New("down")
		}
		return answer(200, `{"access_token":"token","expires_in":3600}`), nil
	})})
	if _, err := s.Token(t.Context(), "a"); err != nil {
		t.Fatal(err)
	}
	down = true
	now = now.Add(time.Hour - time.Minute)
	if token, err := s.Token(t.Context(), "a"); err != nil || token != "token" {
		t.Errorf("a minute before it expires: %q, %v", token, err)
	}
	now = now.Add(2 * time.Minute)
	if _, err := s.Token(oneshot.Context(t.Context()), "a"); err == nil {
		t.Error("an expired token was used")
	}
}

func TestWaiterGivesUpWithItsContext(t *testing.T) {
	s := New(Config{Now: time.Now})
	s.lock <- struct{}{} // another caller is getting a token
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
	defer cancel()
	if _, err := s.Token(ctx, "a"); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v, want the context's", err)
	}
}

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func client(f roundTripper) *http.Client { return &http.Client{Transport: f} }

func answer(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}
}
