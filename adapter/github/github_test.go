package github

import (
	"context"
	"crypto"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/card"
	"github.com/autonomousminds/chat-go/internal/failstore"
	"github.com/autonomousminds/chat-go/internal/oneshot"
	"github.com/autonomousminds/chat-go/state/memory"
)

func TestThreadIDMatchesTypeScript(t *testing.T) {
	tests := []struct {
		id   ThreadID
		want string
	}{
		{ThreadID{Owner: "acme", Repo: "app", Number: 42}, "github:acme/app:42"},
		{ThreadID{Owner: "acme", Repo: "app", Number: 42, Issue: true}, "github:acme/app:issue:42"},
		{ThreadID{Owner: "acme", Repo: "app.js", Number: 42, ReviewCommentID: 200}, "github:acme/app.js:42:rc:200"},
	}
	for _, tt := range tests {
		if got := tt.id.String(); got != tt.want {
			t.Errorf("%+v encodes as %q, want %q", tt.id, got, tt.want)
		}
		if back, err := DecodeThreadID(tt.want); err != nil || back != tt.id {
			t.Errorf("DecodeThreadID(%q) = %+v, %v", tt.want, back, err)
		}
	}
	for _, bad := range []string{"", "github:acme", "github:acme/app", "github:acme/app:0", "github:acme/app:issue:4:rc:5", "slack:acme/app:1", "github:a/b/c:1", "github:acme/app:x", "github:../app:1", "github:acme/..:issue:1", "github:./app:1:rc:2"} {
		if _, err := DecodeThreadID(bad); !errors.Is(err, chat.ErrInvalidThreadID) {
			t.Errorf("DecodeThreadID(%q) error %v", bad, err)
		}
	}
}

func TestWebhookVerification(t *testing.T) {
	b := newTestBot(t, Config{Token: "pat"})
	body := []byte(`{"action":"created"}`)
	for name, sig := range map[string]string{
		"missing":    "",
		"wrong":      "sha256=" + strings.Repeat("0", 64),
		"not hex":    "sha256=zz",
		"other body": sign("secret", []byte(`{}`)),
	} {
		if w := b.serve("issue_comment", body, sig); w.Code != http.StatusUnauthorized {
			t.Errorf("%s signature: status %d", name, w.Code)
		}
	}
	if w := b.deliver("ping", map[string]any{"zen": "Keep it simple"}); w.Code != http.StatusOK || w.Body.String() != "pong" {
		t.Errorf("ping: %d %q", w.Code, w.Body.String())
	}
	if w := b.serve("issue_comment", []byte("not json"), sign("secret", []byte("not json"))); w.Code != http.StatusBadRequest {
		t.Errorf("invalid JSON: status %d", w.Code)
	}
}

func TestOversizedWebhookIsRefused(t *testing.T) {
	b := newTestBot(t, Config{Token: "pat"})
	body := []byte(strings.Repeat(" ", maxWebhookSize+1))
	if w := b.serve("issue_comment", body, sign("secret", body)); w.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("status %d", w.Code)
	}
}

func TestMentions(t *testing.T) {
	tests := []struct {
		userName, body string
		want           bool
	}{
		{"test-bot", "@test-bot please review", true},
		{"test-bot", "run `@test-bot review`", false},
		{"test-bot", "```\n@test-bot review\n```", false},
		{"test-bot", "> > **@test-bot**", false},
		{"test-bot", "<!-- @test-bot -->", false},
		{"test-bot", "<div>\n@test-bot\n</div>", false},
		{"test-bot", "> @test-bot\n\n**@TEST-BOT**, review", true},
		{"test-bot", "@test-botx hi", false},
		{"test-bot", "@test-bot-extra", false},
		{"test-bot", "mail jane@test-bot.com", false},
		{"test-bot", "@777 please review", true},
		// People mention an App by its name, without the "[bot]" of its login.
		{"my-app[bot]", "@my-app please review", true},
		{"my-app[bot]", "@my-app[bot] please review", true},
		{"my-app[bot]", "@my-apps please review", false},
	}
	for _, tt := range tests {
		a := New(Config{UserName: tt.userName, BotUserID: 777})
		if m := a.parseBody(tt.body); m.IsMention != tt.want {
			t.Errorf("%s: %q mentions the bot: %v, want %v", tt.userName, tt.body, m.IsMention, tt.want)
		}
	}
}

func TestIssueCommentMentionIsAnswered(t *testing.T) {
	b := newTestBot(t, Config{Token: "pat", UserName: "review-bot"})
	var got []*chat.Message
	b.chat.OnMention(func(ctx context.Context, th *chat.Thread, m *chat.Message) error {
		got = append(got, m)
		_, err := th.Post(ctx, chat.Markdown("On it {{emoji:rocket}}"))
		return err
	})
	b.mustDeliver("issue_comment", issueCommentEvent(100, "@review-bot please look", 500, false))
	b.mustDeliver("issue_comment", issueCommentEvent(101, "no mention here", 500, false))

	if len(got) != 1 {
		t.Fatalf("handled %d messages", len(got))
	}
	m := got[0]
	if m.ID != "100" || m.ThreadID != "github:acme/app:issue:42" || !m.IsMention || m.Author.UserName != "alice" || m.Author.IsMe {
		t.Errorf("message %+v", m)
	}
	raw := m.Raw.(*RawMessage)
	if raw.Type != "issue_comment" || raw.ThreadType != "issue" || raw.Number != 42 {
		t.Errorf("raw %+v", raw)
	}
	posts := b.api.callsTo("POST", "/repos/acme/app/issues/42/comments")
	if len(posts) != 1 || posts[0].JSON["body"] != "On it 🚀" || posts[0].Auth != "Bearer pat" {
		t.Errorf("posts %+v", posts)
	}
}

func TestTheBotsOwnCommentsAreIgnored(t *testing.T) {
	b := newTestBot(t, Config{Token: "pat"})
	handled := 0
	b.chat.OnSubscribedMessage(func(context.Context, *chat.Thread, *chat.Message) error { handled++; return nil })
	b.chat.OnMention(func(context.Context, *chat.Thread, *chat.Message) error { handled++; return nil })
	// The bot's user ID came from GET /user at start.
	b.mustDeliver("issue_comment", issueCommentEvent(100, "@github-bot loop?", botID, true))
	if handled != 0 {
		t.Errorf("the bot's own comment was handled")
	}
}

