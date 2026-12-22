package messenger

import (
	"context"
	"encoding/json"
	"errors"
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
	"github.com/autonomousminds/chat-go/internal/graph"
	"github.com/autonomousminds/chat-go/internal/meta"
	"github.com/autonomousminds/chat-go/internal/meta/metatest"
	"github.com/autonomousminds/chat-go/internal/oneshot"
	"github.com/autonomousminds/chat-go/internal/utf16"
	"github.com/autonomousminds/chat-go/markdown"
	"github.com/autonomousminds/chat-go/state/memory"
)

func TestThreadIDRoundTrip(t *testing.T) {
	id := ThreadID{PSID: "24680"}.String()
	if id != "messenger:24680" {
		t.Fatalf("String = %q", id)
	}
	if got, err := DecodeThreadID(id); err != nil || got.PSID != "24680" {
		t.Errorf("DecodeThreadID = %+v, %v", got, err)
	}
	for _, bad := range []string{"", "messenger:", "slack:1", "messenger:1:2", "messenger:../me"} {
		if _, err := DecodeThreadID(bad); !errors.Is(err, chat.ErrInvalidThreadID) {
			t.Errorf("DecodeThreadID(%q) = %v", bad, err)
		}
	}
}

func TestInitializeLearnsThePage(t *testing.T) {
	b := newTestBot(t, Config{})
	if b.adapter.BotUserID() != "PAGE1" || b.adapter.UserName() != "Acme Support" {
		t.Errorf("page %q named %q", b.adapter.BotUserID(), b.adapter.UserName())
	}
	named := newTestBot(t, Config{PageID: "P2", UserName: "helper"})
	if named.adapter.BotUserID() != "P2" || named.adapter.UserName() != "helper" || len(named.api.callsTo("/v25.0/me")) != 0 {
		t.Errorf("configured page %q named %q", named.adapter.BotUserID(), named.adapter.UserName())
	}
}

func TestWebhookVerification(t *testing.T) {
	b := newTestBot(t, Config{})
	tests := []struct {
		query string
		want  int
		body  string
	}{
		{"hub.mode=subscribe&hub.verify_token=verify&hub.challenge=42", http.StatusOK, "42"},
		{"hub.mode=subscribe&hub.verify_token=wrong&hub.challenge=42", http.StatusForbidden, ""},
		{"hub.mode=unsubscribe&hub.verify_token=verify&hub.challenge=42", http.StatusForbidden, ""},
	}
	for _, tt := range tests {
		w := httptest.NewRecorder()
		b.chat.Webhook("messenger").ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/webhook?"+tt.query, nil))
		if w.Code != tt.want || (tt.body != "" && w.Body.String() != tt.body) {
			t.Errorf("%s: %d %q", tt.query, w.Code, w.Body.String())
		}
	}
}

func TestWebhooksAreChecked(t *testing.T) {
	b := newTestBot(t, Config{})
	body := pageWebhook(textEvent("m1", "hi"))
	tests := []struct {
		name      string
		body      string
		signature string
		want      int
	}{
		{"no signature", body, "", http.StatusUnauthorized},
		{"wrong signature", body, meta.Sign([]byte(body), "other"), http.StatusUnauthorized},
		{"not JSON", "{", meta.Sign([]byte("{"), "app-secret"), http.StatusBadRequest},
		{"not a page", `{"object":"instagram","entry":[]}`, meta.Sign([]byte(`{"object":"instagram","entry":[]}`), "app-secret"), http.StatusNotFound},
	}
	for _, tt := range tests {
		if w := b.serve(tt.body, tt.signature); w.Code != tt.want {
			t.Errorf("%s: status %d, want %d", tt.name, w.Code, tt.want)
		}
	}
}

