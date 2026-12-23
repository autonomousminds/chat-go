package instagram

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/card"
	"github.com/autonomousminds/chat-go/internal/graph"
	"github.com/autonomousminds/chat-go/internal/meta"
	"github.com/autonomousminds/chat-go/internal/meta/metatest"
	"github.com/autonomousminds/chat-go/internal/oneshot"
	"github.com/autonomousminds/chat-go/markdown"
	"github.com/autonomousminds/chat-go/state/memory"
)

func TestThreadIDRoundTrip(t *testing.T) {
	id := ThreadID{AccountID: "17841", UserID: "9001"}.String()
	if id != "instagram:17841:9001" {
		t.Fatalf("String = %q", id)
	}
	if got, err := DecodeThreadID(id); err != nil || got.AccountID != "17841" || got.UserID != "9001" {
		t.Errorf("DecodeThreadID = %+v, %v", got, err)
	}
	for _, bad := range []string{"", "instagram:", "instagram:1", "instagram:1:", "instagram::2", "messenger:1:2", "instagram:1:2:3", "instagram:1:../me"} {
		if _, err := DecodeThreadID(bad); !errors.Is(err, chat.ErrInvalidThreadID) {
			t.Errorf("DecodeThreadID(%q) = %v", bad, err)
		}
	}
}

func TestInitializeLearnsTheUsername(t *testing.T) {
	b := newTestBot(t, Config{})
	if b.adapter.BotUserID() != "ACCT" || b.adapter.UserName() != "acme" {
		t.Errorf("account %q named %q", b.adapter.BotUserID(), b.adapter.UserName())
	}
	named := newTestBot(t, Config{UserName: "helper"})
	if named.adapter.UserName() != "helper" || len(named.api.callsTo("/v26.0/ACCT")) != 0 {
		t.Errorf("configured name %q", named.adapter.UserName())
	}
}

func TestWebhookVerification(t *testing.T) {
	b := newTestBot(t, Config{})
	for query, want := range map[string]int{
		"hub.mode=subscribe&hub.verify_token=verify&hub.challenge=42": http.StatusOK,
		"hub.mode=subscribe&hub.verify_token=wrong&hub.challenge=42":  http.StatusForbidden,
	} {
		w := httptest.NewRecorder()
		b.chat.Webhook("instagram").ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/webhook?"+query, nil))
		if w.Code != want || (want == http.StatusOK && w.Body.String() != "42") {
			t.Errorf("%s: %d %q", query, w.Code, w.Body.String())
		}
	}
}

func TestWebhooksAreChecked(t *testing.T) {
	b := newTestBot(t, Config{})
	body := igWebhook(textEvent("m1", "hi"))
	page := `{"object":"page","entry":[]}`
	tests := []struct {
		name, body, signature string
		want                  int
	}{
		{"no signature", body, "", http.StatusUnauthorized},
		{"wrong signature", body, meta.Sign([]byte(body), "other"), http.StatusUnauthorized},
		{"not JSON", "{", meta.Sign([]byte("{"), "app-secret"), http.StatusBadRequest},
		{"not Instagram", page, meta.Sign([]byte(page), "app-secret"), http.StatusNotFound},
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
		_, err := th.Post(ctx, chat.Markdown("**Hi** {{emoji:wave}}, see [the docs](https://x.dev/guide)"))
		return err
	})
	echo := textEvent("m0", "earlier")
	echo["sender"], echo["recipient"] = map[string]any{"id": "ACCT"}, map[string]any{"id": "USER1"}
	echo["message"].(map[string]any)["is_echo"] = true
	b.mustServe(igWebhook(textEvent("m1", "hello"), echo))
	if got == nil {
		t.Fatal("handler did not run")
	}
	if got.ID != "m1" || got.ThreadID != "instagram:ACCT:USER1" || got.Text != "hello" || !got.IsMention {
		t.Errorf("message %+v", got)
	}
	if !got.Metadata.DateSent.Equal(time.UnixMilli(1766300000000)) {
		t.Errorf("sent %v", got.Metadata.DateSent)
	}
	sends := b.api.callsTo("/v26.0/ACCT/messages")
	if len(sends) != 1 {
		t.Fatalf("%d sends", len(sends))
	}
	want := `{"message":{"text":"Hi 👋, see the docs (https://x.dev/guide)"},"messaging_type":"RESPONSE","recipient":{"id":"USER1"}}`
	if got := mustJSON(sends[0].Body); got != want || sends[0].Auth != "Bearer ig-token" {
		t.Errorf("sent %s with %q, want %s", got, sends[0].Auth, want)
	}
}

