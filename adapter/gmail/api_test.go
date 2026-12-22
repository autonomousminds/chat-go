package gmail

import (
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/internal/oneshot"
)

func TestClientAsksForWhatTheOptionsSay(t *testing.T) {
	var got string
	c := testClient(func(r *http.Request) (int, string) {
		got = r.URL.Path + "?" + r.URL.RawQuery
		return http.StatusOK, `{"historyId":"7"}`
	})
	list := func(o ListOptions) func() error {
		return func() error { _, err := c.ListMessages(t.Context(), o); return err }
	}
	history := func(o HistoryOptions) func() error {
		return func() error { _, err := c.History(t.Context(), o); return err }
	}
	const users = "/gmail/v1/users/agent@example.com/"
	tests := []struct {
		name string
		call func() error
		want string // the request, or "" when the options are refused
	}{
		{"every message", list(ListOptions{}), "messages?maxResults=100"},
		{"every list option", list(ListOptions{Query: "is:unread", LabelID: "L", IncludeSpamTrash: true, MaxResults: 500, PageToken: "p"}),
			"messages?includeSpamTrash=true&labelIds=L&maxResults=500&pageToken=p&q=is%3Aunread"},
		{"one message", list(ListOptions{MaxResults: 1}), "messages?maxResults=1"},
		{"too few", list(ListOptions{MaxResults: -1}), ""},
		{"too many", list(ListOptions{MaxResults: 501}), ""},
		{"every change", history(HistoryOptions{StartHistoryID: "5"}), "history?maxResults=100&startHistoryId=5"},
		{"every history option", history(HistoryOptions{StartHistoryID: "5", Types: []string{"messageAdded", "labelRemoved"}, LabelID: "L", MaxResults: 2, PageToken: "p"}),
			"history?historyTypes=messageAdded&historyTypes=labelRemoved&labelId=L&maxResults=2&pageToken=p&startHistoryId=5"},
		{"too many changes", history(HistoryOptions{StartHistoryID: "5", MaxResults: 501}), ""},
		{"no start", history(HistoryOptions{}), ""},
		{"unknown change", history(HistoryOptions{StartHistoryID: "5", Types: []string{"messageRead"}}), ""},
	}
	for _, tt := range tests {
		got = ""
		err := tt.call()
		if tt.want == "" {
			if err == nil || got != "" {
				t.Errorf("%s: error %v after the request %q, want an error before one", tt.name, err, got)
			}
			continue
		}
		if err != nil || got != users+tt.want {
			t.Errorf("%s: requested %s, %v, want %s", tt.name, got, err, users+tt.want)
		}
	}
}

func TestWatchOfTheWholeMailbox(t *testing.T) {
	var body string
	c := testClient(func(r *http.Request) (int, string) {
		if got := r.Header.Get("Content-Type"); got != "application/json" {
			t.Errorf("Content-Type %q", got)
		}
		data, _ := io.ReadAll(r.Body)
		body = string(data)
		return http.StatusOK, `{"historyId":"7","expiration":"1"}`
	})
	if w, err := c.Watch(t.Context(), "projects/a/topics/b", ""); err != nil || w.HistoryID != "7" || body != `{"topicName":"projects/a/topics/b"}` {
		t.Errorf("Watch = %+v, %v after %s", w, err, body)
	}
	if _, err := c.Watch(t.Context(), "gmail", ""); err == nil {
		t.Error("a topic without its project was accepted")
	}
}

func TestClientChecksIDs(t *testing.T) {
	c := testClient(func(r *http.Request) (int, string) {
		t.Errorf("requested %s", r.URL)
		return http.StatusOK, `{}`
	})
	for _, id := range []string{"", "a/b", "a?b", strings.Repeat("a", 257)} {
		if _, err := c.Message(t.Context(), id); err == nil {
			t.Errorf("Message(%q) was asked for", id)
		}
		if _, err := c.MessageLabels(t.Context(), id); err == nil {
			t.Errorf("MessageLabels(%q) was asked for", id)
		}
		if _, err := c.Thread(t.Context(), id); err == nil {
			t.Errorf("Thread(%q) was asked for", id)
		}
	}
	if _, err := c.SendRaw(t.Context(), "aGk", "a/b"); err == nil {
		t.Error("an email was sent to an invalid thread")
	}
	if _, err := c.SendRaw(t.Context(), "not base64", ""); err == nil {
		t.Error("an email that is not base64url was sent")
	}
}

