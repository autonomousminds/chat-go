package gchat

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/card"
	"github.com/autonomousminds/chat-go/markdown"
	"github.com/autonomousminds/chat-go/state/memory"
)

func TestCallsToGoogleChat(t *testing.T) {
	const messageID = "spaces/S1/messages/M1"
	thread := ThreadID{Space: "spaces/S1", Thread: "spaces/S1/threads/T1"}.String()
	tests := []struct {
		name   string
		call   func(ctx context.Context, a *Adapter) error
		method string
		path   string
		auth   string
		body   string
	}{
		{
			name:   "delete",
			call:   func(ctx context.Context, a *Adapter) error { return a.DeleteMessage(ctx, thread, messageID) },
			method: http.MethodDelete, path: "/v1/spaces/S1/messages/M1", auth: "Bearer bot-token", body: "null",
		},
		{
			name: "add reaction",
			call: func(ctx context.Context, a *Adapter) error {
				return a.AddReaction(ctx, thread, messageID, chat.EmojiThumbsUp)
			},
			method: http.MethodPost, path: "/v1/spaces/S1/messages/M1/reactions", auth: "Bearer bot-token", body: `{"emoji":{"unicode":"👍"}}`,
		},
		{
			name: "ephemeral message",
			call: func(ctx context.Context, a *Adapter) error {
				_, err := a.PostEphemeral(ctx, thread, "users/alice", chat.Text("psst"))
				return err
			},
			method: http.MethodPost, path: "/v1/spaces/S1/messages", auth: "Bearer bot-token",
			body: `{"privateMessageViewer":{"name":"users/alice"},"text":"psst","thread":{"name":"spaces/S1/threads/T1"}}`,
		},
		{
			name: "post to the space",
			call: func(ctx context.Context, a *Adapter) error {
				_, err := a.PostChannelMessage(ctx, thread, chat.FromAST(markdown.Doc(markdown.P(markdown.T("news")))))
				return err
			},
			method: http.MethodPost, path: "/v1/spaces/S1/messages", auth: "Bearer bot-token", body: `{"text":"news"}`,
		},
		{
			name:   "delete a space subscription",
			call:   func(ctx context.Context, a *Adapter) error { return a.DeleteSpaceSubscription(ctx, "subscriptions/s1") },
			method: http.MethodDelete, path: "/v1/subscriptions/s1", auth: "Bearer events-token", body: "null",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := newTestBot(t, Config{PubSubTopic: "projects/p/topics/t", ImpersonateUser: "admin@example.com"})
			b.api.answer = func(w http.ResponseWriter, _ apiCall) bool { _, _ = io.WriteString(w, `{}`); return true }
			if err := tt.call(t.Context(), b.adapter); err != nil {
				t.Fatal(err)
			}
			calls := b.api.callsTo(tt.method, tt.path)
			if len(calls) != 1 || calls[0].Auth != tt.auth {
				t.Fatalf("calls = %+v", b.api.all())
			}
			if body, _ := json.Marshal(calls[0].JSON); string(body) != tt.body {
				t.Errorf("body = %s, want %s", body, tt.body)
			}
			b.api.answer = func(w http.ResponseWriter, _ apiCall) bool {
				w.WriteHeader(http.StatusForbidden)
				_, _ = io.WriteString(w, `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"not a member"}}`)
				return true
			}
			if err := tt.call(t.Context(), b.adapter); err == nil || !strings.Contains(err.Error(), "not a member") {
				t.Errorf("a refused call returned %v", err)
			}
		})
	}
}

