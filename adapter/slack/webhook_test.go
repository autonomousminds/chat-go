package slack

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	chat "github.com/autonomousminds/chat-go"
)

func TestSlashCommand(t *testing.T) {
	b := newTestBot(t, Config{})
	b.api.respond("users.info", func(url.Values) any {
		return map[string]any{"ok": true, "user": map[string]any{"name": "ann", "real_name": "Ann Lee", "profile": map[string]any{"display_name": "Annie"}}}
	})
	var got *chat.SlashCommandEvent
	b.chat.OnSlashCommand("/deploy", func(_ context.Context, e *chat.SlashCommandEvent) error { got = e; return nil })
	b.mustServe(b.signedForm(url.Values{
		"command": {"/deploy"}, "text": {"staging now"}, "trigger_id": {"T.1"}, "user_id": {"U1"}, "channel_id": {"C1"}, "team_id": {"T0"},
	}))
	if got == nil {
		t.Fatal("the handler did not run")
	}
	if got.Text != "staging now" || got.TriggerID != "T.1" || got.ChannelID != "slack:C1" {
		t.Errorf("event %+v", got)
	}
	if u := got.User; u.UserID != "U1" || u.UserName != "Annie" || u.FullName != "Ann Lee" {
		t.Errorf("user %+v", u)
	}
	if raw, _ := got.Raw.(map[string]string); raw["team_id"] != "T0" {
		t.Errorf("raw = %v", got.Raw)
	}
}

// Slack would repeat a request it got an error for, and no repeat can help
// an app that is not installed.
func TestRequestsFromUnknownWorkspaces(t *testing.T) {
	b := newMultiWorkspaceBot(t, installations{})
	fail := func(what string) { t.Errorf("a %s handler ran", what) }
	b.chat.OnSlashCommand("", func(context.Context, *chat.SlashCommandEvent) error { fail("command"); return nil })
	b.chat.OnAction("", func(context.Context, *chat.ActionEvent) error { fail("action"); return nil })
	b.chat.OnMention(func(context.Context, *chat.Thread, *chat.Message) error { fail("mention"); return nil })
	b.mustServe(b.signedForm(url.Values{"command": {"/go"}, "team_id": {"T9"}}))
	b.mustServe(b.signedForm(url.Values{"payload": {`{"type":"block_actions","team":{"id":"T9"},"user":{"id":"U1"},"channel":{"id":"C1"},"actions":[{"action_id":"a"}]}`}}))
	b.mustServe(b.signedJSON(mentionEvent("Ev1", "<@UBOT> hi")))
}

func TestWebhookRejectsBadRequests(t *testing.T) {
	b := newTestBot(t, Config{})
	now := strconv.FormatInt(time.Now().Unix(), 10)
	withHeaders := func(ts, signature string) *http.Request {
		r := b.signedJSON("{}")
		r.Header.Set("X-Slack-Request-Timestamp", ts)
		r.Header.Set("X-Slack-Signature", signature)
		return r
	}
	get := httptest.NewRequest(http.MethodGet, "/slack/events", nil)
	cut := b.signedJSON("{}")
	cut.Body = io.NopCloser(io.MultiReader(strings.NewReader("{"), brokenReader{}))
	for name, tt := range map[string]struct {
		r    *http.Request
		want int
	}{
		"GET":                 {get, http.StatusMethodNotAllowed},
		"body cut off":        {cut, http.StatusBadRequest},
		"no signature":        {withHeaders(now, ""), http.StatusUnauthorized},
		"signature not hex":   {withHeaders(now, "v0=zz"), http.StatusUnauthorized},
		"signature version":   {withHeaders(now, "v1=00"), http.StatusUnauthorized},
		"timestamp not a num": {withHeaders("soon", "v0=00"), http.StatusUnauthorized},
		"old timestamp":       {withHeaders("1000", sign(testSigningSecret, "1000", "{}")), http.StatusUnauthorized},
		"invalid form":        {signedRequest("a=%zz", "application/x-www-form-urlencoded"), http.StatusBadRequest},
		"form with no payload": {
			b.signedForm(url.Values{"x": {"y"}}), http.StatusBadRequest,
		},
		"payload not JSON": {b.signedForm(url.Values{"payload": {"{"}}), http.StatusBadRequest},
		"event not JSON":   {b.signedJSON("{"), http.StatusBadRequest},
		"unknown type":     {b.signedJSON(`{"type":"app_rate_limited"}`), http.StatusOK},
		"unknown payload":  {b.signedForm(url.Values{"payload": {`{"type":"shortcut"}`}}), http.StatusOK},
	} {
		if w := b.serve(tt.r); w.Code != tt.want {
			t.Errorf("%s: status %d, want %d", name, w.Code, tt.want)
		}
	}
}

func TestWebhookBeforeInitialize(t *testing.T) {
	w := httptest.NewRecorder()
	New(Config{SigningSecret: testSigningSecret}).ServeHTTP(w, signedRequest("{}", "application/json"))
	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("status %d, want 503", w.Code)
	}
}

func TestVerifyRequestReplacesTheSignature(t *testing.T) {
	b := newTestBot(t, Config{VerifyRequest: func(r *http.Request, body []byte) error {
		if r.Header.Get("X-Proxy") != "ok" || string(body) != "{}" {
			return errors.New("not from the proxy")
		}
		return nil
	}})
	for header, want := range map[string]int{"ok": http.StatusOK, "": http.StatusUnauthorized} {
		r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader("{}"))
		r.Header.Set("X-Proxy", header)
		if w := b.serve(r); w.Code != want {
			t.Errorf("X-Proxy %q: status %d, want %d", header, w.Code, want)
		}
	}
}

type brokenReader struct{}

func (brokenReader) Read([]byte) (int, error) { return 0, errors.New("connection reset") }