func TestClientUsesGoogleByDefault(t *testing.T) {
	var got string
	c := testClient(func(r *http.Request) (int, string) {
		got = r.URL.String()
		return http.StatusOK, `{"historyId":"7"}`
	})
	c.BaseURL = ""
	if _, err := c.Profile(t.Context()); err != nil || got != "https://gmail.googleapis.com/gmail/v1/users/agent@example.com/profile" {
		t.Errorf("requested %s, %v", got, err)
	}
	c.Token = nil
	if _, err := c.Profile(t.Context()); err == nil {
		t.Error("a client without a token made a request")
	}
}

func TestSendLimits(t *testing.T) {
	sends := 0
	c := testClient(func(*http.Request) (int, string) {
		sends++
		return http.StatusOK, `{"id":"m","threadId":"t"}`
	})
	largest := strings.Repeat("A", base64.RawURLEncoding.EncodedLen(MaxMessageSize))
	if _, err := c.SendRaw(t.Context(), largest, ""); err != nil {
		t.Errorf("an email of 25 MiB: %v", err)
	}
	if _, err := c.SendRaw(t.Context(), largest+"AA", ""); !errors.Is(err, ErrTooLarge) {
		t.Errorf("an email over 25 MiB: %v", err)
	}
	other := &Continuation{Mailbox: "someone@example.com", ThreadID: "t", MessageID: "m", InReplyTo: "<m@example.com>", To: []Address{{Address: "a@example.com"}}}
	if _, err := c.Send(t.Context(), Outgoing{Continuation: other, Text: "x"}); err == nil {
		t.Error("a reply to another mailbox's email was sent")
	}
	if sends != 1 {
		t.Errorf("sent %d emails, want 1", sends)
	}
}

func TestErrorsSayWhatGoogleSaid(t *testing.T) {
	apiBody := func(reason string) string { return `{"error":{"code":400,"errors":[{"reason":"` + reason + `"}]}}` }
	tests := []struct {
		name                          string
		status                        int
		body                          string
		message                       string
		limited, authFailed, notFound bool
	}{
		{name: "no reason", status: 500, body: "oops", message: "gmail: get profile: HTTP 500"},
		{name: "empty list of reasons", status: 500, body: `{"error":{"errors":[]}}`, message: "gmail: get profile: HTTP 500"},
		{name: "redirect", status: 300, message: "gmail: get profile: HTTP 300"},
		{name: "bad request", status: 400, body: apiBody("invalidArgument"), message: "gmail: get profile: HTTP 400 (invalidArgument)"},
		{name: "revoked", status: 400, body: `{"error":"invalid_grant"}`, message: "gmail: get profile: HTTP 400 (invalid_grant)", authFailed: true},
		{name: "a server error that names a grant", status: 500, body: `{"error":"invalid_grant"}`, message: "gmail: get profile: HTTP 500 (invalid_grant)"},
		{name: "refused token", status: 401, message: "gmail: get profile: HTTP 401", authFailed: true},
		{name: "forbidden", status: 403, body: apiBody("insufficientPermissions"), message: "gmail: get profile: HTTP 403 (insufficientPermissions)"},
		{name: "daily limit", status: 403, body: apiBody("dailyLimitExceeded"), message: "gmail: get profile: HTTP 403 (dailyLimitExceeded)", limited: true},
		{name: "a bad request that names a limit", status: 400, body: apiBody("rateLimitExceeded"), message: "gmail: get profile: HTTP 400 (rateLimitExceeded)"},
		{name: "too many requests", status: 429, message: "gmail: get profile: HTTP 429", limited: true},
		{name: "not found", status: 404, message: "gmail: get profile: HTTP 404", notFound: true},
	}
	for _, tt := range tests {
		c := testClient(func(*http.Request) (int, string) { return tt.status, tt.body })
		_, err := c.Profile(oneshot.Context(t.Context()))
		apiErr, ok := errors.AsType[*APIError](err)
		if !ok {
			t.Errorf("%s: %v is no *APIError", tt.name, err)
			continue
		}
		if apiErr.Error() != tt.message || apiErr.RateLimited() != tt.limited || apiErr.AuthFailed() != tt.authFailed || apiErr.NotFound() != tt.notFound {
			t.Errorf("%s: %q, rate limited %t, auth failed %t, not found %t", tt.name, apiErr, apiErr.RateLimited(), apiErr.AuthFailed(), apiErr.NotFound())
		}
		if _, ok := errors.AsType[*chat.RateLimitError](err); ok != tt.limited {
			t.Errorf("%s: a rate limit error: %t, want %t", tt.name, ok, tt.limited)
		}
	}
}