func TestQuickRepliesAndPostbacksBecomeActions(t *testing.T) {
	b := newTestBot(t, Config{})
	var got []chat.ActionEvent
	var messages int
	b.chat.OnAction("", func(_ context.Context, e *chat.ActionEvent) error {
		got = append(got, *e)
		return nil
	})
	b.chat.OnDirectMessage(func(context.Context, *chat.Thread, *chat.Message) error { messages++; return nil })
	quick := textEvent("mid.q", "Approve")
	quick["message"].(map[string]any)["quick_reply"] = map[string]any{"payload": `chat:{"a":"approve","v":"v2"}`}
	postback := map[string]any{"sender": map[string]any{"id": "USER1"}, "recipient": map[string]any{"id": "ACCT"}, "timestamp": 1766300000000,
		"postback": map[string]any{"title": "Start", "payload": "GET_STARTED"}}
	for range 2 { // Meta may send a webhook again
		b.mustServe(igWebhook(quick, postback))
	}
	if messages != 0 {
		t.Errorf("a quick reply was also a message")
	}
	if len(got) != 2 {
		t.Fatalf("%d actions", len(got))
	}
	if got[0].ActionID != "approve" || got[0].Value != "v2" || got[0].MessageID != "mid.q" || got[0].ThreadID != "instagram:ACCT:USER1" {
		t.Errorf("quick reply %+v", got[0])
	}
	if got[1].ActionID != "GET_STARTED" || got[1].MessageID != "action:1766300000000" {
		t.Errorf("postback %+v", got[1])
	}
}

func TestReactions(t *testing.T) {
	b := newTestBot(t, Config{})
	var got []chat.ReactionEvent
	b.chat.OnReaction("", func(_ context.Context, e *chat.ReactionEvent) error {
		got = append(got, *e)
		return nil
	})
	reaction := func(action string, fields map[string]any) map[string]any {
		r := map[string]any{"mid": "m0", "action": action}
		for k, v := range fields {
			r[k] = v
		}
		return map[string]any{"sender": map[string]any{"id": "USER1"}, "recipient": map[string]any{"id": "ACCT"}, "timestamp": 1766300000000, "reaction": r}
	}
	b.mustServe(igWebhook(reaction("react", map[string]any{"emoji": "👍", "reaction": "like"}), reaction("unreact", map[string]any{"reaction": "❤️"})))
	if len(got) != 2 || !got[0].Added || got[1].Added || got[0].Emoji != chat.EmojiThumbsUp || got[1].RawEmoji != "❤️" || got[0].MessageID != "m0" {
		t.Errorf("reactions %+v", got)
	}
}

