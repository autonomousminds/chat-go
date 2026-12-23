package twilio

import (
	"cmp"
	"context"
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
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/card"
	"github.com/autonomousminds/chat-go/internal/cutcall"
	"github.com/autonomousminds/chat-go/internal/oneshot"
	"github.com/autonomousminds/chat-go/internal/utf16"
	"github.com/autonomousminds/chat-go/markdown"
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

func TestOpenDMStaysOnOneChannel(t *testing.T) {
	const sms, whatsApp, rcs = "+15550000002", "whatsapp:+15550000002", "rcs:+15550000002"
	tests := []struct {
		cfg  Config
		user string
		want ThreadID
	}{
		{Config{PhoneNumber: "+15550000001"}, whatsApp, ThreadID{"whatsapp:+15550000001", whatsApp}},
		{Config{PhoneNumber: "whatsapp:+15550000001"}, sms, ThreadID{"whatsapp:+15550000001", whatsApp}},
		{Config{PhoneNumber: "whatsapp:+15550000001"}, whatsApp, ThreadID{"whatsapp:+15550000001", whatsApp}},
		{Config{MessagingServiceSID: "MG1"}, whatsApp, ThreadID{"MG1", whatsApp}},
		{Config{PhoneNumber: "+15550000001", MessagingServiceSID: "MG1", RCSSenderID: "agent"}, rcs, ThreadID{"MG1", rcs}},
		{Config{PhoneNumber: "+15550000001", RCSSenderID: "agent"}, rcs, ThreadID{"rcs:agent", rcs}},
	}
	for _, tt := range tests {
		got, err := New(tt.cfg).OpenDM(t.Context(), tt.user)
		if err != nil || got != tt.want.String() {
			t.Errorf("OpenDM(%q) with %+v = %q, %v; want %q", tt.user, tt.cfg, got, err, tt.want)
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
	if got.ThreadID != "twilio:%2B15550000001:%2B15550000002" || got.Text != "**bold** and _soft_" || got.Author.UserID != "+15550000002" {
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
	form.Set("Label", "Office")
	form.Set("Address", "1 Main St")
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
	if loc.FetchMetadata["label"] != "Office" || loc.FetchMetadata["address"] != "1 Main St" {
		t.Errorf("location is described by %v", loc.FetchMetadata)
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

	n := 0
	tap := func(payload, text, body string) {
		n++
		form := smsForm("SM"+strconv.Itoa(n), body)
		form.Set("SmsStatus", "received")
		form.Set("ButtonPayload", payload)
		form.Set("ButtonText", text)
		b.mustServe(form)
	}
	tap(`chat:{"a":"approve","v":"v2"}`, "Approve", "Approve") // ours: an action, even with a body
	tap(`chat:{"a":"retry"}`, "Retry", "")                     // ours, no value: the button text
	tap("LEGACY", "Yes", "")                                   // foreign, no body: an action
	tap("LEGACY", "Yes", "Yes")                                // foreign with a body: a message
	n = 0
	tap(`chat:{"a":"approve","v":"v2"}`, "Approve", "Approve") // Twilio sending the first again
	if len(got) != 3 || messages != 1 {
		t.Fatalf("%d actions and %d messages: %+v", len(got), messages, got)
	}
	if got[0].ActionID != "approve" || got[0].Value != "v2" || got[1].Value != "Retry" || got[2].ActionID != "LEGACY" {
		t.Errorf("actions = %+v", got)
	}
}

func TestWhatsAppUsesItsOwnMarkup(t *testing.T) {
	b := newTestBot(t, Config{})
	var got *chat.Message
	b.chat.OnDirectMessage(func(ctx context.Context, th *chat.Thread, m *chat.Message) error {
		got = m
		_, err := th.Post(ctx, chat.Markdown("**Total** is ~~5~~ *6*\n\n# Next"))
		return err
	})
	form := smsForm("SM1", "a *bold* move")
	form.Set("From", "whatsapp:+15550000002")
	form.Set("To", "whatsapp:+15550000001")
	form.Set("ProfileName", "Ada")
	b.mustServe(form)
	if got == nil {
		t.Fatal("handler did not run")
	}
	if md := markdown.String(got.Formatted); md != "a **bold** move\n" || got.Text != "a bold move" {
		t.Errorf("text %q, formatted %q", got.Text, md)
	}
	if got.Author.FullName != "Ada" || got.Author.UserID != "whatsapp:+15550000002" {
		t.Errorf("author = %+v", got.Author)
	}
	if body := b.api.sends()[0].Get("Body"); body != "*Total* is ~5~ _6_\n\n*Next*" {
		t.Errorf("sent %q", body)
	}
}

func TestPlainTextIsKept(t *testing.T) {
	b := newTestBot(t, Config{})
	var got string
	b.chat.OnDirectMessage(func(_ context.Context, _ *chat.Thread, m *chat.Message) error {
		got = m.Text
		return nil
	})
	const body = "2*3*4 = 24\n#1 my_file_name"
	b.mustServe(smsForm("SM1", body))
	if got != body {
		t.Errorf("text = %q, want %q", got, body)
	}
}

func TestMediaIsSpreadOverMessages(t *testing.T) {
	att := func(urls ...string) (out []chat.Attachment) {
		for _, u := range urls {
			out = append(out, chat.Attachment{URL: "https://example.com/" + u})
		}
		return out
	}
	many := make([]string, 12)
	for i := range many {
		many[i] = "a.png"
	}
	const sms, wa = "twilio:%2B1:%2B2", "twilio:whatsapp%3A%2B1:whatsapp%3A%2B2"
	tests := []struct {
		name, thread, text string
		atts               []chat.Attachment
		want               []string // "body|number of media" of each message
	}{
		{"SMS puts ten in a message", sms, "hi", att(many...), []string{"hi|10", "|2"}},
		{"WhatsApp image with a caption", wa, "hi", att("a.PNG?sig=1"), []string{"hi|1"}},
		{"WhatsApp images", wa, "hi", att("a.png", "b.png"), []string{"hi|1", "|1"}},
		{"WhatsApp ignores the text of a document", wa, "hi", att("a.pdf"), []string{"hi|0", "|1"}},
		{"WhatsApp caption too long", wa, strings.Repeat("x", 1025), att("a.png"), []string{strings.Repeat("x", 1025) + "|0", "|1"}},
		{"blank text", wa, " \n", att("a.png"), []string{"|1"}},
	}
	for _, tt := range tests {
		b := newTestBot(t, Config{})
		if _, err := b.adapter.PostMessage(t.Context(), tt.thread, chat.PostableMessage{Body: chat.TextBody(tt.text), Attachments: tt.atts}); err != nil {
			t.Errorf("%s: %v", tt.name, err)
		}
		var got []string
		for _, f := range b.api.sends() {
			got = append(got, fmt.Sprintf("%s|%d", f.Get("Body"), len(f["MediaUrl"])))
		}
		if !slices.Equal(got, tt.want) {
			t.Errorf("%s: sent %q, want %q", tt.name, got, tt.want)
		}
	}
}

func TestCaptionedImages(t *testing.T) {
	for _, tt := range []struct {
		att  chat.Attachment
		want bool
	}{
		{chat.Attachment{URL: "https://x.dev/a.PNG?sig=1"}, true},
		{chat.Attachment{Type: chat.AttachmentImage, URL: "https://x.dev/chart"}, true},
		{chat.Attachment{MIMEType: "image/jpeg", URL: "https://x.dev/1"}, true},
		{chat.Attachment{Type: chat.AttachmentImage, MIMEType: "image/webp", URL: "https://x.dev/1"}, false},
		{chat.Attachment{Type: chat.AttachmentImage, URL: "https://x.dev/a.webp"}, false},
		{chat.Attachment{Type: chat.AttachmentFile, URL: "https://x.dev/a.png"}, false},
	} {
		if got := isImage(tt.att); got != tt.want {
			t.Errorf("isImage(%+v) = %v", tt.att, got)
		}
	}
}

func TestIntroOfAFailedRichCardIsReported(t *testing.T) {
	b := newTestBot(t, Config{})
	b.api.failSend, b.api.failCode = 2, 30001
	c := &card.Card{Children: []card.Child{card.Text{Content: strings.Repeat("a", 1100)}, card.Actions{card.Button{ID: "a", Label: "A"}}}}
	sent, err := b.adapter.PostMessage(t.Context(), "twilio:MG1:%2B15550000002", chat.CardMessage(c))
	if err == nil || sent == nil || sent.ID != "SM_sent" {
		t.Fatalf("sent %+v, error %v, want the text that arrived and the error", sent, err)
	}
}

func TestFailureHalfwayReturnsWhatWasSent(t *testing.T) {
	b := newTestBot(t, Config{})
	b.api.failSend = 2
	sent, err := b.adapter.PostMessage(t.Context(), "twilio:%2B1:%2B2", chat.Text(strings.Repeat("word ", 500)))
	var apiErr *APIError
	if !errors.As(err, &apiErr) || !strings.Contains(err.Error(), "message 2 of 2") {
		t.Errorf("error = %v", err)
	}
	if sent == nil || sent.ID != "SM_sent" || sent.Delivered == nil || *sent.Delivered != strings.TrimSpace(strings.Repeat("word ", 320)) {
		t.Errorf("sent = %+v, want the first message", sent)
	}
	b.api.next, b.api.failSend = 0, 2
	sent, err = b.adapter.PostMessage(t.Context(), "twilio:whatsapp%3A%2B1:whatsapp%3A%2B2",
		chat.PostableMessage{Body: chat.TextBody("# *bold* 2*3"), Attachments: []chat.Attachment{{URL: "https://x.dev/a.pdf"}}})
	if err == nil || sent == nil || markdown.FromMarkdownToPlainText(*sent.Delivered) != "# bold 2*3" {
		t.Errorf("WhatsApp: sent %+v, error %v", sent, err)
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
		Body:        chat.TextBody(first + "\n" + second),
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
	if got := sends[2].Form.Get("Body"); got != "Deploy?\nShip v2\nDocs: https://example.com" {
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

func TestRichCardKeepsMediaAndEmoji(t *testing.T) {
	b := newTestBot(t, Config{})
	m := chat.CardMessage(&card.Card{Children: []card.Child{
		card.Text{Content: "Pick {{emoji:wave}}"},
		card.Actions{card.Button{ID: "a", Label: "A"}},
		card.Actions{card.Button{ID: "b", Label: "B {{emoji:wave}}"}},
	}})
	m.Attachments = []chat.Attachment{{URL: "https://example.com/a.png"}}
	if _, err := b.adapter.PostMessage(t.Context(), "twilio:MG1:%2B15550000002", m); err != nil {
		t.Fatal(err)
	}
	sends := b.api.sends()
	if len(sends) != 2 || sends[0].Get("MediaUrl") == "" || sends[1].Get("ContentSid") != "HX1" {
		t.Errorf("sends = %v, want the media and then the card", sends)
	}
	created := b.api.callsTo("/v1/Content")
	if got := string(created[len(created)-1].Body); strings.Contains(got, "{{emoji") || !strings.Contains(got, `"B 👋"`) {
		t.Errorf("template = %s", got)
	}
	m.Files = []chat.FileUpload{{Filename: "a.txt", Data: []byte("x")}}
	if _, err := b.adapter.PostMessage(t.Context(), "twilio:MG1:%2B15550000002", m); !errors.Is(err, chat.ErrNotSupported) {
		t.Errorf("a card with a file: error = %v", err)
	}
}

// A template that another process made is looked up once.
func TestFoundTemplateIsRemembered(t *testing.T) {
	c := &Content{Language: "en", Types: map[string]any{"twilio/text": textContent{Body: "x"}}}
	hash, err := contentHash(c)
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	a := New(Config{AccountSID: "AC123", AuthToken: "auth-token"})
	a.http = &http.Client{Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
		calls++
		body := `{"contents":[{"sid":"HX7","friendly_name":"chat_sdk_` + primaryType(c) + `_` + hash[:16] + `"}],"meta":{}}`
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	for range 2 {
		if sid, err := a.contentSID(t.Context(), c); err != nil || sid != "HX7" || calls != 1 {
			t.Errorf("contentSID = %q, %v after %d calls", sid, err, calls)
		}
	}
}

func TestDeletedTemplateIsMadeAgain(t *testing.T) {
	b := newTestBot(t, Config{})
	m := chat.CardMessage(&card.Card{Children: []card.Child{card.Text{Content: "Pick"}, card.Actions{card.Button{ID: "a", Label: "A"}}}})
	post := func() {
		t.Helper()
		if _, err := b.adapter.PostMessage(t.Context(), "twilio:MG1:%2B15550000002", m); err != nil {
			t.Fatal(err)
		}
	}
	post()
	b.api.failSend, b.api.failCode = 2, codeInvalidContentSID
	post()
	if n := len(b.api.callsTo("/v1/Content")); n != 4 {
		t.Errorf("%d Content API calls, want a lookup and a creation, twice", n)
	}
	if n := len(b.api.sends()); n != 3 {
		t.Errorf("%d sends, want 3", n)
	}
}

func TestCardsLoseNothing(t *testing.T) {
	image := card.Image{URL: "https://x.dev/b.png", Alt: "Chart"}
	var manyLinks card.Actions
	for i := range 12 {
		manyLinks = append(manyLinks, card.LinkButton{Label: fmt.Sprint("L", i), URL: fmt.Sprint("https://x.dev/", i)})
	}
	docs := card.Actions{card.LinkButton{Label: "Docs", URL: "https://x.dev"}}
	tests := []struct {
		name, kind string
		card       *card.Card
		want       string // body of the template
	}{
		{"title, image and text of a link card", "twilio/call-to-action",
			&card.Card{Title: "Order", ImageURL: "https://x.dev/a.png", Children: []card.Child{card.Text{Content: "Shipped"}, image, docs}},
			"Order\nhttps://x.dev/a.png\nShipped\nChart: https://x.dev/b.png"},
		{"links there is no room for", "twilio/card",
			&card.Card{Title: "Pick", Children: []card.Child{card.Section{image}, card.Actions{card.Button{ID: "a", Label: "A"}}, manyLinks}},
			"Chart: https://x.dev/b.png\nL10: https://x.dev/10\nL11: https://x.dev/11"},
	}
	for _, tt := range tests {
		data, err := json.Marshal(RenderRichCard(tt.card).Types[tt.kind])
		if err != nil {
			t.Fatal(err)
		}
		var got struct{ Body string }
		if err := json.Unmarshal(data, &got); err != nil {
			t.Fatal(err)
		}
		if got.Body != tt.want {
			t.Errorf("%s: body = %q, want %q", tt.name, got.Body, tt.want)
		}
	}
	if got, want := CardText(tests[0].card), "Order\nhttps://x.dev/a.png\nShipped\nChart: https://x.dev/b.png\nDocs: https://x.dev"; got != want {
		t.Errorf("CardText = %q, want %q", got, want)
	}
}

func TestSMSHasNoBackslashes(t *testing.T) {
	b := newTestBot(t, Config{})
	text := "Status: 2 * 3 [draft] <ok>\n\n--\n\n1\\. not a list"
	if _, err := b.adapter.PostMessage(t.Context(), "twilio:%2B1:%2B2", chat.Markdown(text)); err != nil {
		t.Fatal(err)
	}
	got := b.api.callsTo("/2010-04-01/Accounts/AC123/Messages.json")[0].Form.Get("Body")
	if want := "Status: 2 * 3 [draft] <ok>\n\n--\n\n1. not a list"; got != want {
		t.Errorf("body = %q, want %q", got, want)
	}
}

func TestSMSShowsNoMarkup(t *testing.T) {
	for md, want := range map[string]string{
		"see https://x.dev/a_b?c=1&d=2 now":       "see https://x.dev/a_b?c=1&d=2 now",
		"[a](<https://x.dev/a b)c>)":              "[a](https://x.dev/a%20b%29c)",
		"[a](https://x.dev/Go_(game))":            "[a](https://x.dev/Go_(game))",
		"mail <a@x.dev>":                          "mail a@x.dev",
		"one  \ntwo\\\nthree":                     "one\ntwo\nthree",
		"[**the** docs](https://x.dev \"title\")": "[**the** docs](https://x.dev)",
	} {
		if got := RenderMarkdown(markdown.Parse(md)); got != want {
			t.Errorf("%q is sent as %q, want %q", md, got, want)
		}
	}
}

func TestRichCardsShowNoMarkers(t *testing.T) {
	c := &card.Card{Subtitle: "*Today*", Children: []card.Child{card.Text{Content: "**Total:** 2 * 3"}, card.Actions{card.Button{ID: "a", Label: "A"}}}}
	got := RenderRichCard(c).Types["twilio/quick-reply"].(quickReplyContent).Body
	if want := "Today\nTotal: 2 * 3"; got != want {
		t.Errorf("body = %q, want %q", got, want)
	}
}

func TestCardsKeepTheStarsOfAddresses(t *testing.T) {
	c := &card.Card{ImageURL: "https://x.dev/*a*.png", Children: []card.Child{
		card.Link{Label: "Search", URL: "https://x.dev/s?q=*blue*&sort=new"}, card.Text{Content: "**see https://x.dev/a** now"},
		card.Actions{card.Button{ID: "a", Label: "A"}},
	}}
	want := "Search (https://x.dev/s?q=*blue*&sort=new)\nsee https://x.dev/a now"
	if got := RenderRichCard(c).Types["twilio/card"].(cardContent).Body; got != want {
		t.Errorf("body = %q, want %q", got, want)
	}
	if got := CardText(c); got != "https://x.dev/*a*.png\n"+want {
		t.Errorf("CardText = %q", got)
	}
}

func TestTablesAreDrawnAroundTheirEmoji(t *testing.T) {
	want := "```\nA | B\n--|--\n👍 | 1\n```"
	table := card.Table{Headers: []string{"A", "B"}, Rows: [][]string{{"{{emoji:thumbs_up}}", "1"}}}
	for _, m := range []chat.PostableMessage{
		chat.Markdown("| A | B |\n|---|---|\n| {{emoji:thumbs_up}} | 1 |"),
		chat.FromAST(markdown.Parse("| A | B |\n|---|---|\n| {{emoji:thumbs_up}} | 1 |")),
		chat.CardMessage(&card.Card{Children: []card.Child{card.Text{Content: "```"}, table, card.Text{Content: "```"}}}),
	} {
		if got := New(Config{}).renderText(ThreadID{Sender: "+1", Recipient: "+2"}, m); got != want {
			t.Errorf("table = %q, want %q", got, want)
		}
	}
}

func TestCardText(t *testing.T) {
	tests := []struct{ in, want string }{
		{"**Bold** and *soft*, ***both***", "Bold and soft, both"},
		{"2*3*4 and 5 * 3", "2*3*4 and 5 * 3"},
		{"* one\n* two", "* one\n* two"},
		{"*open\nline*", "*open\nline*"},
		{"(**a**)", "(a)"},
	}
	for _, tt := range tests {
		if got := CardText(&card.Card{Children: []card.Child{card.Text{Content: tt.in}}}); got != tt.want {
			t.Errorf("CardText of %q = %q, want %q", tt.in, got, tt.want)
		}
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
	if got := typing(wa, chat.TypingOptions{MessageID: "twilio:123"}); got != nil {
		t.Errorf("typed on a synthetic message ID: %v", got)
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

	b.api.refuseTyping = true
	var api *APIError
	if err := b.adapter.StartTyping(t.Context(), wa, chat.TypingOptions{MessageID: "SM9"}); !errors.As(err, &api) {
		t.Errorf("an indicator that Twilio did not show: %v, want an APIError", err)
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

func TestFetchMessagesAfterADeletedMessage(t *testing.T) {
	b := newTestBot(t, Config{})
	for _, dir := range []chat.FetchDirection{chat.Backward, chat.Forward} {
		opts := chat.FetchOptions{Cursor: "SM_gone", Direction: dir}
		if page, err := b.adapter.FetchMessages(t.Context(), "twilio:%2B15550000001:%2B15550000002", opts); err == nil {
			t.Errorf("direction %v: page %+v, want an error", dir, page)
		}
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

func TestStoppedStreamSendsWhatArrived(t *testing.T) {
	b := newTestBot(t, Config{PhoneNumber: "+15550000001"})
	th, err := b.chat.Thread("twilio:%2B15550000001:%2B15550000002")
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(t.Context())
	sent, err := th.Stream(ctx, func(yield func(chat.StreamChunk, error) bool) {
		_ = yield(chat.TextChunk("Your order"), nil)
		stop()
		yield(chat.TextChunk(" has shipped."), nil)
	}, chat.StreamOptions{})
	if !errors.Is(err, context.Canceled) || sent == nil || sent.Text != "Your order" {
		t.Errorf("sent %+v, error %v, want the text that arrived and the cancellation", sent, err)
	}
	sends := b.api.callsTo("/2010-04-01/Accounts/AC123/Messages.json")
	if len(sends) != 1 || sends[0].Form.Get("Body") != "Your order" {
		t.Errorf("sends %+v, want one with the text that arrived", sends)
	}
}

// Stop can come while the first message of a complete reply is on its way.
func TestStreamStoppedWhileItIsSentArrivesWhole(t *testing.T) {
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	cut := &cutcall.Transport{Match: func(r *http.Request) bool { return r.Method == http.MethodPost }, Cut: stop}
	b := newTestBot(t, Config{PhoneNumber: "+15550000001", HTTPClient: cut.Client()})
	const threadID = "twilio:%2B15550000001:%2B15550000002"
	th, err := b.chat.Thread(threadID)
	if err != nil {
		t.Fatal(err)
	}
	reply := strings.Repeat("word ", MaxTextLength/4)
	sent, err := th.Stream(ctx, func(yield func(chat.StreamChunk, error) bool) { yield(chat.TextChunk(reply), nil) }, chat.StreamOptions{})
	if err != nil || sent == nil {
		t.Errorf("sent %+v, error %v, want the reply", sent, err)
	}
	if sends := b.api.sends(); len(sends) != 2 {
		t.Errorf("%d of 2 messages were sent", len(sends))
	}
	host, err := b.adapter.hostOf()
	if err != nil {
		t.Fatal(err)
	}
	history, err := chat.ThreadHistory(t.Context(), host.State(), threadID, 0)
	if err != nil || len(history) != 1 || history[0].Text != strings.TrimSpace(reply) {
		t.Errorf("the history has %+v, error %v, want the reply", history, err)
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

func TestSignedURLMayHaveAPort(t *testing.T) {
	tests := []struct{ configured, signed string }{
		{"https://bot.example.com/hook?a=1", "https://bot.example.com:443/hook?a=1"},
		{"https://bot.example.com:8443/hook", "https://bot.example.com/hook"},
		{"http://[::1]/hook", "http://[::1]:80/hook"},
		{"https://bot.example.com", "https://bot.example.com:443"},
	}
	for _, tt := range tests {
		if got := togglePort(tt.configured); got != tt.signed {
			t.Errorf("togglePort(%q) = %q, want %q", tt.configured, got, tt.signed)
		}
	}
	b := newTestBot(t, Config{})
	form := smsForm("SM1", "hello")
	r := httptest.NewRequest(http.MethodPost, testWebhookURL, strings.NewReader(form.Encode()))
	r.Header.Set("X-Twilio-Signature", Signature("auth-token", "https://bot.example.com:443/webhooks/twilio", form))
	w := httptest.NewRecorder()
	b.chat.Webhook("twilio").ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Errorf("status %d, want 200", w.Code)
	}
}

func TestTogglePortKeepsCredentials(t *testing.T) {
	for u, want := range map[string]string{
		"https://user:pass@bot.example/hook":     "https://user:pass@bot.example:443/hook",
		"https://user:pass@bot.example:443/hook": "https://user:pass@bot.example/hook",
		"https://bot.example/hook?to=a@b:c":      "https://bot.example:443/hook?to=a@b:c",
	} {
		if got := togglePort(u); got != want {
			t.Errorf("togglePort(%q) = %q, want %q", u, got, want)
		}
	}
}

func TestWebhookURLBehindProxies(t *testing.T) {
	r := httptest.NewRequest(http.MethodPost, "/hook", nil)
	r.Host = "bot.example.com"
	r.Header.Set("X-Forwarded-Proto", "https, http")
	if got := New(Config{}).webhookURL(r); got != "https://bot.example.com/hook" {
		t.Errorf("webhookURL = %q", got)
	}
}

func TestRateLimitedSendIsRepeated(t *testing.T) {
	t.Parallel()
	b := newTestBot(t, Config{})
	b.api.failSend, b.api.failSendStatus = 1, http.StatusTooManyRequests
	sent, err := b.adapter.PostMessage(t.Context(), "twilio:%2B15550000001:%2B15550000002", chat.Text("x"))
	if err != nil || sent.ID != "SM_sent" || len(b.api.sends()) != 2 {
		t.Errorf("sent %+v in %d tries, error %v", sent, len(b.api.sends()), err)
	}
}

func TestAPIErrors(t *testing.T) {
	b := newTestBot(t, Config{})
	b.api.failStatus = http.StatusTooManyRequests
	_, err := b.adapter.PostMessage(oneshot.Context(t.Context()), "twilio:%2B15550000001:%2B15550000002", chat.Text("x"))
	var apiErr *APIError
	if !errors.Is(err, chat.ErrRateLimited) || !errors.As(err, &apiErr) || apiErr.Code != 20429 {
		t.Errorf("error = %v", err)
	}
	if _, err := b.adapter.PostMessage(t.Context(), "twilio:%2B1:%2B2", chat.Text("")); !errors.Is(err, errEmptyMessage) {
		t.Errorf("empty message error = %v", err)
	}
}

const testWebhookURL = "https://bot.example.com/webhooks/twilio"

func TestFetchedPartsOfOneReplyKeepTheirOrder(t *testing.T) {
	b := newTestBot(t, Config{})
	// Twilio lists the newest first, with times in whole seconds.
	b.api.outbound = `{"messages":[
		{"sid":"SM_part2","direction":"outbound-api","body":"two","date_sent":"Mon, 01 Jan 2024 00:00:05 +0000"},
		{"sid":"SM_part1","direction":"outbound-api","body":"one","date_sent":"Mon, 01 Jan 2024 00:00:05 +0000"}]}`
	b.api.inbound = `{"messages":[
		{"sid":"SM_question","direction":"inbound","body":"?","date_sent":"Mon, 01 Jan 2024 00:00:05 +0000"},
		{"sid":"SM_hello","direction":"inbound","body":"hi","date_sent":"Mon, 01 Jan 2024 00:00:05 +0000"}]}`
	for limit, want := range map[int]string{10: "SM_hello,SM_question,SM_part1,SM_part2", 1: "SM_part2"} {
		page, err := b.adapter.FetchMessages(t.Context(), "twilio:%2B15550000001:%2B15550000002", chat.FetchOptions{Limit: limit})
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, m := range page.Messages {
			ids = append(ids, m.ID)
		}
		if got := strings.Join(ids, ","); got != want {
			t.Errorf("limit %d: messages = %s, want %s", limit, got, want)
		}
	}
}

func TestFetchedMessageWithoutASendDateIsPlacedByItsCreation(t *testing.T) {
	b := newTestBot(t, Config{})
	b.api.outbound = `{"messages":[
		{"sid":"SM_3","direction":"outbound-api","body":"three","date_sent":"Mon, 01 Jan 2024 00:03:00 +0000"},
		{"sid":"SM_1","direction":"outbound-api","body":"one","date_sent":"Mon, 01 Jan 2024 00:01:00 +0000"},
		{"sid":"SM_2","direction":"outbound-api","body":"two","date_created":"Mon, 01 Jan 2024 00:02:00 +0000"}]}`
	b.api.inbound = `{"messages":[]}`
	page, err := b.adapter.FetchMessages(t.Context(), "twilio:%2B15550000001:%2B15550000002", chat.FetchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, m := range page.Messages {
		ids = append(ids, m.ID)
	}
	if got := strings.Join(ids, ","); got != "SM_1,SM_2,SM_3" {
		t.Errorf("messages = %s", got)
	}
}

func TestCardToWhatsAppThroughAMessagingServiceIsText(t *testing.T) {
	b := newTestBot(t, Config{MessagingServiceSID: "MG1"})
	th, err := b.adapter.OpenDM(t.Context(), "whatsapp:+15550000002")
	if err != nil {
		t.Fatal(err)
	}
	c := &card.Card{Title: "Deploy?", Children: []card.Child{card.Text{Content: "Ship v2"}, card.Actions{card.Button{ID: "a", Label: "A"}}}}
	if _, err := b.adapter.PostMessage(t.Context(), th, chat.CardMessage(c)); err != nil {
		t.Fatal(err)
	}
	if sends := b.api.sends(); len(sends) != 1 || sends[0].Get("Body") != "Deploy?\nShip v2" {
		t.Errorf("sends = %v, want the card as text: WhatsApp does not show the body of an RCS card", sends)
	}
}

func TestRichCardsFitTwilioLimits(t *testing.T) {
	long := strings.TrimSpace(strings.Repeat("word ", 330))
	var many card.Actions
	for i := range 12 {
		many = append(many, card.Button{ID: strconv.Itoa(i), Label: "A label of 25 characters!"})
	}
	link := card.LinkButton{Label: "Docs", URL: "https://x.dev"}
	signed := card.LinkButton{Label: "File", URL: "https://x.dev/" + strings.Repeat("s", 1100)}
	tests := []struct {
		name  string
		card  *card.Card
		intro string // the text before the card, or "" when the card is alone
	}{
		{"many buttons", &card.Card{Children: []card.Child{card.Text{Content: "Pick"}, many}}, ""},
		{"long quick reply", &card.Card{Children: []card.Child{card.Text{Content: long[:1100]}, many[:2]}}, long[:1100]},
		{"long card", &card.Card{Title: "T", Children: []card.Child{card.Text{Content: long[:1605]}, many[:2]}}, long[:1605]},
		{"long call to action", &card.Card{Title: "T", Children: []card.Child{card.Text{Content: long[:1100]}, card.Actions{link}}}, long[:1100]},
		{"long third link", &card.Card{Children: []card.Child{card.Actions{link, link, signed}}}, "File: " + signed.URL},
		{"long fallback", &card.Card{Title: "T", Children: []card.Child{card.Text{Content: long[:1590]}, card.Actions{many[0], link}}}, long[:1590]},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := newTestBot(t, Config{})
			if _, err := b.adapter.PostMessage(t.Context(), "twilio:MG1:%2B15550000002", chat.CardMessage(tt.card)); err != nil {
				t.Fatal(err)
			}
			sends := b.api.sends()
			var intro []string
			for _, s := range sends[:len(sends)-1] {
				intro = append(intro, s.Get("Body"))
			}
			if got := strings.Join(intro, " "); got != tt.intro || sends[len(sends)-1].Get("ContentSid") == "" {
				t.Errorf("sent %d messages, the text %q, want %q before the rich card", len(sends), got, tt.intro)
			}
		})
	}
}

func TestDisabledButtonsCannotBePressed(t *testing.T) {
	c := &card.Card{Title: "T", Children: []card.Child{card.Actions{card.Button{ID: "off", Label: "Off", Disabled: true}, card.Button{ID: "on", Label: "On"}}}}
	acts := RenderRichCard(c).Types["twilio/card"].(cardContent).Actions
	if len(acts) != 1 || acts[0].Title != "On" {
		t.Errorf("actions = %+v", acts)
	}
}

func TestElevenRepliesSurviveALongCard(t *testing.T) {
	var row card.Actions
	for i := range 11 {
		row = append(row, card.Button{ID: strconv.Itoa(i), Label: "B"})
	}
	row = append(row, card.LinkButton{Label: "File", URL: "https://x.dev/" + strings.Repeat("s", 450)})
	content, intro := richCard(&card.Card{Children: []card.Child{card.Text{Content: strings.Repeat("a", 1200)}, row}})
	rc, ok := content.Types["twilio/card"].(cardContent)
	if !ok || len(rc.Actions) != 11 || !strings.Contains(intro, "File: https://x.dev/") {
		t.Errorf("content %+v, intro %q, want 11 replies and the link in the intro", content, intro)
	}
}

func TestCardWithTooLongButtonsIsText(t *testing.T) {
	b := newTestBot(t, Config{})
	long := card.LinkButton{Label: "File", URL: "https://x.dev/" + strings.Repeat("s", 900)}
	c := &card.Card{Children: []card.Child{card.Actions{long, long}}}
	if _, err := b.adapter.PostMessage(t.Context(), "twilio:MG1:%2B15550000002", chat.CardMessage(c)); err != nil {
		t.Fatal(err)
	}
	sends := b.api.sends()
	if len(sends) != 2 || sends[0].Get("ContentSid")+sends[1].Get("ContentSid") != "" {
		t.Errorf("sent %v, want both links as text", sends)
	}
}

func TestRateLimitedTemplateLookupIsRepeated(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := New(Config{AccountSID: "AC1", AuthToken: "t"})
		calls := 0
		a.http = &http.Client{Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
			calls++
			status, body := http.StatusOK, `{"contents":[],"sid":"HX1"}`
			if calls%2 == 1 { // each call is refused once
				status, body = http.StatusTooManyRequests, `{"code":20429}`
			}
			if r.Method == http.MethodPost && r.Body != nil {
				if data, _ := io.ReadAll(r.Body); len(data) == 0 {
					t.Error("the template was sent without a body")
				}
			}
			return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
		})}
		sid, err := a.contentSID(t.Context(), &Content{Language: "en", Types: map[string]any{"twilio/text": textContent{Body: "x"}}})
		if err != nil || sid != "HX1" || calls != 4 {
			t.Errorf("contentSID = %q, %v after %d calls", sid, err, calls)
		}
	})
}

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
	srv            *httptest.Server
	failStatus     int
	failContent    bool
	refuseTyping   bool // answers success=false
	failSend       int  // the number of the send that fails, from 1
	failCode       int  // its error code
	failSendStatus int  // its HTTP status, 400 when zero

	inbound, outbound string // replace the listed messages when set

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
			if msg := contentProblem(body); msg != "" {
				http.Error(w, fmt.Sprintf(`{"code":20001,"message":%q}`, msg), http.StatusBadRequest)
				return
			}
			_, _ = io.WriteString(w, `{"sid":"HX1"}`)
		case r.URL.Path == "/v3/Indicators/Typing.json":
			_, _ = fmt.Fprintf(w, `{"success":%t}`, !f.refuseTyping)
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
			if list := map[bool]string{true: f.outbound, false: f.inbound}[from == "+15550000001"]; list != "" {
				_, _ = io.WriteString(w, list)
				return
			}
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
			if msg := messageProblem(call.Form); msg != "" {
				http.Error(w, fmt.Sprintf(`{"code":21617,"message":%q}`, msg), http.StatusBadRequest)
				return
			}
			f.next++
			if f.next == f.failSend {
				http.Error(w, fmt.Sprintf(`{"code":%d,"message":"refused"}`, f.failCode), cmp.Or(f.failSendStatus, http.StatusBadRequest))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"sid": "SM_sent", "direction": "outbound-api", "from": call.Form.Get("From"), "to": call.Form.Get("To")})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

// messageProblem returns why Twilio would refuse a message, or "".
func messageProblem(form url.Values) string {
	content := form.Get("ContentSid") != ""
	switch {
	case utf16.Len(form.Get("Body")) > 1600:
		return "the message body exceeds the 1600 character limit"
	case !content && form.Get("Body") == "" && !form.Has("MediaUrl"):
		return "a text message body or media urls must be specified"
	case content && (form.Has("Body") || form.Has("MediaUrl")):
		return "ContentSid cannot go with Body or MediaUrl"
	case len(form["MediaUrl"]) > 10:
		return "the number of media files exceeds the allowed limit"
	case form.Has("From") == form.Has("MessagingServiceSid"):
		return "one of From and MessagingServiceSid is required"
	case form.Has("From") && IsWhatsAppAddress(form.Get("From")) != IsWhatsAppAddress(form.Get("To")):
		return "From and To must be of the same channel"
	}
	return ""
}

// contentProblem returns which of the documented limits a template breaks,
// or "".
//
// See https://www.twilio.com/docs/content/twilio-quick-reply and
// https://www.twilio.com/docs/content/twiliocard
func contentProblem(data []byte) string {
	var c struct {
		Types map[string]struct {
			Title, Body string
			Actions     []contentAction
		}
	}
	if err := json.Unmarshal(data, &c); err != nil {
		return err.Error()
	}
	for kind, v := range c.Types {
		limits := map[string]struct{ body, actions int }{
			"twilio/text": {1600, 0}, "twilio/card": {1600, 11}, "twilio/quick-reply": {1024, 10}, "twilio/call-to-action": {1024, 2},
		}[kind]
		if v.Body == "" || utf16.Len(v.Body) > limits.body || len(v.Actions) > limits.actions || utf16.Len(v.Title) > 200 {
			return kind + " is over a limit or has no body"
		}
		for _, a := range v.Actions {
			if n := utf16.Len(a.Title); n == 0 || n > 25 || a.Type == "quick_reply" && (n > 20 || len(a.ID) > 200) {
				return "bad action " + a.Title
			}
		}
	}
	return ""
}

// sends returns the forms of the messages sent.
func (f *fakeTwilio) sends() []url.Values {
	var out []url.Values
	for _, c := range f.callsTo("/2010-04-01/Accounts/AC123/Messages.json") {
		if c.Req.Method == http.MethodPost {
			out = append(out, c.Form)
		}
	}
	return out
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

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