func TestUnreadableResponses(t *testing.T) {
	for name, body := range map[string]string{"no JSON": "<html>", "invalid history ID": `{"historyId":"x"}`} {
		c := testClient(func(*http.Request) (int, string) { return http.StatusOK, body })
		if _, err := c.Profile(t.Context()); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	// The largest message there can be is under the limit once encoded.
	size := maxResponseSize
	c := testClient(func(*http.Request) (int, string) {
		return http.StatusOK, `{"historyId":"7"}` + strings.Repeat(" ", size-len(`{"historyId":"7"}`))
	})
	if _, err := c.Profile(t.Context()); err != nil {
		t.Errorf("a response of 40 MiB: %v", err)
	}
	size++
	if _, err := c.Profile(t.Context()); !errors.Is(err, ErrTooLarge) {
		t.Errorf("a response over 40 MiB: %v", err)
	}
}

func TestAccessTokensAreRefreshedAMinuteEarly(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		refreshes := 0
		src := RefreshTokenSource(OAuthConfig{ClientID: "c", ClientSecret: "s", RefreshToken: "r", HTTP: answer(func(r *http.Request) (int, string) {
			refreshes++
			if got := r.URL.String(); got != "https://oauth2.googleapis.com/token" {
				t.Errorf("refreshed at %s", got)
			}
			if err := r.ParseForm(); err != nil || r.Form.Encode() != "client_id=c&client_secret=s&grant_type=refresh_token&refresh_token=r" {
				t.Errorf("refreshed with %v, %v", r.Form, err)
			}
			return http.StatusOK, `{"access_token":"at","expires_in":3600}`
		})})
		use := func(want int) {
			t.Helper()
			if tok, err := src.Token(t.Context()); err != nil || tok != "at" || refreshes != want {
				t.Errorf("token %q, %v after %d refreshes, want %d", tok, err, refreshes, want)
			}
		}
		use(1)
		time.Sleep(59*time.Minute - time.Second)
		use(1)
		time.Sleep(time.Second)
		use(2)
	})
}

func TestTokenSourceRefusesWhatItCannotUse(t *testing.T) {
	complete := OAuthConfig{ClientID: "c", ClientSecret: "s", RefreshToken: "r"}
	for name, change := range map[string]func(*OAuthConfig){
		"no client ID":     func(c *OAuthConfig) { c.ClientID = "" },
		"no client secret": func(c *OAuthConfig) { c.ClientSecret = "" },
		"no refresh token": func(c *OAuthConfig) { c.RefreshToken = "" },
	} {
		cfg := complete
		cfg.HTTP = answer(func(*http.Request) (int, string) {
			t.Errorf("%s: made a request", name)
			return http.StatusOK, `{}`
		})
		change(&cfg)
		if _, err := RefreshTokenSource(cfg).Token(t.Context()); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	for _, body := range []string{`{"expires_in":3600}`, `{"access_token":"at"}`, `{"access_token":"at","expires_in":0}`} {
		cfg := complete
		cfg.HTTP = answer(func(*http.Request) (int, string) { return http.StatusOK, body })
		if tok, err := RefreshTokenSource(cfg).Token(t.Context()); err == nil {
			t.Errorf("%s gave the token %q", body, tok)
		}
	}
	// A token that lives a second is used, once.
	cfg := complete
	cfg.HTTP = answer(func(*http.Request) (int, string) {
		return http.StatusOK, `{"access_token":"at","expires_in":1}`
	})
	if tok, err := RefreshTokenSource(cfg).Token(t.Context()); err != nil || tok != "at" {
		t.Errorf("a short-lived token: %q, %v", tok, err)
	}
	if _, err := StaticToken("").Token(t.Context()); err == nil {
		t.Error("an empty static token was used")
	}
}

// A server that never answers must not hold a caller up for ever.
func TestRequestsTimeOut(t *testing.T) {
	custom := &http.Client{Timeout: time.Minute}
	if got := httpClient(nil).Timeout; got != 30*time.Second {
		t.Errorf("the default client waits %v", got)
	}
	if got := httpClient(custom); got.Timeout != time.Minute || got == custom || custom.CheckRedirect != nil {
		t.Errorf("the client %+v, from %+v, which must stay as it is", got, custom)
	}
}

// testClient is a Client of a fake API that answers with a status and body.
func testClient(serve func(r *http.Request) (int, string)) *Client {
	return &Client{Mailbox: "Agent@example.com", Token: StaticToken("t"), BaseURL: "https://gmail.test/gmail/v1/", HTTP: answer(serve)}
}

func answer(serve func(r *http.Request) (int, string)) *http.Client {
	return &http.Client{Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		status, body := serve(r)
		w.WriteHeader(status)
		if _, err := io.WriteString(w, body); err != nil {
			return nil, err
		}
		return w.Result(), nil
	})}
}
