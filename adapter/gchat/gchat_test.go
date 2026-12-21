package gchat

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/internal/jwt"
	"github.com/autonomousminds/chat-go/state/memory"
)

func TestThreadIDMatchesTypeScript(t *testing.T) {
	tests := []struct {
		id   ThreadID
		want string
	}{
		{ThreadID{Space: "spaces/ABC123"}, "gchat:spaces/ABC123"},
		{ThreadID{Space: "spaces/ABC123", Thread: "spaces/ABC123/threads/xyz"}, "gchat:spaces/ABC123:c3BhY2VzL0FCQzEyMy90aHJlYWRzL3h5eg"},
		{ThreadID{Space: "spaces/DM123", DM: true}, "gchat:spaces/DM123:dm"},
		{ThreadID{Space: "spaces/DM123", Thread: "spaces/DM123/threads/t1", DM: true}, "gchat:spaces/DM123:c3BhY2VzL0RNMTIzL3RocmVhZHMvdDE:dm"},
	}
	for _, tt := range tests {
		if got := tt.id.String(); got != tt.want {
			t.Errorf("%+v encodes as %q, want %q", tt.id, got, tt.want)
		}
		back, err := DecodeThreadID(tt.want)
		if err != nil || back != tt.id {
			t.Errorf("DecodeThreadID(%q) = %+v, %v", tt.want, back, err)
		}
	}
	for _, bad := range []string{"", "gchat", "gchat:", "slack:C1", "gchat:spaces/A:!!"} {
		if _, err := DecodeThreadID(bad); !errors.Is(err, chat.ErrInvalidThreadID) {
			t.Errorf("DecodeThreadID(%q) error %v", bad, err)
		}
	}
}

func TestRequestVerification(t *testing.T) {
	b := newTestBot(t, Config{WorkspaceAddOnServiceAccountEmail: "service-42@gcp-sa-gsuiteaddons.iam.gserviceaccount.com"})
	endpointToken := func(email string) string {
		return b.oidcToken(claims{"aud": testEndpoint, "email": email})
	}
	pushToken := func(email string) string {
		return b.oidcToken(claims{"aud": testPushAudience, "email": email})
	}
	tests := []struct {
		name  string
		push  bool
		token string
		want  int
	}{
		{"Chat's ID token", false, endpointToken(chatServiceAccount), http.StatusOK},
		{"the app's add-on account", false, endpointToken("service-42@gcp-sa-gsuiteaddons.iam.gserviceaccount.com"), http.StatusOK},
		{"Chat's own project-number token", false, b.chatToken(claims{"aud": testProjectNumber}), http.StatusOK},
		{"Pub/Sub's push account", true, pushToken(testPushAccount), http.StatusOK},

		{"no token", false, "", http.StatusUnauthorized},
		{"a token for another URL", false, b.oidcToken(claims{"aud": "https://evil.example", "email": chatServiceAccount}), http.StatusUnauthorized},
		{"anyone's ID token for the URL", false, endpointToken("mallory@gmail.com"), http.StatusUnauthorized},
		{"another add-on's account", false, endpointToken("service-7@gcp-sa-gsuiteaddons.iam.gserviceaccount.com"), http.StatusUnauthorized},
		{"an unverified email", false, b.oidcToken(claims{"aud": testEndpoint, "email": chatServiceAccount, "email_verified": false}), http.StatusUnauthorized},
		{"an expired token", false, b.oidcToken(claims{"aud": testEndpoint, "email": chatServiceAccount, "exp": time.Now().Add(-time.Hour).Unix()}), http.StatusUnauthorized},
		{"a project token for another project", false, b.chatToken(claims{"aud": "999"}), http.StatusUnauthorized},
		{"the push account on the event path", false, endpointToken(testPushAccount), http.StatusUnauthorized},
		{"Chat's token on the push path", true, pushToken(chatServiceAccount), http.StatusUnauthorized},
		{"an event token as a push", true, endpointToken(chatServiceAccount), http.StatusUnauthorized},
		{"another push account", true, pushToken("other@proj.iam.gserviceaccount.com"), http.StatusUnauthorized},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body := map[string]any{"chat": map[string]any{}}
			if tt.push {
				body = pushBody("google.workspace.chat.message.v1.updated", map[string]any{})
			}
			if w := b.serve(body, tt.token); w.Code != tt.want {
				t.Errorf("status %d, want %d: %s", w.Code, tt.want, w.Body.String())
			}
		})
	}
}

