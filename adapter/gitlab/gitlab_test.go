package gitlab

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"log/slog"
	"math"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/card"
	"github.com/autonomousminds/chat-go/internal/oneshot"
	"github.com/autonomousminds/chat-go/state/memory"
)

func TestThreadIDMatchesTypeScript(t *testing.T) {
	tests := []struct {
		id   ThreadID
		want string
	}{
		{ThreadID{ProjectID: 42, MergeRequest: true, IID: 7}, "gitlab:42:mr:7"},
		{ThreadID{ProjectID: 42, IID: 3}, "gitlab:42:issue:3"},
		{ThreadID{ProjectID: 42, MergeRequest: true, IID: 7, DiscussionID: "6a9c1750b37d513a43987b574953fceb50b03ce7"}, "gitlab:42:mr:7:6a9c1750b37d513a43987b574953fceb50b03ce7"},
	}
	for _, tt := range tests {
		if got := tt.id.String(); got != tt.want {
			t.Errorf("%+v encodes as %q, want %q", tt.id, got, tt.want)
		}
		if back, err := DecodeThreadID(tt.want); err != nil || back != tt.id {
			t.Errorf("DecodeThreadID(%q) = %+v, %v", tt.want, back, err)
		}
	}
	for _, bad := range []string{"", "gitlab:42", "gitlab:42:pr:7", "gitlab:x:mr:7", "gitlab:42:mr:7:XYZ", "github:42:mr:7"} {
		if _, err := DecodeThreadID(bad); !errors.Is(err, chat.ErrInvalidThreadID) {
			t.Errorf("DecodeThreadID(%q) error %v", bad, err)
		}
	}
}