func TestMessageGetsAReply(t *testing.T) {
	b := newTestBot(t, Config{})
	var got *chat.Message
	b.chat.OnDirectMessage(func(ctx context.Context, th *chat.Thread, m *chat.Message) error {
		got = m
		_, err := th.Post(ctx, chat.Markdown("**Hi** {{emoji:wave}}"))
		return err
	})
	b.mustServe(pageWebhook(textEvent("m1", "hello"), echoEvent("m0", "earlier")))
	if got == nil {
		t.Fatal("handler did not run")
	}
	if got.ID != "m1" || got.ThreadID != "messenger:USER1" || got.Text != "hello" || !got.IsMention || got.Author.UserID != "USER1" {
		t.Errorf("message %+v", got)
	}
	if !got.Metadata.DateSent.Equal(time.UnixMilli(1766300000000)) {
		t.Errorf("sent %v", got.Metadata.DateSent)
	}
	sends := b.api.callsTo("/v25.0/me/messages")
	if len(sends) != 1 {
		t.Fatalf("%d sends", len(sends))
	}
	want := `{"message":{"text":"**Hi** 👋"},"messaging_type":"RESPONSE","recipient":{"id":"USER1"}}`
	if got := mustJSON(sends[0].Body); got != want || sends[0].Auth != "Bearer page-token" {
		t.Errorf("sent %s with %q, want %s", got, sends[0].Auth, want)
	}
}

func TestPostbacksBecomeActions(t *testing.T) {
	b := newTestBot(t, Config{})
	var got []chat.ActionEvent
	var mu sync.Mutex
	b.chat.OnAction("", func(_ context.Context, e *chat.ActionEvent) error {
		mu.Lock()
		defer mu.Unlock()
		got = append(got, *e)
		return nil
	})
	postback := func(mid, payload string) map[string]any {
		pb := map[string]any{"title": "Approve", "payload": payload}
		if mid != "" {
			pb["mid"] = mid
		}
		return map[string]any{"sender": map[string]any{"id": "USER1"}, "recipient": map[string]any{"id": "PAGE1"}, "timestamp": 1766300000000, "postback": pb}
	}
	for range 2 { // Meta may send a webhook again
		b.mustServe(pageWebhook(postback("mid.p1", `chat:{"a":"approve","v":"v2"}`), postback("", "GET_STARTED")))
	}
	if len(got) != 2 {
		t.Fatalf("%d actions", len(got))
	}
	if got[0].ActionID != "approve" || got[0].Value != "v2" || got[0].MessageID != "mid.p1" || got[0].ThreadID != "messenger:USER1" {
		t.Errorf("chat postback %+v", got[0])
	}
	if got[1].ActionID != "GET_STARTED" || got[1].MessageID != "postback:1766300000000" {
		t.Errorf("legacy postback %+v", got[1])
	}
}

func TestReactions(t *testing.T) {
	b := newTestBot(t, Config{})
	var got []chat.ReactionEvent
	b.chat.OnReaction("", func(_ context.Context, e *chat.ReactionEvent) error {
		got = append(got, *e)
		return nil
	})
	reaction := func(action string) map[string]any {
		return map[string]any{"sender": map[string]any{"id": "USER1"}, "recipient": map[string]any{"id": "PAGE1"}, "timestamp": 1766300000000,
			"reaction": map[string]any{"mid": "m0", "action": action, "emoji": "👍", "reaction": "like"}}
	}
	b.mustServe(pageWebhook(reaction("react"), reaction("unreact")))
	if len(got) != 2 || !got[0].Added || got[1].Added || got[0].Emoji != chat.EmojiThumbsUp || got[0].MessageID != "m0" {
		t.Errorf("reactions %+v", got)
	}
}