func TestMentionGetsAThreadedReply(t *testing.T) {
	b := newTestBot(t, Config{})
	var got *chat.Message
	b.chat.OnMention(func(ctx context.Context, th *chat.Thread, m *chat.Message) error {
		got = m
		_, err := th.Post(ctx, chat.Markdown("**done** {{emoji:thumbs_up}}"))
		return err
	})
	// "😀 " is three UTF-16 code units: the mention starts at 3.
	msg := message("spaces/S1/messages/M1", "spaces/S1/threads/T1", "😀 @Chatbot hi", mention(3, 8))
	w := b.mustServe(messageEvent("spaces/S1", "SPACE", msg))
	if w.Body.String() != "{}\n" {
		t.Errorf("response %q", w.Body.String())
	}
	if got == nil {
		t.Fatal("mention handler did not run")
	}
	wantThread := ThreadID{Space: "spaces/S1", Thread: "spaces/S1/threads/T1"}.String()
	if got.Text != "😀 @Bot hi" || got.ThreadID != wantThread || !got.IsMention {
		t.Errorf("message %q in %s, mention %v", got.Text, got.ThreadID, got.IsMention)
	}
	if got.Author.UserID != "users/alice" || got.Author.FullName != "Alice" || got.Author.Email != "alice@example.com" || got.Author.IsMe {
		t.Errorf("author %+v", got.Author)
	}
	posts := b.api.callsTo(http.MethodPost, "/v1/spaces/S1/messages")
	if len(posts) != 1 {
		t.Fatalf("%d posts", len(posts))
	}
	p := posts[0]
	if p.Query.Get("messageReplyOption") != "REPLY_MESSAGE_FALLBACK_TO_NEW_THREAD" {
		t.Errorf("query %v", p.Query)
	}
	if p.JSON["text"] != "*done* 👍" || p.JSON["thread"].(map[string]any)["name"] != "spaces/S1/threads/T1" {
		t.Errorf("posted %v", p.JSON)
	}
}

func TestLegacyEventsOfAChatAppThatIsNotAnAddOn(t *testing.T) {
	b := newTestBot(t, Config{})
	var mentioned *chat.Message
	b.chat.OnMention(func(_ context.Context, _ *chat.Thread, m *chat.Message) error {
		mentioned = m
		return nil
	})
	var clicked *chat.ActionEvent
	b.chat.OnAction("approve", func(_ context.Context, e *chat.ActionEvent) error {
		clicked = e
		return nil
	})
	// Only apps that are not add-ons authenticate with the project number,
	// and they get events with the fields at the top level.
	token := b.chatToken(claims{"aud": testProjectNumber})
	msg := message("spaces/S1/messages/M1", "spaces/S1/threads/T1", "@Chatbot hi", mention(0, 8))
	legacyMessage := map[string]any{"type": "MESSAGE", "eventTime": "2026-12-21T10:00:00Z", "space": map[string]any{"name": "spaces/S1", "type": "ROOM"}, "message": msg, "user": msg["sender"]}
	if w := b.serve(legacyMessage, token); w.Code != http.StatusOK {
		t.Fatalf("status %d", w.Code)
	}
	if mentioned == nil || mentioned.Text != "@Bot hi" {
		t.Fatalf("mention %+v", mentioned)
	}
	legacyClick := map[string]any{
		"type": "CARD_CLICKED", "space": map[string]any{"name": "spaces/S1", "type": "ROOM"},
		"message": map[string]any{"name": "spaces/S1/messages/C1", "thread": map[string]any{"name": "spaces/S1/threads/T1"}},
		"user":    msg["sender"],
		"common":  map[string]any{"invokedFunction": testEndpoint, "parameters": map[string]any{"actionId": "approve", "value": "yes"}},
	}
	if w := b.serve(legacyClick, token); w.Code != http.StatusOK {
		t.Fatalf("status %d", w.Code)
	}
	if clicked == nil || clicked.Value != "yes" || clicked.User.UserID != "users/alice" {
		t.Errorf("action %+v", clicked)
	}
}