func TestCards(t *testing.T) {
	approve := card.Button{ID: "approve", Label: "Approve", Value: "v2"}
	reject := card.Button{ID: "reject", Label: "Reject"}
	docs := card.LinkButton{Label: "Docs", URL: "https://example.com/docs"}
	tests := []struct {
		name string
		card *card.Card
		want string
	}{
		{
			"quick replies",
			&card.Card{Title: "Deploy?", Children: []card.Child{card.Text{Content: "Ship **v2**"}, card.Actions{approve, reject}}},
			`{"quick_replies":[{"content_type":"text","payload":"chat:{\"a\":\"approve\",\"v\":\"v2\"}","title":"Approve"},{"content_type":"text","payload":"chat:{\"a\":\"reject\"}","title":"Reject"}],"text":"Deploy?\nShip v2"}`,
		},
		{
			"generic template for a link button",
			&card.Card{Title: "Deploy?", Subtitle: "v2", ImageURL: "https://example.com/i.png", Children: []card.Child{card.Actions{approve, docs}}},
			`{"attachment":{"payload":{"elements":[{"buttons":[{"payload":"chat:{\"a\":\"approve\",\"v\":\"v2\"}","title":"Approve","type":"postback"},{"title":"Docs","type":"web_url","url":"https://example.com/docs"}],"image_url":"https://example.com/i.png","subtitle":"v2","title":"Deploy?"}],"template_type":"generic"},"type":"template"}}`,
		},
		{
			"button template without a title",
			&card.Card{Children: []card.Child{card.Text{Content: "Read [this](https://x.dev)"}, card.Actions{docs}}},
			`{"attachment":{"payload":{"buttons":[{"title":"Docs","type":"web_url","url":"https://example.com/docs"}],"template_type":"button","text":"Read this (https://x.dev)"},"type":"template"}}`,
		},
		{
			"text without buttons",
			&card.Card{Title: "Report", Children: []card.Child{card.Fields{{Label: "Status", Value: "green"}}, card.Link{Label: "More", URL: "https://x.dev/more"}}},
			`{"text":"Report\nStatus: green\nMore (https://x.dev/more)"}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := newTestBot(t, Config{UserName: "bot"})
			if _, err := b.adapter.PostMessage(t.Context(), "instagram:ACCT:USER1", chat.PostableMessage{Body: chat.CardBody{Card: tt.card}}); err != nil {
				t.Fatal(err)
			}
			sends := b.api.callsTo("/v26.0/ACCT/messages")
			if got := mustJSON(sends[0].Body["message"]); got != tt.want {
				t.Errorf("message\n%s\nwant\n%s", got, tt.want)
			}
		})
	}
}

func TestListsKeepTheirNumbers(t *testing.T) {
	a := New(Config{})
	for in, want := range map[string]string{
		"Pick one:\n\n1. **Red**\n2. [Blue](https://x.dev)\n   - dark": "Pick one:\n\n1. Red\n2. Blue (https://x.dev)\n   • dark",
		"| A | B |\n|---|---|\n| 1 | 2 |":                              "A\tB\n1\t2",
	} {
		if got := a.RenderMarkdown(markdown.Parse(in)); got != want {
			t.Errorf("RenderMarkdown(%q) = %q, want %q", in, got, want)
		}
	}
	steps := &card.Card{Children: []card.Child{card.Fields{{Label: "1. Build", Value: "done"}, {Label: "2. Test", Value: "failed"}}}}
	if got := CardToText(steps); got != "1. Build: done\n2. Test: failed" {
		t.Errorf("fields = %q", got)
	}
}

func TestLinksDoNotPushOutReplies(t *testing.T) {
	sizes := card.Actions{card.Button{ID: "s", Label: "S"}, card.Button{ID: "m", Label: "M"}, card.Button{ID: "l", Label: "L"}, card.Button{ID: "c", Label: "Custom"}}
	guide := card.Actions{card.LinkButton{Label: "Guide", URL: "https://x.dev"}}
	cm := CardToMessage(&card.Card{Title: "Size", Children: []card.Child{sizes, guide}})
	if len(cm.QuickReplies) != 4 || cm.Text != "Size\nGuide (https://x.dev)" {
		t.Errorf("four buttons and a link: %+v", cm)
	}
	if cm := CardToMessage(&card.Card{Title: "Size", Children: []card.Child{sizes[:2], guide}}); cm.Template == nil {
		t.Errorf("two buttons and a link: %+v", cm)
	}
}

func TestDisabledButtonsCannotBePressed(t *testing.T) {
	c := &card.Card{Children: []card.Child{card.Actions{card.Button{ID: "off", Label: "Off", Disabled: true}, card.Button{ID: "on", Label: "On"}}}}
	if cm := CardToMessage(c); len(cm.QuickReplies) != 1 || cm.QuickReplies[0].Title != "On" {
		t.Errorf("CardToMessage = %+v", cm)
	}
	b := newTestBot(t, Config{})
	c.Children = []card.Child{card.Actions{card.Button{ID: "off", Label: "Off", Disabled: true}}}
	if _, err := b.adapter.PostMessage(t.Context(), "instagram:ACCT:USER1", chat.CardMessage(c)); err != nil {
		t.Errorf("a card with only a disabled button: %v", err)
	}
}

func TestOnlyButtonsWithAnIDAreQuickReplies(t *testing.T) {
	got := quickReplies(card.Actions{card.Button{Label: "No ID"}, card.LinkButton{Label: "Docs", URL: "https://example.com"}, card.Button{ID: "ok", Label: "OK"}})
	if len(got) != 1 || got[0].Title != "OK" {
		t.Errorf("quickReplies = %+v", got)
	}
}

func TestQuickReplyLimits(t *testing.T) {
	var many card.Actions
	for range 14 {
		many = append(many, card.Button{ID: "x", Label: strings.Repeat("y", 30)})
	}
	cm := CardToMessage(&card.Card{Title: "Pick", Children: []card.Child{many}})
	if cm.Template == nil || len(cm.Template.Elements[0].Buttons) != 3 {
		t.Errorf("14 buttons: %+v", cm)
	}
	if cm := CardToMessage(&card.Card{Children: []card.Child{many}}); cm.Template == nil || cm.Template.Text != "Choose an option" {
		t.Errorf("14 buttons and no text: %+v", cm)
	}
	cm = CardToMessage(&card.Card{Children: []card.Child{many[:2]}})
	if len(cm.QuickReplies) != 2 || cm.Text != "Choose an option" || len([]rune(cm.QuickReplies[0].Title)) != 20 {
		t.Errorf("2 buttons: %+v", cm)
	}
}

func TestLabelOfALinkATemplateLeavesOutIsPlain(t *testing.T) {
	c := &card.Card{Title: "Order", Children: []card.Child{card.Actions{
		card.LinkButton{Label: "One", URL: "https://x.dev/1"}, card.LinkButton{Label: "Two", URL: "https://x.dev/2"},
		card.LinkButton{Label: "Three", URL: "https://x.dev/3"}, card.LinkButton{Label: "**Four**", URL: "https://x.dev/4"},
	}}}
	if got, want := overflowText(c, CardToMessage(c).Template), "Order\nFour (https://x.dev/4)"; got != want {
		t.Errorf("text %q, want %q", got, want)
	}
}

func TestCardTextATemplateCannotShowIsSentFirst(t *testing.T) {
	docs := card.Actions{card.LinkButton{Label: "Docs", URL: "https://x.dev"}}
	long := strings.Repeat("word ", 30) + "end"
	tests := []struct {
		name string
		card *card.Card
		want string // the first message's text, or "" when the template is alone
	}{
		{"all shown", &card.Card{Title: "T {{emoji:wave}}", Children: []card.Child{card.Text{Content: "Body"}, docs}}, ""},
		{"button template", &card.Card{Subtitle: "S", Children: []card.Child{card.Text{Content: "Body"}, docs}}, ""},
		{"no text", &card.Card{Children: []card.Child{docs}}, ""},
		{"body beside a subtitle", &card.Card{Title: "T", Subtitle: "S", Children: []card.Child{card.Text{Content: "Body"}, docs}}, "T\nS\nBody"},
		{"long body", &card.Card{ImageURL: "https://x.dev/a.png", Children: []card.Child{card.Text{Content: long}, docs}}, long},
		{"image", &card.Card{Children: []card.Child{card.Image{URL: "https://x.dev/a.png", Alt: "Chart"}, docs}}, "Chart (https://x.dev/a.png)"},
	}
	for _, tt := range tests {
		b := newTestBot(t, Config{UserName: "bot"})
		if _, err := b.adapter.PostMessage(t.Context(), "instagram:ACCT:USER1", chat.CardMessage(tt.card)); err != nil {
			t.Errorf("%s: %v", tt.name, err)
			continue
		}
		sends := b.api.callsTo("/v26.0/ACCT/messages")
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
	sent, err := b.adapter.PostMessage(t.Context(), "instagram:ACCT:USER1", chat.Text(text))
	if err == nil || !strings.Contains(err.Error(), "message 2 of 2") || sent == nil {
		t.Fatalf("sent %+v, error %v", sent, err)
	}
	if got, want := markdown.FromMarkdownToPlainText(*sent.Delivered), text[:MessageLimit-10]; got != want {
		t.Errorf("Delivered = %q, want %q", got, want)
	}
}

// The text comes last, so none of it arrives when a file before it fails.
func TestFailedAttachmentLeavesNoTextDelivered(t *testing.T) {
	b := newTestBot(t, Config{UserName: "bot"})
	m := chat.Text("Your receipts")
	m.Attachments = []chat.Attachment{
		{Type: chat.AttachmentImage, URL: "https://cdn.example/1.png"},
		{Type: chat.AttachmentImage, URL: "http://cdn.example/2.png"},
	}
	sent, err := b.adapter.PostMessage(t.Context(), "instagram:ACCT:USER1", m)
	if err == nil || sent == nil || sent.Delivered == nil || *sent.Delivered != "" {
		t.Errorf("sent %+v, error %v; want the first image's message without text", sent, err)
	}
}

func TestLongQuickReplyText(t *testing.T) {
	b := newTestBot(t, Config{UserName: "bot"})
	c := &card.Card{Children: []card.Child{card.Text{Content: strings.Repeat("word ", 300)}, card.Actions{card.Button{ID: "a", Label: "{{emoji:wave}} Hello there, go"}}}}
	if _, err := b.adapter.PostMessage(t.Context(), "instagram:ACCT:USER1", chat.CardMessage(c)); err != nil {
		t.Fatal(err)
	}
	sends := b.api.callsTo("/v26.0/ACCT/messages")
	if len(sends) != 2 || sends[0].Body["message"].(map[string]any)["quick_replies"] != nil {
		t.Fatalf("sends %+v", sends)
	}
	if got := mustJSON(sends[1].Body["message"].(map[string]any)["quick_replies"]); !strings.Contains(got, `"👋 Hello there, go"`) {
		t.Errorf("quick replies %s", got)
	}
}

func TestDeletedMessage(t *testing.T) {
	b := newTestBot(t, Config{UserName: "bot"})
	b.chat.OnDirectMessage(func(context.Context, *chat.Thread, *chat.Message) error {
		t.Error("a deletion reached the message handler")
		return nil
	})
	var got string
	b.chat.OnMessageDeleted(func(_ context.Context, e *chat.MessageDeletedEvent) error {
		got = e.ThreadID + " " + e.MessageID
		return nil
	})
	deleted := textEvent("mid.1", "")
	deleted["message"].(map[string]any)["is_deleted"] = true
	b.mustServe(igWebhook(deleted))
	if got != "instagram:ACCT:USER1 mid.1" {
		t.Errorf("deleted %q", got)
	}
}

// When the Chat cannot take a message, Meta sends the whole webhook again, with
// the deletion that came along. The handlers hear of that once.
func TestDeletionBesideARefusedMessageIsDeliveredOnce(t *testing.T) {
	t.Parallel()
	state := &refusingStore{StateStore: memory.New()}
	a := New(Config{UserName: "bot", AccessToken: "ig-token", AccountID: "ACCT", AppSecret: "app-secret", VerifyToken: "verify"})
	c, err := chat.New(t.Context(), chat.Config{
		UserName: "Bot", Adapters: []chat.Adapter{a}, State: state,
		Go: func(task func()) { task() }, Logger: slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Shutdown(context.Background()) })
	var got []string
	c.OnDirectMessage(func(_ context.Context, _ *chat.Thread, m *chat.Message) error {
		got = append(got, "message "+m.ID)
		return nil
	})
	c.OnMessageDeleted(func(_ context.Context, e *chat.MessageDeletedEvent) error {
		got = append(got, "deleted "+e.MessageID)
		return nil
	})
	deleted := textEvent("mid.1", "")
	deleted["message"].(map[string]any)["is_deleted"] = true
	body := igWebhook(deleted, textEvent("mid.2", "hi"))
	b := &testBot{t: t, chat: c, adapter: a}

	state.down.Store(true)
	if w := b.serve(body, meta.Sign([]byte(body), "app-secret")); w.Code != http.StatusServiceUnavailable {
		t.Errorf("status %d during the outage", w.Code)
	}
	state.down.Store(false)
	b.mustServe(body)
	if want := []string{"message mid.2", "deleted mid.1"}; !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

// refusingStore records nothing while it is down.
type refusingStore struct {
	chat.StateStore
	down atomic.Bool
}

func (s *refusingStore) SetIfNotExists(ctx context.Context, key string, v json.RawMessage, ttl time.Duration) (bool, error) {
	if s.down.Load() {
		return false, errors.New("connection refused")
	}
	return s.StateStore.SetIfNotExists(ctx, key, v, ttl)
}

func TestOnlyWebLinksBecomeButtons(t *testing.T) {
	mail := card.LinkButton{Label: "Mail us", URL: "mailto:a@x.dev"}
	docs := card.LinkButton{Label: "Docs", URL: "https://x.dev"}
	for _, actions := range []card.Actions{{mail}, {docs, mail}} {
		b := newTestBot(t, Config{UserName: "bot"})
		c := &card.Card{Title: "T", Children: []card.Child{actions}}
		if _, err := b.adapter.PostMessage(t.Context(), "instagram:ACCT:USER1", chat.CardMessage(c)); err != nil {
			t.Fatal(err)
		}
		text, _ := b.api.callsTo("/v26.0/ACCT/messages")[0].Body["message"].(map[string]any)["text"].(string)
		if text != "T\nMail us (mailto:a@x.dev)" {
			t.Errorf("text %q does not have the address", text)
		}
	}
}

func TestFilesWithoutAnExtensionAreRecognised(t *testing.T) {
	png := []byte("\x89PNG\r\n\x1a\n")
	b := newTestBot(t, Config{UserName: "bot"})
	_, err := b.adapter.PostMessage(t.Context(), "instagram:ACCT:USER1", chat.PostableMessage{
		Files: []chat.FileUpload{{Filename: "chart", Data: png}},
		Attachments: []chat.Attachment{{Type: chat.AttachmentImage, Name: "photo", Fetch: func(context.Context) (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader(png)), nil
		}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, u := range b.api.callsTo("/v26.0/ACCT/message_attachments") {
		if u.FileType != "image/png" || !strings.Contains(u.Form["message"], `"type":"image"`) {
			t.Errorf("uploaded as %s %s", u.FileType, u.Form["message"])
		}
	}
}

func TestFetchedAttachmentsAreRecognised(t *testing.T) {
	png := "\x89PNG\r\n\x1a\n"
	for _, tt := range []struct {
		name           string
		att            chat.Attachment
		data           string
		kind, mimeType string
	}{
		{"nothing known", chat.Attachment{Name: "chart"}, png, "image", "image/png"},
		{"unnamed image", chat.Attachment{Type: chat.AttachmentImage}, png, "image", "image/png"},
		{"unnamed video of an unknown format", chat.Attachment{Type: chat.AttachmentVideo}, "??\x00", "video", "video/mp4"},
		{"type that says nothing", chat.Attachment{Name: "a.png", MIMEType: "application/octet-stream"}, png, "image", "image/png"},
		{"type of the URL", chat.Attachment{URL: "https://x.dev/a.mov?s=1"}, "??\x00", "video", "video/quicktime"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			b := newTestBot(t, Config{UserName: "bot"})
			tt.att.Fetch = func(context.Context) (io.ReadCloser, error) { return io.NopCloser(strings.NewReader(tt.data)), nil }
			if _, err := b.adapter.PostMessage(t.Context(), "instagram:ACCT:USER1", chat.PostableMessage{Attachments: []chat.Attachment{tt.att}}); err != nil {
				t.Fatal(err)
			}
			u := b.api.callsTo("/v26.0/ACCT/message_attachments")[0]
			if u.FileType != tt.mimeType || !strings.Contains(u.Form["message"], `"type":"`+tt.kind+`"`) {
				t.Errorf("uploaded as %s %s", u.FileType, u.Form["message"])
			}
		})
	}
}

func TestNumericMediaID(t *testing.T) {
	b := newTestBot(t, Config{UserName: "bot"})
	var got *chat.Message
	b.chat.OnDirectMessage(func(_ context.Context, _ *chat.Thread, m *chat.Message) error { got = m; return nil })
	event := textEvent("m1", "look")
	event["message"].(map[string]any)["attachments"] = []any{
		map[string]any{"type": "ig_post", "payload": map[string]any{"id": json.Number("17900000000000001"), "url": "https://lookaside.fbsbx.com/p"}},
	}
	b.mustServe(igWebhook(event))
	if got == nil || len(got.Attachments) != 1 || got.Attachments[0].FetchMetadata["instagramMediaId"] != "17900000000000001" {
		t.Errorf("message %+v", got)
	}
}

func TestAttachmentKinds(t *testing.T) {
	for want, att := range map[string]chat.Attachment{
		"image": {URL: "https://x.dev/a.PNG?sig=1"},
		"video": {MIMEType: "video/mp4", URL: "https://x.dev/1"},
		"audio": {Name: "a.mp3", MIMEType: "application/octet-stream"},
		"file":  {URL: "https://x.dev/a"},
	} {
		if got := attachmentKind(att); got != want {
			t.Errorf("%+v is sent as %s, want %s", att, got, want)
		}
	}
	for want, att := range map[string]chat.Attachment{
		"image": {Name: "Photo", URL: "https://x.dev/a.jpg"},
		"audio": {Type: chat.AttachmentAudio, Name: "a.png"},
		"file":  {Name: "a.pdf", URL: "https://x.dev/a.jpg"},
	} {
		if got := attachmentKind(att); got != want {
			t.Errorf("%+v is sent as %s, want %s", att, got, want)
		}
	}
}

func TestLongTextIsSplitWithoutBreakingAURL(t *testing.T) {
	b := newTestBot(t, Config{UserName: "bot"})
	text := strings.Repeat("a ", 490) + "see https://x.dev/a/very/long/path/that/would/be/cut"
	if _, err := b.adapter.PostMessage(t.Context(), "instagram:ACCT:USER1", chat.Text(text)); err != nil {
		t.Fatal(err)
	}
	sends := b.api.callsTo("/v26.0/ACCT/messages")
	if len(sends) != 2 || sends[1].Body["message"].(map[string]any)["text"] != "https://x.dev/a/very/long/path/that/would/be/cut" {
		t.Errorf("sends %+v", sends)
	}
	if _, err := b.adapter.PostMessage(t.Context(), "instagram:ACCT:USER1", chat.Text(" ")); !errors.Is(err, ErrEmptyMessage) {
		t.Errorf("empty message: %v", err)
	}
}

func TestFilesAreUploadedFirst(t *testing.T) {
	b := newTestBot(t, Config{UserName: "bot"})
	sent, err := b.adapter.PostMessage(t.Context(), "instagram:ACCT:USER1", chat.PostableMessage{
		Body:        chat.TextBody("Here you go"),
		Files:       []chat.FileUpload{{Filename: "chart.png", Data: []byte("png")}},
		Attachments: []chat.Attachment{{Type: chat.AttachmentVideo, URL: "https://cdn.example/v.mp4"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	uploads := b.api.callsTo("/v26.0/ACCT/message_attachments")
	if len(uploads) != 1 || uploads[0].Form["message"] != `{"attachment":{"payload":{"is_reusable":true},"type":"image"}}` ||
		uploads[0].Form["filedata"] != "png" || uploads[0].FileType != "image/png" {
		t.Errorf("uploads %+v", uploads)
	}
	sends := b.api.callsTo("/v26.0/ACCT/messages")
	var got []string
	for _, s := range sends {
		got = append(got, mustJSON(s.Body["message"]))
	}
	want := []string{
		`{"attachment":{"payload":{"attachment_id":"att-1"},"type":"image"}}`,
		`{"attachment":{"payload":{"url":"https://cdn.example/v.mp4"},"type":"video"}}`,
		`{"text":"Here you go"}`,
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("sends\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if sent.ID != "mid.sent" {
		t.Errorf("sent %+v", sent)
	}
}

func TestUploadedFileNamesAreASCII(t *testing.T) {
	for name, want := range map[string]string{"Müller 2026.pdf": "M_ller 2026.pdf", "报告.pdf": "__.pdf", "": "attachment.pdf"} {
		b := newTestBot(t, Config{UserName: "bot"})
		if _, err := b.adapter.PostMessage(t.Context(), "instagram:ACCT:USER1", chat.PostableMessage{Files: []chat.FileUpload{{Filename: name, MIMEType: "application/pdf", Data: []byte("%PDF")}}}); err != nil {
			t.Fatal(err)
		}
		if got := b.api.callsTo("/v26.0/ACCT/message_attachments")[0].FileName; got != want {
			t.Errorf("%q is uploaded as %q, want %q", name, got, want)
		}
	}
}

func TestMediaChecks(t *testing.T) {
	b := newTestBot(t, Config{UserName: "bot"})
	th := "instagram:ACCT:USER1"
	_, big := b.adapter.PostMessage(t.Context(), th, chat.PostableMessage{Files: []chat.FileUpload{{Filename: "a.jpg", Data: make([]byte, maxImageSize+1)}}})
	_, insecure := b.adapter.PostMessage(t.Context(), th, chat.PostableMessage{Attachments: []chat.Attachment{{Type: chat.AttachmentImage, URL: "http://x.dev/a.png"}}})
	if !errors.Is(big, ErrMediaTooLarge) || !errors.Is(insecure, ErrNoMediaSource) {
		t.Errorf("big image: %v; plain HTTP: %v", big, insecure)
	}
	if n := len(b.api.callsTo("/v26.0/ACCT/messages")); n != 0 {
		t.Errorf("%d sends", n)
	}
}

func TestHumanAgentTag(t *testing.T) {
	b := newTestBot(t, Config{UserName: "bot"})
	if _, err := b.adapter.PostHumanAgentMessage(t.Context(), "instagram:ACCT:USER1", chat.Text("Sorry for the wait")); err != nil {
		t.Fatal(err)
	}
	body := b.api.callsTo("/v26.0/ACCT/messages")[0].Body
	if body["messaging_type"] != "MESSAGE_TAG" || body["tag"] != "HUMAN_AGENT" {
		t.Errorf("body %s", mustJSON(body))
	}
}

func TestClosedWindow(t *testing.T) {
	b := newTestBot(t, Config{UserName: "bot"})
	b.api.fail = func(w http.ResponseWriter) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"message":"This message is sent outside of allowed window.","code":10,"error_subcode":2534022}}`)
	}
	_, err := b.adapter.PostMessage(t.Context(), "instagram:ACCT:USER1", chat.Text("x"))
	if gerr, ok := errors.AsType[*graph.Error](err); !errors.Is(err, ErrWindowClosed) || !ok || gerr.Subcode != 2534022 {
		t.Errorf("error %v", err)
	}
}