func TestCardsBecomeTemplates(t *testing.T) {
	approve := card.Button{ID: "approve", Label: "Approve", Value: "v2"}
	docs := card.LinkButton{Label: "Docs", URL: "https://example.com/docs"}
	tests := []struct {
		name string
		card *card.Card
		want string
	}{
		{
			"generic with a title",
			&card.Card{Title: "Deploy?", ImageURL: "https://example.com/i.png", Children: []card.Child{card.Text{Content: "Ship v2"}, card.Actions{approve, docs}}},
			`{"attachment":{"payload":{"elements":[{"buttons":[{"payload":"chat:{\"a\":\"approve\",\"v\":\"v2\"}","title":"Approve","type":"postback"},{"title":"Docs","type":"web_url","url":"https://example.com/docs"}],"image_url":"https://example.com/i.png","subtitle":"Ship v2","title":"Deploy?"}],"template_type":"generic"},"type":"template"}}`,
		},
		{
			"button template without a title",
			&card.Card{Children: []card.Child{card.Text{Content: "Ship v2?"}, card.Actions{approve}}},
			`{"attachment":{"payload":{"buttons":[{"payload":"chat:{\"a\":\"approve\",\"v\":\"v2\"}","title":"Approve","type":"postback"}],"template_type":"button","text":"Ship v2?"},"type":"template"}}`,
		},
		{
			"text for a table",
			&card.Card{Title: "Report", Children: []card.Child{card.Table{Headers: []string{"A", "B"}, Rows: [][]string{{"1", "2"}}}, card.Actions{approve}}},
			`{"text":"Report\n\nA | B\n--- | ---\n1 | 2\n\n[Approve]"}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := newTestBot(t, Config{})
			if _, err := b.adapter.PostMessage(t.Context(), "messenger:USER1", chat.CardMessage(tt.card)); err != nil {
				t.Fatal(err)
			}
			sends := b.api.callsTo("/v25.0/me/messages")
			if got := mustJSON(sends[0].Body["message"]); got != tt.want {
				t.Errorf("message\n%s\nwant\n%s", got, tt.want)
			}
		})
	}
}

func TestMarkdownIsSentWithoutEscapes(t *testing.T) {
	b := newTestBot(t, Config{})
	if _, err := b.adapter.PostMessage(t.Context(), "messenger:USER1", chat.Markdown("5 * 3 [draft]  \nsee https://x.dev/a and [docs](https://x.dev)")); err != nil {
		t.Fatal(err)
	}
	got := b.api.callsTo("/v25.0/me/messages")[0].Body["message"].(map[string]any)["text"]
	if want := "5 * 3 [draft]\nsee https://x.dev/a and [docs](https://x.dev)"; got != want {
		t.Errorf("text = %q, want %q", got, want)
	}
}

func TestCardsWithoutBodyTextKeepTheirButtons(t *testing.T) {
	approve := card.Actions{card.Button{ID: "approve", Label: "Approve"}}
	for want, c := range map[string]*card.Card{
		"Choose an option": {Children: []card.Child{approve}},
		"Ready?":           {Subtitle: "Ready?", Children: []card.Child{approve}},
		"Ready?\nBody":     {Subtitle: "Ready?", Children: []card.Child{card.Text{Content: "Body"}, approve}},
	} {
		b := newTestBot(t, Config{})
		if _, err := b.adapter.PostMessage(t.Context(), "messenger:USER1", chat.CardMessage(c)); err != nil {
			t.Fatal(err)
		}
		sends := b.api.callsTo("/v25.0/me/messages")
		if tmpl, ok := CardToTemplate(c); !ok || tmpl.Text != want || len(tmpl.Buttons) != 1 || len(sends) != 1 {
			t.Errorf("template %+v in %d messages, want one with the text %q", tmpl, len(sends), want)
		}
	}
}

func TestOnlyWebLinksBecomeButtons(t *testing.T) {
	mail := card.LinkButton{Label: "Mail us", URL: "mailto:a@x.dev"}
	approve := card.Button{ID: "approve", Label: "Approve"}
	for _, c := range []*card.Card{
		{Title: "T", Children: []card.Child{card.Actions{approve, mail}}},
		{Title: "T", Children: []card.Child{card.Actions{mail}}},
	} {
		b := newTestBot(t, Config{})
		if _, err := b.adapter.PostMessage(t.Context(), "messenger:USER1", chat.CardMessage(c)); err != nil {
			t.Fatal(err)
		}
		text, _ := b.api.callsTo("/v25.0/me/messages")[0].Body["message"].(map[string]any)["text"].(string)
		if !strings.Contains(text, "Mail us: mailto:a@x.dev") {
			t.Errorf("text %q does not have the address", text)
		}
	}
}

func TestStickersAreImages(t *testing.T) {
	if got := attachmentType("sticker"); got != chat.AttachmentImage {
		t.Errorf("a sticker is %q", got)
	}
}

func TestLinksDoNotPushOutReplies(t *testing.T) {
	var titles []string
	tmpl, _ := CardToTemplate(&card.Card{Title: "T", Children: []card.Child{card.Actions{
		card.LinkButton{Label: "L1", URL: "https://x.dev/longer"}, card.LinkButton{Label: "L2", URL: "https://x.dev"},
		card.Button{ID: "a", Label: "A"}, card.Button{ID: "b", Label: "B"},
	}}})
	for _, b := range tmpl.Elements[0].Buttons {
		titles = append(titles, b.Title)
	}
	if got := strings.Join(titles, " "); got != "A B L1" {
		t.Errorf("buttons = %s, want A B L1", got)
	}
}

func TestDisabledButtonsCannotBePressed(t *testing.T) {
	c := &card.Card{Children: []card.Child{card.Actions{card.Button{ID: "off", Label: "Off", Disabled: true}, card.Button{ID: "on", Label: "On"}}}}
	tmpl, ok := CardToTemplate(c)
	if !ok || len(tmpl.Buttons) != 1 || tmpl.Buttons[0].Title != "On" {
		t.Errorf("CardToTemplate = %+v, %v", tmpl, ok)
	}
}

func TestCardLimits(t *testing.T) {
	var buttons card.Actions
	for _, id := range []string{"a", "b", "c", "d"} {
		buttons = append(buttons, card.Button{ID: id, Label: strings.Repeat("x", 30)})
	}
	tmpl, ok := CardToTemplate(&card.Card{Title: strings.Repeat("t", 100), Children: []card.Child{buttons}})
	if !ok {
		t.Fatal("no template")
	}
	e := tmpl.Elements[0]
	if len(e.Buttons) != 3 || len([]rune(e.Buttons[0].Title)) != 20 || len([]rune(e.Title)) != 80 || !strings.HasSuffix(e.Title, "…") {
		t.Errorf("element %+v", e)
	}
	if _, ok := CardToTemplate(&card.Card{Title: "No buttons"}); ok {
		t.Error("a card without buttons became a template")
	}
}

func TestCardTextATemplateCannotShowIsSentFirst(t *testing.T) {
	approve := card.Actions{card.Button{ID: "approve", Label: "Approve"}}
	long := strings.Repeat("word ", 30) + "end"
	docs := card.LinkButton{Label: "Docs", URL: "https://x.dev"}
	tests := []struct {
		name string
		card *card.Card
		want string // the first message's text, or "" when the template is alone
	}{
		{"all shown", &card.Card{Title: "T", Children: []card.Child{card.Text{Content: "Body {{emoji:wave}}"}, approve}}, ""},
		{"body beside a subtitle", &card.Card{Title: "T", Subtitle: "S", Children: []card.Child{card.Text{Content: "Body {{emoji:wave}}"}, approve}}, "T\nS\nBody 👋"},
		{"long body", &card.Card{Title: "T", Children: []card.Child{card.Text{Content: long}, approve}}, "T\n" + long},
		{"image", &card.Card{Children: []card.Child{card.Text{Content: "Body"}, card.Image{URL: "https://x.dev/a.png"}, approve}}, "Body\nhttps://x.dev/a.png"},
		{"fourth button", &card.Card{Children: []card.Child{card.Text{Content: "Body"}, approve, approve, approve, card.Actions{docs}}}, "Body\nDocs: https://x.dev"},
	}
	for _, tt := range tests {
		b := newTestBot(t, Config{})
		if _, err := b.adapter.PostMessage(t.Context(), "messenger:USER1", chat.CardMessage(tt.card)); err != nil {
			t.Fatal(err)
		}
		sends := b.api.callsTo("/v25.0/me/messages")
		var got string
		if len(sends) == 2 {
			got, _ = sends[0].Body["message"].(map[string]any)["text"].(string)
		}
		if last := sends[len(sends)-1].Body["message"].(map[string]any); got != tt.want || last["attachment"] == nil {
			t.Errorf("%s: sent %d messages, the first %q, want %q before the template", tt.name, len(sends), got, tt.want)
		}
	}
}

func TestFailureHalfwayReturnsWhatWasSent(t *testing.T) {
	b := newTestBot(t, Config{UserName: "bot"})
	b.api.pass = 1
	b.api.fail = func(w http.ResponseWriter) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"message":"no","code":100}}`)
	}
	text := "2 * 3 * 4 " + strings.Repeat("a", MessageLimit-20) + "\n\n" + strings.Repeat("b", 100)
	sent, err := b.adapter.PostMessage(t.Context(), "messenger:USER1", chat.Text(text))
	if err == nil || !strings.Contains(err.Error(), "message 2 of 2") || sent == nil {
		t.Fatalf("sent %+v, error %v", sent, err)
	}
	if got, want := markdown.FromMarkdownToPlainText(*sent.Delivered), text[:MessageLimit-10]; got != want {
		t.Errorf("Delivered = %q, want %q", got, want)
	}
}