func TestOwnMessagesAreNotMentions(t *testing.T) {
	b := newTestBot(t, Config{})
	b.chat.OnMention(func(context.Context, *chat.Thread, *chat.Message) error {
		t.Error("handler ran for the bot's own message")
		return nil
	})
	msg := message("spaces/S1/messages/M2", "", "@Chatbot echo", mention(0, 8))
	msg["sender"] = map[string]any{"name": testBotUserID, "displayName": "Chatbot", "type": "BOT"}
	b.mustServe(messageEvent("spaces/S1", "SPACE", msg))
}

func TestPubSubMessageUsesTheCachedSender(t *testing.T) {
	b := newTestBot(t, Config{PubSubTopic: "projects/p/topics/chat"})
	var got []*chat.Message
	b.chat.OnMention(func(_ context.Context, _ *chat.Thread, m *chat.Message) error {
		got = append(got, m)
		return nil
	})
	// A webhook teaches the adapter Alice's name and email.
	b.mustServe(messageEvent("spaces/S1", "SPACE", message("spaces/S1/messages/M1", "spaces/S1/threads/T1", "@Chatbot one", mention(0, 8))))

	// Pub/Sub messages carry neither, nor mention offsets.
	msg := message("spaces/S1/messages/M2", "spaces/S1/threads/T2", "@Chatbot two", map[string]any{
		"type": "USER_MENTION", "userMention": map[string]any{"user": map[string]any{"name": testBotUserID, "displayName": "Chatbot", "type": "BOT"}},
	})
	msg["sender"] = map[string]any{"name": "users/alice", "type": "HUMAN"}
	b.mustServe(pushBody("google.workspace.chat.message.v1.created", map[string]any{"message": msg}))

	if len(got) != 2 {
		t.Fatalf("%d mentions", len(got))
	}
	m := got[1]
	if m.Text != "@Bot two" || m.Author.FullName != "Alice" || m.Author.Email != "alice@example.com" {
		t.Errorf("message %q by %+v", m.Text, m.Author)
	}
	if m.ThreadID != (ThreadID{Space: "spaces/S1", Thread: "spaces/S1/threads/T2"}).String() {
		t.Errorf("thread %s", m.ThreadID)
	}
	// The push renewed the space's subscription.
	if n := len(b.api.callsTo(http.MethodPost, "/v1/subscriptions")); n != 1 {
		t.Errorf("%d subscriptions created", n)
	}
}

func TestOtherWorkspaceEventsAreAcknowledged(t *testing.T) {
	b := newTestBot(t, Config{})
	b.chat.OnMention(func(context.Context, *chat.Thread, *chat.Message) error {
		t.Error("an updated message was delivered as new")
		return nil
	})
	msg := message("spaces/S1/messages/M1", "", "@Chatbot edited", mention(0, 8))
	w := b.mustServe(pushBody("google.workspace.chat.message.v1.updated", map[string]any{"message": msg}))
	if w.Body.String() != `{"success":true}`+"\n" {
		t.Errorf("response %q", w.Body.String())
	}
}

func TestCardClickBecomesAnAction(t *testing.T) {
	b := newTestBot(t, Config{})
	var got *chat.ActionEvent
	b.chat.OnAction("submit", func(_ context.Context, e *chat.ActionEvent) error {
		got = e
		return nil
	})
	b.mustServe(map[string]any{
		"chat": map[string]any{
			"user": map[string]any{"name": "users/alice", "displayName": "Alice", "type": "HUMAN"},
			"buttonClickedPayload": map[string]any{
				"space":   map[string]any{"name": "spaces/DM1", "spaceType": "DIRECT_MESSAGE"},
				"message": map[string]any{"name": "spaces/DM1/messages/C1"},
			},
		},
		"commonEventObject": map[string]any{
			"invokedFunction": testEndpoint,
			"parameters":      map[string]any{"actionId": "submit", "value": "ok"},
			"formInputs": map[string]any{
				"days":  map[string]any{"stringInputs": map[string]any{"value": []string{"mon", "tue"}}},
				"notes": map[string]any{"stringInputs": map[string]any{"value": []string{"bring cake"}}},
			},
		},
	})
	if got == nil {
		t.Fatal("action handler did not run")
	}
	// A direct message is one conversation: the message's own thread is dropped.
	wantThread := ThreadID{Space: "spaces/DM1", DM: true}.String()
	if got.Value != "ok" || got.ThreadID != wantThread || got.MessageID != "spaces/DM1/messages/C1" || got.User.UserID != "users/alice" {
		t.Errorf("action %+v", got)
	}
	if got.Values["notes"] != "bring cake" || strings.Join(got.MultiValues["days"], ",") != "mon,tue" {
		t.Errorf("values %v, multi %v", got.Values, got.MultiValues)
	}
}