func TestConfiguration(t *testing.T) {
	tests := map[string]Config{
		"no token":              {SecretToken: "s"},
		"no verification":       {Token: "t"},
		"empty signing token":   {Token: "t", SigningToken: "whsec_"},
		"invalid signing token": {Token: "t", SigningToken: "whsec_abc!def"},
		"short signing key":     {Token: "t", SigningToken: "whsec_" + base64.StdEncoding.EncodeToString(make([]byte, 16))},
	}
	for name, cfg := range tests {
		if err := New(cfg).Initialize(t.Context(), nil); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func TestIdentityFromTheToken(t *testing.T) {
	b := newTestBot(t, Config{})
	if b.adapter.BotUserID() != "99" || b.adapter.UserName() != "review-bot" {
		t.Errorf("identity %q %q", b.adapter.BotUserID(), b.adapter.UserName())
	}
	named := newTestBot(t, Config{UserName: "custom"})
	if named.adapter.UserName() != "custom" || named.adapter.BotUserID() != "99" {
		t.Errorf("identity %q %q", named.adapter.UserName(), named.adapter.BotUserID())
	}
	known := newTestBot(t, Config{UserName: "custom", BotUserID: 5})
	if len(known.api.callsTo("GET", "/user")) != 0 {
		t.Error("GET /user called with both values configured")
	}
}

func TestWebhookVerification(t *testing.T) {
	b := newTestBot(t, Config{SecretToken: "s3cret", SigningToken: signingToken})
	body := noteHook(10, "hi", "MergeRequest")
	for name, h := range map[string]http.Header{
		"secret token": {"X-Gitlab-Token": {"s3cret"}},
		"signature":    signed(signingKey, "msg_1", time.Now(), body),
		"one of two signatures": func() http.Header {
			h := signed(signingKey, "msg_1", time.Now(), body)
			h.Set("Webhook-Signature", "v1,AAAA "+h.Get("Webhook-Signature"))
			return h
		}(),
	} {
		if w := b.serve(body, h); w.Code != http.StatusOK {
			t.Errorf("%s: status %d", name, w.Code)
		}
	}
	for name, h := range map[string]http.Header{
		"no token":        {},
		"wrong token":     {"X-Gitlab-Token": {"nope"}},
		"other key":       signed([]byte(strings.Repeat("k", 32)), "msg_1", time.Now(), body),
		"stale":           signed(signingKey, "msg_1", time.Now().Add(-6*time.Minute), body),
		"tampered":        signed(signingKey, "msg_1", time.Now(), []byte(`{"object_kind":"note"}`)),
		"wrong token too": {"X-Gitlab-Token": {"nope"}, "Webhook-Signature": {"v1,AAAA"}, "Webhook-Id": {"m"}, "Webhook-Timestamp": {"1"}},
	} {
		if w := b.serve(body, h); w.Code != http.StatusUnauthorized {
			t.Errorf("%s: status %d", name, w.Code)
		}
	}
	signedOnly := newTestBot(t, Config{SigningToken: strings.TrimPrefix(signingToken, "whsec_")})
	if w := signedOnly.serve(body, http.Header{"X-Gitlab-Token": {"s3cret"}}); w.Code != http.StatusUnauthorized {
		t.Errorf("unsigned request with only a signing token: status %d", w.Code)
	}
	if w := b.serve([]byte("not json"), http.Header{"X-Gitlab-Token": {"s3cret"}}); w.Code != http.StatusBadRequest {
		t.Errorf("invalid JSON: status %d", w.Code)
	}
}

func TestVerifyWebhookReplacesTheTokens(t *testing.T) {
	b := newTestBot(t, Config{SecretToken: "s3cret", VerifyWebhook: func(r *http.Request, body []byte) error {
		if again, err := io.ReadAll(r.Body); err != nil || string(again) != string(body) {
			t.Errorf("request body %.20q, %v", again, err)
		}
		if r.Header.Get("X-Proxy") != "ok" {
			return errors.New("not from the proxy")
		}
		return nil
	}})
	body := noteHook(10, "hi", "Issue")
	if w := b.serve(body, http.Header{"X-Proxy": {"ok"}}); w.Code != http.StatusOK {
		t.Errorf("accepted request: status %d", w.Code)
	}
	if w := b.serve(body, http.Header{"X-Gitlab-Token": {"s3cret"}}); w.Code != http.StatusUnauthorized {
		t.Errorf("refused request: status %d", w.Code)
	}
}

func TestWebhookPayloadsOfOtherShapes(t *testing.T) {
	b := newTestBot(t, Config{SecretToken: "s3cret"})
	tests := []struct {
		name, event, body string
		want              int
	}{
		{"unsupported event with other field types", "Pipeline Hook", `{"object_kind":"pipeline","object_attributes":{"id":"1","created_at":"soon"},"user":[]}`, http.StatusOK},
		{"null", "Note Hook", `null`, http.StatusOK},
		{"no attributes", "Note Hook", `{"object_kind":"note","project_id":42}`, http.StatusOK},
		{"confidential note event", "Confidential Note Hook", string(noteHook(10, "hi", "Issue")), http.StatusOK},
		{"too large", "Note Hook", `{"object_kind":"note","x":"` + strings.Repeat("a", maxWebhookSize) + `"}`, http.StatusRequestEntityTooLarge},
	}
	for _, tt := range tests {
		r := httptest.NewRequest(http.MethodPost, "/gitlab", strings.NewReader(tt.body))
		r.Header.Set("X-Gitlab-Token", "s3cret")
		r.Header.Set("X-Gitlab-Event", tt.event)
		w := httptest.NewRecorder()
		b.adapter.ServeHTTP(w, r)
		if w.Code != tt.want {
			t.Errorf("%s: status %d, want %d", tt.name, w.Code, tt.want)
		}
	}
}

func TestTimeUnmarshalJSON(t *testing.T) {
	want := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	for _, s := range []string{
		`"2026-12-21T10:00:00Z"`,
		`"2026-12-21T10:00:00.000Z"`,
		`"2026-12-21T11:00:00.000+01:00"`,
		`"2026-12-21 10:00:00 UTC"`,
		`"2026-12-21 11:00:00 +0100"`, // an instance with another time zone
		`"2026-12-21 11:00:00 \u002b0100"`,
	} {
		var got Time
		if err := json.Unmarshal([]byte(s), &got); err != nil || !got.Equal(want) {
			t.Errorf("%s reads as %v, %v", s, got, err)
		}
	}
	for _, s := range []string{`null`, `""`} {
		var got Time
		if err := json.Unmarshal([]byte(s), &got); err != nil || !got.IsZero() {
			t.Errorf("%s reads as %v, %v", s, got, err)
		}
	}
	for _, s := range []string{`"soon"`, `7`, `"2026-12-21 10:00:00 CET"`} {
		var got Time
		if err := json.Unmarshal([]byte(s), &got); err == nil {
			t.Errorf("%s reads as %v, want an error", s, got)
		}
	}
}

func TestCommentsGoToTheirDiscussion(t *testing.T) {
	b := newTestBot(t, Config{SecretToken: "s3cret"})
	var got []*chat.Message
	b.chat.OnMention(func(ctx context.Context, th *chat.Thread, m *chat.Message) error {
		got = append(got, m)
		_, err := th.Post(ctx, chat.Markdown("See !12 and #3 {{emoji:rocket}}"))
		return err
	})
	b.mustDeliver(noteHook(10, "@review-bot review please", "MergeRequest"))
	b.mustDeliver(noteHook(11, "@review-bot on the issue", "Issue"))
	if len(got) != 2 {
		t.Fatalf("handled %d", len(got))
	}
	m := got[0]
	if m.ID != "10" || m.ThreadID != "gitlab:42:mr:7:abc123" || !m.IsMention || m.Author.UserName != "alice" || m.Author.FullName != "Alice" || m.Metadata.Edited {
		t.Errorf("message %+v", m)
	}
	if want := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC); !m.Metadata.DateSent.Equal(want) {
		t.Errorf("legacy timestamp read as %v", m.Metadata.DateSent)
	}
	if got[1].ThreadID != "gitlab:42:issue:3:abc123" {
		t.Errorf("issue thread %q", got[1].ThreadID)
	}
	posts := b.api.callsTo("POST", "/projects/42/merge_requests/7/discussions/abc123/notes")
	if len(posts) != 1 || posts[0].JSON["body"] != "See !12 and #3 🚀" || posts[0].Auth != "Bearer tok" {
		t.Errorf("posts %+v", posts)
	}
}

func TestMentions(t *testing.T) {
	b := newTestBot(t, Config{})
	tests := []struct {
		body string
		want bool
	}{
		{"@review-bot please", true},
		{"@Review-Bot please", true},
		{"run `@review-bot review`", false},
		{"```\n@review-bot review\n```", false},
		{"> @review-bot review", false},
		{"mail jane@review-bot.com", false},
		{"@review-bot-2 please", false},
		{"@review-bot.smith please", false},
		{"@review-bot/backend please", false},
		{"Thanks  \n@review-bot", true},
		{"x<br>@review-bot", true},
		{"@review-bot " + strings.Repeat("a", 20_000), true},
		{"```\n" + strings.Repeat("log line\n", 3000) + "@review-bot review\n```", false},
	}
	for _, tt := range tests {
		m := b.adapter.ParseRaw(&RawMessage{Note: Note{ID: 1, Body: tt.body}})
		if m.IsMention != tt.want {
			t.Errorf("%.40q: IsMention = %v", tt.body, m.IsMention)
		}
	}
}

func TestPrivateAndOwnCommentsAreNotDelivered(t *testing.T) {
	b := newTestBot(t, Config{SecretToken: "s3cret"})
	handled := 0
	b.chat.OnMention(func(context.Context, *chat.Thread, *chat.Message) error { handled++; return nil })
	for name, change := range map[string]func(map[string]any){
		"internal":     func(p map[string]any) { attrs(p)["internal"] = true },
		"confidential": func(p map[string]any) { p["event_type"] = "confidential_note" },
		"system":       func(p map[string]any) { attrs(p)["system"] = true },
		"update":       func(p map[string]any) { attrs(p)["action"] = "update" },
		"by the bot": func(p map[string]any) {
			p["user"] = map[string]any{"id": 99, "username": "review-bot", "name": "Review Bot"}
		},
		"on a commit": func(p map[string]any) { attrs(p)["noteable_type"] = "Commit" },
	} {
		var p map[string]any
		_ = json.Unmarshal(noteHook(10, "@review-bot hi", "MergeRequest"), &p)
		change(p)
		body, _ := json.Marshal(p)
		b.mustDeliver(body)
		if handled != 0 {
			t.Fatalf("%s comment delivered", name)
		}
	}
	var p map[string]any
	_ = json.Unmarshal(noteHook(11, "@review-bot hi", "Issue"), &p)
	p["issue"].(map[string]any)["confidential"] = true
	body, _ := json.Marshal(p)
	b.mustDeliver(body)
	if handled != 0 {
		t.Error("comment on a confidential issue delivered")
	}
}

func TestCommentsWaitForTheBotsIdentity(t *testing.T) {
	b := newTestBot(t, Config{SecretToken: "s3cret"}, func(f *fakeGitLab) { f.userFails = true })
	handled := 0
	b.chat.OnMention(func(context.Context, *chat.Thread, *chat.Message) error { handled++; return nil })
	b.mustDeliver(noteHook(10, "@gitlab-bot hi", "MergeRequest"))
	if handled != 0 {
		t.Fatal("delivered while the bot could not tell its own comments")
	}
	// After the cooldown GET /user is tried again, and works.
	b.api.setUserFails(false)
	b.adapter.now = func() time.Time { return time.Now().Add(time.Minute) }
	b.mustDeliver(noteHook(11, "@review-bot hi", "MergeRequest"))
	if handled != 1 || b.adapter.BotUserID() != "99" {
		t.Errorf("handled %d, bot %q", handled, b.adapter.BotUserID())
	}
}

func TestUserNameIsLearntAfterTheID(t *testing.T) {
	// GET /user failed at start, and the ID came from the configuration or
	// from the bot's first comment.
	for name, cfg := range map[string]Config{"configured ID": {BotUserID: 99}, "ID from a comment": {}} {
		b := newTestBot(t, cfg, func(f *fakeGitLab) { f.userFails = true })
		if cfg.BotUserID == 0 {
			if _, err := b.adapter.PostMessage(t.Context(), "gitlab:42:issue:3", chat.Text("hi")); err != nil {
				t.Fatal(err)
			}
		}
		b.api.setUserFails(false)
		b.adapter.now = func() time.Time { return time.Now().Add(time.Minute) }
		mentioned := 0
		b.chat.OnMention(func(context.Context, *chat.Thread, *chat.Message) error { mentioned++; return nil })
		b.mustDeliver(noteHook(10, "@review-bot hi", "MergeRequest"))
		if mentioned != 1 || b.adapter.UserName() != "review-bot" {
			t.Errorf("%s: mentioned %d, user name %q", name, mentioned, b.adapter.UserName())
		}
	}
}

func TestCancelledWebhookDoesNotFailTheIdentityLookup(t *testing.T) {
	b := newTestBot(t, Config{}, func(f *fakeGitLab) { f.userFails = true })
	b.api.setUserFails(false)
	b.adapter.now = func() time.Time { return time.Now().Add(time.Minute) }
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/gitlab", strings.NewReader(string(noteHook(10, "hi", "Issue"))))
	r.Header.Set("X-Gitlab-Token", "s3cret")
	r.Header.Set("X-Gitlab-Event", "Note Hook")
	b.adapter.ServeHTTP(httptest.NewRecorder(), r)
	if b.adapter.BotUserID() != "99" {
		t.Error("the bot user was not looked up")
	}
}

func TestReactionEvents(t *testing.T) {
	b := newTestBot(t, Config{SecretToken: "s3cret"})
	var got []string
	b.chat.OnReaction("", func(_ context.Context, e *chat.ReactionEvent) error {
		got = append(got, fmt.Sprintf("%s %s %s %v", e.ThreadID, e.MessageID, string(e.Emoji), e.Added))
		return nil
	})
	b.mustDeliver(emojiHook("award", "thumbsup", 500))
	b.mustDeliver(emojiHook("revoke", "rocket", 500))
	b.mustDeliver(emojiHook("award", "thumbsup", 99)) // the bot's own
	for range 2 {                                     // GitLab repeats a webhook under the same ID
		b.serve(emojiHook("award", "tada", 500), http.Header{"X-Gitlab-Token": {"s3cret"}, "Webhook-Id": {"w1"}})
	}
	want := []string{"gitlab:42:mr:7:abc123 10 thumbs_up true", "gitlab:42:mr:7:abc123 10 rocket false", "gitlab:42:mr:7:abc123 10 party true"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("reactions %q, want %q", got, want)
	}
}

func TestReactionsToPrivateCommentsAreNotDelivered(t *testing.T) {
	b := newTestBot(t, Config{})
	b.chat.OnReaction("", func(_ context.Context, e *chat.ReactionEvent) error {
		t.Errorf("delivered %+v", e)
		return nil
	})
	for _, change := range []func(map[string]any){
		func(p map[string]any) { p["note"].(map[string]any)["internal"] = true },
		func(p map[string]any) { p["issue"] = map[string]any{"iid": 3, "confidential": true} },
		func(p map[string]any) { attrs(p)["awardable_type"] = "MergeRequest" },
	} {
		var p map[string]any
		_ = json.Unmarshal(emojiHook("award", "eyes", 500), &p)
		change(p)
		body, _ := json.Marshal(p)
		b.mustDeliver(body)
	}
}

func TestPostCardsAndFiles(t *testing.T) {
	b := newTestBot(t, Config{SecretToken: "s3cret"})
	_, err := b.adapter.PostMessage(t.Context(), "gitlab:42:mr:7", chat.PostableMessage{
		Body: chat.CardBody{Card: &card.Card{Title: "Deploy", Children: []card.Child{card.Link{Label: "Logs", URL: "https://ci.example.com/a (1)"}}}},
		Files: []chat.FileUpload{
			{Filename: "a.txt", Data: []byte("A")},
			{Filename: "b.txt", Data: []byte("B")},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	posts := b.api.callsTo("POST", "/projects/42/merge_requests/7/notes")
	want := "**Deploy**\n\n[Logs](https://ci.example.com/a%20%281%29)\n\n[a.txt](/uploads/a.txt)\n\n[b.txt](/uploads/b.txt)"
	if len(posts) != 1 || posts[0].JSON["body"] != want {
		t.Errorf("posts %+v", posts)
	}
	if _, err := b.adapter.PostMessage(t.Context(), "gitlab:42:mr:7", chat.Markdown("  ")); !errors.Is(err, ErrEmptyComment) {
		t.Errorf("empty comment: %v", err)
	}
}

// A backslash at the end of an address would escape the link's ")".
func TestEscapeURL(t *testing.T) {
	if got, want := escapeURL("https://a.b/?$top=5"), `https://a.b/?\$top=5`; got != want {
		t.Errorf("escapeURL = %q, want %q", got, want)
	}
	if got, want := escapeURL(`https://a.b/c d\`), "https://a.b/c%20d%5C"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestRefusedPostUploadsNothing(t *testing.T) {
	b := newTestBot(t, Config{})
	_, err := b.adapter.PostMessage(t.Context(), "gitlab:42:mr:7", chat.PostableMessage{
		Body:        chat.MarkdownBody("x"),
		Files:       []chat.FileUpload{{Filename: "a.txt", Data: []byte("A")}},
		Attachments: []chat.Attachment{{URL: "https://example.com/a"}},
	})
	if !errors.Is(err, chat.ErrNotSupported) {
		t.Errorf("error %v", err)
	}
	if n := len(b.api.callsTo("POST", "/projects/42/uploads")); n != 0 {
		t.Errorf("%d files uploaded for a refused message", n)
	}
}

func TestEditMessage(t *testing.T) {
	b := newTestBot(t, Config{})
	ctx, thread := t.Context(), "gitlab:42:mr:7:abc123"
	sent, err := b.adapter.EditMessage(ctx, thread, "900", chat.PostableMessage{
		Body:  chat.MarkdownBody("Updated ~bug"),
		Files: []chat.FileUpload{{Filename: "a.txt", MIMEType: "text/plain", Data: []byte("A")}},
	})
	if err != nil || sent.ID != "900" || sent.ThreadID != thread {
		t.Fatalf("sent %+v, %v", sent, err)
	}
	puts := b.api.callsTo("PUT", "/projects/42/merge_requests/7/notes/900")
	if len(puts) != 1 || puts[0].JSON["body"] != "Updated ~bug\n\n[a.txt](/uploads/a.txt)" {
		t.Errorf("edits %+v", puts)
	}
	if up := b.api.callsTo("POST", "/projects/42/uploads"); len(up) != 1 || up[0].FileType != "text/plain" {
		t.Errorf("uploads %+v", up)
	}
	if _, err := b.adapter.EditMessage(ctx, thread, "900", chat.PostableMessage{Body: chat.MarkdownBody("x"), Attachments: []chat.Attachment{{URL: "u"}}}); !errors.Is(err, chat.ErrNotSupported) {
		t.Errorf("edit with an attachment: %v", err)
	}
	if _, err := b.adapter.EditMessage(ctx, thread, "mr-7", chat.Text("x")); !errors.Is(err, ErrMessageID) {
		t.Errorf("edit of a non-note: %v", err)
	}
}

func TestQuickActionsPostNoComment(t *testing.T) {
	b := newTestBot(t, Config{}, func(f *fakeGitLab) {
		f.handle = func(w http.ResponseWriter, r *http.Request) bool {
			if r.Method != http.MethodPost && r.Method != http.MethodPut {
				return false
			}
			w.WriteHeader(http.StatusAccepted)
			_, _ = io.WriteString(w, `{"commands_changes":{"state_event":"close"},"summary":["Closed this issue."]}`)
			return true
		}
	})
	if _, err := b.adapter.PostMessage(t.Context(), "gitlab:42:issue:3", chat.Text("/close")); !errors.Is(err, ErrNoComment) {
		t.Errorf("post: %v", err)
	}
	if _, err := b.adapter.EditMessage(t.Context(), "gitlab:42:issue:3", "900", chat.Text("/close")); !errors.Is(err, ErrNoComment) {
		t.Errorf("edit: %v", err)
	}
}

func TestStream(t *testing.T) {
	b := newTestBot(t, Config{})
	chunks := func(texts ...string) iter.Seq2[chat.StreamChunk, error] {
		return func(yield func(chat.StreamChunk, error) bool) {
			for _, s := range texts {
				if !yield(chat.TextChunk(s), nil) {
					return
				}
			}
		}
	}
	if _, err := b.adapter.Stream(t.Context(), "gitlab:42:mr:7", chunks("Fixes ~bug, ", "see !12"), chat.StreamOptions{}); err != nil {
		t.Fatal(err)
	}
	posts := b.api.callsTo("POST", "/projects/42/merge_requests/7/notes")
	if len(posts) != 1 || posts[0].JSON["body"] != "Fixes ~bug, see !12" {
		t.Errorf("posts %+v", posts)
	}
	if _, err := b.adapter.Stream(t.Context(), "gitlab:42:mr:7", chunks("  ", "\n"), chat.StreamOptions{}); err != nil {
		t.Errorf("blank stream: %v", err)
	}
	if posts := b.api.callsTo("POST", "/projects/42/merge_requests/7/notes"); len(posts) != 1 {
		t.Errorf("a blank stream posted: %+v", posts)
	}
}

func TestBotIDIsLearntFromItsFirstComment(t *testing.T) {
	b := newTestBot(t, Config{SecretToken: "s3cret", UserName: "review-bot"}, func(f *fakeGitLab) { f.userFails = true })
	if _, err := b.adapter.PostMessage(t.Context(), "gitlab:42:issue:3", chat.Text("hi")); err != nil {
		t.Fatal(err)
	}
	if b.adapter.BotUserID() != "99" {
		t.Errorf("bot ID %q", b.adapter.BotUserID())
	}
}

func TestReactions(t *testing.T) {
	b := newTestBot(t, Config{SecretToken: "s3cret"})
	ctx := t.Context()
	thread := "gitlab:42:mr:7:abc123"
	for _, e := range []chat.Emoji{"thumbs_up", "+1", "rocket"} {
		if err := b.adapter.AddReaction(ctx, thread, "10", e); err != nil {
			t.Fatal(err)
		}
	}
	var names []string
	for _, c := range b.api.callsTo("POST", "/projects/42/merge_requests/7/notes/10/award_emoji") {
		names = append(names, c.JSON["name"].(string))
	}
	if fmt.Sprint(names) != "[thumbsup thumbsup rocket]" {
		t.Errorf("award names %v", names)
	}
	// GitLab answers 404 for an award the bot already gave.
	if err := b.adapter.AddReaction(ctx, thread, "11", "eyes"); err != nil {
		t.Errorf("repeated award: %v", err)
	}
	if err := b.adapter.AddReaction(ctx, thread, "11", "tada"); !isNotFound(err) {
		t.Errorf("unknown award: %v", err)
	}
	// The bot's award is on the second page.
	if err := b.adapter.RemoveReaction(ctx, thread, "11", "eyes"); err != nil {
		t.Fatal(err)
	}
	if calls := b.api.callsTo("DELETE", "/projects/42/merge_requests/7/notes/11/award_emoji/202"); len(calls) != 1 {
		t.Errorf("calls %v", b.api.paths())
	}
	if err := b.adapter.RemoveReaction(ctx, thread, "11", "rocket"); err != nil {
		t.Errorf("removing an award the bot did not give: %v", err)
	}
	if err := b.adapter.AddReaction(ctx, thread, "mr-7", "eyes"); !errors.Is(err, ErrMessageID) {
		t.Errorf("reaction on a non-note: %v", err)
	}
}

func TestAwardNames(t *testing.T) {
	a := New(Config{})
	// want is the emoji's name in GitLab's own list.
	for e, want := range map[chat.Emoji]string{
		"thumbs_up": "thumbsup", "+1": "thumbsup", "👍": "thumbsup", "🚀": "rocket", "🎉": "tada", "🥳": "partying_face", "😂": "joy", "😆": "laughing", "✔️": "heavy_check_mark", "thinking": "thinking", "thinking_face": "thinking",
		":white_check_mark:": "white_check_mark", "✅": "white_check_mark", ":partying_face:": "partying_face",
		"cry": "sob", "party": "tada", "hug": "hugging", "memo": "pencil", "facepalm": "face_palm",
		"email": "e-mail", "medal": "first_place", "rain": "cloud_rain", "rocket": "rocket",
		"green_circle": "green_circle", "yellow_circle": "yellow_circle", "blue_circle": "large_blue_circle",
	} {
		if got := a.awardName(e); got != want {
			t.Errorf("awardName(%q) = %q, want %q", string(e), got, want)
		}
	}
	custom := New(Config{Emoji: chat.NewEmojiResolver(map[chat.Emoji]chat.EmojiFormats{
		"lgtm":     {Slack: []string{"+1"}},
		"thumbsup": {Slack: []string{"+1"}},
		"check":    {Slack: []string{"shipit"}, Unicode: []string{"✔️"}},
		"laugh":    {Slack: []string{"laughing"}, Unicode: []string{"😆"}}, // without 😂
		"confetti": {Slack: []string{"confetti_ball", "party"}, Unicode: []string{"🎊"}},
		"📅":        {Slack: []string{"spiral_calendar_pad"}, Unicode: []string{"📅"}},
	})})
	for e, want := range map[chat.Emoji]string{
		"✔️": "shipit", "check": "shipit", "😂": "joy", "🥳": "partying_face", "🎉": "tada", "🎊": "confetti_ball",
		"📅": "spiral_calendar_pad", "lgtm": "thumbsup", "thumbsup": "thumbsup",
	} {
		if got := custom.awardName(e); got != want {
			t.Errorf("custom awardName(%q) = %q, want %q", string(e), got, want)
		}
	}
	for name, want := range map[string]chat.Emoji{
		"thumbsup": "thumbs_up", "thinking": "thinking", "pencil": "memo", "hugging": "hug",
		"green_circle": "green_circle", "yellow_circle": "yellow_circle", "partyparrot": "partyparrot",
		"thumbsup_tone3": "thumbs_up", "wave_tone1": "wave", "ring_tone1": "ring_tone1",
	} {
		if got := a.fromAward(name); got != want {
			t.Errorf("fromAward(%q) = %q, want %q", name, string(got), string(want))
		}
	}
}

func TestFetchMessages(t *testing.T) {
	b := newTestBot(t, Config{SecretToken: "s3cret"})
	ctx := t.Context()
	page, err := b.adapter.FetchMessages(ctx, "gitlab:42:mr:7", chat.FetchOptions{Limit: 2})
	if err != nil {
		t.Fatal(err)
	}
	// Newest first from GitLab, oldest first in the page; internal and
	// system notes are left out.
	if ids(page) != "[1 2]" || page.NextCursor != "2" {
		t.Errorf("page %s, cursor %q", ids(page), page.NextCursor)
	}
	if q := b.api.callsTo("GET", "/projects/42/merge_requests/7/notes")[0].Query; q != "order_by=created_at&per_page=2&sort=desc" {
		t.Errorf("query %q", q)
	}
	page, _ = b.adapter.FetchMessages(ctx, "gitlab:42:mr:7:abc123", chat.FetchOptions{Limit: 1, Direction: chat.Forward})
	if ids(page) != "[10]" {
		t.Errorf("discussion %s", ids(page))
	}
	if m, err := b.adapter.FetchMessage(ctx, "gitlab:42:mr:7", "mr-7"); m != nil || err != nil {
		t.Errorf("root message ID fetched: %v %v", m, err)
	}
	if m, err := b.adapter.FetchMessage(ctx, "gitlab:42:mr:7", "404"); m != nil || err != nil {
		t.Errorf("missing note: %v %v", m, err)
	}
	if m, err := b.adapter.FetchMessage(ctx, "gitlab:42:mr:7:abc123", "11"); err != nil || m == nil || m.ID != "11" || m.ThreadID != "gitlab:42:mr:7:abc123" {
		t.Errorf("note of the discussion: %v %v", m, err)
	}
	if m, err := b.adapter.FetchMessage(ctx, "gitlab:42:mr:7", "1"); err != nil || m == nil {
		t.Errorf("note of the merge request: %v %v", m, err)
	}
	// Note 1 is on the merge request, but in another discussion.
	for _, id := range []string{"gitlab:42:mr:7:abc123", "gitlab:42:mr:7:dead"} {
		if m, err := b.adapter.FetchMessage(ctx, id, "1"); m != nil || err != nil {
			t.Errorf("note outside %s: %v %v", id, m, err)
		}
	}
}

func TestFetchMessagesKeepsTheOrderOfEqualTimes(t *testing.T) {
	// A submitted review makes all its comments at once.
	b := newTestBot(t, Config{}, func(f *fakeGitLab) {
		f.handle = func(w http.ResponseWriter, r *http.Request) bool {
			if !strings.HasSuffix(r.URL.Path, "/notes") {
				return false
			}
			_, _ = io.WriteString(w, "["+noteJSON(3, "10:00:00")+","+noteJSON(2, "10:00:00")+","+noteJSON(1, "09:00:00")+"]")
			return true
		}
	})
	page, err := b.adapter.FetchMessages(t.Context(), "gitlab:42:mr:7", chat.FetchOptions{})
	if err != nil || ids(page) != "[1 2 3]" {
		t.Errorf("messages %s, %v", ids(page), err)
	}
}

func TestFetchMessagesSkipsPagesWithoutComments(t *testing.T) {
	b := newTestBot(t, Config{}, func(f *fakeGitLab) {
		f.handle = func(w http.ResponseWriter, r *http.Request) bool {
			if !strings.HasSuffix(r.URL.Path, "/notes") {
				return false
			}
			switch r.URL.Query().Get("page") {
			case "", "1":
				w.Header().Set("X-Next-Page", "2")
				_, _ = io.WriteString(w, `[{"id":5,"body":"added 1 commit","system":true}]`)
			case "2":
				w.Header().Set("X-Next-Page", "3")
				_, _ = io.WriteString(w, `[{"id":4,"body":"secret","internal":true}]`)
			default:
				_, _ = io.WriteString(w, "["+noteJSON(1, "09:00:00")+"]")
			}
			return true
		}
	})
	page, err := b.adapter.FetchMessages(t.Context(), "gitlab:42:mr:7", chat.FetchOptions{Limit: 1})
	if err != nil || ids(page) != "[1]" || page.NextCursor != "" {
		t.Errorf("messages %s, cursor %q, %v", ids(page), page.NextCursor, err)
	}
}

func TestFetchMessagesPagesThroughADiscussion(t *testing.T) {
	b := newTestBot(t, Config{}, func(f *fakeGitLab) {
		f.handle = func(w http.ResponseWriter, r *http.Request) bool {
			if !strings.HasSuffix(r.URL.Path, "/discussions/abc123") {
				return false
			}
			var notes []string
			for i := 1; i <= 5; i++ {
				notes = append(notes, noteJSON(i, fmt.Sprintf("10:00:0%d", i)))
			}
			_, _ = io.WriteString(w, `{"id":"abc123","notes":[`+strings.Join(notes, ",")+`]}`)
			return true
		}
	})
	for dir, want := range map[chat.FetchDirection]string{
		chat.Backward: "[4 5] [2 3] [1]",
		chat.Forward:  "[1 2] [3 4] [5]",
	} {
		var got []string
		for cursor := ""; len(got) < 10; {
			page, err := b.adapter.FetchMessages(t.Context(), "gitlab:42:mr:7:abc123", chat.FetchOptions{Limit: 2, Direction: dir, Cursor: cursor})
			if err != nil {
				t.Fatal(err)
			}
			got = append(got, ids(page))
			if cursor = page.NextCursor; cursor == "" {
				break
			}
		}
		if strings.Join(got, " ") != want {
			t.Errorf("direction %d: pages %v, want %s", dir, got, want)
		}
	}
	page, err := b.adapter.FetchMessages(t.Context(), "gitlab:42:mr:7:abc123", chat.FetchOptions{Cursor: strconv.Itoa(math.MaxInt)})
	if err != nil || len(page.Messages) != 0 || page.NextCursor != "" {
		t.Errorf("past the end: %s, cursor %q, %v", ids(page), page.NextCursor, err)
	}
}

func TestListThreads(t *testing.T) {
	b := newTestBot(t, Config{SecretToken: "s3cret"})
	page, err := b.adapter.ListThreads(t.Context(), "gitlab:42", "nope", 500)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Threads) != 1 || page.Threads[0].ID != "gitlab:42:mr:7" || page.Threads[0].RootMessage.ID != "mr-7" || page.Threads[0].RootMessage.Text != "Adds dark mode" {
		t.Errorf("page %+v", page)
	}
	if q := b.api.callsTo("GET", "/projects/42/merge_requests")[0].Query; q != "order_by=updated_at&per_page=100&sort=desc&state=opened" {
		t.Errorf("query %q", q)
	}
	if _, err := b.adapter.ListThreads(t.Context(), "gitlab:acme", "", 0); !errors.Is(err, chat.ErrInvalidThreadID) {
		t.Errorf("bad channel: %v", err)
	}
}

func TestFetchThreadProjectAndUser(t *testing.T) {
	b := newTestBot(t, Config{}, func(f *fakeGitLab) {
		f.handle = func(w http.ResponseWriter, r *http.Request) bool {
			body, ok := map[string]string{
				"/api/v4/projects/42/merge_requests/7": `{"iid":7,"title":"Dark mode","state":"opened","web_url":"https://gitlab.com/mr/7","references":{"full":"acme/app!7"}}`,
				"/api/v4/projects/42/issues/3":         `{"iid":3,"title":"Bug","state":"closed"}`,
				"/api/v4/projects/42":                  `{"id":42,"path_with_namespace":"acme/app","description":null}`,
				"/api/v4/users/500":                    `{"id":500,"username":"alice","name":"","public_email":"alice@example.com","avatar_url":null}`,
			}[r.URL.Path]
			if ok {
				_, _ = io.WriteString(w, body)
			}
			return ok
		}
	})
	ctx := t.Context()
	mr, err := b.adapter.FetchThread(ctx, "gitlab:42:mr:7:abc123")
	if err != nil || mr.ChannelID != "gitlab:42" || mr.ChannelName != "acme/app!7" || mr.Metadata["title"] != "Dark mode" || mr.Metadata["discussionId"] != "abc123" {
		t.Errorf("merge request %+v, %v", mr, err)
	}
	if issue, err := b.adapter.FetchThread(ctx, "gitlab:42:issue:3"); err != nil || issue.ChannelName != "#3" {
		t.Errorf("issue %+v, %v", issue, err)
	}
	if p, err := b.adapter.FetchProject(ctx, "gitlab:42"); err != nil || p.PathWithNamespace != "acme/app" {
		t.Errorf("project %+v, %v", p, err)
	}
	if u, err := b.adapter.FetchUser(ctx, "500"); err != nil || u.FullName != "alice" || u.Email != "alice@example.com" {
		t.Errorf("user %+v, %v", u, err)
	}
	for _, id := range []string{"501", "../user", "-1"} {
		if u, err := b.adapter.FetchUser(ctx, id); u != nil || err != nil {
			t.Errorf("user %q: %+v, %v", id, u, err)
		}
	}
}

func TestAPIErrors(t *testing.T) {
	b := newTestBot(t, Config{SecretToken: "s3cret"})
	_, err := b.adapter.PostMessage(oneshot.Context(t.Context()), "gitlab:429:mr:1", chat.Text("x"))
	var rl *chat.RateLimitError
	if !errors.As(err, &rl) || rl.RetryAfter != 30*time.Second {
		t.Errorf("rate limit: %v", err)
	}
	_, err = b.adapter.PostMessage(t.Context(), "gitlab:400:mr:1", chat.Text("x"))
	var api *APIError
	if !errors.As(err, &api) || api.Message != "body is too long; note is invalid" {
		t.Errorf("validation: %v", err)
	}
}

func TestRateLimitedPostIsRepeated(t *testing.T) {
	b := newTestBot(t, Config{SecretToken: "s3cret"})
	refused := false
	b.api.handle = func(w http.ResponseWriter, _ *http.Request) bool {
		if refused {
			return false
		}
		refused = true
		w.WriteHeader(http.StatusTooManyRequests)
		return true
	}
	if _, err := b.adapter.PostMessage(t.Context(), "gitlab:42:mr:7", chat.Text("again")); err != nil {
		t.Fatal(err)
	}
	// The body must be sent whole the second time.
	posts := b.api.callsTo("POST", "/projects/42/merge_requests/7/notes")
	if !refused || len(posts) == 0 || posts[len(posts)-1].JSON["body"] != "again" {
		t.Errorf("refused %v, posts %+v", refused, posts)
	}
}

func TestRedirectedWriteIsAnError(t *testing.T) {
	// An http:// API URL is redirected to https://, and the HTTP client
	// follows a redirected PUT or DELETE with a GET, which changes nothing.
	b := newTestBot(t, Config{}, func(f *fakeGitLab) {
		f.handle = func(w http.ResponseWriter, r *http.Request) bool {
			if !strings.HasSuffix(r.URL.Path, "/notes/900") {
				return false
			}
			if r.Method == http.MethodGet {
				_, _ = io.WriteString(w, noteJSON(900, "10:00:00"))
			} else {
				http.Redirect(w, r, r.URL.Path, http.StatusMovedPermanently)
			}
			return true
		}
	})
	if _, err := b.adapter.EditMessage(t.Context(), "gitlab:42:mr:7", "900", chat.Text("x")); err == nil {
		t.Error("no error for a redirected edit")
	}
	if err := b.adapter.DeleteMessage(t.Context(), "gitlab:42:mr:7", "900"); err == nil {
		t.Error("no error for a redirected delete")
	}
}

func TestOversizedResponse(t *testing.T) {
	b := newTestBot(t, Config{}, func(f *fakeGitLab) {
		f.handle = func(w http.ResponseWriter, r *http.Request) bool {
			if r.URL.Path != "/api/v4/big" {
				return false
			}
			_, _ = io.WriteString(w, strings.Repeat(" ", maxResponseSize)+"{}")
			return true
		}
	})
	var out struct{}
	if err := b.adapter.Request(t.Context(), "GET", "/big", nil, &out); err == nil || !strings.Contains(err.Error(), "larger than") {
		t.Errorf("error %v", err)
	}
}

const signingTokenKey = "0123456789abcdef0123456789abcdef"

var (
	signingKey   = []byte(signingTokenKey)
	signingToken = "whsec_" + base64.StdEncoding.EncodeToString(signingKey)
)

// testBot is a Chat with the GitLab adapter and a fake GitLab API.
type testBot struct {
	t       *testing.T
	chat    *chat.Chat
	adapter *Adapter
	api     *fakeGitLab
}

func newTestBot(t *testing.T, cfg Config, opts ...func(*fakeGitLab)) *testBot {
	t.Helper()
	api := newFakeGitLab(t)
	for _, opt := range opts {
		opt(api)
	}
	cfg.Token = "tok"
	cfg.APIURL = api.srv.URL + "/api/v4/"
	if cfg.SecretToken == "" && cfg.SigningToken == "" {
		cfg.SecretToken = "s3cret"
	}
	a := New(cfg)
	c, err := chat.New(t.Context(), chat.Config{
		UserName: "review-bot",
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

func (b *testBot) serve(body []byte, h http.Header) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, "/gitlab", strings.NewReader(string(body)))
	r.Header = h.Clone()
	if r.Header == nil {
		r.Header = http.Header{}
	}
	var p struct {
		ObjectKind string `json:"object_kind"`
	}
	_ = json.Unmarshal(body, &p)
	event := "Note Hook"
	if p.ObjectKind == "emoji" {
		event = "Emoji Hook"
	}
	r.Header.Set("X-Gitlab-Event", event)
	w := httptest.NewRecorder()
	b.chat.Webhook("gitlab").ServeHTTP(w, r)
	return w
}

func (b *testBot) mustDeliver(body []byte) {
	b.t.Helper()
	if w := b.serve(body, http.Header{"X-Gitlab-Token": {"s3cret"}}); w.Code != http.StatusOK {
		b.t.Fatalf("status %d: %s", w.Code, w.Body.String())
	}
}

func signed(key []byte, id string, at time.Time, body []byte) http.Header {
	ts := strconv.FormatInt(at.Unix(), 10)
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(id + "." + ts + "."))
	mac.Write(body)
	return http.Header{
		"Webhook-Id":        {id},
		"Webhook-Timestamp": {ts},
		"Webhook-Signature": {"v1," + base64.StdEncoding.EncodeToString(mac.Sum(nil))},
	}
}

// noteHook is Alice's new comment in discussion abc123 of merge request 7
// or issue 3 of project 42, with an old-style timestamp.
func noteHook(id int, text, noteableType string) []byte {
	p := map[string]any{
		"object_kind": "note", "event_type": "note", "project_id": 42, "project": map[string]any{"id": 42},
		"user": map[string]any{"id": 500, "username": "alice", "name": "Alice"},
		"object_attributes": map[string]any{
			"id": id, "note": text, "noteable_type": noteableType, "discussion_id": "abc123", "action": "create",
			"created_at": "2026-12-21 10:00:00 UTC", "updated_at": "2026-12-21 10:05:00 UTC", "system": false,
		},
	}
	if noteableType == "Issue" {
		p["issue"] = map[string]any{"id": 300, "iid": 3}
	} else {
		p["merge_request"] = map[string]any{"id": 700, "iid": 7}
	}
	body, _ := json.Marshal(p)
	return body
}

func attrs(p map[string]any) map[string]any { return p["object_attributes"].(map[string]any) }

// emojiHook is an award on note 10 of merge request 7, by user userID.
func emojiHook(event, name string, userID int) []byte {
	body, _ := json.Marshal(map[string]any{
		"object_kind": "emoji", "event_type": event, "project_id": 42,
		"user":              map[string]any{"id": userID, "username": "u" + strconv.Itoa(userID), "name": "U"},
		"merge_request":     map[string]any{"id": 700, "iid": 7},
		"object_attributes": map[string]any{"id": 1, "name": name, "awardable_type": "Note", "awardable_id": 10, "user_id": userID},
		"note":              map[string]any{"id": 10, "noteable_type": "MergeRequest", "discussion_id": "abc123", "note": "x"},
	})
	return body
}

// noteJSON is Alice's note in an API response, made at the given time of day.
func noteJSON(id int, at string) string {
	return fmt.Sprintf(`{"id":%d,"body":"note %d","author":{"id":500,"username":"alice","name":"Alice"},"created_at":"2026-12-21T%s.000Z","system":false}`, id, id, at)
}

func ids(p *chat.MessagePage) string {
	var out []string
	for _, m := range p.Messages {
		out = append(out, m.ID)
	}
	return fmt.Sprint(out)
}

// fakeGitLab is the GitLab API for bot user 99 (review-bot). Merge request 7
// of project 42 has notes 1 to 4 (3 a system note, 4 internal) and discussion abc123
// (notes 10, 11); note 11 has the bot's "eyes" award on its second page;
// project 429 is rate limited and project 400 refuses comments.
type fakeGitLab struct {
	srv *httptest.Server

	mu        sync.Mutex
	calls     []apiCall
	userFails bool

	// handle, when set, answers a request first; it returns false to leave
	// it to the fake's own answers.
	handle func(w http.ResponseWriter, r *http.Request) bool
}

type apiCall struct {
	Method, Path, Query, Auth string
	// FileType is the content type of an uploaded file.
	FileType string
	JSON     map[string]any
}

func newFakeGitLab(t *testing.T) *fakeGitLab {
	f := &fakeGitLab{}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeGitLab) serve(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/api/v4")
	call := apiCall{Method: r.Method, Path: path, Query: r.URL.RawQuery, Auth: r.Header.Get("Authorization")}
	mediaType, params, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	var upload string
	if mediaType == "multipart/form-data" {
		part, err := multipart.NewReader(r.Body, params["boundary"]).NextPart()
		if err == nil {
			upload, call.FileType = part.FileName(), part.Header.Get("Content-Type")
		}
	} else {
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &call.JSON)
	}
	f.mu.Lock()
	f.calls = append(f.calls, call)
	userFails := f.userFails
	f.mu.Unlock()
	if f.handle != nil && f.handle(w, r) {
		return
	}

	bot := `{"id":99,"username":"review-bot","name":"Review Bot"}`
	note := func(id int, extra string) string {
		return fmt.Sprintf(`{"id":%d,"body":"note %d","author":{"id":500,"username":"alice","name":"Alice"},"created_at":"2026-12-21T10:0%d:00.000Z","updated_at":"2026-12-21T10:0%d:00.000Z","system":false%s}`, id, id, id%10, id%10, extra)
	}
	switch {
	case path == "/user":
		if userFails {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_, _ = io.WriteString(w, bot)
	case strings.HasPrefix(path, "/projects/429/"):
		w.Header().Set("Retry-After", "30")
		w.WriteHeader(http.StatusTooManyRequests)
	case strings.HasPrefix(path, "/projects/400/"):
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"message":{"note":["is invalid"],"body":["is too long"]}}`)
	case path == "/projects/42/uploads":
		_, _ = io.WriteString(w, fmt.Sprintf(`{"markdown":"[%s](/uploads/%s)"}`, upload, upload))
	case r.Method == http.MethodGet && path == "/projects/42/merge_requests/7/notes":
		// Newest first, as asked.
		w.Header().Set("X-Next-Page", "2")
		_, _ = io.WriteString(w, "["+note(4, `,"internal":true`)+","+note(3, `,"system":true`)+","+note(2, "")+","+note(1, "")+"]")
	case r.Method == http.MethodGet && path == "/projects/42/merge_requests/7/notes/1":
		_, _ = io.WriteString(w, note(1, ""))
	case r.Method == http.MethodGet && path == "/projects/42/merge_requests/7/discussions/abc123":
		_, _ = io.WriteString(w, `{"id":"abc123","notes":[`+note(11, "")+","+note(10, "")+`]}`)
	case r.Method == http.MethodGet && path == "/projects/42/merge_requests":
		_, _ = io.WriteString(w, `[{"id":700,"iid":7,"project_id":42,"title":"Dark mode","description":"Adds dark mode","state":"opened","author":{"id":500,"username":"alice","name":"Alice"},"created_at":"2026-12-20T10:00:00Z","updated_at":"2026-12-21T10:00:00Z"}]`)
	case r.Method == http.MethodGet && strings.HasSuffix(path, "/notes/11/award_emoji"):
		if r.URL.Query().Get("page") == "1" {
			w.Header().Set("X-Next-Page", "2")
			_, _ = io.WriteString(w, `[{"id":201,"name":"eyes","user":{"id":500,"username":"alice"}}]`)
			return
		}
		_, _ = io.WriteString(w, `[{"id":202,"name":"eyes","user":`+bot+`}]`)
	case r.Method == http.MethodPost && strings.HasSuffix(path, "/notes/11/award_emoji"):
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"message":"404 Award Emoji Name has already been taken"}`)
	case r.Method == http.MethodPost && awardsPath.MatchString(path):
		if name, _ := call.JSON["name"].(string); !awardPattern.MatchString(name) {
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"message":"404 Award Emoji Name is not a valid emoji name Not Found"}`)
			return
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"id":1,"name":"x"}`)
	case r.Method == http.MethodPost && newNotePath.MatchString(path), r.Method == http.MethodPut && notePathPattern.MatchString(path):
		if body, _ := call.JSON["body"].(string); strings.TrimSpace(body) == "" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"message":"400 Bad request - Note {:note=>[\"can't be blank\"]}"}`)
			return
		}
		if r.Method == http.MethodPost {
			w.WriteHeader(http.StatusCreated)
		}
		_, _ = io.WriteString(w, `{"id":900,"body":"x","author":`+bot+`,"created_at":"2026-12-21T11:00:00Z","updated_at":"2026-12-21T11:00:00Z","system":false}`)
	case r.Method == http.MethodDelete && (notePathPattern.MatchString(path) || awardPath.MatchString(path)):
		w.WriteHeader(http.StatusNoContent)
	default:
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"message":"404 Not found"}`)
	}
}

// The paths GitLab takes writes on, and the form of an award's name.
var (
	newNotePath     = regexp.MustCompile(`^/projects/\d+/(merge_requests|issues)/\d+/(discussions/\w+/)?notes$`)
	notePathPattern = regexp.MustCompile(`^/projects/\d+/(merge_requests|issues)/\d+/(discussions/\w+/)?notes/\d+$`)
	awardsPath      = regexp.MustCompile(`^/projects/\d+/(merge_requests|issues)/\d+/notes/\d+/award_emoji$`)
	awardPath       = regexp.MustCompile(`^/projects/\d+/(merge_requests|issues)/\d+/notes/\d+/award_emoji/\d+$`)
	awardPattern    = regexp.MustCompile(`^[a-z0-9_+-]+$`)
)

func (f *fakeGitLab) setUserFails(fails bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.userFails = fails
}

func (f *fakeGitLab) callsTo(method, path string) []apiCall {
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

func (f *fakeGitLab) paths() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, c := range f.calls {
		out = append(out, c.Method+" "+c.Path)
	}
	return out
}
