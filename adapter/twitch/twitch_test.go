package twitch

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/card"
	"github.com/autonomousminds/chat-go/internal/cutcall"
	"github.com/autonomousminds/chat-go/markdown"
	"github.com/autonomousminds/chat-go/state/memory"
)

func TestThreadIDs(t *testing.T) {
	for id, want := range map[string]ThreadID{
		"twitch:1234":         {BroadcasterID: "1234"},
		"twitch:whisper:5678": {Whisper: true, UserID: "5678"},
	} {
		got, err := DecodeThreadID(id)
		if err != nil || got != want || got.String() != id {
			t.Errorf("DecodeThreadID(%q) = %+v, %v", id, got, err)
		}
	}
	for _, bad := range []string{"", "twitch", "twitch:", "twitch:whisper", "twitch:whisper:", "twitch:1:2", "x:1"} {
		if _, err := DecodeThreadID(bad); !errors.Is(err, chat.ErrInvalidThreadID) {
			t.Errorf("DecodeThreadID(%q) = %v", bad, err)
		}
	}
}

func TestRenderMarkdown(t *testing.T) {
	for _, tt := range []struct{ in, want string }{
		{"**Top songs**\n\n- one\n- two\n\nSee [the list](https://example.com)", "Top songs • one • two See the list (https://example.com)"},
		{"# Title\n\n**bold** and _italic_ and `code`\n\n1. first\n2. second", "Title bold and italic and code 1. first 2. second"},
		{"a\n\n---\n\n```\nconst x = 1;\n```", "a const x = 1;"},
		{"> First.\n>\n> Second.", "First. Second."},
		{"> Intro:\n>\n> - one\n> - two", "Intro: • one • two"},
		{"Before\n\n> a\n>\n> b\n\nAfter", "Before a b After"},
		{"> Outer.\n>\n> > Inner.\n>\n> ```\n> a\n> ```", "Outer. Inner. a"},
		{"> ![chart](https://chat-sdk.dev/a.png)\n>\n> text", "chart (https://chat-sdk.dev/a.png) text"},
		{"| Game | Votes |\n| --- | --- |\n| Celeste | 42 |\n| Hades | 17 |", "Game: Celeste, Votes: 42 · Game: Hades, Votes: 17"},
		{"| Name | Link |\n| --- | --- |\n| **Clip** | [watch](https://clips.twitch.tv/abc) |", "Name: Clip, Link: watch (https://clips.twitch.tv/abc)"},
		{"| Game | Notes |\n| --- | --- |\n| Celeste |  |\n| Hades | fun |", "Game: Celeste · Game: Hades, Notes: fun"},
	} {
		if got := RenderMarkdown(markdown.Parse(tt.in)); got != tt.want {
			t.Errorf("RenderMarkdown(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
	if got := SingleLine("  one \n\n  two\nthree  "); got != "one two three" {
		t.Errorf("SingleLine = %q", got)
	}
}

func TestParseText(t *testing.T) {
	clip, docs := "https://clips.twitch.tv/abc", "http://chat-sdk.dev"
	root := ParseText(clip + "\n\n[" + docs + "]")
	if len(root.Children) != 1 {
		t.Fatalf("%d paragraphs", len(root.Children))
	}
	nodes := markdown.Children(root.Children[0])
	if len(nodes) != 4 || nodes[0].(*markdown.Link).URL != clip || nodes[1].(*markdown.Text).Value != "\n\n[" || nodes[2].(*markdown.Link).URL != docs {
		t.Errorf("nodes %#v", nodes)
	}
	if len(ParseText("").Children) != 0 {
		t.Error("empty text has a paragraph")
	}
	if got := markdown.PlainText(ParseText("*waves* Kappa **not bold** #hype")); got != "*waves* Kappa **not bold** #hype" {
		t.Errorf("plain text %q", got)
	}
}

func TestCardText(t *testing.T) {
	c := &card.Card{Title: "Poll", Children: []card.Child{
		card.Text{Content: "Vote now"},
		card.Divider{},
		card.Actions{card.Button{ID: "yes", Label: "Yes"}, card.LinkButton{Label: "Open", URL: "https://example.com"}},
		card.Fields{{Label: "Ends", Value: "soon"}, {Label: "Votes", Value: "3"}},
		card.Table{Headers: []string{"Game", "Votes"}, Rows: [][]string{{"Celeste", "42"}}},
	}}
	if got, want := CardText(c), "Poll · Vote now · Open: https://example.com · Ends: soon · Votes: 3 · Game: Celeste, Votes: 42"; got != want {
		t.Errorf("got %q\nwant %q", got, want)
	}
}

func TestTruncate(t *testing.T) {
	if got := truncate(strings.Repeat("a", 600), 500); len([]rune(got)) != 500 || !strings.HasSuffix(got, "…") {
		t.Errorf("long word: %d characters", len([]rune(got)))
	}
	var words []string
	for i := 1; i <= 100; i++ {
		words = append(words, fmt.Sprintf("word%d", i))
	}
	if got := truncate(strings.Join(words, " "), 500); !strings.HasSuffix(got, " word72…") || len([]rune(got)) > 500 {
		t.Errorf("words: …%s", got[len(got)-20:])
	}
	prefix := strings.Repeat("🎵", 493) + " hello"
	if got := truncate(prefix+" world", 500); got != prefix+"…" {
		t.Errorf("exact fit: …%s", got[len(got)-20:])
	}
}

func TestInitialize(t *testing.T) {
	b := newTestBot(t, Config{UserID: "-"})
	if b.adapter.BotUserID() != "999" || b.adapter.UserName() != "testbot" {
		t.Errorf("from login: %q %q", b.adapter.BotUserID(), b.adapter.UserName())
	}
	if q := b.api.callsTo("GET /users")[0].Query; q.Get("login") != "testbot" {
		t.Errorf("looked up %v", q)
	}
	b = newTestBot(t, Config{UserName: "-"})
	if b.adapter.UserName() != "testbot" {
		t.Errorf("from ID: %q", b.adapter.UserName())
	}
	b = newTestBot(t, Config{})
	if len(b.api.callsTo("GET /users")) != 0 || len(b.api.callsTo("POST /token")) != 0 {
		t.Error("looked up a configured identity")
	}
	for name, cfg := range map[string]Config{
		"no client":      {WebhookSecret: "0123456789", UserID: "1"},
		"short secret":   {ClientID: "c", ClientSecret: "s", WebhookSecret: "short", UserID: "1"},
		"no account":     {ClientID: "c", ClientSecret: "s", WebhookSecret: "0123456789"},
		"two user modes": {ClientID: "c", ClientSecret: "s", WebhookSecret: "0123456789", UserID: "1", UserAccessToken: "t", UserToken: func(context.Context) (string, error) { return "", nil }},
	} {
		if err := New(cfg).Initialize(t.Context(), nil); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	api := newFakeAPI(t)
	a := New(Config{ClientID: "client", ClientSecret: "secret", WebhookSecret: webhookSecret, UserName: "nobody", APIURL: api.srv.URL, AuthURL: api.srv.URL})
	if err := a.Initialize(t.Context(), newTestBot(t, Config{}).adapter.host); err == nil {
		t.Error("no error for an unknown login")
	}
}

func TestWebhooksAreChecked(t *testing.T) {
	b := newTestBot(t, Config{})
	body := notification("channel.chat.message", chatEvent("m1", "hi"))
	now := time.Now().UTC().Format(time.RFC3339Nano)
	for _, tt := range []struct {
		name, id, timestamp, signature string
		want                           int
	}{
		{"valid", "n1", now, "", http.StatusNoContent},
		{"no signature", "n2", now, "-", http.StatusForbidden},
		{"wrong signature", "n3", now, "sha256=" + strings.Repeat("0", 64), http.StatusForbidden},
		{"no ID", "", now, "", http.StatusForbidden},
		{"stale", "n4", time.Now().Add(-11 * time.Minute).UTC().Format(time.RFC3339Nano), "", http.StatusForbidden},
	} {
		if w := b.serve(body, "notification", tt.id, tt.timestamp, tt.signature); w.Code != tt.want {
			t.Errorf("%s: %d, want %d", tt.name, w.Code, tt.want)
		}
	}
	if w := b.serve("{", "notification", "n5", now, ""); w.Code != http.StatusBadRequest {
		t.Errorf("bad JSON: %d", w.Code)
	}
	w := httptest.NewRecorder()
	b.chat.Webhook("twitch").ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/", nil))
	if w.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET: %d", w.Code)
	}
}

func TestSubscriptionChallengeAndRevocation(t *testing.T) {
	b := newTestBot(t, Config{})
	now := time.Now().UTC().Format(time.RFC3339Nano)
	w := b.serve(`{"challenge":"pogchamp-kappa-360","subscription":{"type":"channel.chat.message"}}`, "webhook_callback_verification", "v1", now, "")
	if w.Code != http.StatusOK || w.Body.String() != "pogchamp-kappa-360" || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/plain") {
		t.Errorf("challenge: %d %q", w.Code, w.Body)
	}
	if w := b.serve(`{"subscription":{}}`, "webhook_callback_verification", "v2", now, ""); w.Code != http.StatusBadRequest {
		t.Errorf("no challenge: %d", w.Code)
	}
	if w := b.serve(`{"subscription":{"type":"channel.chat.message","status":"authorization_revoked"}}`, "revocation", "v3", now, ""); w.Code != http.StatusNoContent {
		t.Errorf("revocation: %d", w.Code)
	}
}

func TestChatMessages(t *testing.T) {
	b := newTestBot(t, Config{})
	var got []*chat.Message
	b.chat.OnMention(func(ctx context.Context, th *chat.Thread, m *chat.Message) error {
		got = append(got, m)
		_, err := th.Post(ctx, chat.Markdown("**Hi** {{emoji:fire}}\n\n- one\n- two"))
		return err
	})
	sent := time.Now().UTC().Truncate(time.Millisecond)
	mention := chatEvent("m1", "@testbot hello")
	mention["message"] = map[string]any{"text": "@testbot hello", "fragments": []any{
		map[string]any{"type": "mention", "text": "@testbot", "mention": map[string]any{"user_id": "999", "user_login": "testbot", "user_name": "TestBot"}},
		map[string]any{"type": "text", "text": " hello"},
	}}
	b.mustServeAt(notification("channel.chat.message", mention), sent)
	if len(got) != 1 {
		t.Fatalf("%d mentions", len(got))
	}
	m := got[0]
	if m.ThreadID != "twitch:1234" || m.ID != "m1" || !m.IsMention || !m.MentionChecked || m.Author.UserName != "viewer" || m.Author.FullName != "Viewer" || m.ReplyTo != nil {
		t.Errorf("message %+v", m)
	}
	if !m.Metadata.DateSent.Equal(sent) {
		t.Errorf("sent %v, want %v", m.Metadata.DateSent, sent)
	}
	posts := b.api.callsTo("POST /chat/messages")
	if len(posts) != 1 {
		t.Fatalf("%d posts", len(posts))
	}
	if want := `{"broadcaster_id":"1234","message":"Hi 🔥 • one • two","sender_id":"999"}`; posts[0].body() != want || posts[0].Auth != "Bearer app-1" || posts[0].ClientID != "client" {
		t.Errorf("posted %s (%s, %s), want %s", posts[0].body(), posts[0].Auth, posts[0].ClientID, want)
	}

	// Others' mentions, the bot's own messages and shared-chat copies
	// reach no mention handler.
	other := chatEvent("m2", "@someone hi")
	other["message"] = map[string]any{"text": "@someone hi", "fragments": []any{
		map[string]any{"type": "mention", "text": "@someone", "mention": map[string]any{"user_id": "5", "user_login": "someone"}},
	}}
	own := chatEvent("m3", "@testbot echo")
	own["chatter_user_id"] = "999"
	shared := chatEvent("m4", "@testbot from another room")
	shared["source_broadcaster_user_id"] = "4321"
	for _, e := range []map[string]any{other, own, shared} {
		b.mustServe(notification("channel.chat.message", e))
	}
	if len(got) != 1 {
		t.Errorf("%d mentions after the ignored messages", len(got))
	}
}

func TestReplies(t *testing.T) {
	b := newTestBot(t, Config{})
	var got *chat.Message
	b.chat.OnMention(func(ctx context.Context, th *chat.Thread, m *chat.Message) error {
		got = m
		return nil
	})
	reply := chatEvent("m2", "thanks")
	reply["reply"] = map[string]any{
		"parent_message_id": "p1", "parent_message_body": "see https://example.com/clip", "parent_user_id": "999",
		"parent_user_login": "testbot", "parent_user_name": "TestBot",
		"thread_message_id": "root", "thread_user_id": "5", "thread_user_login": "other", "thread_user_name": "Other",
	}
	b.mustServe(notification("channel.chat.message", reply))
	if got == nil || !got.IsMention || got.ReplyTo == nil {
		t.Fatalf("reply %+v", got)
	}
	p := got.ReplyTo
	if p.ID != "p1" || !p.Author.IsMe || p.Text != "see https://example.com/clip" || !p.Metadata.DateSent.Before(got.Metadata.DateSent) {
		t.Errorf("parent %+v", p)
	}

	if _, err := b.adapter.Reply(t.Context(), "twitch:1234", "m2", chat.Text("np")); err != nil {
		t.Fatal(err)
	}
	if got := b.api.callsTo("POST /chat/messages")[0].body(); got != `{"broadcaster_id":"1234","message":"np","reply_parent_message_id":"m2","sender_id":"999"}` {
		t.Errorf("reply %s", got)
	}
}

func TestWhispers(t *testing.T) {
	b := newTestBot(t, Config{UserAccessToken: "user-token"})
	long := strings.Repeat("a ", 400)
	if _, err := b.adapter.PostMessage(t.Context(), "twitch:whisper:5678", chat.Text(long)); err != nil {
		t.Fatal(err)
	}
	var got *chat.Message
	b.chat.OnDirectMessage(func(ctx context.Context, th *chat.Thread, m *chat.Message) error {
		got = m
		_, err := th.Post(ctx, chat.Text(long))
		return err
	})
	b.mustServe(notification("user.whisper.message", map[string]any{
		"from_user_id": "5678", "from_user_login": "fan", "from_user_name": "Fan",
		"to_user_id": "999", "to_user_login": "testbot", "to_user_name": "TestBot",
		"whisper_id": "w1", "whisper": map[string]any{"text": "psst"},
	}))
	if got == nil || got.ThreadID != "twitch:whisper:5678" || got.Text != "psst" || got.Author.UserName != "fan" {
		t.Fatalf("whisper %+v", got)
	}
	whispers := b.api.callsTo("POST /whispers")
	if len(whispers) != 2 {
		t.Fatalf("%d whispers", len(whispers))
	}
	first, second := whispers[0], whispers[1]
	if q := first.Query; q.Get("from_user_id") != "999" || q.Get("to_user_id") != "5678" || first.Auth != "Bearer user-token" {
		t.Errorf("whisper %+v", first)
	}
	if n := len([]rune(first.Body["message"].(string))); n != FirstWhisperLimit {
		t.Errorf("first whisper of %d characters", n)
	}
	if n := len([]rune(second.Body["message"].(string))); n != len(strings.TrimSpace(long)) {
		t.Errorf("whisper after theirs of %d characters", n)
	}

	none := newTestBot(t, Config{})
	if _, err := none.adapter.PostMessage(t.Context(), "twitch:whisper:5678", chat.Text("hi")); !errors.Is(err, ErrNoUserToken) {
		t.Errorf("no user token: %v", err)
	}
	if id, _ := none.adapter.OpenDM(t.Context(), "5678"); id != "twitch:whisper:5678" || !none.adapter.IsDM(id) {
		t.Errorf("OpenDM = %q", id)
	}
}

func TestPostingRules(t *testing.T) {
	b := newTestBot(t, Config{})
	ctx := t.Context()
	sent, err := b.adapter.PostMessage(ctx, "twitch:1234", chat.Markdown("  "))
	if err != nil || sent.ID == "" || len(b.api.callsTo("POST /chat/messages")) != 0 {
		t.Errorf("blank message: %+v, %v", sent, err)
	}
	if _, err := b.adapter.PostMessage(ctx, "twitch:1234", chat.Markdown("---")); !errors.Is(err, ErrEmptyMessage) {
		t.Errorf("empty render: %v", err)
	}
	if _, err := b.adapter.PostMessage(ctx, "twitch:1234", chat.PostableMessage{Body: chat.MarkdownBody("pic"), Files: []chat.FileUpload{{Filename: "x.png"}}}); !errors.Is(err, chat.ErrNotSupported) {
		t.Errorf("file: %v", err)
	}
	if _, err := b.adapter.PostMessage(ctx, "twitch:1234", chat.Text("one \r two\r\nthree")); err != nil {
		t.Fatal(err)
	}
	if got := b.api.callsTo("POST /chat/messages")[0].Body["message"]; got != "one two three" {
		t.Errorf("line breaks: %q", got)
	}
	if _, err := b.adapter.PostChannelMessage(ctx, "twitch:1234", chat.Text("Stream starting!")); err != nil {
		t.Fatal(err)
	}
	b.api.drop = true
	var dropped *DroppedError
	if _, err := b.adapter.PostMessage(ctx, "twitch:1234", chat.Text("hi")); !errors.As(err, &dropped) || dropped.Code != "msg_duplicate" {
		t.Errorf("dropped: %v", err)
	}
	if err := b.adapter.DeleteMessage(ctx, "twitch:whisper:1", "m"); !errors.Is(err, chat.ErrNotSupported) {
		t.Errorf("deleting a whisper: %v", err)
	}
}

func TestDeleteMessage(t *testing.T) {
	b := newTestBot(t, Config{})
	if err := b.adapter.DeleteMessage(t.Context(), "twitch:1234", "m1"); err != nil {
		t.Fatal(err)
	}
	q := b.api.callsTo("DELETE /moderation/chat")[0].Query
	if q.Get("broadcaster_id") != "1234" || q.Get("moderator_id") != "999" || q.Get("message_id") != "m1" {
		t.Errorf("query %v", q)
	}
	if err := b.adapter.DeleteMessage(t.Context(), "twitch:1234", " "); err == nil || len(b.api.callsTo("DELETE /moderation/chat")) != 1 {
		t.Errorf("an empty ID would clear the room: %v", err)
	}
}

func TestStream(t *testing.T) {
	b := newTestBot(t, Config{})
	chunks := func(yield func(chat.StreamChunk, error) bool) {
		for _, s := range []string{"Hello", " ", "world"} {
			if !yield(chat.TextChunk(s), nil) {
				return
			}
		}
	}
	if _, err := b.adapter.Stream(t.Context(), "twitch:1234", chunks, chat.StreamOptions{}); err != nil {
		t.Fatal(err)
	}
	if posts := b.api.callsTo("POST /chat/messages"); len(posts) != 1 || posts[0].Body["message"] != "Hello world" {
		t.Errorf("posts %+v", posts)
	}
}

// Stop can come while Twitch answers the post.
func TestStreamStoppedWhileItIsPostedIsReturned(t *testing.T) {
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	cut := &cutcall.Transport{Match: func(r *http.Request) bool { return strings.HasSuffix(r.URL.Path, "/chat/messages") }, Cut: stop}
	b := newTestBot(t, Config{HTTPClient: cut.Client()})
	chunks := func(yield func(chat.StreamChunk, error) bool) { yield(chat.TextChunk("Hello"), nil) }
	sent, err := b.adapter.Stream(ctx, "twitch:1234", chunks, chat.StreamOptions{})
	if n := len(b.api.callsTo("POST /chat/messages")); n != 1 || err != nil || sent == nil {
		t.Errorf("%d posts, returned %+v, %v; want one, and that it is returned", n, sent, err)
	}
}

func TestAppToken(t *testing.T) {
	b := newTestBot(t, Config{})
	ctx := t.Context()
	for range 2 {
		if _, err := b.adapter.PostMessage(ctx, "twitch:1234", chat.Text("hi")); err != nil {
			t.Fatal(err)
		}
	}
	tokens := b.api.callsTo("POST /token")
	if len(tokens) != 1 || tokens[0].Form["grant_type"] != "client_credentials" || tokens[0].Form["client_secret"] != "secret" {
		t.Errorf("token requests %+v", tokens)
	}
	// A refused token is renewed, and the call made again.
	b.api.reject["app-1"] = true
	if _, err := b.adapter.PostMessage(ctx, "twitch:1234", chat.Text("hi")); err != nil {
		t.Fatal(err)
	}
	if posts := b.api.callsTo("POST /chat/messages"); posts[len(posts)-1].Auth != "Bearer app-2" {
		t.Errorf("retried with %s", posts[len(posts)-1].Auth)
	}
	// Another instance shares the saved token.
	other := New(b.adapter.cfg)
	if err := other.Initialize(ctx, b.adapter.host); err != nil {
		t.Fatal(err)
	}
	if token, err := other.token(ctx, appToken); token != "app-2" || err != nil {
		t.Errorf("shared token %q, %v", token, err)
	}

	bad := newTestBot(t, Config{})
	bad.api.refuseTokens = true
	if _, err := bad.adapter.PostMessage(ctx, "twitch:1234", chat.Text("hi")); !errors.Is(err, ErrTokenFailed) {
		t.Errorf("refused credentials: %v", err)
	}
}

func TestManagedUserToken(t *testing.T) {
	cfg := Config{RefreshToken: "initial-refresh"}
	whisper := func(b *testBot) error {
		_, err := b.adapter.PostMessage(context.Background(), "twitch:whisper:5678", chat.Text("hi"))
		return err
	}

	b := newTestBot(t, cfg)
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			if err := whisper(b); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	refreshes := b.api.refreshes()
	if len(refreshes) != 1 || refreshes[0].Form["refresh_token"] != "initial-refresh" {
		t.Fatalf("refreshes %+v", refreshes)
	}
	if got := b.api.callsTo("POST /whispers")[0].Auth; got != "Bearer user-1" {
		t.Errorf("auth %s", got)
	}
	raw, _ := b.adapter.host.State().Get(t.Context(), "twitch:oauth:client:999")
	var stored map[string]any
	_ = json.Unmarshal(raw, &stored)
	seed := sha256.Sum256([]byte("initial-refresh"))
	if stored["refreshToken"] != "rotated-1" || stored["seed"] != hex.EncodeToString(seed[:]) {
		t.Errorf("stored %s", raw)
	}

	// A configured access token is used until Twitch refuses it.
	configured := newTestBot(t, Config{RefreshToken: "initial-refresh", UserAccessToken: "configured"})
	configured.api.reject["configured"] = true
	if err := whisper(configured); err != nil {
		t.Fatal(err)
	}
	ws := configured.api.callsTo("POST /whispers")
	if len(ws) != 2 || ws[0].Auth != "Bearer configured" || ws[1].Auth != "Bearer user-1" {
		t.Errorf("whispers %+v", ws)
	}

	// A static token is not retried.
	static := newTestBot(t, Config{UserAccessToken: "static"})
	static.api.reject["static"] = true
	var apiErr *APIError
	if err := whisper(static); !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusUnauthorized || len(static.api.callsTo("POST /whispers")) != 1 {
		t.Errorf("static token: %v", err)
	}
}

func TestTheConfiguredRefreshTokenReplacesARefusedOne(t *testing.T) {
	b := newTestBot(t, Config{RefreshToken: "configured"})
	b.api.deadRefresh = "revoked"
	seed := sha256.Sum256([]byte("configured"))
	saved := mustJSON(map[string]any{"accessToken": "stale", "expiresAt": 0, "refreshToken": "revoked", "seed": hex.EncodeToString(seed[:])})
	if err := b.adapter.host.State().Set(t.Context(), "twitch:oauth:client:999", json.RawMessage(saved), 0); err != nil {
		t.Fatal(err)
	}
	if _, err := b.adapter.PostMessage(t.Context(), "twitch:whisper:5678", chat.Text("hi")); err != nil {
		t.Fatal(err)
	}
	if r := b.api.refreshes(); len(r) != 2 || r[1].Form["refresh_token"] != "configured" {
		t.Errorf("refreshes %+v", r)
	}
}

func TestErrorsAndUsers(t *testing.T) {
	b := newTestBot(t, Config{})
	ctx := t.Context()
	b.api.status = func(w http.ResponseWriter) {
		w.Header().Set("Ratelimit-Reset", fmt.Sprint(time.Now().Add(10*time.Minute).Unix()))
		w.WriteHeader(http.StatusTooManyRequests)
	}
	var rl *chat.RateLimitError
	if _, err := b.adapter.PostMessage(ctx, "twitch:1234", chat.Text("hi")); !errors.As(err, &rl) || rl.RetryAfter < 9*time.Minute {
		t.Errorf("rate limit: %v", err)
	}
	b.api.status = func(w http.ResponseWriter) {
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = io.WriteString(w, `{"error":"Unprocessable Entity","status":422,"message":"The message is too long."}`)
	}
	var apiErr *APIError
	if _, err := b.adapter.PostMessage(ctx, "twitch:1234", chat.Text("hi")); !errors.As(err, &apiErr) || apiErr.Message != "The message is too long." {
		t.Errorf("422: %v", err)
	}
	b.api.status = nil

	u, err := b.adapter.FetchUser(ctx, "999")
	if err != nil || u.UserName != "testbot" || u.FullName != "TestBot" || !u.IsBot || u.AvatarURL != "https://static-cdn.jtvnw.net/a.png" {
		t.Errorf("FetchUser = %+v, %v", u, err)
	}
	if u, err := b.adapter.FetchUser(ctx, "404"); u != nil || err != nil {
		t.Errorf("missing user = %+v, %v", u, err)
	}
	info, err := b.adapter.FetchThread(ctx, "twitch:whisper:5")
	if err != nil || !info.IsDM || info.Metadata["userId"] != "5" {
		t.Errorf("FetchThread = %+v, %v", info, err)
	}
	if page, err := b.adapter.FetchMessages(ctx, "twitch:1234", chat.FetchOptions{}); err != nil || len(page.Messages) != 0 {
		t.Errorf("FetchMessages = %+v, %v", page, err)
	}
}

func TestSubscribe(t *testing.T) {
	b := newTestBot(t, Config{})
	s, err := b.adapter.SubscribeToChat(t.Context(), "1234", "https://bot.example.com/twitch")
	if err != nil || s.ID != "sub-1" {
		t.Fatalf("SubscribeToChat = %+v, %v", s, err)
	}
	want := `{"condition":{"broadcaster_user_id":"1234","user_id":"999"},"transport":{"callback":"https://bot.example.com/twitch","method":"webhook","secret":"` + webhookSecret + `"},"type":"channel.chat.message","version":"1"}`
	if got := b.api.callsTo("POST /eventsub/subscriptions")[0].body(); got != want {
		t.Errorf("subscribed with %s", got)
	}
	if _, err := b.adapter.SubscribeToWhispers(t.Context(), "https://bot.example.com/twitch"); err != nil {
		t.Fatal(err)
	}
	if got := b.api.callsTo("POST /eventsub/subscriptions")[1].Body["type"]; got != "user.whisper.message" {
		t.Errorf("type %v", got)
	}
}

func TestRawMessageRoundTrip(t *testing.T) {
	a := New(Config{UserID: "999", UserName: "testbot"})
	e := &WhisperEvent{FromUserID: "999", ToUserID: "5", WhisperID: "w1"}
	e.Whisper.Text = "hi"
	data, err := json.Marshal(&RawMessage{Whisper: e, ReceivedAt: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"kind":"whisper"`) || !strings.Contains(string(data), `"receivedAt":"2026-01-02T03:04:05Z"`) {
		t.Errorf("JSON %s", data)
	}
	var raw RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatal(err)
	}
	m, err := a.ParseMessage(&raw)
	if err != nil || m.ThreadID != "twitch:whisper:5" || !m.Author.IsMe || m.Text != "hi" {
		t.Errorf("ParseMessage = %+v, %v", m, err)
	}
	if _, err := a.ParseMessage(&RawMessage{}); !errors.Is(err, ErrInvalidRaw) {
		t.Errorf("empty raw: %v", err)
	}
}

const webhookSecret = "test-webhook-secret"

// testBot is a Chat with the Twitch adapter for the bot 999 "testbot",
// talking to a fake Twitch.
type testBot struct {
	t       *testing.T
	chat    *chat.Chat
	adapter *Adapter
	api     *fakeAPI
}

// newTestBot returns a bot. UserID or UserName set to "-" is left empty.
func newTestBot(t *testing.T, cfg Config) *testBot {
	t.Helper()
	api := newFakeAPI(t)
	cfg.ClientID, cfg.ClientSecret, cfg.WebhookSecret = "client", "secret", webhookSecret
	cfg.APIURL, cfg.AuthURL = api.srv.URL, api.srv.URL
	cfg.UserID = orDefault(cfg.UserID, "999")
	cfg.UserName = orDefault(cfg.UserName, "testbot")
	a := New(cfg)
	c, err := chat.New(t.Context(), chat.Config{
		UserName: "testbot",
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
	return &testBot{t: t, chat: c, adapter: a, api: api}
}

func orDefault(v, def string) string {
	switch v {
	case "-":
		return ""
	case "":
		return def
	}
	return v
}

// serve posts an EventSub message. signature "" signs it; "-" sends none.
func (b *testBot) serve(body, kind, id, timestamp, signature string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, "/webhook", strings.NewReader(body))
	r.Header.Set("Twitch-Eventsub-Message-Id", id)
	r.Header.Set("Twitch-Eventsub-Message-Timestamp", timestamp)
	r.Header.Set("Twitch-Eventsub-Message-Type", kind)
	switch signature {
	case "":
		h := hmac.New(sha256.New, []byte(webhookSecret))
		h.Write([]byte(id + timestamp + body))
		r.Header.Set("Twitch-Eventsub-Message-Signature", "sha256="+hex.EncodeToString(h.Sum(nil)))
	case "-":
	default:
		r.Header.Set("Twitch-Eventsub-Message-Signature", signature)
	}
	w := httptest.NewRecorder()
	b.chat.Webhook("twitch").ServeHTTP(w, r)
	return w
}

func (b *testBot) mustServe(body string) { b.t.Helper(); b.mustServeAt(body, time.Now()) }

func (b *testBot) mustServeAt(body string, at time.Time) {
	b.t.Helper()
	id := fmt.Sprintf("n-%d", at.UnixNano())
	if w := b.serve(body, "notification", id, at.UTC().Format(time.RFC3339Nano), ""); w.Code != http.StatusNoContent {
		b.t.Fatalf("webhook status %d: %s", w.Code, w.Body)
	}
}

func notification(kind string, event map[string]any) string {
	return mustJSON(map[string]any{
		"subscription": map[string]any{"id": "sub", "type": kind, "version": "1", "status": "enabled"},
		"event":        event,
	})
}

// chatEvent is a message from viewer in the room of broadcaster 1234.
func chatEvent(id, text string) map[string]any {
	return map[string]any{
		"broadcaster_user_id": "1234", "broadcaster_user_login": "streamer", "broadcaster_user_name": "Streamer",
		"chatter_user_id": "111", "chatter_user_login": "viewer", "chatter_user_name": "Viewer",
		"message_id": id, "message": map[string]any{"text": text, "fragments": []any{map[string]any{"type": "text", "text": text}}},
		"message_type": "text", "reply": nil,
	}
}

// fakeAPI is Twitch's Helix API and OAuth service.
type fakeAPI struct {
	srv          *httptest.Server
	reject       map[string]bool // access tokens answered with 401
	drop         bool            // chat messages are dropped
	refuseTokens bool
	deadRefresh  string                      // a refresh token that is refused
	status       func(w http.ResponseWriter) // answers chat messages

	mu     sync.Mutex
	calls  []apiCall
	tokens map[string]int
}

type apiCall struct {
	Route, Auth, ClientID string
	Query                 url.Values
	Body                  map[string]any
	Form                  map[string]string
}

func (c apiCall) body() string { return mustJSON(c.Body) }

func newFakeAPI(t *testing.T) *fakeAPI {
	f := &fakeAPI{reject: map[string]bool{}, tokens: map[string]int{}}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		call := apiCall{Route: r.Method + " " + r.URL.Path, Auth: r.Header.Get("Authorization"), ClientID: r.Header.Get("Client-Id"), Query: r.URL.Query()}
		if r.Header.Get("Content-Type") == "application/x-www-form-urlencoded" {
			_ = r.ParseForm()
			call.Form = map[string]string{}
			for k := range r.PostForm {
				call.Form[k] = r.PostForm.Get(k)
			}
		} else {
			_ = json.NewDecoder(r.Body).Decode(&call.Body)
		}
		f.calls = append(f.calls, call)
		reply := func(s string) { _, _ = io.WriteString(w, s) }
		if token, ok := strings.CutPrefix(call.Auth, "Bearer "); ok && f.reject[token] {
			w.WriteHeader(http.StatusUnauthorized)
			reply(`{"error":"Unauthorized","status":401,"message":"Invalid OAuth token"}`)
			return
		}
		if why := refusal(call); why != "" {
			w.WriteHeader(http.StatusBadRequest)
			reply(mustJSON(map[string]any{"error": "Bad Request", "status": 400, "message": why}))
			return
		}
		switch call.Route {
		case "POST /token":
			if f.refuseTokens {
				w.WriteHeader(http.StatusForbidden)
				reply(`{"status":403,"message":"invalid client secret"}`)
				return
			}
			if f.deadRefresh != "" && call.Form["refresh_token"] == f.deadRefresh {
				w.WriteHeader(http.StatusBadRequest)
				reply(`{"error":"Bad Request","status":400,"message":"Invalid refresh token"}`)
				return
			}
			kind := "app"
			if call.Form["grant_type"] == "refresh_token" {
				kind = "user"
			}
			f.tokens[kind]++
			n := f.tokens[kind]
			reply(fmt.Sprintf(`{"access_token":"%s-%d","refresh_token":"rotated-%d","expires_in":5000,"token_type":"bearer"}`, kind, n, n))
		case "GET /users":
			switch {
			case call.Query.Get("id") == "999" || call.Query.Get("login") == "testbot":
				reply(`{"data":[{"id":"999","login":"testbot","display_name":"TestBot","profile_image_url":"https://static-cdn.jtvnw.net/a.png"}]}`)
			default:
				reply(`{"data":[]}`)
			}
		case "POST /chat/messages":
			switch {
			case f.status != nil:
				f.status(w)
			case f.drop:
				reply(`{"data":[{"message_id":"","is_sent":false,"drop_reason":{"code":"msg_duplicate","message":"Message is a duplicate"}}]}`)
			default:
				reply(fmt.Sprintf(`{"data":[{"message_id":"sent-%d","is_sent":true}]}`, len(f.calls)))
			}
		case "POST /whispers", "DELETE /moderation/chat":
			w.WriteHeader(http.StatusNoContent)
		case "POST /eventsub/subscriptions":
			reply(`{"data":[{"id":"sub-1","status":"webhook_callback_verification_pending","type":"channel.chat.message","version":"1","condition":{},"transport":{"method":"webhook"},"created_at":"2026-12-21T00:00:00Z","cost":0}],"total":1,"total_cost":0,"max_total_cost":10000}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

// refusal returns why Twitch would refuse a call, or "".
//
// See https://dev.twitch.tv/docs/api/reference/
func refusal(call apiCall) string {
	required := func(values url.Values, names ...string) string {
		for _, name := range names {
			if values.Get(name) == "" {
				return "Missing required parameter \"" + name + "\""
			}
		}
		return ""
	}
	text, _ := call.Body["message"].(string)
	switch call.Route {
	case "POST /chat/messages":
		for _, name := range []string{"broadcaster_id", "sender_id"} {
			if s, _ := call.Body[name].(string); s == "" {
				return "The " + name + " field is required"
			}
		}
		if strings.TrimSpace(text) == "" || utf8.RuneCountInString(text) > 500 {
			return "The message must be 1 to 500 characters"
		}
	case "POST /whispers":
		if strings.TrimSpace(text) == "" {
			return "The message must not be empty"
		}
		return required(call.Query, "from_user_id", "to_user_id")
	case "DELETE /moderation/chat":
		return required(call.Query, "broadcaster_id", "moderator_id")
	case "POST /eventsub/subscriptions":
		transport, _ := call.Body["transport"].(map[string]any)
		secret, _ := transport["secret"].(string)
		callback, _ := transport["callback"].(string)
		if len(secret) < 10 || len(secret) > 100 || !strings.HasPrefix(callback, "https://") {
			return "The transport needs an HTTPS callback and a secret of 10 to 100 characters"
		}
	}
	return ""
}

func (f *fakeAPI) callsTo(route string) []apiCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []apiCall
	for _, c := range f.calls {
		if c.Route == route {
			out = append(out, c)
		}
	}
	return out
}

func (f *fakeAPI) refreshes() []apiCall {
	var out []apiCall
	for _, c := range f.callsTo("POST /token") {
		if c.Form["grant_type"] == "refresh_token" {
			out = append(out, c)
		}
	}
	return out
}

func mustJSON(v any) string {
	data, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(data)
}
