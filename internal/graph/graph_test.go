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
		{"Page limit", 400, `{"error":{"message":"There have been too many calls to this Page account.","code":80001}}`, 80001, "There have been too many calls to this Page account.", true},
		{"Instagram limit", 400, `{"error":{"message":"There have been too many calls to this Instagram account.","code":80002}}`, 80002, "There have been too many calls to this Instagram account.", true},
		{"Messenger limit", 400, `{"error":{"message":"Too many calls","code":80006}}`, 80006, "Too many calls", true},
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

func TestErrorKinds(t *testing.T) {
	for _, tt := range []struct {
		err          Error
		text         string
		auth, denied bool
	}{
		{Error{Adapter: "test", Op: "send", StatusCode: 400, Code: 190, Message: "Expired"}, "test: send: HTTP 400 (code 190): Expired", true, false},
		{Error{Adapter: "test", Op: "send", StatusCode: 401}, "test: send: HTTP 401", true, false},
		{Error{Adapter: "test", Op: "send", StatusCode: 403, Body: "<html>"}, "test: send: HTTP 403: <html>", false, true},
		{Error{Adapter: "test", Op: "send", StatusCode: 400, Code: 10}, "test: send: HTTP 400 (code 10)", false, true},
		{Error{Adapter: "test", Op: "send", StatusCode: 400, Code: 3}, "test: send: HTTP 400 (code 3)", false, true},
		{Error{Adapter: "test", Op: "send", StatusCode: 400, Code: 230}, "test: send: HTTP 400 (code 230)", false, true},
		{Error{Adapter: "test", Op: "send", StatusCode: 400, Code: 300}, "test: send: HTTP 400 (code 300)", false, false},
	} {
		if got := tt.err.Error(); got != tt.text {
			t.Errorf("Error() = %q, want %q", got, tt.text)
		}
		if tt.err.AuthFailed() != tt.auth || tt.err.PermissionDenied() != tt.denied {
			t.Errorf("%s: AuthFailed %v, PermissionDenied %v", tt.text, tt.err.AuthFailed(), tt.err.PermissionDenied())
		}
	}
}

func TestUnusableAnswers(t *testing.T) {
	c := newClient(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "<html>") })
	var out struct{}
	perr, ok := errors.AsType[*chat.PlatformError](c.PostJSON(t.Context(), "send", "/x", nil, &out))
	if !ok || perr.StatusCode != http.StatusOK || perr.Op != "send" {
		t.Errorf("answer that is not JSON: %+v", perr)
	}
	if err := c.PostJSON(t.Context(), "send", "/x", nil, nil); err != nil {
		t.Errorf("answer nobody reads: %v", err)
	}
	if err := c.PostJSON(t.Context(), "send", "/x", func() {}, nil); err == nil {
		t.Error("a body that cannot be JSON was sent")
	}
	c.BaseURL = "http://127.0.0.1:0"
	if perr, ok := errors.AsType[*chat.PlatformError](c.PostJSON(t.Context(), "send", "/x", nil, nil)); !ok || perr.Err == nil {
		t.Errorf("no connection: %+v", perr)
	}
}

func TestRateLimitCodes(t *testing.T) {
	for _, code := range []int{4, 17, 32, 613, 130429, 131048, 131056, 80000, 80014} {
		if e := (&Error{StatusCode: 400, Code: code}); !e.RateLimited() {
			t.Errorf("code %d is not a rate limit", code)
		}
	}
	for _, code := range []int{0, 5, 100, 79999, 80015} {
		if e := (&Error{StatusCode: 400, Code: code}); e.RateLimited() {
			t.Errorf("code %d is a rate limit", code)
		}
	}
}

func TestUploadIsRepeatedWhole(t *testing.T) {
	calls := 0
	c := newClient(t, func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Content-Type"); got != "text/plain" {
			t.Errorf("Content-Type %q", got)
		}
		data, _ := io.ReadAll(r.Body)
		if calls++; calls == 1 {
			w.Header().Set("Retry-After", "0.01")
			http.Error(w, `{"error":{"code":4}}`, http.StatusTooManyRequests)
			return
		}
		_, _ = io.WriteString(w, `{"id":"`+string(data)+`"}`)
	})
	var res struct{ ID string }
	if err := c.Upload(t.Context(), "upload", "/x", "text/plain", []byte("file"), &res); err != nil || res.ID != "file" || calls != 2 {
		t.Errorf("uploaded %q in %d calls: %v", res.ID, calls, err)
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
