package teams

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/card"
	"github.com/autonomousminds/chat-go/state/memory"
)

func TestThreadIDRoundTrip(t *testing.T) {
	tests := []struct {
		id       ThreadID
		wantType bool // whether the encoded ID keeps the type
		dm       bool
	}{
		{ThreadID{ConversationID: "a:1xyz", ServiceURL: "https://smba.trafficmanager.net/teams/", ConversationType: Personal}, false, true},
		{ThreadID{ConversationID: "19:abc@thread.tacv2;messageid=123", ServiceURL: "https://s", ConversationType: Channel}, false, false},
		{ThreadID{ConversationID: "19:abc@thread.v2", ServiceURL: "https://s", ConversationType: GroupChat}, false, false},
		{ThreadID{ConversationID: "19:abc@thread.v2", ServiceURL: "https://s", ConversationType: Personal}, true, true},
		{ThreadID{ConversationID: "19:abc@thread.v2", ServiceURL: "https://s"}, false, false},
	}
	for _, tt := range tests {
		s := tt.id.String()
		if got := strings.Count(s, ":") == 3; got != tt.wantType {
			t.Errorf("%+v encodes as %q; type kept = %v, want %v", tt.id, s, got, tt.wantType)
		}
		back, err := DecodeThreadID(s)
		if err != nil {
			t.Fatalf("DecodeThreadID(%q): %v", s, err)
		}
		if back.ConversationID != tt.id.ConversationID || back.ServiceURL != tt.id.ServiceURL {
			t.Errorf("round trip of %+v = %+v", tt.id, back)
		}
		if back.isPersonal() != tt.dm {
			t.Errorf("%+v: isPersonal = %v, want %v", tt.id, back.isPersonal(), tt.dm)
		}
	}
	for _, bad := range []string{"slack:a:b", "teams:a", "teams:YQ:Yg:weird", "teams:!!:Yg"} {
		if _, err := DecodeThreadID(bad); err == nil {
			t.Errorf("DecodeThreadID(%q) succeeded", bad)
		}
	}
}

func TestWebhookRejectsBadTokens(t *testing.T) {
	b := newTestBot(t, Config{})
	other, _ := rsa.GenerateKey(rand.Reader, 2048)
	tests := []struct {
		name    string
		token   string
		channel string
	}{
		{"no token", "", ""},
		{"wrong audience", b.token(claims{"aud": "someone-else"}), ""},
		{"wrong issuer", b.token(claims{"iss": "https://evil.example"}), ""},
		{"expired", b.token(claims{"exp": time.Now().Add(-time.Hour).Unix()}), ""},
		{"other service URL", b.token(claims{"serviceurl": "https://elsewhere.example"}), ""},
		{"unknown signer", signToken(other, "other-key", b.claims(nil)), ""},
		{"key not endorsed for the channel", b.token(nil), "skype"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			act := b.activity(messageActivity("hi"))
			if tt.channel != "" {
				act["channelId"] = tt.channel
			}
			w := b.serve(act, tt.token)
			if w.Code != http.StatusUnauthorized {
				t.Errorf("status = %d, want 401", w.Code)
			}
		})
	}
}

func TestMessageRepliesInConversation(t *testing.T) {
	b := newTestBot(t, Config{})
	var got *chat.Message
	b.chat.OnMention(func(ctx context.Context, th *chat.Thread, m *chat.Message) error {
		got = m
		_, err := th.Post(ctx, chat.PostableMessage{Markdown: "Hi **there** {{emoji:wave}}", AIGenerated: true})
		return err
	})
	b.mustServe(b.activity(messageActivity("<at>Bot</at> hello <b>world</b>")))
	if got == nil {
		t.Fatal("mention handler did not run")
	}
	if got.Text != "@Bot hello world" || got.Author.UserName != "Alice" || got.Author.IsMe {
		t.Errorf("message = %q by %+v", got.Text, got.Author)
	}
	sends := b.api.callsTo("POST", "/v3/conversations/19:chat@thread.v2/activities")
	if len(sends) != 1 {
		t.Fatalf("sent %d activities, want 1: %v", len(sends), b.api.all())
	}
	s := sends[0]
	if s.Body["text"] != "Hi **there** 👋" || s.Body["textFormat"] != "markdown" {
		t.Errorf("activity = %v", s.Body)
	}
	if !strings.Contains(mustJSON(t, s.Body["entities"]), "AIGeneratedContent") {
		t.Errorf("entities = %v, want the AI label", s.Body["entities"])
	}
	if s.Auth != "Bearer bot-token" {
		t.Errorf("Authorization = %q", s.Auth)
	}
}