func TestRateLimit(t *testing.T) {
	b := newTestBot(t, Config{UserName: "bot"})
	b.api.fail = func(w http.ResponseWriter) {
		w.Header().Set("Retry-After", "7")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"error":{"message":"Too many calls","code":4}}`)
	}
	_, err := b.adapter.PostMessage(oneshot.Context(t.Context()), "instagram:ACCT:USER1", chat.Text("x"))
	var rl *chat.RateLimitError
	if !errors.As(err, &rl) || rl.RetryAfter != 7*time.Second {
		t.Errorf("error %v", err)
	}
}

func TestStreamSendsOnce(t *testing.T) {
	b := newTestBot(t, Config{UserName: "bot"})
	th, err := b.chat.Thread("instagram:ACCT:USER1")
	if err != nil {
		t.Fatal(err)
	}
	chunks := func(yield func(chat.StreamChunk, error) bool) {
		for _, s := range []string{"Your order ", "has *shipped*."} {
			if !yield(chat.TextChunk(s), nil) {
				return
			}
		}
	}
	if _, err := th.Stream(t.Context(), chunks, chat.StreamOptions{}); err != nil {
		t.Fatal(err)
	}
	sends := b.api.callsTo("/v26.0/ACCT/messages")
	if len(sends) != 1 || mustJSON(sends[0].Body["message"]) != `{"text":"Your order has shipped."}` {
		t.Errorf("sends %+v", sends)
	}
}

func TestTyping(t *testing.T) {
	b := newTestBot(t, Config{UserName: "bot"})
	th := "instagram:ACCT:USER1"
	if err := b.adapter.StartTyping(t.Context(), th, chat.TypingOptions{}); err != nil {
		t.Fatal(err)
	}
	if s := b.api.callsTo("/v26.0/ACCT/messages"); len(s) != 1 || s[0].Body["sender_action"] != "typing_on" {
		t.Errorf("sends %+v", s)
	}
}

func TestFetchThreadUsesTheProfile(t *testing.T) {
	b := newTestBot(t, Config{UserName: "bot"})
	info, err := b.adapter.FetchThread(t.Context(), "instagram:ACCT:USER1")
	if err != nil || info.ChannelName != "alice" || !info.IsDM {
		t.Fatalf("info %+v, %v", info, err)
	}
	if p := info.Metadata["profile"].(*Profile); p.ID != "USER1" || p.ProfilePictureURL != "https://scontent.cdninstagram.com/a.jpg" {
		t.Errorf("profile %+v", p)
	}
	if _, err := b.adapter.FetchThread(t.Context(), "instagram:ACCT:USER1"); err != nil {
		t.Fatal(err)
	}
	if n := len(b.api.callsTo("/v26.0/USER1")); n != 1 {
		t.Errorf("profile fetched %d times, want once", n)
	}
	info, err = b.adapter.FetchThread(t.Context(), "instagram:ACCT:HIDDEN")
	if err != nil || info.ChannelName != "HIDDEN" {
		t.Errorf("hidden profile: %+v, %v", info, err)
	}
}

func TestOpenDM(t *testing.T) {
	b := newTestBot(t, Config{UserName: "bot"})
	id, err := b.adapter.OpenDM(t.Context(), "USER1")
	if err != nil || id != "instagram:ACCT:USER1" {
		t.Errorf("OpenDM = %q, %v", id, err)
	}
	if _, err := b.adapter.OpenDM(t.Context(), ""); err == nil {
		t.Error("a DM with nobody was opened")
	}
	if page, err := b.adapter.FetchMessages(t.Context(), id, chat.FetchOptions{}); err != nil || len(page.Messages) != 0 {
		t.Errorf("FetchMessages = %+v, %v, want an empty page", page, err)
	}
	if _, err := b.adapter.FetchMessages(t.Context(), "slack:C1:1", chat.FetchOptions{}); err == nil {
		t.Error("another platform's thread was read")
	}
}

func TestAttachmentsAndStories(t *testing.T) {
	b := newTestBot(t, Config{UserName: "bot"})
	var got *chat.Message
	b.chat.OnDirectMessage(func(_ context.Context, _ *chat.Thread, m *chat.Message) error { got = m; return nil })
	event := textEvent("m1", "")
	msg := event["message"].(map[string]any)
	msg["attachments"] = []any{
		map[string]any{"type": "ig_reel", "payload": map[string]any{"url": "https://lookaside.fbsbx.com/r.mp4", "id": "R1"}},
		map[string]any{"type": "share", "payload": map[string]any{}},
		map[string]any{"type": "file", "payload": map[string]any{"url": "https://evil.example/x"}},
	}
	msg["reply_to"] = map[string]any{"story": map[string]any{"id": "S1", "url": "https://scontent.cdninstagram.com/s.jpg"}}
	b.mustServe(igWebhook(event))
	if got == nil || len(got.Attachments) != 3 {
		t.Fatalf("attachments %+v", got)
	}
	reel, file, story := got.Attachments[0], got.Attachments[1], got.Attachments[2]
	if reel.Type != chat.AttachmentVideo || reel.FetchMetadata["instagramMediaId"] != "R1" || story.Type != chat.AttachmentImage || story.FetchMetadata["instagramType"] != "story_mention" {
		t.Errorf("attachments %+v", got.Attachments)
	}
	if _, err := file.Fetch(t.Context()); !errors.Is(err, graph.ErrUntrustedURL) {
		t.Errorf("download from another host: %v", err)
	}
	rehydrated := b.adapter.RehydrateAttachment(chat.Attachment{URL: "https://evil.example/x"})
	if _, err := rehydrated.Fetch(t.Context()); !errors.Is(err, graph.ErrUntrustedURL) {
		t.Errorf("rehydrated download from another host: %v", err)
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
	cfg.AccessToken = "ig-token"
	cfg.AccountID = "ACCT"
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
	b.chat.Webhook("instagram").ServeHTTP(w, r)
	return w
}

// mustServe posts a signed webhook body.
func (b *testBot) mustServe(body string) {
	b.t.Helper()
	if w := b.serve(body, meta.Sign([]byte(body), "app-secret")); w.Code != http.StatusOK {
		b.t.Fatalf("webhook status %d: %s", w.Code, w.Body.String())
	}
}

// igWebhook wraps messaging events in a webhook body for the account ACCT.
func igWebhook(events ...map[string]any) string {
	return mustJSON(map[string]any{
		"object": "instagram",
		"entry":  []any{map[string]any{"id": "ACCT", "time": 1766300000000, "messaging": events}},
	})
}

// textEvent is a message from USER1 to the account.
func textEvent(mid, text string) map[string]any {
	return map[string]any{
		"sender": map[string]any{"id": "USER1"}, "recipient": map[string]any{"id": "ACCT"}, "timestamp": 1766300000000,
		"message": map[string]any{"mid": mid, "text": text},
	}
}

// fakeGraph is the Instagram Graph API, recording the calls it gets.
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
	// Form, FileName and FileType are the fields, file name and file type of
	// a multipart upload.
	Form               map[string]string
	FileName, FileType string
}

func newFakeGraph(t *testing.T) *fakeGraph {
	f := &fakeGraph{}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		call := graphCall{Path: r.URL.Path, Auth: r.Header.Get("Authorization")}
		if mt, params, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); mt == "multipart/form-data" {
			call.Form = map[string]string{}
			mr := multipart.NewReader(r.Body, params["boundary"])
			for p, err := mr.NextPart(); err == nil; p, err = mr.NextPart() {
				data, _ := io.ReadAll(p)
				call.Form[p.FormName()] = string(data)
				if p.FormName() == "filedata" {
					call.FileName, call.FileType = p.FileName(), p.Header.Get("Content-Type")
				}
			}
		} else {
			_ = json.NewDecoder(r.Body).Decode(&call.Body)
		}
		f.calls = append(f.calls, call)
		switch r.URL.Path {
		case "/v26.0/ACCT":
			// The id is app-scoped, unlike the account ID in webhooks.
			_, _ = io.WriteString(w, `{"id":"APP-SCOPED","name":"Acme","username":"acme"}`)
		case "/v26.0/USER1":
			if strings.Contains(r.URL.Query().Get("fields"), "profile_picture_url") {
				w.WriteHeader(http.StatusBadRequest) // a field of accounts; people have profile_pic
				_, _ = io.WriteString(w, `{"error":{"message":"(#100) Tried accessing nonexisting field (profile_picture_url)","code":100}}`)
				return
			}
			_, _ = io.WriteString(w, `{"name":"Alice","username":"alice","profile_pic":"https://scontent.cdninstagram.com/a.jpg"}`)
		case "/v26.0/HIDDEN":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"message":"(#230) Requires pages_messaging permission","code":230}}`)
		case "/v26.0/ACCT/message_attachments":
			_, _ = io.WriteString(w, `{"attachment_id":"att-1"}`)
		case "/v26.0/ACCT/messages":
			if f.pass--; f.fail != nil && f.pass < 0 {
				f.fail(w)
				return
			}
			if call.Body["sender_action"] != nil {
				_, _ = io.WriteString(w, `{"recipient_id":"USER1"}`)
				return
			}
			if msg := metatest.MessageProblem(call.Body["message"], func(text string) bool { return len(text) <= 1000 }); msg != "" {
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
