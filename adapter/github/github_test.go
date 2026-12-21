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
	"strings"
	"sync"
	"testing"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/card"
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
	for _, bad := range []string{"", "github:acme", "github:acme/app", "github:acme/app:0", "github:acme/app:issue:4:rc:5", "slack:acme/app:1", "github:a/b/c:1", "github:acme/app:x"} {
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
	_, err := b.adapter.PostMessage(t.Context(), "github:acme/app:42", chat.PostableMessage{Card: &card.Card{
		Title:    "Deploy?",
		Children: []card.Child{card.Actions{card.Button{ID: "go", Label: "Ship it"}, card.LinkButton{Label: "Diff", URL: "https://example.com/d"}}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if body := b.api.callsTo("POST", "/repos/acme/app/issues/42/comments")[0].JSON["body"]; body != "**Deploy?**\n\n**[Ship it]** • [Diff](https://example.com/d)" {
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

	// Backward starts at the last page and pages toward the first.
	page, err := b.adapter.FetchMessages(ctx, "github:acme/app:42", chat.FetchOptions{Limit: 2})
	if err != nil {
		t.Fatal(err)
	}
	if ids(page) != "[5]" || page.NextCursor != "2" {
		t.Errorf("last page %s, cursor %q", ids(page), page.NextCursor)
	}
	page, _ = b.adapter.FetchMessages(ctx, "github:acme/app:42", chat.FetchOptions{Limit: 2, Cursor: "2"})
	if ids(page) != "[3 4]" || page.NextCursor != "1" {
		t.Errorf("middle page %s, cursor %q", ids(page), page.NextCursor)
	}
	page, _ = b.adapter.FetchMessages(ctx, "github:acme/app:42", chat.FetchOptions{Limit: 2, Direction: chat.Forward})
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

func TestRateLimit(t *testing.T) {
	b := newTestBot(t, Config{Token: "pat"})
	_, err := b.adapter.PostMessage(t.Context(), "github:acme/limited:1", chat.Text("x"))
	var rl *chat.RateLimitError
	var api *APIError
	if !errors.As(err, &rl) || rl.RetryAfter != 60*time.Second || !errors.As(err, &api) || api.StatusCode != 403 {
		t.Errorf("error %v", err)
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
	if _, err := b.adapter.ListThreads(t.Context(), "github:acme", "", 0); !errors.Is(err, chat.ErrInvalidThreadID) {
		t.Errorf("bad channel: %v", err)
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
// 201) beside thread 300; acme/limited is rate limited. GET /user answers
// a personal access token with the bot (9999), and refuses others.
type fakeGitHub struct {
	srv *httptest.Server

	mu    sync.Mutex
	calls []apiCall
	// reactions returns a page of reactions and the next page number.
	reactions func(page string) (body, next string)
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
	case strings.HasPrefix(path, "/repos/acme/limited/"):
		w.Header().Set("X-Ratelimit-Remaining", "0")
		w.Header().Set("Retry-After", "60")
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `{"message":"API rate limit exceeded"}`)
	case r.Method == "GET" && strings.HasSuffix(path, "/reactions"):
		body, next := f.reactions(page)
		if next != "" {
			w.Header().Set("Link", fmt.Sprintf(`<%s%s?page=%s>; rel="next"`, f.srv.URL, path, next))
		}
		_, _ = io.WriteString(w, body)
	case r.Method == "GET" && path == "/repos/acme/app/issues/42/comments":
		pages := map[string][]int{"1": {1, 2}, "2": {3, 4}, "3": {5}}
		var cs []string
		for _, id := range pages[page] {
			cs = append(cs, comment(id, ""))
		}
		link := fmt.Sprintf(`<%s%s?page=3&per_page=2>; rel="last"`, f.srv.URL, path)
		if page != "3" {
			link += fmt.Sprintf(`, <%s%s?page=2&per_page=2>; rel="next"`, f.srv.URL, path)
		}
		w.Header().Set("Link", link)
		_, _ = io.WriteString(w, "["+strings.Join(cs, ",")+"]")
	case r.Method == "GET" && path == "/repos/acme/app/pulls/42/comments":
		_, _ = io.WriteString(w, "["+comment(300, "")+","+comment(201, `,"in_reply_to_id":200`)+","+comment(200, "")+"]")
	case r.Method == "GET" && path == "/repos/acme/app/issues/comments/5":
		_, _ = io.WriteString(w, comment(5, `,"issue_url":"https://api.github.com/repos/acme/app/issues/42"`))
	case r.Method == "GET" && path == "/repos/acme/app/issues/comments/500":
		w.WriteHeader(http.StatusInternalServerError)
	case r.Method == "GET" && path == "/repos/acme/app/pulls/comments/201":
		_, _ = io.WriteString(w, comment(201, `,"in_reply_to_id":200,"pull_request_url":"https://api.github.com/repos/acme/app/pulls/42"`))
	case r.Method == "GET" && path == "/repos/acme/app/issues/42":
		_, _ = io.WriteString(w, `{"id":4242,"number":42,"title":"PR","state":"open","user":{"id":500,"login":"alice"},"pull_request":{"url":"x"}}`)
	case r.Method == "GET" && path == "/repos/acme/app/pulls":
		_, _ = io.WriteString(w, `[{"number":8,"title":"Add dark mode","state":"open","user":{"id":500,"login":"alice"},"created_at":"2026-12-20T10:00:00Z","updated_at":"2026-12-21T10:00:00Z"},
			{"number":5,"title":"Fix","state":"open","user":{"id":500,"login":"alice"},"created_at":"2026-12-19T10:00:00Z","updated_at":"2026-12-20T10:00:00Z"}]`)
	case r.Method == "POST" && strings.HasSuffix(path, "/reactions"):
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"id":1,"content":"eyes"}`)
	case r.Method == "POST", r.Method == "PATCH":
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"id":777001,"body":"x","user":`+bot+`,"created_at":"2026-12-21T11:00:00Z","updated_at":"2026-12-21T11:00:00Z"}`)
	case r.Method == "DELETE":
		w.WriteHeader(http.StatusNoContent)
	default:
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"message":"Not Found"}`)
	}
}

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