func TestSpaceInfo(t *testing.T) {
	ctx := t.Context()
	b := newTestBot(t, Config{})
	b.api.answer = func(w http.ResponseWriter, c apiCall) bool {
		if c.Path != "/v1/spaces/S1" {
			return false
		}
		_, _ = io.WriteString(w, `{"name":"spaces/S1","displayName":"Ops","spaceType":"SPACE","spaceThreadingState":"THREADED_MESSAGES"}`)
		return true
	}
	thread := ThreadID{Space: "spaces/S1", Thread: "spaces/S1/threads/T1"}.String()
	info, err := b.adapter.FetchThread(ctx, thread)
	if err != nil {
		t.Fatal(err)
	}
	if info.ID != thread || info.ChannelID != "gchat:spaces/S1" || info.ChannelName != "Ops" || info.IsDM {
		t.Errorf("thread = %+v", info)
	}
	channel, err := b.adapter.FetchChannelInfo(ctx, "gchat:spaces/S1")
	if err != nil {
		t.Fatal(err)
	}
	if channel.Name != "Ops" || channel.Metadata["spaceThreadingState"] != "THREADED_MESSAGES" {
		t.Errorf("space = %+v", channel)
	}
	for _, id := range []string{"gchat:spaces/GONE", "slack:C1"} {
		if _, err := b.adapter.FetchThread(ctx, id); err == nil {
			t.Errorf("FetchThread(%q) succeeded", id)
		}
		if _, err := b.adapter.FetchChannelInfo(ctx, id); err == nil {
			t.Errorf("FetchChannelInfo(%q) succeeded", id)
		}
	}
}

func TestSubscribingAThreadSubscribesItsSpace(t *testing.T) {
	thread := ThreadID{Space: "spaces/S1", Thread: "spaces/S1/threads/T1"}.String()
	without := newTestBot(t, Config{})
	if err := without.adapter.OnThreadSubscribe(t.Context(), thread); err != nil || len(without.api.all()) != 0 {
		t.Errorf("without a topic: %v, %+v", err, without.api.all())
	}
	b := newTestBot(t, Config{PubSubTopic: "projects/p/topics/t", ImpersonateUser: "admin@example.com"})
	if err := b.adapter.OnThreadSubscribe(t.Context(), thread); err != nil {
		t.Fatal(err)
	}
	if len(b.api.callsTo(http.MethodPost, "/v1/subscriptions")) != 1 {
		t.Errorf("calls = %+v", b.api.all())
	}
	if err := b.adapter.OnThreadSubscribe(t.Context(), "slack:C1"); !errors.Is(err, chat.ErrInvalidThreadID) {
		t.Errorf("a Slack thread = %v", err)
	}
}