func TestReactionIsDeliveredInItsThread(t *testing.T) {
	b := newTestBot(t, Config{})
	var got *chat.ReactionEvent
	b.chat.OnReaction("", func(_ context.Context, e *chat.ReactionEvent) error {
		got = e
		return nil
	})
	b.mustServe(pushBody("google.workspace.chat.reaction.v1.created", map[string]any{"reaction": map[string]any{
		"name":  "spaces/S1/messages/M1/reactions/R1",
		"user":  map[string]any{"name": "users/alice", "type": "HUMAN"},
		"emoji": map[string]any{"unicode": "👍"},
	}}))
	if got == nil {
		t.Fatal("reaction handler did not run")
	}
	wantThread := ThreadID{Space: "spaces/S1", Thread: "spaces/S1/threads/T1"}.String()
	if got.ThreadID != wantThread || got.MessageID != "spaces/S1/messages/M1" || got.Emoji != chat.EmojiThumbsUp || !got.Added {
		t.Errorf("reaction %+v", got)
	}
}

func TestOpenDM(t *testing.T) {
	b := newTestBot(t, Config{ImpersonateUser: "admin@example.com"})
	id, err := b.adapter.OpenDM(t.Context(), "users/known")
	if err != nil || id != "gchat:spaces/DMKNOWN:dm" {
		t.Errorf("existing DM: %q, %v", id, err)
	}
	if _, err := b.adapter.OpenDM(t.Context(), "users/new"); !errors.Is(err, ErrCannotOpenDM) {
		t.Errorf("new DM with an unknown email: %v, want ErrCannotOpenDM", err)
	}
	var subjects []string
	token := b.adapter.tokens.custom
	b.adapter.tokens.custom = func(ctx context.Context, scopes []string, subject string) (string, error) {
		subjects = append(subjects, subject)
		return token(ctx, scopes, subject)
	}
	if err := b.adapter.users.set(t.Context(), &User{Name: "users/new", DisplayName: "New", Email: "new@example.com"}); err != nil {
		t.Fatal(err)
	}
	id, err = b.adapter.OpenDM(t.Context(), "users/new")
	if err != nil || id != "gchat:spaces/DMNEW:dm" {
		t.Errorf("new DM: %q, %v", id, err)
	}
	setups := b.api.callsTo(http.MethodPost, "/v1/spaces:setup")
	if len(setups) != 1 || setups[0].Auth != "Bearer user-token" || !slices.Contains(subjects, "new@example.com") {
		t.Fatalf("setups %+v as %v", setups, subjects)
	}
	if space, _ := setups[0].JSON["space"].(map[string]any); space["singleUserBotDm"] != true || setups[0].JSON["memberships"] != nil {
		t.Errorf("setup body %v, want an app DM with no memberships", setups[0].JSON)
	}
	if !b.adapter.IsDM(id) {
		t.Errorf("IsDM(%q) = false", id)
	}
}

func TestMessagesOfAnotherSpaceAreRefused(t *testing.T) {
	b := newTestBot(t, Config{})
	thread := ThreadID{Space: "spaces/A", Thread: "spaces/A/threads/T"}.String()
	for _, msg := range []string{"spaces/B/messages/M1", "spaces/A/messages/M1/../../../B/messages/M1", "spaces/A/messages/M1?x=1", "M1"} {
		if _, err := b.adapter.EditMessage(t.Context(), thread, msg, chat.Text("x")); err == nil {
			t.Errorf("EditMessage(%q) succeeded", msg)
		}
		if err := b.adapter.DeleteMessage(t.Context(), thread, msg); err == nil {
			t.Errorf("DeleteMessage(%q) succeeded", msg)
		}
	}
	if calls := b.api.all(); len(calls) != 0 {
		t.Errorf("API called: %+v", calls)
	}
}

