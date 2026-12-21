package twilio

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/card"
	"github.com/autonomousminds/chat-go/state/memory"
)

func TestSignatureMatchesTwilioExample(t *testing.T) {
	params := url.Values{
		"CallSid": {"CA1234567890ABCDE"}, "Caller": {"+12349013030"}, "Digits": {"1234"},
		"From": {"+12349013030"}, "To": {"+18005551212"},
	}
	if got := Signature("12345", "https://mycompany.com/myapp", params); got != "3KI2uRuYyAdhZIJXcpU0izDUzWI=" {
		t.Errorf("Signature = %s", got)
	}
}

func TestThreadIDRoundTrip(t *testing.T) {
	tests := []struct {
		id   ThreadID
		want string
	}{
		{ThreadID{"+15550000001", "+15550000002"}, "twilio:%2B15550000001:%2B15550000002"},
		{ThreadID{"MG123", "+15550000002"}, "twilio:MG123:%2B15550000002"},
		{ThreadID{"whatsapp:+15550000001", "whatsapp:+15550000002"}, "twilio:whatsapp%3A%2B15550000001:whatsapp%3A%2B15550000002"},
	}
	for _, tt := range tests {
		if got := tt.id.String(); got != tt.want {
			t.Errorf("String() = %q, want %q", got, tt.want)
		}
		back, err := DecodeThreadID(tt.want)
		if err != nil || back != tt.id {
			t.Errorf("DecodeThreadID(%q) = %+v, %v", tt.want, back, err)
		}
	}
	for _, bad := range []string{"twilio:a", "slack:a:b", "twilio:a:b:c", "twilio:%zz:b"} {
		if _, err := DecodeThreadID(bad); !errors.Is(err, chat.ErrInvalidThreadID) {
			t.Errorf("DecodeThreadID(%q) error = %v", bad, err)
		}
	}
}

func TestOpenDMPicksTheSender(t *testing.T) {
	tests := []struct {
		cfg  Config
		want string
	}{
		{Config{PhoneNumber: "+15550000001", MessagingServiceSID: "MG1", RCSSenderID: "agent"}, "twilio:%2B15550000001:%2B15550000002"},
		{Config{MessagingServiceSID: "MG1", RCSSenderID: "agent"}, "twilio:MG1:%2B15550000002"},
		{Config{RCSSenderID: "agent"}, "twilio:rcs%3Aagent:%2B15550000002"},
	}
	for _, tt := range tests {
		got, err := New(tt.cfg).OpenDM(t.Context(), "+15550000002")
		if err != nil || got != tt.want {
			t.Errorf("OpenDM with %+v = %q, %v; want %q", tt.cfg, got, err, tt.want)
		}
	}
}