func TestLongTextIsSplit(t *testing.T) {
	b := newTestBot(t, Config{})
	text := strings.TrimSpace(strings.Repeat("word ", 500))
	if _, err := b.adapter.PostMessage(t.Context(), "messenger:USER1", chat.Text(text)); err != nil {
		t.Fatal(err)
	}
	var pieces []string
	for _, s := range b.api.callsTo("/v25.0/me/messages") {
		pieces = append(pieces, s.Body["message"].(map[string]any)["text"].(string))
	}
	if len(pieces) != 2 || len(pieces[0]) > MessageLimit || strings.Join(pieces, " ") != text {
		t.Errorf("sent %q", pieces)
	}
	if _, err := b.adapter.PostMessage(t.Context(), "messenger:USER1", chat.Text("  ")); !errors.Is(err, ErrEmptyMessage) {
		t.Errorf("empty message: %v", err)
	}
}

func TestQueuedAttachmentsCanBeDownloaded(t *testing.T) {
	b := newTestBot(t, Config{})
	att := b.adapter.RehydrateAttachment(chat.Attachment{URL: "https://evil.example.com/a.png"})
	if att.Fetch == nil {
		t.Fatal("no Fetch")
	}
	if _, err := att.Fetch(t.Context()); !errors.Is(err, graph.ErrUntrustedURL) {
		t.Errorf("error = %v", err)
	}
	if b.adapter.RehydrateAttachment(chat.Attachment{}).Fetch != nil {
		t.Error("an attachment without a URL got a Fetch")
	}
}