func TestAttachmentsAndSenders(t *testing.T) {
	b := newTestBot(t, Config{})
	b.api.answer = func(w http.ResponseWriter, c apiCall) bool {
		switch {
		case !strings.HasPrefix(c.Path, "/v1/media/"):
			return false
		case c.Path != "/v1/media/spaces/S1/a+b=" || c.Query.Get("alt") != "media" || c.Auth != "Bearer bot-token":
			http.Error(w, `{"error":{"code":403,"message":"no"}}`, http.StatusForbidden)
		default:
			_, _ = io.WriteString(w, "PNG")
		}
		return true
	}
	var got *chat.Message
	b.chat.OnMention(func(_ context.Context, _ *chat.Thread, m *chat.Message) error { got = m; return nil })
	msg := message("spaces/S1/messages/M1", "spaces/S1/threads/T1", "@Chatbot look", mention(0, 8))
	file := func(contentType, resource string) map[string]any {
		return map[string]any{"contentName": "f", "contentType": contentType, "downloadUri": "https://chat.google.com/x", "attachmentDataRef": map[string]any{"resourceName": resource}}
	}
	msg["attachment"] = []any{file("image/png", "spaces/S1/a+b="), file("video/mp4", "other"), file("audio/ogg", "../x"), map[string]any{"contentType": "application/pdf", "downloadUri": "https://drive.google.com/x"}}
	b.mustServe(messageEvent("spaces/S1", "SPACE", msg))
	if got == nil || len(got.Attachments) != 4 {
		t.Fatalf("message = %+v", got)
	}
	for i, want := range []chat.AttachmentType{chat.AttachmentImage, chat.AttachmentVideo, chat.AttachmentAudio, chat.AttachmentFile} {
		if got.Attachments[i].Type != want {
			t.Errorf("attachment %d is a %s, want %s", i, got.Attachments[i].Type, want)
		}
	}
	body, err := got.Attachments[0].Fetch(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer body.Close()
	if data, err := io.ReadAll(body); err != nil || string(data) != "PNG" {
		t.Errorf("file = %q, %v", data, err)
	}
	for _, i := range []int{1, 2} {
		if _, err := got.Attachments[i].Fetch(t.Context()); err == nil {
			t.Errorf("attachment %d was downloaded", i)
		}
	}
	if got.Attachments[3].Fetch != nil {
		t.Error("a Drive file, which needs the user's sign-in, can be fetched")
	}

	user, err := b.adapter.FetchUser(t.Context(), "users/alice")
	if err != nil {
		t.Fatal(err)
	}
	if user.FullName != "Alice" || user.Email != "alice@example.com" {
		t.Errorf("user = %+v", user)
	}
	if user, err := b.adapter.FetchUser(t.Context(), "users/nobody"); user != nil || err != nil {
		t.Errorf("a user never seen = %+v, %v", user, err)
	}
}

func TestNativeCards(t *testing.T) {
	b := newTestBot(t, Config{})
	cards := []CardV2{RenderCard(&card.Card{Title: "Hi"}, CardOptions{CardID: "c1"})}
	if _, err := b.adapter.PostMessage(t.Context(), "gchat:spaces/S1", chat.NativeMessage(cards, "hi")); err != nil {
		t.Fatal(err)
	}
	if calls := b.api.callsTo(http.MethodPost, "/v1/spaces/S1/messages"); len(calls) != 1 || calls[0].JSON["fallbackText"] != "hi" || len(calls[0].JSON["cardsV2"].([]any)) != 1 {
		t.Errorf("calls = %+v", calls)
	}
	if _, err := b.adapter.PostMessage(t.Context(), "gchat:spaces/S1", chat.NativeMessage("cards", "")); !errors.Is(err, chat.ErrNotSupported) {
		t.Errorf("a string as a native message = %v", err)
	}
}

// With a service account key the adapter signs its own token requests, and
// keeps each token until shortly before it expires.
func TestServiceAccountTokens(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	var grants []claims
	fail := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/token" {
			_, _ = io.WriteString(w, `{"name":"spaces/S1","displayName":"`+r.Header.Get("Authorization")+`"}`)
			return
		}
		if fail {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":"invalid_grant","error_description":"account disabled"}`)
			return
		}
		parts := strings.Split(r.FormValue("assertion"), ".")
		payload, _ := base64.RawURLEncoding.DecodeString(parts[1])
		var c claims
		if err := json.Unmarshal(payload, &c); err != nil || r.FormValue("grant_type") != "urn:ietf:params:oauth:grant-type:jwt-bearer" {
			t.Errorf("token request %v: %v", r.Form, err)
		}
		grants = append(grants, c)
		_, _ = io.WriteString(w, `{"access_token":"token-`+strconv.Itoa(len(grants))+`","expires_in":3600}`)
	}))
	t.Cleanup(srv.Close)
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	credentials, _ := json.Marshal(map[string]string{
		"client_email": "bot@p.iam.gserviceaccount.com", "private_key_id": "k1", "token_uri": srv.URL + "/token",
		"private_key": string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})),
	})
	a := New(Config{Credentials: credentials, ProjectNumber: "1", APIURL: srv.URL})
	now := time.Unix(1_700_000_000, 0)
	a.tokens.now = func() time.Time { return now }
	c, err := chat.New(t.Context(), chat.Config{UserName: "Bot", Adapters: []chat.Adapter{a}, State: memory.New()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Shutdown(context.Background()) })
	used := func() string {
		t.Helper()
		info, err := a.FetchChannelInfo(t.Context(), "gchat:spaces/S1")
		if err != nil {
			t.Fatal(err)
		}
		return info.Name
	}
	if first, second := used(), used(); first != "Bearer token-1" || second != "Bearer token-1" {
		t.Errorf("used %q, then %q", first, second)
	}
	if g := grants[0]; g["iss"] != "bot@p.iam.gserviceaccount.com" || g["aud"] != srv.URL+"/token" || g["sub"] != nil || !strings.Contains(g["scope"].(string), "chat.bot") {
		t.Errorf("claims = %v", g)
	}
	now = now.Add(56 * time.Minute)
	if got := used(); got != "Bearer token-2" {
		t.Errorf("shortly before the token expired, used %q", got)
	}
	now, fail = now.Add(time.Hour), true
	if _, err := a.FetchChannelInfo(t.Context(), "gchat:spaces/S1"); err == nil || !strings.Contains(err.Error(), "account disabled") {
		t.Errorf("a refused grant = %v", err)
	}
}