// The bot's user ID is looked up again when fetching it at start failed.
func TestTheBotsOwnCommentsAreIgnoredAfterAFailedStart(t *testing.T) {
	b := newTestBot(t, Config{Token: "pat"})
	b.adapter.botUserID.Store(0)
	handled := 0
	b.chat.OnMention(func(context.Context, *chat.Thread, *chat.Message) error { handled++; return nil })
	b.mustDeliver("issue_comment", issueCommentEvent(100, "@github-bot loop?", botID, true))
	if handled != 0 {
		t.Errorf("the bot's own comment was handled")
	}
}

func TestReviewCommentRepliesStayInTheirThread(t *testing.T) {
	b := newTestBot(t, Config{Token: "pat"})
	var threads []string
	b.chat.OnMention(func(ctx context.Context, th *chat.Thread, m *chat.Message) error {
		threads = append(threads, th.ID())
		_, err := th.Post(ctx, chat.Text("Fixed."))
		return err
	})
	b.mustDeliver("pull_request_review_comment", reviewCommentEvent(201, 200, "@github-bot why?"))
	b.mustDeliver("pull_request_review_comment", reviewCommentEvent(300, 0, "@github-bot new thread"))
	if fmt.Sprint(threads) != "[github:acme/app:7:rc:200 github:acme/app:7:rc:300]" {
		t.Errorf("threads %v", threads)
	}
	if n := len(b.api.callsTo("POST", "/repos/acme/app/pulls/7/comments/200/replies")); n != 1 {
		t.Errorf("%d replies in thread 200", n)
	}
	if n := len(b.api.callsTo("POST", "/repos/acme/app/pulls/7/comments/300/replies")); n != 1 {
		t.Errorf("%d replies in thread 300", n)
	}
}

func TestOpenedIssueIsTheThreadsFirstMessage(t *testing.T) {
	b := newTestBot(t, Config{Token: "pat"})
	var got *chat.Message
	b.chat.OnMention(func(ctx context.Context, th *chat.Thread, m *chat.Message) error {
		got = m
		return b.adapter.AddReaction(ctx, th.ID(), m.ID, "eyes")
	})
	b.mustDeliver("issues", map[string]any{
		"action": "opened", "repository": repository, "sender": alice,
		"issue": map[string]any{"id": 9001, "number": 42, "title": "Crash on start", "body": "@github-bot see logs", "state": "open",
			"user": alice, "created_at": "2026-12-21T10:00:00Z", "updated_at": "2026-12-21T10:00:00Z"},
	})
	if got == nil || got.ID != "github:acme/app:issue:42" || got.Text != "Crash on start\n\n@github-bot see logs" {
		t.Fatalf("message %+v", got)
	}
	if calls := b.api.callsTo("POST", "/repos/acme/app/issues/42/reactions"); len(calls) != 1 || calls[0].JSON["content"] != "eyes" {
		t.Errorf("reaction %v", calls)
	}
	if err := b.adapter.DeleteMessage(t.Context(), got.ThreadID, got.ID); !errors.Is(err, ErrMessageID) {
		t.Errorf("deleting the issue as a comment: %v", err)
	}
}

func TestMultiTenantApp(t *testing.T) {
	key, pemKey := rsaKey(t)
	b := newTestBot(t, Config{AppID: "12", PrivateKey: pemKey})
	var replied []string
	b.chat.OnMention(func(ctx context.Context, th *chat.Thread, m *chat.Message) error {
		replied = append(replied, m.ID)
		_, err := th.Post(ctx, chat.Text("Hello"))
		return err
	})
	if b.adapter.BotUserID() != "" {
		t.Fatalf("bot ID known before any webhook: %s", b.adapter.BotUserID())
	}
	event := issueCommentEvent(100, "@github-bot hi", 500, false)
	event["installation"] = map[string]any{"id": 77}
	b.mustDeliver("issue_comment", event)

	// The installation token comes from the App's JWT.
	tokens := b.api.callsTo("POST", "/app/installations/77/access_tokens")
	if len(tokens) != 1 {
		t.Fatalf("%d token requests", len(tokens))
	}
	claims := verifyJWT(t, &key.PublicKey, strings.TrimPrefix(tokens[0].Auth, "Bearer "))
	if claims["iss"] != "12" {
		t.Errorf("JWT claims %v", claims)
	}
	// The bot's ID came from its App's bot account, as GET /user refuses an
	// installation token.
	if b.adapter.BotUserID() != "9999" {
		t.Errorf("bot ID %q", b.adapter.BotUserID())
	}
	if posts := b.api.callsTo("POST", "/repos/acme/app/issues/42/comments"); len(replied) != 1 || len(posts) != 1 || posts[0].Auth != "Bearer inst-token-77" {
		t.Errorf("replies %v, posts %+v", replied, posts)
	}
	if inst, err := b.adapter.Installation(t.Context(), "github:acme/app:issue:42"); err != nil || inst != 77 {
		t.Errorf("Installation = %d, %v", inst, err)
	}
	if _, err := b.adapter.PostMessage(t.Context(), "github:other/repo:1", chat.Text("x")); !errors.Is(err, ErrNoInstallation) {
		t.Errorf("unknown repository: %v", err)
	}
}