func TestEditReplacesCardsWithText(t *testing.T) {
	b := newTestBot(t, Config{})
	thread := ThreadID{Space: "spaces/A"}.String()
	if _, err := b.adapter.EditMessage(t.Context(), thread, "spaces/A/messages/M1", chat.Text("now text")); err != nil {
		t.Fatal(err)
	}
	calls := b.api.callsTo(http.MethodPatch, "/v1/spaces/A/messages/M1")
	if len(calls) != 1 || calls[0].Query.Get("updateMask") != "text,cardsV2" || calls[0].JSON["text"] != "now text" {
		t.Fatalf("edit %+v", calls)
	}
	if cards, ok := calls[0].JSON["cardsV2"].([]any); !ok || len(cards) != 0 {
		t.Errorf("cardsV2 %v, want []", calls[0].JSON["cardsV2"])
	}
}

func TestFilesAreNotSupported(t *testing.T) {
	b := newTestBot(t, Config{})
	m := chat.Text("see file")
	m.Files = []chat.FileUpload{{Filename: "a.txt", Data: []byte("a")}}
	_, err := b.adapter.PostMessage(t.Context(), ThreadID{Space: "spaces/A"}.String(), m)
	if !errors.Is(err, chat.ErrNotSupported) {
		t.Errorf("error %v", err)
	}
}