func TestInitializeRejectsBadConfig(t *testing.T) {
	token := func(context.Context, []string, string) (string, error) { return "", errors.New("no token today") }
	for want, cfg := range map[string]Config{
		"webhook verification":      {Token: token},
		"Credentials or Token":      {ProjectNumber: "1"},
		"not a service account key": {ProjectNumber: "1", Credentials: []byte("{")},
		"lacks client_email":        {ProjectNumber: "1", Credentials: []byte("{}")},
		"not PEM":                   {ProjectNumber: "1", Credentials: []byte(`{"client_email":"a@x.test","private_key":"key"}`)},
		"not a users/{id}":          {ProjectNumber: "1", Token: token, BotUserID: "123"},
	} {
		_, err := chat.New(t.Context(), chat.Config{UserName: "Bot", Adapters: []chat.Adapter{New(cfg)}, State: memory.New()})
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("error = %v, want one about %q", err, want)
		}
	}
	a := New(Config{ProjectNumber: "1", Token: token})
	if _, err := a.FetchThread(t.Context(), "gchat:spaces/S1"); err == nil || !strings.Contains(err.Error(), "no token today") {
		t.Errorf("a failing Token = %v", err)
	}
}

// Without EndpointURL, card buttons call the URL of the last verified
// webhook; without any means to verify, requests are refused.
func TestWebhooksWithoutAnEndpointURL(t *testing.T) {
	token := func(context.Context, []string, string) (string, error) { return "bot-token", nil }
	serve := func(cfg Config, body string) (*Adapter, int) {
		cfg.Token = token
		a := New(cfg)
		c, err := chat.New(t.Context(), chat.Config{UserName: "Bot", Adapters: []chat.Adapter{a}, State: memory.New(), Go: func(task func()) { task() }})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Shutdown(context.Background()) })
		r := httptest.NewRequest(http.MethodPost, "http://bot.test/hook?x=1", strings.NewReader(body))
		r.Header.Set("X-Forwarded-Proto", "https")
		w := httptest.NewRecorder()
		a.ServeHTTP(w, r)
		return a, w.Code
	}
	event, _ := json.Marshal(messageEvent("spaces/S1", "SPACE", message("spaces/S1/messages/M1", "", "hi")))
	push, _ := json.Marshal(pushBody("google.workspace.chat.unknown", map[string]any{}))
	a, status := serve(Config{DisableSignatureVerification: true}, string(event))
	if status != http.StatusOK || a.buttonEndpoint() != "https://bot.test/hook?x=1" {
		t.Errorf("status %d, endpoint %q", status, a.buttonEndpoint())
	}
	if _, status := serve(Config{DisableSignatureVerification: true}, string(push)); status != http.StatusOK {
		t.Errorf("unverified push: status %d", status)
	}
	if _, status := serve(Config{PubSubAudience: "https://push.test"}, string(event)); status != http.StatusUnauthorized {
		t.Errorf("a webhook to an app that only takes pushes: status %d", status)
	}
	if _, status := serve(Config{ProjectNumber: "1"}, string(push)); status != http.StatusUnauthorized {
		t.Errorf("a push to an app that takes none: status %d", status)
	}
}