func TestStreamSendsOnce(t *testing.T) {
	b := newTestBot(t, Config{})
	th, err := b.chat.Thread("messenger:USER1")
	if err != nil {
		t.Fatal(err)
	}
	chunks := func(yield func(chat.StreamChunk, error) bool) {
		for _, s := range []string{"Your order ", "has shipped."} {
			if !yield(chat.TextChunk(s), nil) {
				return
			}
		}
	}
	if _, err := th.Stream(t.Context(), chunks, chat.StreamOptions{}); err != nil {
		t.Fatal(err)
	}
	sends := b.api.callsTo("/v25.0/me/messages")
	if len(sends) != 1 || mustJSON(sends[0].Body["message"]) != `{"text":"Your order has shipped."}` {
		t.Errorf("sends %+v", sends)
	}
}

func TestSenderActions(t *testing.T) {
	b := newTestBot(t, Config{})
	if err := b.adapter.StartTyping(t.Context(), "messenger:USER1", chat.TypingOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := b.adapter.MarkAsRead(t.Context(), "messenger:USER1", "m1"); err != nil {
		t.Fatal(err)
	}
	sends := b.api.callsTo("/v25.0/me/messages")
	if len(sends) != 2 || sends[0].Body["sender_action"] != "typing_on" || sends[1].Body["sender_action"] != "mark_seen" {
		t.Errorf("sends %+v", sends)
	}
}

func TestUnsupportedOperations(t *testing.T) {
	b := newTestBot(t, Config{})
	th := "messenger:USER1"
	_, editErr := b.adapter.EditMessage(t.Context(), th, "m1", chat.Text("x"))
	_, fileErr := b.adapter.PostMessage(t.Context(), th, chat.PostableMessage{Text: "x", Files: []chat.FileUpload{{Filename: "a.txt"}}})
	for name, err := range map[string]error{
		"edit":     editErr,
		"delete":   b.adapter.DeleteMessage(t.Context(), th, "m1"),
		"reaction": b.adapter.AddReaction(t.Context(), th, "m1", chat.EmojiThumbsUp),
		"files":    fileErr,
	} {
		if !errors.Is(err, chat.ErrNotSupported) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestFetchThreadUsesTheProfile(t *testing.T) {
	b := newTestBot(t, Config{})
	info, err := b.adapter.FetchThread(t.Context(), "messenger:USER1")
	if err != nil {
		t.Fatal(err)
	}
	if info.ChannelName != "Alice Smith" || !info.IsDM {
		t.Errorf("info %+v", info)
	}
	if _, err := b.adapter.FetchThread(t.Context(), "messenger:USER1"); err != nil {
		t.Fatal(err)
	}
	if n := len(b.api.callsTo("/v25.0/USER1")); n != 1 {
		t.Errorf("profile fetched %d times, want once", n)
	}
	// Without the permission to read profiles, the thread is named by ID.
	info, err = b.adapter.FetchThread(t.Context(), "messenger:HIDDEN")
	if err != nil || info.ChannelName != "HIDDEN" {
		t.Errorf("hidden profile: %+v, %v", info, err)
	}
}

func TestAttachments(t *testing.T) {
	b := newTestBot(t, Config{})
	var got *chat.Message
	b.chat.OnDirectMessage(func(_ context.Context, _ *chat.Thread, m *chat.Message) error { got = m; return nil })
	event := textEvent("m1", "")
	event["message"].(map[string]any)["attachments"] = []any{
		map[string]any{"type": "image", "payload": map[string]any{"url": "https://scontent.xx.fbcdn.net/a.jpg"}},
		map[string]any{"type": "location", "payload": map[string]any{}},
		map[string]any{"type": "fallback", "payload": map[string]any{"url": "https://evil.example/x"}},
	}
	b.mustServe(pageWebhook(event))
	if got == nil || len(got.Attachments) != 2 || got.Attachments[0].Type != chat.AttachmentImage || got.Attachments[1].Type != chat.AttachmentFile {
		t.Fatalf("attachments %+v", got)
	}
	if _, err := got.Attachments[1].Fetch(t.Context()); !errors.Is(err, graph.ErrUntrustedURL) {
		t.Errorf("download from another host: %v", err)
	}
}

func TestRateLimit(t *testing.T) {
	b := newTestBot(t, Config{})
	b.api.fail = func(w http.ResponseWriter) {
		w.Header().Set("Retry-After", "7")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"message":"Calls to this api have exceeded the rate limit.","code":613}}`)
	}
	_, err := b.adapter.PostMessage(oneshot.Context(t.Context()), "messenger:USER1", chat.Text("x"))
	var rl *chat.RateLimitError
	if !errors.As(err, &rl) || rl.RetryAfter != 7*time.Second {
		t.Errorf("error %v", err)
	}
}

type testBot struct {
	t       *testing.T
	chat    *chat.Chat
	adapter *Adapter
	api     *fakeGraph
}

func newTestBot(t *testing.T, cfg Config) *testBot {
	t.Helper()
	api := newFakeGraph(t)
	cfg.PageAccessToken = "page-token"
	cfg.AppSecret = "app-secret"
	cfg.VerifyToken = "verify"
	cfg.APIURL = api.srv.URL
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
	return &testBot{t: t, chat: c, adapter: a, api: api}
}

// serve posts a webhook body with the given signature.
func (b *testBot) serve(body, signature string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, "/webhook", strings.NewReader(body))
	if signature != "" {
		r.Header.Set("X-Hub-Signature-256", signature)
	}
	w := httptest.NewRecorder()
	b.chat.Webhook("messenger").ServeHTTP(w, r)
	return w
}

// mustServe posts a signed webhook body.
func (b *testBot) mustServe(body string) {
	b.t.Helper()
	if w := b.serve(body, meta.Sign([]byte(body), "app-secret")); w.Code != http.StatusOK {
		b.t.Fatalf("webhook status %d: %s", w.Code, w.Body.String())
	}
}

// pageWebhook wraps messaging events in a webhook body.
func pageWebhook(events ...map[string]any) string {
	return mustJSON(map[string]any{
		"object": "page",
		"entry":  []any{map[string]any{"id": "PAGE1", "time": 1766300000000, "messaging": events}},
	})
}

// textEvent is a message from USER1 to the Page.
func textEvent(mid, text string) map[string]any {
	return map[string]any{
		"sender": map[string]any{"id": "USER1"}, "recipient": map[string]any{"id": "PAGE1"}, "timestamp": 1766300000000,
		"message": map[string]any{"mid": mid, "text": text},
	}
}

// echoEvent is the echo of a message the Page sent to USER1.
func echoEvent(mid, text string) map[string]any {
	return map[string]any{
		"sender": map[string]any{"id": "PAGE1"}, "recipient": map[string]any{"id": "USER1"}, "timestamp": 1766299990000,
		"message": map[string]any{"mid": mid, "text": text, "is_echo": true},
	}
}

// fakeGraph is the Graph API, recording the calls it gets.
type fakeGraph struct {
	srv  *httptest.Server
	fail func(w http.ResponseWriter) // when set, answers every send
	pass int                         // sends that succeed before fail answers

	mu    sync.Mutex
	calls []graphCall
}

type graphCall struct {
	Path, Auth string
	Body       map[string]any
}

func newFakeGraph(t *testing.T) *fakeGraph {
	f := &fakeGraph{}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		call := graphCall{Path: r.URL.Path, Auth: r.Header.Get("Authorization")}
		_ = json.NewDecoder(r.Body).Decode(&call.Body)
		f.calls = append(f.calls, call)
		switch r.URL.Path {
		case "/v25.0/me":
			_, _ = io.WriteString(w, `{"id":"PAGE1","name":"Acme Support"}`)
		case "/v25.0/USER1":
			_, _ = io.WriteString(w, `{"id":"USER1","first_name":"Alice","last_name":"Smith"}`)
		case "/v25.0/HIDDEN":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"message":"(#200) Missing permission","code":200}}`)
		case "/v25.0/me/messages":
			if f.pass--; f.fail != nil && f.pass < 0 {
				f.fail(w)
				return
			}
			if call.Body["sender_action"] != nil {
				_, _ = io.WriteString(w, `{"recipient_id":"USER1"}`)
				return
			}
			if msg := metatest.MessageProblem(call.Body["message"], func(text string) bool { return utf16.Len(text) <= 2000 }); msg != "" {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, mustJSON(map[string]any{"error": map[string]any{"message": "(#100) " + msg, "code": 100}}))
				return
			}
			_, _ = io.WriteString(w, `{"recipient_id":"USER1","message_id":"mid.sent"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeGraph) callsTo(path string) []graphCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []graphCall
	for _, c := range f.calls {
		if c.Path == path {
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