func TestSpaceSubscriptionIsCreatedOnce(t *testing.T) {
	b := newTestBot(t, Config{PubSubTopic: "projects/p/topics/chat", ImpersonateUser: "admin@example.com"})
	var wg sync.WaitGroup
	for range 5 {
		wg.Go(func() {
			if err := b.adapter.EnsureSpaceSubscription(t.Context(), "spaces/S1"); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if err := b.adapter.EnsureSpaceSubscription(t.Context(), "spaces/S1"); err != nil {
		t.Fatal(err)
	}
	creates := b.api.callsTo(http.MethodPost, "/v1/subscriptions")
	if len(creates) != 1 {
		t.Fatalf("%d subscriptions created", len(creates))
	}
	c := creates[0]
	if c.Auth != "Bearer events-token" || c.JSON["targetResource"] != "//chat.googleapis.com/spaces/S1" || c.JSON["ttl"] != "86400s" {
		t.Errorf("create %+v", c.JSON)
	}
	if c.JSON["notificationEndpoint"].(map[string]any)["pubsubTopic"] != "projects/p/topics/chat" {
		t.Errorf("endpoint %v", c.JSON["notificationEndpoint"])
	}
	raw, err := b.state.Get(t.Context(), "gchat:space-sub:spaces/S1")
	if err != nil || !strings.Contains(string(raw), `"subscriptionName":"subscriptions/new"`) {
		t.Errorf("cached %s, %v", raw, err)
	}
}

func TestExistingSpaceSubscriptionIsReused(t *testing.T) {
	b := newTestBot(t, Config{PubSubTopic: "projects/p/topics/chat"})
	b.api.existing = `{"subscriptions":[` +
		`{"name":"subscriptions/stale","expireTime":"` + time.Now().Add(10*time.Minute).Format(time.RFC3339) + `"},` +
		`{"name":"subscriptions/live","expireTime":"` + time.Now().Add(20*time.Hour).Format(time.RFC3339) + `"}]}`
	if err := b.adapter.EnsureSpaceSubscription(t.Context(), "spaces/S1"); err != nil {
		t.Fatal(err)
	}
	if n := len(b.api.callsTo(http.MethodPost, "/v1/subscriptions")); n != 0 {
		t.Errorf("%d subscriptions created", n)
	}
	lists := b.api.callsTo(http.MethodGet, "/v1/subscriptions")
	if len(lists) != 1 || lists[0].Query.Get("filter") != `event_types:"google.workspace.chat.message.v1.created" AND target_resource="//chat.googleapis.com/spaces/S1"` {
		t.Errorf("lists %+v", lists)
	}
	raw, _ := b.state.Get(t.Context(), "gchat:space-sub:spaces/S1")
	if !strings.Contains(string(raw), "subscriptions/live") {
		t.Errorf("cached %s", raw)
	}
	if err := b.adapter.EnsureSpaceSubscription(t.Context(), "spaces/S1/../../x"); err == nil {
		t.Error("a malformed space was accepted")
	}
}

func TestFetchMessagesOldestFirst(t *testing.T) {
	b := newTestBot(t, Config{})
	// Listed messages name their senders from what webhooks taught.
	b.mustServe(messageEvent("spaces/S1", "SPACE", message("spaces/S1/messages/M0", "", "hello")))
	thread := ThreadID{Space: "spaces/S1", Thread: "spaces/S1/threads/T1"}.String()
	page, err := b.adapter.FetchMessages(t.Context(), thread, chat.FetchOptions{Limit: 2})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Messages) != 2 || page.Messages[0].ID != "spaces/S1/messages/old" || page.Messages[1].ID != "spaces/S1/messages/new" || page.NextCursor != "next" {
		t.Fatalf("page %+v", page)
	}
	if a := page.Messages[1].Author; a.FullName != "Alice" || a.Email != "alice@example.com" {
		t.Errorf("author %+v", a)
	}
	if a := page.Messages[0].Author; a.UserID != "users/bob" || a.FullName != "User bob" {
		t.Errorf("unknown author %+v", a)
	}
	q := b.api.callsTo(http.MethodGet, "/v1/spaces/S1/messages")[0].Query
	if q.Get("filter") != `thread.name = "spaces/S1/threads/T1"` || q.Get("orderBy") != "createTime desc" || q.Get("pageSize") != "2" {
		t.Errorf("query %v", q)
	}
}

const (
	testEndpoint      = "https://bot.example/api/webhooks/gchat"
	testPushAudience  = "https://bot.example/api/webhooks/gchat/pubsub"
	testPushAccount   = "push@proj.iam.gserviceaccount.com"
	testProjectNumber = "123456"
	testBotUserID     = "users/bot"
)

type testBot struct {
	t       *testing.T
	chat    *chat.Chat
	adapter *Adapter
	api     *fakeGoogle
	state   chat.StateStore
}

// newTestBot returns a Chat with a Google Chat adapter that talks to a
// fake Google. Its tokens are "bot-token", "user-token" and
// "events-token", by identity.
func newTestBot(t *testing.T, cfg Config) *testBot {
	t.Helper()
	api := newFakeGoogle(t)
	cfg.BotUserID = testBotUserID
	cfg.UserName = "Bot"
	cfg.EndpointURL = testEndpoint
	cfg.ProjectNumber = testProjectNumber
	cfg.PubSubAudience = testPushAudience
	cfg.PubSubServiceAccountEmail = testPushAccount
	cfg.APIURL = api.srv.URL
	cfg.WorkspaceEventsURL = api.srv.URL
	cfg.Token = func(_ context.Context, scopes []string, subject string) (string, error) {
		switch {
		case subject != "" && strings.Join(scopes, " ") == strings.Join(eventsScopes, " "):
			return "events-token", nil
		case subject != "":
			return "user-token", nil
		}
		return "bot-token", nil
	}
	a := New(cfg)
	a.oidcKeys.URL = api.srv.URL + "/oauth2/v3/certs"
	a.chatKeys.URL = api.srv.URL + "/x509/chat"
	state := memory.New()
	c, err := chat.New(t.Context(), chat.Config{
		UserName: "Bot",
		Adapters: []chat.Adapter{a},
		State:    state,
		Go:       func(task func()) { task() },
		Logger:   slog.New(slog.DiscardHandler),
		OnError:  func(_ context.Context, err error) { t.Errorf("chat error: %v", err) },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Shutdown(context.Background()) })
	return &testBot{t: t, chat: c, adapter: a, api: api, state: state}
}

func (b *testBot) serve(body any, token string) *httptest.ResponseRecorder {
	raw, _ := json.Marshal(body)
	r := httptest.NewRequest(http.MethodPost, testEndpoint, strings.NewReader(string(raw)))
	r.Header.Set("Content-Type", "application/json")
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	b.chat.Webhook("gchat").ServeHTTP(w, r)
	return w
}

// mustServe posts an event or a push with a valid token for it.
func (b *testBot) mustServe(body map[string]any) *httptest.ResponseRecorder {
	b.t.Helper()
	token := b.oidcToken(claims{"aud": testEndpoint, "email": chatServiceAccount})
	if _, ok := body["subscription"]; ok {
		token = b.oidcToken(claims{"aud": testPushAudience, "email": testPushAccount})
	}
	w := b.serve(body, token)
	if w.Code != http.StatusOK {
		b.t.Fatalf("webhook status %d: %s", w.Code, w.Body.String())
	}
	return w
}

type claims map[string]any

// oidcToken is a Google ID token, signed with the fake's OpenID key.
func (b *testBot) oidcToken(extra claims) string {
	c := claims{"iss": "https://accounts.google.com", "email_verified": true, "exp": time.Now().Add(time.Hour).Unix()}
	for k, v := range extra {
		c[k] = v
	}
	return signToken(b.api.key, "oidc-1", c)
}

// chatToken is a token Chat's service account signs itself.
func (b *testBot) chatToken(extra claims) string {
	c := claims{"iss": chatServiceAccount, "exp": time.Now().Add(time.Hour).Unix()}
	for k, v := range extra {
		c[k] = v
	}
	return signToken(b.api.key, "chat-1", c)
}

// messageEvent is a message to the app, in the add-on event format.
func messageEvent(space, spaceType string, msg map[string]any) map[string]any {
	return map[string]any{
		"chat": map[string]any{
			"user":      msg["sender"],
			"eventTime": "2026-12-21T10:00:00Z",
			"messagePayload": map[string]any{
				"space":   map[string]any{"name": space, "spaceType": spaceType},
				"message": msg,
			},
		},
	}
}

// message is a message from Alice.
func message(name, thread, text string, annotations ...map[string]any) map[string]any {
	m := map[string]any{
		"name":        name,
		"sender":      map[string]any{"name": "users/alice", "displayName": "Alice", "email": "alice@example.com", "type": "HUMAN"},
		"createTime":  "2026-12-21T10:00:00Z",
		"text":        text,
		"annotations": annotations,
	}
	if thread != "" {
		m["thread"] = map[string]any{"name": thread}
	}
	return m
}

// mention is an annotation mentioning the bot at a UTF-16 offset.
func mention(start, length int) map[string]any {
	return map[string]any{
		"type": "USER_MENTION", "startIndex": start, "length": length,
		"userMention": map[string]any{"user": map[string]any{"name": testBotUserID, "displayName": "Chatbot", "type": "BOT"}, "type": "MENTION"},
	}
}

// pushBody is a Pub/Sub push of a Workspace Events notification in
// spaces/S1.
func pushBody(eventType string, payload map[string]any) map[string]any {
	data, _ := json.Marshal(payload)
	return map[string]any{
		"message": map[string]any{
			"data":        base64.StdEncoding.EncodeToString(data),
			"messageId":   "pm-1",
			"publishTime": "2026-12-21T10:00:00Z",
			"attributes": map[string]string{
				"ce-type":    eventType,
				"ce-subject": "//chat.googleapis.com/spaces/S1",
				"ce-time":    "2026-12-21T10:00:00Z",
			},
		},
		"subscription": "projects/p/subscriptions/chat-push",
	}
}

func signToken(key *rsa.PrivateKey, kid string, c claims) string {
	raw, err := jwt.Sign(key, kid, c)
	if err != nil {
		panic(err)
	}
	return raw
}

// fakeGoogle serves Google's signing keys, the Chat API and the Workspace
// Events API, and records the API calls.
type fakeGoogle struct {
	srv *httptest.Server
	key *rsa.PrivateKey
	// existing is the body of a subscriptions.list response.
	existing string

	mu    sync.Mutex
	calls []apiCall
}

type apiCall struct {
	Method string
	Path   string
	Query  url.Values
	Auth   string
	JSON   map[string]any
}

func newFakeGoogle(t *testing.T) *fakeGoogle {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeGoogle{key: key, existing: `{}`}
	jwks, _ := json.Marshal(map[string]any{"keys": []any{map[string]string{
		"kid": "oidc-1", "kty": "RSA", "alg": "RS256", "use": "sig",
		"n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()),
		"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes()),
	}}})
	certs, _ := json.Marshal(map[string]string{"chat-1": selfSigned(t, key)})
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth2/v3/certs":
			_, _ = w.Write(jwks)
			return
		case "/x509/chat":
			_, _ = w.Write(certs)
			return
		}
		body, _ := io.ReadAll(r.Body)
		call := apiCall{Method: r.Method, Path: r.URL.Path, Query: r.URL.Query(), Auth: r.Header.Get("Authorization")}
		_ = json.Unmarshal(body, &call.JSON)
		f.mu.Lock()
		f.calls = append(f.calls, call)
		existing := f.existing
		f.mu.Unlock()
		if !strings.HasPrefix(call.Auth, "Bearer ") {
			http.Error(w, `{"error":{"code":401,"status":"UNAUTHENTICATED","message":"no token"}}`, http.StatusUnauthorized)
			return
		}
		notFound := func() {
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"error":{"code":404,"status":"NOT_FOUND","message":"not found"}}`)
		}
		switch route := r.Method + " " + r.URL.Path; {
		case route == "GET /v1/spaces:findDirectMessage":
			if r.URL.Query().Get("name") == "users/known" {
				_, _ = io.WriteString(w, `{"name":"spaces/DMKNOWN","spaceType":"DIRECT_MESSAGE"}`)
				return
			}
			notFound()
		case route == "POST /v1/spaces:setup":
			_, _ = io.WriteString(w, `{"name":"spaces/DMNEW","spaceType":"DIRECT_MESSAGE"}`)
		case route == "GET /v1/subscriptions":
			// Google rejects a filter without an event type.
			if !strings.Contains(r.URL.Query().Get("filter"), "event_types:") {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"error":{"code":400,"status":"INVALID_ARGUMENT"}}`)
				return
			}
			_, _ = io.WriteString(w, existing)
		case route == "POST /v1/subscriptions":
			_, _ = io.WriteString(w, `{"name":"operations/1","done":true,"response":{"name":"subscriptions/new","expireTime":"`+
				time.Now().Add(24*time.Hour).UTC().Format(time.RFC3339)+`"}}`)
		case route == "GET /v1/spaces/S1/messages/M1":
			_, _ = io.WriteString(w, `{"name":"spaces/S1/messages/M1","thread":{"name":"spaces/S1/threads/T1"},"space":{"name":"spaces/S1","spaceType":"SPACE"}}`)
		case route == "GET /v1/spaces/S1/messages":
			_, _ = io.WriteString(w, `{"messages":[`+
				`{"name":"spaces/S1/messages/new","sender":{"name":"users/alice","type":"HUMAN"},"text":"second","createTime":"2026-12-21T10:01:00Z","thread":{"name":"spaces/S1/threads/T1"}},`+
				`{"name":"spaces/S1/messages/old","sender":{"name":"users/bob","type":"HUMAN"},"text":"first","createTime":"2026-12-21T10:00:00Z","thread":{"name":"spaces/S1/threads/T1"}}],`+
				`"nextPageToken":"next"}`)
		case route == "GET /v1/users/alice":
			notFound()
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/messages"):
			space := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v1/"), "/messages")
			_ = json.NewEncoder(w).Encode(map[string]any{"name": space + "/messages/sent-1", "thread": call.JSON["thread"]})
		case r.Method == http.MethodPatch:
			_ = json.NewEncoder(w).Encode(map[string]any{"name": strings.TrimPrefix(r.URL.Path, "/v1/")})
		default:
			notFound()
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeGoogle) callsTo(method, path string) []apiCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []apiCall
	for _, c := range f.calls {
		if c.Method == method && c.Path == path {
			out = append(out, c)
		}
	}
	return out
}

func (f *fakeGoogle) all() []apiCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]apiCall(nil), f.calls...)
}

// selfSigned returns a PEM certificate for key, as Google publishes the
// Chat service account's keys.
func selfSigned(t *testing.T, key *rsa.PrivateKey) string {
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: chatServiceAccount},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}