func TestBadSignatureIsRejected(t *testing.T) {
	b := newTestBot(t, Config{})
	form := smsForm("SM1", "hello")
	r := httptest.NewRequest(http.MethodPost, testWebhookURL, strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set("X-Twilio-Signature", Signature("wrong", testWebhookURL, form))
	w := httptest.NewRecorder()
	b.chat.Webhook("twilio").ServeHTTP(w, r)
	if w.Code != http.StatusUnauthorized {
		t.Errorf("status %d, want 401", w.Code)
	}
}

func TestSMSGetsAReply(t *testing.T) {
	b := newTestBot(t, Config{PhoneNumber: "+15550000001"})
	var got *chat.Message
	b.chat.OnDirectMessage(func(ctx context.Context, th *chat.Thread, m *chat.Message) error {
		got = m
		_, err := th.Post(ctx, chat.Markdown("**Hi** {{emoji:wave}}"))
		return err
	})
	w := b.mustServe(smsForm("SM1", "**bold** and _soft_"))
	if w.Body.String() != "<Response></Response>" || w.Header().Get("Content-Type") != "application/xml" {
		t.Errorf("response %q (%s)", w.Body.String(), w.Header().Get("Content-Type"))
	}
	if got == nil {
		t.Fatal("handler did not run")
	}
	if got.ThreadID != "twilio:%2B15550000001:%2B15550000002" || got.Text != "bold and soft" || got.Author.UserID != "+15550000002" {
		t.Errorf("message %q in %s by %+v", got.Text, got.ThreadID, got.Author)
	}
	sends := b.api.callsTo("/2010-04-01/Accounts/AC123/Messages.json")
	if len(sends) != 1 {
		t.Fatalf("%d sends", len(sends))
	}
	f := sends[0].Form
	if f.Get("Body") != "**Hi** 👋" || f.Get("From") != "+15550000001" || f.Get("To") != "+15550000002" {
		t.Errorf("sent %v", f)
	}
	if user, pass, _ := sends[0].Req.BasicAuth(); user != "AC123" || pass != "auth-token" {
		t.Errorf("auth %q:%q", user, pass)
	}
}

func TestMediaWebhooksAndMMS(t *testing.T) {
	b := newTestBot(t, Config{})
	var got *chat.Message
	b.chat.OnDirectMessage(func(_ context.Context, _ *chat.Thread, m *chat.Message) error {
		got = m
		return nil
	})
	form := smsForm("SM2", "")
	form.Set("NumMedia", "1")
	form.Set("MediaUrl0", b.api.srv.URL+"/2010-04-01/Accounts/AC123/Messages/SM2/Media/ME1")
	form.Set("MediaContentType0", "image/jpeg")
	form.Set("Latitude", "52.5")
	form.Set("Longitude", "13.4")
	b.mustServe(form)
	if got == nil || len(got.Attachments) != 2 {
		t.Fatalf("message = %+v", got)
	}
	img, loc := got.Attachments[0], got.Attachments[1]
	if img.Type != chat.AttachmentImage || img.Fetch == nil {
		t.Errorf("image = %+v", img)
	}
	rc, err := img.Fetch(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	data, _ := io.ReadAll(rc)
	rc.Close()
	if string(data) != "JPEG" {
		t.Errorf("downloaded %q", data)
	}
	if loc.URL != "geo:52.5,13.4" || loc.Fetch != nil || b.adapter.RehydrateAttachment(loc).Fetch != nil {
		t.Errorf("location = %+v", loc)
	}
	evil := b.adapter.RehydrateAttachment(chat.Attachment{URL: "https://evil.example.com/x"})
	if _, err := evil.Fetch(t.Context()); err == nil {
		t.Error("fetched media from another origin with the account's credentials")
	}

	_, err = b.adapter.PostMessage(t.Context(), "twilio:%2B15550000001:%2B15550000002", chat.PostableMessage{
		Attachments: []chat.Attachment{{URL: "https://example.com/a.png"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	f := b.api.callsTo("/2010-04-01/Accounts/AC123/Messages.json")[0].Form
	if f.Get("MediaUrl") != "https://example.com/a.png" || f.Has("Body") {
		t.Errorf("MMS form = %v", f)
	}
	_, err = b.adapter.PostMessage(t.Context(), "twilio:%2B15550000001:%2B15550000002", chat.PostableMessage{
		Files: []chat.FileUpload{{Filename: "a.txt", Data: []byte("x")}},
	})
	if !errors.Is(err, chat.ErrNotSupported) {
		t.Errorf("file upload error = %v", err)
	}
}

func TestButtonTapsBecomeActions(t *testing.T) {
	b := newTestBot(t, Config{})
	var got []chat.ActionEvent
	var mu sync.Mutex
	b.chat.OnAction("", func(_ context.Context, e *chat.ActionEvent) error {
		mu.Lock()
		defer mu.Unlock()
		got = append(got, *e)
		return nil
	})
	var messages int
	b.chat.OnDirectMessage(func(context.Context, *chat.Thread, *chat.Message) error { messages++; return nil })

	tap := func(payload, text, body string) {
		form := smsForm("SM3", body)
		form.Set("SmsStatus", "received")
		form.Set("ButtonPayload", payload)
		form.Set("ButtonText", text)
		b.mustServe(form)
	}
	tap(`chat:{"a":"approve","v":"v2"}`, "Approve", "Approve") // ours: an action, even with a body
	tap(`chat:{"a":"retry"}`, "Retry", "")                     // ours, no value: the button text
	tap("LEGACY", "Yes", "")                                   // foreign, no body: an action
	tap("LEGACY", "Yes", "Yes")                                // foreign with a body: a message
	if len(got) != 3 || messages != 1 {
		t.Fatalf("%d actions and %d messages: %+v", len(got), messages, got)
	}
	if got[0].ActionID != "approve" || got[0].Value != "v2" || got[1].Value != "Retry" || got[2].ActionID != "LEGACY" {
		t.Errorf("actions = %+v", got)
	}
}

func TestStatusCallbacksAreNotMessages(t *testing.T) {
	b := newTestBot(t, Config{})
	b.chat.OnDirectMessage(func(context.Context, *chat.Thread, *chat.Message) error {
		t.Error("a status callback reached the message handler")
		return nil
	})
	form := smsForm("SM4", "hello")
	form.Set("MessageStatus", "delivered")
	b.mustServe(form)
}

func TestLongTextIsSplitAtLineBreaks(t *testing.T) {
	b := newTestBot(t, Config{})
	first := strings.Repeat("a", 1000)
	second := strings.Repeat("b", 1000)
	sent, err := b.adapter.PostMessage(t.Context(), "twilio:%2B15550000001:%2B15550000002", chat.PostableMessage{
		Text:        first + "\n" + second,
		Attachments: []chat.Attachment{{Type: chat.AttachmentImage, URL: "https://example.com/a.png"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	sends := b.api.callsTo("/2010-04-01/Accounts/AC123/Messages.json")
	if len(sends) != 2 {
		t.Fatalf("sent %d messages, want 2", len(sends))
	}
	if got := sends[0].Form.Get("Body"); got != first {
		t.Errorf("first body has %d characters, want %d", len(got), len(first))
	}
	if got := sends[1].Form.Get("Body"); got != second {
		t.Errorf("second body has %d characters, want %d", len(got), len(second))
	}
	if sends[0].Form.Get("MediaUrl") == "" || sends[1].Form.Get("MediaUrl") != "" {
		t.Errorf("media should go with the first message only: %v, %v", sends[0].Form, sends[1].Form)
	}
	if sent == nil || sent.ID == "" {
		t.Errorf("sent = %+v", sent)
	}
}

func TestCardsBecomeRCSOrText(t *testing.T) {
	b := newTestBot(t, Config{})
	c := &card.Card{Title: "Deploy?", Children: []card.Child{
		card.Text{Content: "Ship v2"},
		card.Actions{card.Button{ID: "approve", Label: "Approve"}, card.LinkButton{Label: "Docs", URL: "https://example.com"}},
	}}
	// From a Messaging Service: a rich card through the Content API, made
	// once and then found in the cache.
	for range 2 {
		if _, err := b.adapter.PostMessage(t.Context(), "twilio:MG1:%2B15550000002", chat.CardMessage(c)); err != nil {
			t.Fatal(err)
		}
	}
	created := b.api.callsTo("/v1/Content")
	var posts []apiCall
	for _, c := range created {
		if c.Req.Method == http.MethodPost {
			posts = append(posts, c)
		}
	}
	if len(posts) != 1 {
		t.Fatalf("created %d templates, want 1", len(posts))
	}
	var content Content
	_ = json.Unmarshal(posts[0].Body, &content)
	if !strings.HasPrefix(content.FriendlyName, "chat_sdk_card_") || content.Types["twilio/card"] == nil || content.Types["twilio/text"] == nil {
		t.Errorf("template = %s", posts[0].Body)
	}
	sends := b.api.callsTo("/2010-04-01/Accounts/AC123/Messages.json")
	if len(sends) != 2 || sends[0].Form.Get("ContentSid") != "HX1" || sends[0].Form.Get("MessagingServiceSid") != "MG1" {
		t.Fatalf("sends = %v", sends)
	}

	// From a phone number: text.
	if _, err := b.adapter.PostMessage(t.Context(), "twilio:%2B15550000001:%2B15550000002", chat.CardMessage(c)); err != nil {
		t.Fatal(err)
	}
	sends = b.api.callsTo("/2010-04-01/Accounts/AC123/Messages.json")
	if got := sends[2].Form.Get("Body"); got != "Deploy?\nShip v2" {
		t.Errorf("text card = %q", got)
	}

	// A card with only buttons still sends text.
	if _, err := b.adapter.PostMessage(t.Context(), "twilio:%2B15550000001:%2B15550000002",
		chat.CardMessage(&card.Card{Children: []card.Child{card.Actions{card.Button{ID: "x", Label: "X"}}}})); err != nil {
		t.Fatal(err)
	}
	if got := b.api.callsTo("/2010-04-01/Accounts/AC123/Messages.json")[3].Form.Get("Body"); got != emptyCardText {
		t.Errorf("buttons-only card = %q", got)
	}
}

func TestRCSTemplateFailureFallsBackToText(t *testing.T) {
	b := newTestBot(t, Config{})
	b.api.failContent = true
	c := &card.Card{Children: []card.Child{card.Text{Content: "Pick"}, card.Actions{card.Button{ID: "a", Label: "A"}}}}
	if _, err := b.adapter.PostMessage(t.Context(), "twilio:MG1:%2B15550000002", chat.CardMessage(c)); err != nil {
		t.Fatal(err)
	}
	f := b.api.callsTo("/2010-04-01/Accounts/AC123/Messages.json")[0].Form
	if f.Get("Body") != "Pick" || f.Has("ContentSid") {
		t.Errorf("fallback form = %v", f)
	}
}

func TestContentHashMatchesTypeScript(t *testing.T) {
	// The TypeScript SDK hashes JSON.stringify({language, types,
	// variables: null}) with insertion-ordered keys.
	c := RenderRichCard(&card.Card{Children: []card.Child{card.Text{Content: "Pick <one>"}, card.Actions{card.Button{ID: "a", Label: "A"}}}})
	key := `{"language":"en","types":{"twilio/quick-reply":{"body":"Pick <one>","actions":[{"id":"chat:{\"a\":\"a\"}","title":"A","type":"quick_reply"}]},"twilio/text":{"body":"Pick <one>"}},"variables":null}`
	got, err := contentHash(c)
	if err != nil {
		t.Fatal(err)
	}
	if want := sha256Hex(key); got != want {
		t.Errorf("hash = %s, want %s", got, want)
	}
}

func TestSendTemplate(t *testing.T) {
	b := newTestBot(t, Config{})
	if _, err := b.adapter.SendTemplate(t.Context(), "twilio:whatsapp%3A%2B15550000001:whatsapp%3A%2B15550000002",
		Template{ContentSID: " HXabc ", Variables: map[string]string{"1": "Tomorrow"}}); err != nil {
		t.Fatal(err)
	}
	f := b.api.callsTo("/2010-04-01/Accounts/AC123/Messages.json")[0].Form
	if f.Get("ContentSid") != "HXabc" || f.Get("ContentVariables") != `{"1":"Tomorrow"}` || f.Get("From") != "whatsapp:+15550000001" {
		t.Errorf("form = %v", f)
	}
	for _, bad := range []string{"", "  ", "XX1"} {
		if _, err := b.adapter.SendTemplate(t.Context(), "twilio:MG1:%2B1", Template{ContentSID: bad}); err == nil {
			t.Errorf("SendTemplate(%q) succeeded", bad)
		}
	}
}

func TestTypingIndicators(t *testing.T) {
	b := newTestBot(t, Config{RCSSenderID: "agent"})
	typing := func(threadID string, opts chat.TypingOptions) map[string]any {
		t.Helper()
		before := len(b.api.callsTo("/v3/Indicators/Typing.json"))
		if err := b.adapter.StartTyping(t.Context(), threadID, opts); err != nil {
			t.Fatal(err)
		}
		calls := b.api.callsTo("/v3/Indicators/Typing.json")
		if len(calls) == before {
			return nil
		}
		var body map[string]any
		_ = json.Unmarshal(calls[len(calls)-1].Body, &body)
		return body
	}
	wa := "twilio:whatsapp%3A%2B15550000001:whatsapp%3A%2B15550000002"
	if got := typing(wa, chat.TypingOptions{MessageID: "SM9"}); got["channel"] != "WHATSAPP" || got["messageId"] != "SM9" {
		t.Errorf("WhatsApp typing = %v", got)
	}
	if got := typing(wa, chat.TypingOptions{MessageID: "action:123"}); got != nil {
		t.Errorf("typed on a synthetic action ID: %v", got)
	}
	if got := typing("twilio:rcs%3Aagent:%2B15550000002", chat.TypingOptions{}); got["channel"] != "RCS" || got["from"] != "rcs:agent" || got["to"] != "rcs:+15550000002" {
		t.Errorf("RCS typing = %v", got)
	}
	if got := typing("twilio:MG1:%2B15550000002", chat.TypingOptions{}); got != nil {
		t.Errorf("typed on a Messaging Service thread nobody wrote in: %v", got)
	}
	if got := typing("twilio:MG1:%2B15550000002", chat.TypingOptions{MessageID: "SM1"}); got["from"] != "rcs:agent" {
		t.Errorf("RCS typing on a Messaging Service thread = %v", got)
	}
	if got := typing("twilio:%2B15550000001:%2B15550000002", chat.TypingOptions{MessageID: "SM1"}); got != nil {
		t.Errorf("typed on SMS: %v", got)
	}
}

func TestFetchMessagesMergesBothDirections(t *testing.T) {
	b := newTestBot(t, Config{})
	page, err := b.adapter.FetchMessages(t.Context(), "twilio:%2B15550000001:%2B15550000002", chat.FetchOptions{Limit: 3})
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, m := range page.Messages {
		ids = append(ids, m.ID+"/"+m.Author.UserID)
	}
	if got := strings.Join(ids, ","); got != "SM_in1/+15550000002,SM_out2/+15550000001,SM_in3/+15550000002" {
		t.Errorf("messages = %s", got)
	}
	if !page.Messages[1].Author.IsMe || len(page.Messages[2].Attachments) != 1 {
		t.Errorf("out = %+v, in3 attachments = %d", page.Messages[1].Author, len(page.Messages[2].Attachments))
	}
}

func TestFetchMessagesOfAMessagingServiceThread(t *testing.T) {
	b := newTestBot(t, Config{})
	page, err := b.adapter.FetchMessages(t.Context(), "twilio:MG1:%2B15550000002", chat.FetchOptions{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, m := range page.Messages {
		ids = append(ids, m.ID)
	}
	if got := strings.Join(ids, ","); got != "SM_svc_in,SM_svc_out" {
		t.Errorf("messages = %s, want only the service's, oldest first", got)
	}
	for _, c := range b.api.callsTo("/2010-04-01/Accounts/AC123/Messages.json") {
		if q := c.Req.URL.Query(); q.Get("From") == "MG1" || q.Get("To") == "MG1" {
			t.Errorf("queried with the service SID as an address: %v", q)
		}
	}
}

func TestStreamSendsTheWholeReplyOnce(t *testing.T) {
	b := newTestBot(t, Config{PhoneNumber: "+15550000001"})
	th, err := b.chat.Thread("twilio:%2B15550000001:%2B15550000002")
	if err != nil {
		t.Fatal(err)
	}
	chunks := func(yield func(chat.StreamChunk, error) bool) {
		for _, s := range []string{"Your order ", "has ", "shipped."} {
			if !yield(chat.TextChunk(s), nil) {
				return
			}
		}
	}
	if _, err := th.Stream(t.Context(), chunks, chat.StreamOptions{}); err != nil {
		t.Fatal(err)
	}
	sends := b.api.callsTo("/2010-04-01/Accounts/AC123/Messages.json")
	if len(sends) != 1 || sends[0].Form.Get("Body") != "Your order has shipped." {
		t.Errorf("sends %+v, want one with the whole reply", sends)
	}
}

func TestSignedGETWithAConfiguredURL(t *testing.T) {
	b := newTestBot(t, Config{})
	form := smsForm("SM1", "hello")
	signedURL := testWebhookURL + "?" + form.Encode()
	r := httptest.NewRequest(http.MethodGet, "/webhooks/twilio?"+form.Encode(), nil)
	r.Header.Set("X-Twilio-Signature", Signature("auth-token", signedURL, nil))
	w := httptest.NewRecorder()
	b.chat.Webhook("twilio").ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Errorf("status %d, want 200", w.Code)
	}
}

func TestAPIErrors(t *testing.T) {
	b := newTestBot(t, Config{})
	b.api.failStatus = http.StatusTooManyRequests
	_, err := b.adapter.PostMessage(t.Context(), "twilio:%2B15550000001:%2B15550000002", chat.Text("x"))
	var apiErr *APIError
	if !errors.Is(err, chat.ErrRateLimited) || !errors.As(err, &apiErr) || apiErr.Code != 20429 {
		t.Errorf("error = %v", err)
	}
	if _, err := b.adapter.PostMessage(t.Context(), "twilio:%2B1:%2B2", chat.Text("")); !errors.Is(err, errEmptyMessage) {
		t.Errorf("empty message error = %v", err)
	}
	if err := b.adapter.AddReaction(t.Context(), "twilio:%2B1:%2B2", "m", "x"); !errors.Is(err, chat.ErrNotSupported) {
		t.Errorf("AddReaction error = %v", err)
	}
}

const testWebhookURL = "https://bot.example.com/webhooks/twilio"

type testBot struct {
	t       *testing.T
	chat    *chat.Chat
	adapter *Adapter
	api     *fakeTwilio
}

func newTestBot(t *testing.T, cfg Config) *testBot {
	t.Helper()
	api := newFakeTwilio(t)
	cfg.AccountSID = "AC123"
	cfg.AuthToken = "auth-token"
	cfg.WebhookURL = testWebhookURL
	cfg.APIURL = api.srv.URL
	cfg.ContentAPIURL = api.srv.URL
	a := New(cfg)
	a.now = func() time.Time { return time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC) }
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

// mustServe posts a signed webhook form.
func (b *testBot) mustServe(form url.Values) *httptest.ResponseRecorder {
	b.t.Helper()
	r := httptest.NewRequest(http.MethodPost, testWebhookURL, strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set("X-Twilio-Signature", Signature("auth-token", testWebhookURL, form))
	w := httptest.NewRecorder()
	b.chat.Webhook("twilio").ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		b.t.Fatalf("webhook status %d: %s", w.Code, w.Body.String())
	}
	return w
}

// smsForm is an SMS from +15550000002 to +15550000001.
func smsForm(sid, body string) url.Values {
	f := url.Values{
		"AccountSid": {"AC123"}, "MessageSid": {sid}, "SmsStatus": {"received"},
		"From": {"+15550000002"}, "To": {"+15550000001"}, "NumMedia": {"0"},
	}
	if body != "" {
		f.Set("Body", body)
	}
	return f
}

// fakeTwilio is the Twilio REST, Messaging and Content APIs.
type fakeTwilio struct {
	srv         *httptest.Server
	failStatus  int
	failContent bool

	mu    sync.Mutex
	calls []apiCall
	next  int
}

type apiCall struct {
	Path string
	Req  *http.Request
	Form url.Values
	Body []byte
}

func newFakeTwilio(t *testing.T) *fakeTwilio {
	f := &fakeTwilio{}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		body, _ := io.ReadAll(r.Body)
		call := apiCall{Path: r.URL.Path, Req: r, Body: body}
		if strings.HasPrefix(r.Header.Get("Content-Type"), "application/x-www-form-urlencoded") {
			call.Form, _ = url.ParseQuery(string(body))
		}
		f.calls = append(f.calls, call)
		if user, pass, ok := r.BasicAuth(); !ok || user != "AC123" || pass != "auth-token" {
			http.Error(w, `{"code":20003,"message":"Authenticate"}`, http.StatusUnauthorized)
			return
		}
		switch {
		case f.failStatus != 0:
			w.WriteHeader(f.failStatus)
			_, _ = io.WriteString(w, `{"code":20429,"message":"Too Many Requests","more_info":"https://www.twilio.com/docs/errors/20429"}`)
		case r.URL.Path == "/v1/Content" && f.failContent:
			http.Error(w, `{"code":20500,"message":"Internal"}`, http.StatusInternalServerError)
		case r.URL.Path == "/v1/Content" && r.Method == http.MethodGet:
			_, _ = io.WriteString(w, `{"contents":[{"sid":"HX0","friendly_name":"other"}],"meta":{"next_page_url":null}}`)
		case r.URL.Path == "/v1/Content":
			_, _ = io.WriteString(w, `{"sid":"HX1"}`)
		case r.URL.Path == "/v3/Indicators/Typing.json":
			_, _ = io.WriteString(w, `{"success":true}`)
		case strings.HasSuffix(r.URL.Path, "/Media/ME1"):
			_, _ = io.WriteString(w, "JPEG")
		case strings.HasSuffix(r.URL.Path, "/Media.json"):
			_, _ = io.WriteString(w, `{"media_list":[{"uri":"/2010-04-01/Accounts/AC123/Messages/SM_in3/Media/ME1.json","content_type":"image/jpeg"}]}`)
		case r.URL.Path == "/2010-04-01/Accounts/AC123/Messages.json" && r.Method == http.MethodGet && !(r.URL.Query().Has("From") && r.URL.Query().Has("To")):
			// A Messaging Service thread: listed by the customer's address.
			if r.URL.Query().Get("To") == "+15550000002" {
				_, _ = io.WriteString(w, `{"messages":[
					{"sid":"SM_other","direction":"outbound-api","from":"+15550000009","to":"+15550000002","messaging_service_sid":"MGother","date_sent":"Mon, 01 Jan 2024 00:00:04 +0000"},
					{"sid":"SM_svc_out","direction":"outbound-api","from":"+15550000001","to":"+15550000002","messaging_service_sid":"MG1","date_sent":"Mon, 01 Jan 2024 00:00:02 +0000"}]}`)
				return
			}
			_, _ = io.WriteString(w, `{"messages":[
				{"sid":"SM_svc_in","direction":"inbound","from":"+15550000002","to":"+15550000001","messaging_service_sid":"MG1","date_sent":"Mon, 01 Jan 2024 00:00:01 +0000"}]}`)
		case r.URL.Path == "/2010-04-01/Accounts/AC123/Messages.json" && r.Method == http.MethodGet:
			from := r.URL.Query().Get("From")
			if from == "+15550000001" {
				_, _ = io.WriteString(w, `{"messages":[
					{"sid":"SM_out2","direction":"outbound-api","from":"+15550000001","to":"+15550000002","body":"two","date_sent":"Mon, 01 Jan 2024 00:00:02 +0000"},
					{"sid":"SM_out0","direction":"outbound-api","from":"+15550000001","to":"+15550000002","body":"zero","date_sent":"Mon, 01 Jan 2024 00:00:00 +0000"}]}`)
				return
			}
			_, _ = io.WriteString(w, `{"messages":[
				{"sid":"SM_in3","direction":"inbound","from":"+15550000002","to":"+15550000001","body":"three","num_media":"1","date_sent":"Mon, 01 Jan 2024 00:00:03 +0000"},
				{"sid":"SM_in1","direction":"inbound","from":"+15550000002","to":"+15550000001","body":"one","date_created":"Mon, 01 Jan 2024 00:00:01 +0000"}]}`)
		case r.URL.Path == "/2010-04-01/Accounts/AC123/Messages.json":
			f.next++
			_ = json.NewEncoder(w).Encode(map[string]any{"sid": "SM_sent", "direction": "outbound-api", "from": call.Form.Get("From"), "to": call.Form.Get("To")})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeTwilio) callsTo(path string) []apiCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []apiCall
	for _, c := range f.calls {
		if c.Path == path {
			out = append(out, c)
		}
	}
	return out
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}