func TestOpenDMWithAnUnknownUser(t *testing.T) {
	b := newTestBot(t, Config{})
	if _, err := b.adapter.OpenDM(t.Context(), "29:new-user"); err == nil {
		t.Fatal("OpenDM of a user the bot has not met in a multi-tenant app: want an error")
	}
	threadID, err := b.adapter.OpenDMWith(t.Context(), "aad-object-id", DMOptions{TenantID: "tenant-1", ServiceURL: b.api.srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	creates := b.api.callsTo("POST", "/v3/conversations")
	if len(creates) != 1 {
		t.Fatalf("created %d conversations, want 1", len(creates))
	}
	if c := creates[0].Body; c["tenantId"] != "tenant-1" || !strings.Contains(mustJSON(t, c["members"]), "aad-object-id") {
		t.Errorf("conversation = %v", c)
	}
	th, err := DecodeThreadID(threadID)
	if err != nil || th.ConversationID != "act-1" || th.ServiceURL != b.api.srv.URL {
		t.Errorf("thread = %+v, %v", th, err)
	}
}

func TestOpenDMFallsBackToTheCloudsConnector(t *testing.T) {
	b := newTestBot(t, Config{AppTenantID: "tenant-1"})
	b.adapter.cloud.ServiceURL = USGovCloud.ServiceURL
	b.adapter.cfg.APIURL = b.api.srv.URL // the fake stands in for the connector
	threadID, err := b.adapter.OpenDMWith(t.Context(), "aad-object-id", DMOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if th, _ := DecodeThreadID(threadID); th.ServiceURL != "https://smba.infra.gov.teams.microsoft.us/teams" {
		t.Errorf("service URL %q, want GCC High's", th.ServiceURL)
	}
}

func TestCardActionInvoke(t *testing.T) {
	b := newTestBot(t, Config{})
	var got []chat.ActionEvent
	var mu sync.Mutex
	record := func(_ context.Context, e *chat.ActionEvent) error {
		mu.Lock()
		defer mu.Unlock()
		got = append(got, *e)
		return nil
	}
	b.chat.OnAction("approve", record)
	b.chat.OnAction("status", record)
	b.chat.OnAction("note", record)

	act := invokeActivity("adaptiveCard/action", map[string]any{"action": map[string]any{"type": "Action.Submit",
		"data": map[string]any{"actionId": "approve", "value": "v1", "note": "ok", "count": 3}}})
	w := b.mustServe(b.activity(act))
	if !strings.Contains(w.Body.String(), `"value":"OK"`) {
		t.Errorf("invoke response = %s, want the OK acknowledgement", w.Body.String())
	}
	if len(got) != 1 || got[0].Value != "v1" || got[0].Values["note"] != "ok" || got[0].Values["count"] != "3" {
		t.Fatalf("actions = %+v", got)
	}

	got = nil
	act = invokeActivity("adaptiveCard/action", map[string]any{"action": map[string]any{
		"data": map[string]any{"actionId": AutoSubmitActionID, "status": "on", "note": "x"}}})
	b.mustServe(b.activity(act))
	if len(got) != 2 {
		t.Fatalf("auto-submit delivered %d actions, want one per input", len(got))
	}
}

func TestQuestionCardWithCheckboxes(t *testing.T) {
	c := &card.Card{Title: "Which regions?", Children: []card.Child{
		card.Actions{card.Checkboxes{ID: "regions", Label: "Regions", Options: []card.Option{{Label: "EU", Value: "eu"}, {Label: "US", Value: "us"}, {Label: "Paris", Value: "Paris, France"}}, InitialOptions: []string{"eu"}}},
		card.TextInput{ID: "notes", Label: "Anything else?", Optional: true},
		card.Actions{card.Button{ID: "submit", Label: "Submit"}},
	}}
	ac, err := CardToAdaptiveCard(c, nil)
	if err != nil {
		t.Fatal(err)
	}
	got := mustJSON(t, ac)
	for _, want := range []string{`"isMultiSelect":true`, `"value":"eu"`, `"value":"Paris%2C France"`, `"type":"Input.Text"`, `"chatMultiInputs":["regions"]`} {
		if !strings.Contains(got, want) {
			t.Errorf("card lacks %s: %s", want, got)
		}
	}

	b := newTestBot(t, Config{})
	var e *chat.ActionEvent
	b.chat.OnAction("submit", func(_ context.Context, got *chat.ActionEvent) error { e = got; return nil })
	act := invokeActivity("adaptiveCard/action", map[string]any{"action": map[string]any{"type": "Action.Submit",
		"data": map[string]any{"actionId": "submit", "regions": "eu,Paris%2C France", "notes": "soon", multiInputsKey: []any{"regions"}}}})
	b.mustServe(b.activity(act))
	if e == nil {
		t.Fatal("submit handler did not run")
	}
	if e.Values["notes"] != "soon" || strings.Join(e.MultiValues["regions"], "|") != "eu|Paris, France" {
		t.Errorf("values = %v, multi = %v", e.Values, e.MultiValues)
	}
	if _, ok := e.Values["regions"]; ok {
		t.Errorf("values carry the multi-choice input as well: %v", e.Values)
	}
	if _, ok := e.Values[multiInputsKey]; ok {
		t.Errorf("values carry the reserved key: %v", e.Values)
	}
}

func TestNativeAdaptiveCard(t *testing.T) {
	b := newTestBot(t, Config{})
	ac := Object{"type": "AdaptiveCard", "version": "1.5", "body": []Object{{"type": "TextBlock", "text": "raw card"}}}
	if _, err := b.adapter.PostMessage(t.Context(), ThreadID{ConversationID: "a:1xyz", ServiceURL: b.api.srv.URL, ConversationType: Personal}.String(), chat.PostableMessage{Native: ac, FallbackText: "raw", Attachments: []chat.Attachment{{URL: "https://example.com/report.pdf", Name: "report.pdf"}}}); err != nil {
		t.Fatal(err)
	}
	all := b.api.all()
	last := all[len(all)-1]
	if got := mustJSON(t, last.Body["attachments"]); !strings.Contains(got, "raw card") || !strings.Contains(got, adaptiveCardType) || !strings.Contains(got, "report.pdf") {
		t.Errorf("attachments = %s", got)
	}
}

func TestDialogOpensAndValidates(t *testing.T) {
	b := newTestBot(t, Config{})
	b.chat.OnAction("feedback", func(ctx context.Context, e *chat.ActionEvent) error {
		_, err := e.OpenModal(&card.Modal{CallbackID: "fb", Title: "Feedback", Children: []card.ModalChild{
			card.TextInput{ID: "message", Label: "Message"},
		}})
		return err
	})
	b.chat.OnModalSubmit("fb", func(ctx context.Context, e *chat.ModalSubmitEvent) (chat.ModalResponse, error) {
		if e.Values["message"] != "short" {
			t.Errorf("values = %v", e.Values)
		}
		return chat.ModalResponse{Action: chat.ModalErrors, Errors: map[string]string{"message": "Say more"}}, nil
	})
	w := b.mustServe(b.activity(invokeActivity("task/fetch", map[string]any{"data": map[string]any{"actionId": "feedback", "msteams": map[string]any{"type": "task/fetch"}}})))
	var opened struct {
		Task struct {
			Type  string
			Value struct {
				Title string
				Card  struct{ Content map[string]any }
			}
		}
	}
	if err := json.Unmarshal(w.Body.Bytes(), &opened); err != nil || opened.Task.Type != "continue" || opened.Task.Value.Title != "Feedback" {
		t.Fatalf("task/fetch response = %s", w.Body.String())
	}
	actions := opened.Task.Value.Card.Content["actions"].([]any)
	data := actions[0].(map[string]any)["data"].(map[string]any)
	if data["__callbackId"] != "fb" || data["__contextId"] == "" {
		t.Fatalf("submit data = %v", data)
	}

	data["message"] = "short"
	w = b.mustServe(b.activity(invokeActivity("task/submit", map[string]any{"data": data})))
	if !strings.Contains(w.Body.String(), "Say more") {
		t.Errorf("task/submit response = %s, want the error", w.Body.String())
	}
}

func TestReactionsAndFeedback(t *testing.T) {
	b := newTestBot(t, Config{})
	var reactions []chat.ReactionEvent
	b.chat.OnReaction("", func(_ context.Context, e *chat.ReactionEvent) error {
		reactions = append(reactions, *e)
		return nil
	})
	var feedback *chat.ActionEvent
	b.chat.OnAction(FeedbackActionID, func(_ context.Context, e *chat.ActionEvent) error {
		feedback = e
		return nil
	})
	act := messageActivity("")
	act["type"] = "messageReaction"
	act["replyToId"] = "m1"
	act["reactionsAdded"] = []any{map[string]any{"type": "like"}}
	b.mustServe(b.activity(act))
	if len(reactions) != 1 || reactions[0].Emoji != chat.EmojiThumbsUp || !reactions[0].Added || reactions[0].MessageID != "m1" {
		t.Errorf("reactions = %+v", reactions)
	}

	fb := invokeActivity("message/submitAction", map[string]any{"actionName": "feedback",
		"actionValue": map[string]any{"reaction": "dislike", "feedback": `{"feedbackText":"Wrong answer"}`}})
	fb["replyToId"] = "m2"
	b.mustServe(b.activity(fb))
	if feedback == nil || feedback.Value != "negative" || feedback.Values["feedback"] != "Wrong answer" || feedback.MessageID != "m2" {
		t.Errorf("feedback = %+v", feedback)
	}
}

func TestStreamInAOneToOneChat(t *testing.T) {
	b := newTestBot(t, Config{})
	clock := time.Unix(1_700_000_000, 0)
	b.adapter.now = func() time.Time { return clock }
	threadID := ThreadID{ConversationID: "a:personal", ServiceURL: b.api.srv.URL, ConversationType: Personal}.String()
	chunks := func(yield func(chat.StreamChunk, error) bool) {
		for _, s := range []string{"Hello", " there", ", friend"} {
			if !yield(chat.TextChunk(s), nil) {
				return
			}
			clock = clock.Add(2 * time.Second)
		}
	}
	sent, err := b.adapter.Stream(t.Context(), threadID, chunks, chat.StreamOptions{FeedbackButtons: true})
	if err != nil {
		t.Fatal(err)
	}
	calls := b.api.callsTo("POST", "/v3/conversations/a:personal/activities")
	if len(calls) != 4 {
		t.Fatalf("sent %d activities, want 3 updates and the final message", len(calls))
	}
	for i, c := range calls[:3] {
		cd := c.Body["channelData"].(map[string]any)
		if c.Body["type"] != "typing" || cd["streamSequence"] != float64(i+1) {
			t.Errorf("update %d = %v", i, c.Body)
		}
		if i > 0 && cd["streamId"] != "act-1" {
			t.Errorf("update %d lacks the stream ID: %v", i, cd)
		}
	}
	final := calls[3].Body
	cd := final["channelData"].(map[string]any)
	if final["type"] != "message" || final["text"] != "Hello there, friend" || cd["streamType"] != "final" || cd["feedbackLoop"] == nil {
		t.Errorf("final = %v", final)
	}
	if sent.ID != "act-1" {
		t.Errorf("sent.ID = %q", sent.ID)
	}
}

func TestStreamKeepsWhatTeamsAcceptedAsAPrefix(t *testing.T) {
	b := newTestBot(t, Config{})
	clock := time.Unix(1_700_000_000, 0)
	b.adapter.now = func() time.Time { return clock }
	threadID := ThreadID{ConversationID: "a:personal", ServiceURL: b.api.srv.URL, ConversationType: Personal}.String()
	chunks := func(yield func(chat.StreamChunk, error) bool) {
		for _, s := range []string{"Hello {{emoji:wa", "ve}} there {", "{emoji:thumbs_up}}"} {
			if !yield(chat.TextChunk(s), nil) {
				return
			}
			clock = clock.Add(2 * time.Second)
		}
	}
	if _, err := b.adapter.Stream(t.Context(), threadID, chunks, chat.StreamOptions{}); err != nil {
		t.Fatal(err)
	}
	var texts []string
	for _, c := range b.api.callsTo("POST", "/v3/conversations/a:personal/activities") {
		texts = append(texts, c.Body["text"].(string))
	}
	want := []string{"Hello ", "Hello 👋 there ", "Hello 👋 there 👍", "Hello 👋 there 👍"}
	if !slices.Equal(texts, want) {
		t.Errorf("texts %q, want %q", texts, want)
	}
}

func TestStreamSendsAtMostOneRequestASecond(t *testing.T) {
	b := newTestBot(t, Config{})
	clock := time.Unix(1_700_000_000, 0)
	b.adapter.now = func() time.Time { return clock }
	var waited time.Duration
	b.adapter.sleep = func(_ context.Context, d time.Duration) error {
		if d > 0 {
			waited += d
			clock = clock.Add(d)
		}
		return nil
	}
	threadID := ThreadID{ConversationID: "a:personal", ServiceURL: b.api.srv.URL, ConversationType: Personal}.String()
	chunks := func(yield func(chat.StreamChunk, error) bool) {
		for _, s := range []string{"a", "b", "c"} {
			if !yield(chat.TextChunk(s), nil) {
				return
			}
			clock = clock.Add(600 * time.Millisecond)
		}
	}
	// The Chat's default interval is half a second, twice Teams' limit.
	if _, err := b.adapter.Stream(t.Context(), threadID, chunks, chat.StreamOptions{UpdateInterval: 500 * time.Millisecond}); err != nil {
		t.Fatal(err)
	}
	calls := b.api.callsTo("POST", "/v3/conversations/a:personal/activities")
	if len(calls) != 3 {
		t.Fatalf("sent %d activities, want updates at 0s and 1.2s and the final message", len(calls))
	}
	if waited != 400*time.Millisecond {
		t.Errorf("waited %v before the final message, want 400ms", waited)
	}
}

func TestStreamElsewherePostsOnce(t *testing.T) {
	b := newTestBot(t, Config{})
	threadID := ThreadID{ConversationID: "19:chat@thread.v2", ServiceURL: b.api.srv.URL}.String()
	if _, err := b.adapter.Stream(t.Context(), threadID, chat.TextChunks(func(yield func(string, error) bool) {
		_ = yield("one ", nil) && yield("two", nil)
	}), chat.StreamOptions{}); err != nil {
		t.Fatal(err)
	}
	calls := b.api.all()
	if len(calls) != 1 || calls[0].Body["text"] != "one two" {
		t.Errorf("calls = %v, want one post of the whole reply", calls)
	}
}

// testBot is a Chat with a Teams adapter, a fake Bot Connector and a fake
// Entra token endpoint, all on one test server.
type testBot struct {
	t       *testing.T
	chat    *chat.Chat
	adapter *Adapter
	api     *fakeTeams
	key     *rsa.PrivateKey
}

const testAppID = "00000000-0000-0000-0000-000000000abc"

type claims map[string]any

func newTestBot(t *testing.T, cfg Config) *testBot {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	api := newFakeTeams(t, &key.PublicKey)
	cfg.AppID = testAppID
	cfg.AppPassword = "secret"
	cfg.Cloud = Cloud{
		LoginEndpoint:     api.srv.URL + "/login",
		LoginTenant:       "botframework.com",
		BotScope:          "https://api.botframework.com/.default",
		OpenIDMetadataURL: api.srv.URL + "/v1/.well-known/openidconfiguration",
		TokenIssuer:       "https://api.botframework.com",
	}
	cfg.DialogOpenTimeout = 2 * time.Second
	a := New(cfg)
	c, err := chat.New(t.Context(), chat.Config{
		UserName: "Bot",
		Adapters: []chat.Adapter{a},
		State:    memory.New(),
		Go:       func(task func()) { task() },
		Logger:   slog.New(slog.DiscardHandler),
		OnError:  func(_ context.Context, err error) { t.Errorf("chat error: %v", err) },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Shutdown(context.Background()) })
	return &testBot{t: t, chat: c, adapter: a, api: api, key: key}
}

func (b *testBot) claims(extra claims) claims {
	c := claims{
		"iss":        "https://api.botframework.com",
		"aud":        testAppID,
		"exp":        time.Now().Add(time.Hour).Unix(),
		"nbf":        time.Now().Add(-time.Minute).Unix(),
		"serviceurl": b.api.srv.URL + "/",
	}
	for k, v := range extra {
		c[k] = v
	}
	return c
}

func (b *testBot) token(extra claims) string { return signToken(b.key, "test-key", b.claims(extra)) }

// activity fills in the service URL of the fake connector.
func (b *testBot) activity(act map[string]any) map[string]any {
	act["serviceUrl"] = b.api.srv.URL
	return act
}

func (b *testBot) serve(act map[string]any, token string) *httptest.ResponseRecorder {
	body, _ := json.Marshal(act)
	r := httptest.NewRequest(http.MethodPost, "/api/messages", strings.NewReader(string(body)))
	r.Header.Set("Content-Type", "application/json")
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	b.chat.Webhook("teams").ServeHTTP(w, r)
	return w
}

func (b *testBot) mustServe(act map[string]any) *httptest.ResponseRecorder {
	b.t.Helper()
	w := b.serve(act, b.token(nil))
	if w.Code != http.StatusOK {
		b.t.Fatalf("webhook status %d: %s", w.Code, w.Body.String())
	}
	return w
}

// messageActivity is a message from Alice in a group chat that mentions
// the bot.
func messageActivity(text string) map[string]any {
	return map[string]any{
		"type":         "message",
		"id":           "1700000000001",
		"timestamp":    "2026-12-21T10:00:00.000Z",
		"channelId":    "msteams",
		"from":         map[string]any{"id": "29:alice", "name": "Alice", "aadObjectId": "aad-alice"},
		"recipient":    map[string]any{"id": "28:" + testAppID, "name": "Bot"},
		"conversation": map[string]any{"id": "19:chat@thread.v2", "conversationType": "groupChat", "tenantId": "tenant-1"},
		"text":         text,
		"entities":     []any{map[string]any{"type": "mention", "mentioned": map[string]any{"id": "28:" + testAppID, "name": "Bot"}, "text": "<at>Bot</at>"}},
	}
}

func invokeActivity(name string, value map[string]any) map[string]any {
	act := messageActivity("")
	act["type"] = "invoke"
	act["name"] = name
	act["value"] = value
	delete(act, "entities")
	return act
}

func signToken(key *rsa.PrivateKey, kid string, c claims) string {
	header, _ := json.Marshal(map[string]string{"alg": "RS256", "typ": "JWT", "kid": kid})
	payload, _ := json.Marshal(c)
	signing := base64.RawURLEncoding.EncodeToString(header) + "." + base64.RawURLEncoding.EncodeToString(payload)
	digest := sha256.Sum256([]byte(signing))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
	if err != nil {
		panic(err)
	}
	return signing + "." + base64.RawURLEncoding.EncodeToString(sig)
}

// fakeTeams serves Bot Framework's signing keys, an Entra token endpoint
// and a Bot Connector that records activities.
type fakeTeams struct {
	srv *httptest.Server

	mu    sync.Mutex
	calls []connectorCall
	next  int
}

type connectorCall struct {
	Method, Path, Auth string
	Body               map[string]any
}

func newFakeTeams(t *testing.T, pub *rsa.PublicKey) *fakeTeams {
	f := &fakeTeams{}
	jwks, _ := json.Marshal(map[string]any{"keys": []any{map[string]any{
		"kty": "RSA", "kid": "test-key", "use": "sig", "endorsements": []string{"msteams"},
		"n": base64.RawURLEncoding.EncodeToString(pub.N.Bytes()),
		"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(pub.E)).Bytes()),
	}}})
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v1/.well-known/keys":
			w.Write(jwks)
			return
		case strings.HasPrefix(r.URL.Path, "/login/"):
			_ = r.ParseForm()
			if r.Form.Get("client_secret") != "secret" || r.Form.Get("grant_type") != "client_credentials" {
				http.Error(w, `{"error":"invalid_client"}`, http.StatusUnauthorized)
				return
			}
			w.Write([]byte(`{"access_token":"bot-token","expires_in":3600}`))
			return
		}
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		f.mu.Lock()
		f.calls = append(f.calls, connectorCall{Method: r.Method, Path: r.URL.Path, Auth: r.Header.Get("Authorization"), Body: body})
		f.next++
		id := "act-" + string(rune('0'+f.next))
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"id":"` + id + `"}`))
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeTeams) callsTo(method, path string) []connectorCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []connectorCall
	for _, c := range f.calls {
		if c.Method == method && c.Path == path {
			out = append(out, c)
		}
	}
	return out
}

func (f *fakeTeams) all() []connectorCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]connectorCall(nil), f.calls...)
}