// GitHub does not send a comment again, so one failed call to the state store
// must not lose it, also not the one that records the installation.
func TestOneStoreFailureLosesNoComment(t *testing.T) {
	_, pemKey := rsaKey(t)
	for n, failed := 1, "?"; failed != ""; n++ {
		api := newFakeGitHub(t)
		a := New(Config{AppID: "12", PrivateKey: pemKey, BotUserID: botID, WebhookSecret: "secret", APIURL: api.srv.URL})
		state := failstore.New(n)
		c, err := chat.New(t.Context(), chat.Config{
			UserName: "github-bot", Adapters: []chat.Adapter{a}, State: state,
			Go: func(task func()) { task() }, Logger: slog.New(slog.DiscardHandler),
			OnError: func(_ context.Context, err error) {
				if !errors.Is(err, failstore.ErrDown) {
					t.Errorf("chat error: %v", err)
				}
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		mentions := 0
		c.OnMention(func(context.Context, *chat.Thread, *chat.Message) error { mentions++; return nil })
		event := issueCommentEvent(100, "@github-bot hi", 500, false)
		event["installation"] = map[string]any{"id": 77}
		b := &testBot{t: t, chat: c, adapter: a, api: api}
		b.mustDeliver("issue_comment", event)
		if err := c.Shutdown(t.Context()); err != nil {
			t.Error(err)
		}
		if failed = state.Failed(); mentions != 1 {
			t.Errorf("failure of call %d, %s: %d mentions", n, failed, mentions)
		}
	}
}

func TestInvalidInstallationIsNotStored(t *testing.T) {
	for _, id := range []any{"77", -5, 1.5, nil} {
		_, pemKey := rsaKey(t)
		b := newTestBot(t, Config{AppID: "12", PrivateKey: pemKey, BotUserID: botID})
		event := issueCommentEvent(100, "hi", 500, false)
		event["installation"] = map[string]any{"id": id}
		b.mustDeliver("issue_comment", event)
		if inst, err := b.adapter.Installation(t.Context(), "github:acme/app:issue:42"); err != nil || inst != 0 {
			t.Errorf("installation ID %v stored as %d, %v", id, inst, err)
		}
	}
}

// A user ID names no repository, so a multi-tenant App looks a user up as
// the installation whose webhook is being handled.
func TestFetchUserAsTheWebhooksInstallation(t *testing.T) {
	_, pemKey := rsaKey(t)
	b := newTestBot(t, Config{AppID: "12", PrivateKey: pemKey, BotUserID: botID})
	b.chat.OnMention(func(ctx context.Context, _ *chat.Thread, m *chat.Message) error {
		u, err := b.adapter.FetchUser(ctx, m.Author.UserID)
		if err != nil || u == nil || u.UserName != "alice" {
			t.Errorf("FetchUser in a handler = %+v, %v", u, err)
		}
		return nil
	})
	for _, inst := range []int{101, 202} {
		event := issueCommentEvent(inst, "@github-bot hi", 500, false)
		event["installation"] = map[string]any{"id": inst}
		b.mustDeliver("issue_comment", event)
	}
	calls := b.api.callsTo("GET", "/user/500")
	if len(calls) != 2 || calls[0].Auth != "Bearer inst-token-101" || calls[1].Auth != "Bearer inst-token-202" {
		t.Errorf("calls %+v", calls)
	}
	if _, err := b.adapter.FetchUser(t.Context(), "500"); !errors.Is(err, ErrNoInstallation) {
		t.Errorf("outside a handler: %v", err)
	}
}

func TestRevokedInstallationTokenIsReplaced(t *testing.T) {
	_, pemKey := rsaKey(t)
	b := newTestBot(t, Config{AppID: "12", PrivateKey: pemKey, InstallationID: 77, BotUserID: botID})
	refusals := 1
	b.api.override = func(w http.ResponseWriter, r *http.Request) bool {
		if !strings.HasSuffix(r.URL.Path, "/comments") || refusals == 0 {
			return false
		}
		refusals--
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"message":"Bad credentials"}`)
		return true
	}
	post := func() error {
		_, err := b.adapter.PostMessage(t.Context(), "github:acme/app:42", chat.Text("x"))
		return err
	}
	if err := post(); err != nil {
		t.Fatal(err)
	}
	if n := len(b.api.callsTo("POST", "/app/installations/77/access_tokens")); n != 2 {
		t.Errorf("%d tokens requested, want 2", n)
	}
	// One retry only.
	refusals = 2
	var api *APIError
	if err := post(); !errors.As(err, &api) || api.StatusCode != http.StatusUnauthorized {
		t.Errorf("refused twice: %v", err)
	}
}

// Tokens are renewed early. When that fails, the old one still works.
func TestFailedRenewalKeepsAValidToken(t *testing.T) {
	_, pemKey := rsaKey(t)
	b := newTestBot(t, Config{AppID: "12", PrivateKey: pemKey, InstallationID: 77, BotUserID: botID})
	if _, err := b.adapter.token(t.Context(), 77, ""); err != nil {
		t.Fatal(err)
	}
	b.api.override = func(w http.ResponseWriter, r *http.Request) bool {
		w.WriteHeader(http.StatusBadGateway)
		return true
	}
	expires := time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC)
	b.adapter.now = func() time.Time { return expires.Add(-10 * time.Second) }
	if token, err := b.adapter.token(t.Context(), 77, ""); err != nil || token != "inst-token-77" {
		t.Errorf("just before it expires: %q, %v", token, err)
	}
	if _, err := b.adapter.token(oneshot.Context(t.Context()), 77, "inst-token-77"); err == nil {
		t.Error("a refused token was used again")
	}
	b.adapter.now = func() time.Time { return expires.Add(24 * time.Hour) }
	if _, err := b.adapter.token(oneshot.Context(t.Context()), 77, ""); err == nil {
		t.Error("an expired token was used")
	}
}

// A slow token request holds up neither other installations nor a caller
// whose context ends.
func TestTokenRequestsDoNotBlockEachOther(t *testing.T) {
	_, pemKey := rsaKey(t)
	b := newTestBot(t, Config{AppID: "12", PrivateKey: pemKey, BotUserID: botID})
	started, release := make(chan struct{}), make(chan struct{})
	b.api.override = func(_ http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path == "/app/installations/1/access_tokens" {
			close(started)
			<-release
		}
		return false
	}
	slow := make(chan error)
	go func() {
		_, err := b.adapter.token(context.Background(), 1, "")
		slow <- err
	}()
	<-started
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if token, err := b.adapter.token(ctx, 2, ""); err != nil || token != "inst-token-2" {
		t.Errorf("other installation: %q, %v", token, err)
	}
	ended, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := b.adapter.token(ended, 1, ""); !errors.Is(err, context.Canceled) {
		t.Errorf("ended context: %v", err)
	}
	close(release)
	if err := <-slow; err != nil {
		t.Error(err)
	}
}

func TestInstallationID(t *testing.T) {
	for _, tt := range []struct {
		body string
		id   int64
		ok   bool
	}{
		{`{}`, 0, false}, {`{"installation":null}`, 0, false}, {`{"installation":{}}`, 0, false}, {`{"installation":{"id":null}}`, 0, false},
		{`{"installation":{"id":77}}`, 77, true},
		{`{"installation":{"id":0}}`, -1, true}, {`{"installation":{"id":-5}}`, -1, true}, {`{"installation":{"id":"77"}}`, -1, true},
	} {
		var p webhookPayload
		if err := json.Unmarshal([]byte(tt.body), &p); err != nil {
			t.Fatal(err)
		}
		if id, ok := installationID(p); id != tt.id || ok != tt.ok {
			t.Errorf("installationID of %s = %d, %t, want %d, %t", tt.body, id, ok, tt.id, tt.ok)
		}
	}
}

func TestAppBeforeInitialize(t *testing.T) {
	_, pemKey := rsaKey(t)
	a := New(Config{AppID: "12", PrivateKey: pemKey, InstallationID: 77, WebhookSecret: "s"})
	if _, err := a.PostMessage(t.Context(), "github:acme/app:1", chat.Text("x")); !errors.Is(err, errNoHost) {
		t.Errorf("error %v", err)
	}
}

func TestPrivateKeyWithEscapedNewlines(t *testing.T) {
	_, pemKey := rsaKey(t)
	b := newTestBot(t, Config{AppID: "12", PrivateKey: strings.ReplaceAll(pemKey, "\n", `\n`), InstallationID: 77, BotUserID: botID})
	if _, err := b.adapter.PostMessage(t.Context(), "github:acme/app:1", chat.Text("x")); err != nil {
		t.Error(err)
	}
}

func TestOtherInstallationsAreRefused(t *testing.T) {
	_, pemKey := rsaKey(t)
	b := newTestBot(t, Config{AppID: "12", PrivateKey: pemKey, InstallationID: 77, BotUserID: botID})
	event := issueCommentEvent(100, "@github-bot hi", 500, false)
	event["installation"] = map[string]any{"id": 78}
	if w := b.deliver("issue_comment", event); w.Code != http.StatusNotFound {
		t.Errorf("comment from another installation: status %d", w.Code)
	}
	event["action"] = "deleted"
	if w := b.deliver("issue_comment", event); w.Code != http.StatusOK {
		t.Errorf("other event from another installation: status %d", w.Code)
	}
}

func TestInstallationTokenFunc(t *testing.T) {
	b := newTestBot(t, Config{InstallationToken: func(context.Context) (string, error) { return "connect-token", nil }})
	if _, err := b.adapter.PostMessage(t.Context(), "github:acme/app:42", chat.Text("first")); err != nil {
		t.Fatal(err)
	}
	if b.adapter.BotUserID() != "9999" {
		t.Errorf("bot ID not learnt from the first comment: %q", b.adapter.BotUserID())
	}
	if len(b.api.callsTo("GET", "/user")) != 0 {
		t.Error("GET /user tried with an installation token")
	}
	if c := b.api.callsTo("POST", "/repos/acme/app/issues/42/comments"); c[0].Auth != "Bearer connect-token" {
		t.Errorf("auth %q", c[0].Auth)
	}
}

func TestCardsAreMarkdown(t *testing.T) {
	b := newTestBot(t, Config{Token: "pat"})
	_, err := b.adapter.PostMessage(t.Context(), "github:acme/app:42", chat.PostableMessage{Body: chat.CardBody{Card: &card.Card{
		Title:    "Deploy?",
		Children: []card.Child{card.Actions{card.Button{ID: "go", Label: "Ship it"}, card.LinkButton{Label: "Diff", URL: "https://example.com/d"}}},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	if body := b.api.callsTo("POST", "/repos/acme/app/issues/42/comments")[0].JSON["body"]; body != "**Deploy?**\n\n**[Ship it]** • [Diff](https://example.com/d)" {
		t.Errorf("body %q", body)
	}
}

// A comment is GitHub's own Markdown: rewriting it would escape an alert's
// marker, which then shows as text, and break footnotes.
func TestMarkdownIsPostedAsWritten(t *testing.T) {
	b := newTestBot(t, Config{Token: "pat"})
	const md = "> [!WARNING]\n> Breaks the API.[^1]\n\n- [ ] Fix\n\n[^1]: See #12."
	if _, err := b.adapter.PostMessage(t.Context(), "github:acme/app:42", chat.Markdown(md+" {{emoji:eyes}}")); err != nil {
		t.Fatal(err)
	}
	if body := b.api.callsTo("POST", "/repos/acme/app/issues/42/comments")[0].JSON["body"]; body != md+" 👀" {
		t.Errorf("body %q", body)
	}
}

func TestStreamPostsOnce(t *testing.T) {
	b := newTestBot(t, Config{Token: "pat"})
	th, _ := b.chat.Thread("github:acme/app:42:rc:200")
	chunks := func(yield func(chat.StreamChunk, error) bool) {
		_ = yield(chat.TextChunk("Looks "), nil) && yield(chat.TextChunk("**good**"), nil)
	}
	if _, err := th.Stream(t.Context(), chunks, chat.StreamOptions{}); err != nil {
		t.Fatal(err)
	}
	posts := b.api.callsTo("POST", "/repos/acme/app/pulls/42/comments/200/replies")
	if len(posts) != 1 || posts[0].JSON["body"] != "Looks **good**" || len(b.api.callsTo("PATCH", "")) != 0 {
		t.Errorf("posts %+v", posts)
	}
}

func TestFailedStreamPostsWhatArrived(t *testing.T) {
	b := newTestBot(t, Config{Token: "pat"})
	th, _ := b.chat.Thread("github:acme/app:42")
	failed := errors.New("model failed")
	sent, err := th.Stream(t.Context(), func(yield func(chat.StreamChunk, error) bool) {
		_ = yield(chat.TextChunk("Half an"), nil) && yield(chat.StreamChunk{}, failed)
	}, chat.StreamOptions{})
	if !errors.Is(err, failed) || sent == nil || sent.Text != "Half an" {
		t.Errorf("sent %+v, error %v", sent, err)
	}
	if posts := b.api.callsTo("POST", "/repos/acme/app/issues/42/comments"); len(posts) != 1 || posts[0].JSON["body"] != "Half an" {
		t.Errorf("posts %+v", posts)
	}
}

func TestEditAndDelete(t *testing.T) {
	b := newTestBot(t, Config{Token: "pat"})
	ctx := t.Context()
	if _, err := b.adapter.EditMessage(ctx, "github:acme/app:42", "555", chat.Markdown("*new*")); err != nil {
		t.Fatal(err)
	}
	if _, err := b.adapter.EditMessage(ctx, "github:acme/app:42:rc:200", "201", chat.Text("x")); err != nil {
		t.Fatal(err)
	}
	if err := b.adapter.DeleteMessage(ctx, "github:acme/app:42:rc:200", "201"); err != nil {
		t.Fatal(err)
	}
	if c := b.api.callsTo("PATCH", "/repos/acme/app/issues/comments/555"); len(c) != 1 || c[0].JSON["body"] != "*new*" {
		t.Errorf("issue comment edit %+v", c)
	}
	if len(b.api.callsTo("PATCH", "/repos/acme/app/pulls/comments/201")) != 1 || len(b.api.callsTo("DELETE", "/repos/acme/app/pulls/comments/201")) != 1 {
		t.Errorf("calls %v", b.api.paths())
	}
	if _, err := b.adapter.EditMessage(ctx, "github:acme/app:42", "01", chat.Text("x")); !errors.Is(err, ErrMessageID) {
		t.Errorf("bad comment ID: %v", err)
	}
}

func TestRemoveReactionPagesToTheBotsReaction(t *testing.T) {
	targets := []struct{ threadID, msgID, path string }{
		{"github:acme/app:issue:42", "github:acme/app:issue:42", "/repos/acme/app/issues/42/reactions"},
		{"github:acme/app:issue:42", "100", "/repos/acme/app/issues/comments/100/reactions"},
		{"github:acme/app:42:rc:200", "201", "/repos/acme/app/pulls/comments/201/reactions"},
	}
	for _, target := range targets {
		for _, found := range []bool{true, false} {
			b := newTestBot(t, Config{Token: "pat", BotUserID: 777})
			b.api.reactions = func(page string) (string, string) {
				switch page {
				case "":
					var r []string
					for i := 1; i <= 30; i++ {
						r = append(r, fmt.Sprintf(`{"id":%d,"content":"eyes","user":{"id":%d}}`, i, i))
					}
					return "[" + strings.Join(r, ",") + "]", "2"
				case "2":
					owner := 888
					if found {
						owner = 777
					}
					return fmt.Sprintf(`[{"id":31,"content":"heart","user":{"id":777}},{"id":32,"content":"eyes","user":{"id":%d}}]`, owner), "3"
				}
				return "[]", ""
			}
			if err := b.adapter.RemoveReaction(t.Context(), target.threadID, target.msgID, "eyes"); err != nil {
				t.Fatal(err)
			}
			want := []string{"GET " + target.path, "GET " + target.path + "?page=2"}
			if found {
				want = append(want, "DELETE "+target.path+"/32")
			} else {
				want = append(want, "GET "+target.path+"?page=3")
			}
			if got := b.api.paths(); fmt.Sprint(got) != fmt.Sprint(want) {
				t.Errorf("%s found=%v: calls %q, want %q", target.path, found, got, want)
			}
		}
	}
}

// Without a user ID to go by, the bot's reaction is told by the response
// that added it, or not at all.
func TestRemoveReactionWithInstallationToken(t *testing.T) {
	b := newTestBot(t, Config{InstallationToken: func(context.Context) (string, error) { return "connect-token", nil }})
	b.api.reactions = func(string) (string, string) {
		return `[{"id":32,"content":"eyes","user":{"id":9999}}]`, ""
	}
	const thread, path = "github:acme/app:42", "/repos/acme/app/issues/comments/5/reactions"
	if err := b.adapter.RemoveReaction(t.Context(), thread, "5", "eyes"); err == nil {
		t.Error("no error for a reaction that could not be found")
	}
	if err := b.adapter.AddReaction(t.Context(), thread, "5", "eyes"); err != nil {
		t.Fatal(err)
	}
	if err := b.adapter.RemoveReaction(t.Context(), thread, "5", "eyes"); err != nil {
		t.Fatal(err)
	}
	if n := len(b.api.callsTo("DELETE", path+"/32")); n != 1 {
		t.Errorf("%d reactions deleted; calls %q", n, b.api.paths())
	}
}

func TestReactionNames(t *testing.T) {
	a := New(Config{})
	for e, want := range map[chat.Emoji]string{
		"thumbs_up": "+1", "👍": "+1", "👍🏽": "+1", "❤️": "heart", "party": "hooray", "rocket": "rocket", "fire": "+1", "thinking": "confused",
	} {
		if got := a.reaction(e); got != want {
			t.Errorf("reaction(%q) = %q, want %q", e, got, want)
		}
	}
}

func TestFetchMessages(t *testing.T) {
	b := newTestBot(t, Config{Token: "pat"})
	ctx := t.Context()

	// Backward starts with a full page of the newest comments, though the
	// API's last page holds only one, and goes on to the oldest.
	var pages []string
	opts := chat.FetchOptions{Limit: 2}
	for {
		page, err := b.adapter.FetchMessages(ctx, "github:acme/app:42", opts)
		if err != nil {
			t.Fatal(err)
		}
		pages = append(pages, ids(page))
		if opts.Cursor = page.NextCursor; opts.Cursor == "" {
			break
		}
	}
	if fmt.Sprint(pages) != "[[4 5] [3] [1 2]]" {
		t.Errorf("backward pages %v", pages)
	}
	page, err := b.adapter.FetchMessages(ctx, "github:acme/app:42", chat.FetchOptions{Limit: 2, Direction: chat.Forward})
	if err != nil {
		t.Fatal(err)
	}
	if ids(page) != "[1 2]" || page.NextCursor != "2" {
		t.Errorf("first page %s, cursor %q", ids(page), page.NextCursor)
	}

	// A review thread's comments are picked from the pull request's.
	page, err = b.adapter.FetchMessages(ctx, "github:acme/app:42:rc:200", chat.FetchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if ids(page) != "[200 201]" || page.NextCursor != "" {
		t.Errorf("review thread %s", ids(page))
	}
}

func TestFetchMessagesFindsAThreadInABusyPullRequest(t *testing.T) {
	b := newTestBot(t, Config{Token: "pat"})
	const pages = 12
	b.api.override = func(w http.ResponseWriter, r *http.Request) bool {
		page := max(1, atoi(r.URL.Query().Get("page")))
		if page < pages {
			w.Header().Set("Link", fmt.Sprintf(`<%s%s?page=%d>; rel="next"`, b.api.srv.URL, r.URL.Path, page+1))
			_, _ = io.WriteString(w, `[{"id":1,"body":"other thread","user":{"id":500}}]`)
			return true
		}
		_, _ = io.WriteString(w, `[{"id":200,"body":"root","user":{"id":500}}]`)
		return true
	}
	page, err := b.adapter.FetchMessages(t.Context(), "github:acme/app:42:rc:200", chat.FetchOptions{})
	if err != nil || ids(page) != "[200]" {
		t.Errorf("page %v, %v", page, err)
	}
}

// GitHub's API leaves out the user of some deleted accounts' comments.
func TestFetchMessagesKeepsCommentsWithoutAUser(t *testing.T) {
	b := newTestBot(t, Config{Token: "pat"})
	b.api.override = func(w http.ResponseWriter, r *http.Request) bool {
		_, _ = io.WriteString(w, `[{"id":7,"body":"still here","user":null}]`)
		return true
	}
	page, err := b.adapter.FetchMessages(t.Context(), "github:acme/app:42", chat.FetchOptions{})
	if err != nil || ids(page) != "[7]" || page.Messages[0].Author.IsBot != chat.BotUnknown {
		t.Errorf("page %+v, %v", page, err)
	}
}

func TestFetchMessageChecksItsThread(t *testing.T) {
	b := newTestBot(t, Config{Token: "pat"})
	ctx := t.Context()
	tests := []struct {
		threadID, msgID string
		found           bool
	}{
		{"github:acme/app:42", "5", true},
		{"github:acme/app:43", "5", false}, // another conversation
		{"github:acme/app:42:rc:200", "201", true},
		{"github:acme/app:42:rc:300", "201", false}, // another review thread
		{"github:acme/app:42", "404", false},
		{"github:acme/app:issue:42", "github:acme/app:issue:42", false}, // 42 is a pull request
		{"github:acme/app:42", "abc", false},
	}
	for _, tt := range tests {
		m, err := b.adapter.FetchMessage(ctx, tt.threadID, tt.msgID)
		if err != nil || (m != nil) != tt.found {
			t.Errorf("FetchMessage(%s, %s) = %v, %v", tt.threadID, tt.msgID, m, err)
		}
	}
	if _, err := b.adapter.FetchMessage(ctx, "github:acme/app:42", "500"); err == nil {
		t.Error("server error not returned")
	}
}

// GitHub answers 410 for an issue that was deleted.
func TestFetchMessageOfADeletedIssue(t *testing.T) {
	b := newTestBot(t, Config{Token: "pat"})
	b.api.override = func(w http.ResponseWriter, _ *http.Request) bool {
		w.WriteHeader(http.StatusGone)
		_, _ = io.WriteString(w, `{"message":"This issue was deleted"}`)
		return true
	}
	const id = "github:acme/app:issue:42"
	if m, err := b.adapter.FetchMessage(t.Context(), id, id); m != nil || err != nil {
		t.Errorf("FetchMessage = %v, %v; want nil, nil", m, err)
	}
}

func TestRateLimit(t *testing.T) {
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	reset := strconv.FormatInt(now.Add(10*time.Minute).Unix(), 10)
	tests := []struct {
		name    string
		status  int
		header  map[string]string
		message string
		want    time.Duration
	}{
		{"Retry-After", 403, map[string]string{"Retry-After": "30", "X-Ratelimit-Remaining": "0", "X-Ratelimit-Reset": reset}, "", 30 * time.Second},
		{"primary", 403, map[string]string{"X-Ratelimit-Remaining": "0", "X-Ratelimit-Reset": reset}, "", 10 * time.Minute},
		// The reset time is the primary limit's, which is not used up.
		{"secondary", 403, map[string]string{"X-Ratelimit-Remaining": "4000", "X-Ratelimit-Reset": reset}, "You have exceeded a secondary rate limit", time.Minute},
		{"no headers", 429, nil, "", time.Minute},
	}
	for _, tt := range tests {
		b := newTestBot(t, Config{Token: "pat"})
		b.adapter.now = func() time.Time { return now }
		b.api.override = func(w http.ResponseWriter, _ *http.Request) bool {
			for k, v := range tt.header {
				w.Header().Set(k, v)
			}
			w.WriteHeader(tt.status)
			_, _ = fmt.Fprintf(w, `{"message":%q}`, tt.message)
			return true
		}
		_, err := b.adapter.PostMessage(oneshot.Context(t.Context()), "github:acme/app:1", chat.Text("x"))
		var rl *chat.RateLimitError
		var api *APIError
		if !errors.As(err, &rl) || rl.RetryAfter != tt.want || !errors.As(err, &api) || api.StatusCode != tt.status {
			t.Errorf("%s: error %v, want a wait of %s", tt.name, err, tt.want)
		}
	}
}

func TestRateLimitedPostIsRepeated(t *testing.T) {
	b := newTestBot(t, Config{Token: "pat"})
	refused := false
	b.api.override = func(w http.ResponseWriter, _ *http.Request) bool {
		if refused {
			return false
		}
		refused = true
		w.Header().Set("Retry-After", "0")
		w.WriteHeader(http.StatusTooManyRequests)
		return true
	}
	if _, err := b.adapter.PostMessage(t.Context(), "github:acme/app:42", chat.Text("x")); err != nil || !refused {
		t.Errorf("refused %v, error %v", refused, err)
	}
}

func TestValidationErrorsSayWhatIsWrong(t *testing.T) {
	b := newTestBot(t, Config{Token: "pat"})
	b.api.override = func(w http.ResponseWriter, _ *http.Request) bool {
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = io.WriteString(w, `{"message":"Validation Failed","errors":[{"code":"unprocessable","message":"Body is too long"}]}`)
		return true
	}
	_, err := b.adapter.PostMessage(t.Context(), "github:acme/app:1", chat.Text("x"))
	if err == nil || !strings.Contains(err.Error(), "Validation Failed") || !strings.Contains(err.Error(), "Body is too long") {
		t.Errorf("error %v", err)
	}
}

// net/http follows a 301 with a GET, whose success must not pass for the
// deletion's.
func TestRedirectThatDropsTheMethodIsAnError(t *testing.T) {
	b := newTestBot(t, Config{Token: "pat"})
	b.api.override = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodDelete {
			http.Redirect(w, r, "/repositories/1/issues/comments/5", http.StatusMovedPermanently)
			return true
		}
		_, _ = io.WriteString(w, `{"id":5}`)
		return true
	}
	if err := b.adapter.DeleteMessage(t.Context(), "github:acme/old:42", "5"); err == nil {
		t.Error("no error for a comment that was not deleted")
	}
}

func TestListThreads(t *testing.T) {
	b := newTestBot(t, Config{Token: "pat"})
	page, err := b.adapter.ListThreads(t.Context(), "github:acme/app", "", 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Threads) != 2 || page.Threads[0].ID != "github:acme/app:8" || page.Threads[0].RootMessage.Text != "Add dark mode" || page.NextCursor != "2" {
		t.Errorf("page %+v", page)
	}
	if _, err := b.adapter.ListThreads(t.Context(), "github:acme/app", "", 500); err != nil {
		t.Fatal(err)
	}
	if calls := b.api.callsTo("GET", "/repos/acme/app/pulls"); !strings.Contains(calls[1].Query, "per_page=100") {
		t.Errorf("a limit of 500 asks for %q, want GitHub's most", calls[1].Query)
	}
	for _, bad := range []string{"github:acme", "github:../app", "github:acme/.."} {
		if _, err := b.adapter.ListThreads(t.Context(), bad, "", 0); !errors.Is(err, chat.ErrInvalidThreadID) {
			t.Errorf("bad channel %q: %v", bad, err)
		}
	}
}

const botID = 9999

var (
	alice      = map[string]any{"id": 500, "login": "alice", "type": "User"}
	repository = map[string]any{"id": 1, "name": "app", "full_name": "acme/app", "owner": map[string]any{"id": 2, "login": "acme", "type": "Organization"}}
)

// testBot is a Chat with the GitHub adapter and a fake GitHub API.
type testBot struct {
	t       *testing.T
	chat    *chat.Chat
	adapter *Adapter
	api     *fakeGitHub
}

func newTestBot(t *testing.T, cfg Config) *testBot {
	t.Helper()
	api := newFakeGitHub(t)
	cfg.WebhookSecret = "secret"
	cfg.APIURL = api.srv.URL
	a := New(cfg)
	c, err := chat.New(t.Context(), chat.Config{
		UserName: "github-bot",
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
	api.reset()
	return &testBot{t: t, chat: c, adapter: a, api: api}
}

func (b *testBot) serve(event string, body []byte, sig string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, "/github", strings.NewReader(string(body)))
	r.Header.Set("X-GitHub-Event", event)
	if sig != "" {
		r.Header.Set("X-Hub-Signature-256", sig)
	}
	w := httptest.NewRecorder()
	b.chat.Webhook("github").ServeHTTP(w, r)
	return w
}

func (b *testBot) deliver(event string, payload any) *httptest.ResponseRecorder {
	body, _ := json.Marshal(payload)
	return b.serve(event, body, sign("secret", body))
}

func (b *testBot) mustDeliver(event string, payload any) {
	b.t.Helper()
	if w := b.deliver(event, payload); w.Code != http.StatusOK {
		b.t.Fatalf("status %d: %s", w.Code, w.Body.String())
	}
}

func sign(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

// issueCommentEvent is a new comment on issue 42 of acme/app, or on pull
// request 42 when onPR is set.
func issueCommentEvent(id int, body string, userID int, onPR bool) map[string]any {
	user := map[string]any{"id": userID, "login": "alice", "type": "User"}
	issue := map[string]any{"number": 42, "title": "Crash"}
	if userID == botID {
		user = map[string]any{"id": botID, "login": "github-bot", "type": "Bot"}
	}
	if onPR {
		issue["pull_request"] = map[string]any{"url": "https://api.github.com/repos/acme/app/pulls/42"}
	}
	return map[string]any{
		"action": "created", "repository": repository, "sender": user, "issue": issue,
		"comment": map[string]any{"id": id, "body": body, "user": user, "created_at": "2026-12-21T10:00:00Z", "updated_at": "2026-12-21T10:00:00Z"},
	}
}

// reviewCommentEvent is a review comment on pull request 7.
func reviewCommentEvent(id, inReplyTo int, body string) map[string]any {
	c := map[string]any{"id": id, "body": body, "user": alice, "path": "main.go", "created_at": "2026-12-21T10:00:00Z", "updated_at": "2026-12-21T10:00:00Z"}
	if inReplyTo != 0 {
		c["in_reply_to_id"] = inReplyTo
	}
	return map[string]any{
		"action": "created", "repository": repository, "sender": alice, "comment": c,
		"pull_request": map[string]any{"id": 70, "number": 7, "title": "Fix", "state": "open", "user": alice},
	}
}

func ids(p *chat.MessagePage) string {
	var out []string
	for _, m := range p.Messages {
		out = append(out, m.ID)
	}
	return fmt.Sprint(out)
}

func rsaKey(t *testing.T) (*rsa.PrivateKey, string) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return key, string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
}

// verifyJWT checks an RS256 token's signature and returns its claims.
func verifyJWT(t *testing.T, pub *rsa.PublicKey, token string) map[string]any {
	t.Helper()
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		t.Fatalf("token %q", token)
	}
	sig, _ := decodeSegment(parts[2])
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(pub, crypto.SHA256, digest[:], sig); err != nil {
		t.Fatalf("JWT signature: %v", err)
	}
	payload, _ := decodeSegment(parts[1])
	var claims map[string]any
	_ = json.Unmarshal(payload, &claims)
	return claims
}

// fakeGitHub is the GitHub REST API. It knows repository acme/app, whose
// pull request 42 has issue comments 1 to 5 and review thread 200 (200,
// 201) beside thread 300. GET /user answers a personal access token with
// the bot (9999), and refuses others.
type fakeGitHub struct {
	srv *httptest.Server

	mu    sync.Mutex
	calls []apiCall
	// reactions returns a page of reactions and the next page number.
	reactions func(page string) (body, next string)
	// override, when set, answers a request itself or returns false.
	override func(w http.ResponseWriter, r *http.Request) bool
}

type apiCall struct {
	Method, Path, Query, Auth string
	JSON                      map[string]any
}

func newFakeGitHub(t *testing.T) *fakeGitHub {
	f := &fakeGitHub{}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeGitHub) serve(w http.ResponseWriter, r *http.Request) {
	call := apiCall{Method: r.Method, Path: r.URL.Path, Query: r.URL.RawQuery, Auth: r.Header.Get("Authorization")}
	body, _ := io.ReadAll(r.Body)
	_ = json.Unmarshal(body, &call.JSON)
	f.mu.Lock()
	f.calls = append(f.calls, call)
	f.mu.Unlock()
	if f.override != nil && f.override(w, r) {
		return
	}

	bot := `{"id":9999,"login":"github-bot[bot]","type":"Bot"}`
	comment := func(id int, extra string) string {
		return fmt.Sprintf(`{"id":%d,"body":"comment %d","user":{"id":500,"login":"alice"},"created_at":"2026-12-21T10:0%d:00Z","updated_at":"2026-12-21T10:0%d:00Z"%s}`, id, id, id%10, id%10, extra)
	}
	page := r.URL.Query().Get("page")
	path := r.URL.Path
	switch {
	case path == "/user":
		if call.Auth != "Bearer pat" {
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `{"message":"Resource not accessible by integration"}`)
			return
		}
		_, _ = io.WriteString(w, bot)
	case path == "/app":
		_, _ = io.WriteString(w, `{"slug":"github-bot"}`)
	case path == "/users/github-bot[bot]":
		_, _ = io.WriteString(w, bot)
	case strings.HasPrefix(path, "/app/installations/"):
		inst := strings.Split(path, "/")[3]
		_, _ = io.WriteString(w, `{"token":"inst-token-`+inst+`","expires_at":"2099-01-01T00:00:00Z"}`)
	case path == "/user/500":
		_, _ = io.WriteString(w, `{"id":500,"login":"alice","type":"User"}`)
	case r.Method == http.MethodGet && strings.HasSuffix(path, "/reactions"):
		body, next := f.reactions(page)
		if next != "" {
			w.Header().Set("Link", fmt.Sprintf(`<%s%s?page=%s>; rel="next"`, f.srv.URL, path, next))
		}
		_, _ = io.WriteString(w, body)
	case r.Method == http.MethodGet && path == "/repos/acme/app/issues/42/comments":
		const total = 5
		n, per := max(atoi(page), 1), min(max(atoi(r.URL.Query().Get("per_page")), 0), 100)
		if per == 0 {
			per = 30
		}
		var cs []string
		for id := (n-1)*per + 1; id <= min(n*per, total); id++ {
			cs = append(cs, comment(id, ""))
		}
		// The last page links to none after it.
		if last := (total + per - 1) / per; n < last {
			w.Header().Set("Link", fmt.Sprintf(`<%[1]s%[2]s?page=%[3]d&per_page=%[5]d>; rel="next", <%[1]s%[2]s?page=%[4]d&per_page=%[5]d>; rel="last"`, f.srv.URL, path, n+1, last, per))
		}
		_, _ = io.WriteString(w, "["+strings.Join(cs, ",")+"]")
	case r.Method == http.MethodGet && path == "/repos/acme/app/pulls/42/comments":
		_, _ = io.WriteString(w, "["+comment(300, "")+","+comment(201, `,"in_reply_to_id":200`)+","+comment(200, "")+"]")
	case r.Method == http.MethodGet && path == "/repos/acme/app/issues/comments/5":
		_, _ = io.WriteString(w, comment(5, `,"issue_url":"https://api.github.com/repos/acme/app/issues/42"`))
	case r.Method == http.MethodGet && path == "/repos/acme/app/issues/comments/500":
		w.WriteHeader(http.StatusInternalServerError)
	case r.Method == http.MethodGet && path == "/repos/acme/app/pulls/comments/201":
		_, _ = io.WriteString(w, comment(201, `,"in_reply_to_id":200,"pull_request_url":"https://api.github.com/repos/acme/app/pulls/42"`))
	case r.Method == http.MethodGet && path == "/repos/acme/app/issues/42":
		_, _ = io.WriteString(w, `{"id":4242,"number":42,"title":"PR","state":"open","user":{"id":500,"login":"alice"},"pull_request":{"url":"x"}}`)
	case r.Method == http.MethodGet && path == "/repos/acme/app/pulls":
		_, _ = io.WriteString(w, `[{"number":8,"title":"Add dark mode","state":"open","user":{"id":500,"login":"alice"},"created_at":"2026-12-20T10:00:00Z","updated_at":"2026-12-21T10:00:00Z"},
			{"number":5,"title":"Fix","state":"open","user":{"id":500,"login":"alice"},"created_at":"2026-12-19T10:00:00Z","updated_at":"2026-12-20T10:00:00Z"}]`)
	case r.Method == http.MethodPost && reactionsPath.MatchString(path):
		if content, _ := call.JSON["content"].(string); !slices.Contains([]string{"+1", "-1", "laugh", "confused", "heart", "hooray", "rocket", "eyes"}, content) {
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = io.WriteString(w, `{"message":"Validation Failed"}`)
			return
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"id":1,"content":"eyes","user":`+bot+`}`)
	case r.Method == http.MethodPost && newCommentPath.MatchString(path), r.Method == http.MethodPatch && commentPath.MatchString(path):
		if body, _ := call.JSON["body"].(string); strings.TrimSpace(body) == "" {
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = io.WriteString(w, `{"message":"Validation Failed","errors":[{"code":"missing_field","field":"body"}]}`)
			return
		}
		if r.Method == http.MethodPost {
			w.WriteHeader(http.StatusCreated)
		}
		_, _ = io.WriteString(w, `{"id":777001,"body":"x","user":`+bot+`,"created_at":"2026-12-21T11:00:00Z","updated_at":"2026-12-21T11:00:00Z"}`)
	case r.Method == http.MethodDelete && (commentPath.MatchString(path) || reactionPath.MatchString(path)):
		w.WriteHeader(http.StatusNoContent)
	default:
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"message":"Not Found"}`)
	}
}

// The paths GitHub takes writes on.
var (
	newCommentPath = regexp.MustCompile(`^/repos/[^/]+/[^/]+/(issues/\d+/comments|pulls/\d+/comments/\d+/replies)$`)
	commentPath    = regexp.MustCompile(`^/repos/[^/]+/[^/]+/(issues|pulls)/comments/\d+$`)
	reactionsPath  = regexp.MustCompile(`^/repos/[^/]+/[^/]+/(issues|(issues|pulls)/comments)/\d+/reactions$`)
	reactionPath   = regexp.MustCompile(`^/repos/[^/]+/[^/]+/(issues|(issues|pulls)/comments)/\d+/reactions/\d+$`)
)

// reset forgets the calls made so far, such as Initialize's.
func (f *fakeGitHub) reset() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = nil
}

// callsTo returns the calls with method to path; "" matches any path.
func (f *fakeGitHub) callsTo(method, path string) []apiCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []apiCall
	for _, c := range f.calls {
		if c.Method == method && (path == "" || c.Path == path) {
			out = append(out, c)
		}
	}
	return out
}

// paths lists the calls as "METHOD path?query".
func (f *fakeGitHub) paths() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, c := range f.calls {
		p := c.Method + " " + c.Path
		if c.Query != "" {
			p += "?" + c.Query
		}
		out = append(out, p)
	}
	return out
}

func decodeSegment(s string) ([]byte, error) { return base64.RawURLEncoding.DecodeString(s) }

func atoi(s string) int {
	n, _ := strconv.Atoi(s)
	return n
}
