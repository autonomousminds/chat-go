package graph

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	chat "github.com/autonomousminds/chat-go"
)

func TestErrors(t *testing.T) {
	tests := []struct {
		name        string
		status      int
		body        string
		wantCode    int
		wantMessage string
		rateLimited bool
	}{
		{"Meta error", 400, `{"error":{"message":"Bad","code":100}}`, 100, "Bad", false},
		{"code as a string", 400, `{"error":{"message":"Slow down","code":"130429"}}`, 130429, "Slow down", true},
		{"HTTP 429", 429, `{"error":{"message":"Wait","code":1}}`, 1, "Wait", true},
		{"not JSON", 502, "<html>", 0, "", false},
	}
	for _, tt := range tests {
		c := newClient(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Retry-After", "7")
			http.Error(w, tt.body, tt.status)
		})
		err := c.PostJSON(t.Context(), "send", "/x", map[string]string{}, nil)
		gerr, ok := errors.AsType[*Error](err)
		if !ok || gerr.StatusCode != tt.status || gerr.Code != tt.wantCode || gerr.Message != tt.wantMessage {
			t.Errorf("%s: error %+v", tt.name, err)
		}
		rl, limited := errors.AsType[*chat.RateLimitError](err)
		if limited != tt.rateLimited || limited && rl.RetryAfter != 7*time.Second {
			t.Errorf("%s: rate limit %+v", tt.name, rl)
		}
	}
}

func TestDownload(t *testing.T) {
	var token string
	c := newClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/file":
			token = r.Header.Get("Authorization")
			_, _ = io.WriteString(w, "12345")
		case "/moved":
			http.Redirect(w, r, "/file", http.StatusFound)
		case "/evil":
			http.Redirect(w, r, "https://evil.example.com/", http.StatusFound)
		case "/chunked":
			_, _ = io.WriteString(w, "123")
			w.(http.Flusher).Flush() // no Content-Length
			_, _ = io.WriteString(w, "45")
		default:
			http.NotFound(w, r)
		}
	})
	get := func(path string, limit int64) (string, error) {
		body, err := c.Download(t.Context(), "download", c.BaseURL+path, true, limit)
		if err != nil {
			return "", err
		}
		defer body.Close()
		data, err := io.ReadAll(body)
		return string(data), err
	}
	if got, err := get("/moved", 5); got != "12345" || err != nil || token != "Bearer token" {
		t.Errorf("download = %q, %v, with %q", got, err, token)
	}
	for path, want := range map[string]error{"/file": ErrTooLarge, "/chunked": ErrTooLarge, "/evil": ErrUntrustedURL} {
		if _, err := get(path, 4); !errors.Is(err, want) {
			t.Errorf("%s: error %v, want %v", path, err, want)
		}
	}
	var perr *chat.PlatformError
	if _, err := get("/missing", 4); !errors.As(err, &perr) || perr.StatusCode != http.StatusNotFound {
		t.Errorf("missing file: %v", err)
	}
}

func TestTrusted(t *testing.T) {
	c := &Client{BaseURL: "https://graph.facebook.com/v25.0"}
	tests := map[string]bool{
		"https://graph.facebook.com/x":      true,
		"https://scontent.xx.fbcdn.net/x":   true,
		"https://FBCDN.net/x":               true,
		"http://lookaside.fbsbx.com/x":      false,
		"https://lookaside.fbsbx.com:444/x": false,
		"https://fbcdn.net.evil.example/x":  false,
		"https://notfbcdn.net/x":            false,
		"https://fbcdn.net@evil.example/x":  false,
		"%":                                 false,
	}
	for u, want := range tests {
		if got := c.Trusted(u); got != want {
			t.Errorf("Trusted(%q) = %v", u, got)
		}
	}
}

func newClient(t *testing.T, h http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return &Client{Adapter: "test", BaseURL: strings.TrimSuffix(srv.URL, "/"), Token: "token", HTTP: srv.Client()}
}
