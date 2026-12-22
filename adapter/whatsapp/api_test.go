package whatsapp

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/markdown"
)

const (
	alice    = "whatsapp:1234567890:15551234567"
	messages = "/v25.0/1234567890/messages"
)

func TestCallsToWhatsApp(t *testing.T) {
	first := 0
	tests := []struct {
		name string
		call func(ctx context.Context, a *Adapter) error
		want string // the parts of the request to check
	}{
		{
			name: "reply",
			call: func(ctx context.Context, a *Adapter) error {
				_, err := a.Reply(ctx, alice, "wamid.1", chat.Text("yes"))
				return err
			},
			want: `{"type":"text","context":{"message_id":"wamid.1"}}`,
		},
		{
			name: "stream",
			call: func(ctx context.Context, a *Adapter) error {
				_, err := a.Stream(ctx, alice, chat.TextChunks(func(yield func(string, error) bool) { _ = yield("Hello ", nil) && yield("**you**", nil) }), chat.StreamOptions{})
				return err
			},
			want: `{"type":"text","text":{"body":"Hello *you*","preview_url":false}}`,
		},
		{
			name: "template",
			call: func(ctx context.Context, a *Adapter) error {
				_, err := a.SendTemplate(ctx, alice, Template{Name: "order", Language: "en_US", Components: []TemplateComponent{
					{Type: "body", Parameters: []TemplateParameter{{Type: "text", Text: "sent {{emoji:rocket}}"}}},
					{Type: "button", SubType: "quick_reply", Index: &first, Parameters: []TemplateParameter{{Type: "payload", Payload: "{{emoji:rocket}}"}}},
				}})
				return err
			},
			want: `{"type":"template","template":{"name":"order","language":{"code":"en_US"},"components":[
				{"type":"body","parameters":[{"type":"text","text":"sent 🚀"}]},
				{"type":"button","sub_type":"quick_reply","index":0,"parameters":[{"type":"payload","payload":"{{emoji:rocket}}"}]}]}}`,
		},
		{
			name: "interactive",
			call: func(ctx context.Context, a *Adapter) error {
				var list Interactive
				if err := json.Unmarshal([]byte(`{"type":"list","body":{"text":"Pick"},"action":{"button":"Open"}}`), &list); err != nil {
					return err
				}
				_, err := a.SendInteractive(ctx, alice, &list)
				return err
			},
			want: `{"type":"interactive"}`,
		},
		{
			name: "read receipt",
			call: func(ctx context.Context, a *Adapter) error { return a.MarkAsRead(ctx, alice, "wamid.1") },
			want: `{"status":"read","message_id":"wamid.1"}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := newTestBot(t, Config{})
			if err := tt.call(t.Context(), b.adapter); err != nil {
				t.Fatal(err)
			}
			calls := b.api.callsTo(messages)
			if len(calls) != 1 {
				t.Fatalf("%d calls", len(calls))
			}
			var want map[string]any
			if err := json.Unmarshal([]byte(tt.want), &want); err != nil {
				t.Fatal(err)
			}
			for k, v := range want {
				if got := calls[0].Body[k]; !reflect.DeepEqual(got, v) {
					t.Errorf("%s = %s, want %s", k, mustJSON(got), mustJSON(v))
				}
			}
			b.api.fail = `{"error":{"message":"(#131047) Re-engagement message","code":131047}}`
			if e, ok := errors.AsType[*APIError](tt.call(t.Context(), b.adapter)); !ok || !strings.Contains(e.Message, "Re-engagement") {
				t.Errorf("a refused call returned %v", e)
			}
		})
	}
}

func TestReadReceiptThatWhatsAppDeclines(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, `{"success":false}`) }))
	t.Cleanup(srv.Close)
	a := New(Config{AccessToken: "token", AppSecret: "s", PhoneNumberID: "1234567890", VerifyToken: "v", APIURL: srv.URL})
	if err := a.MarkAsRead(t.Context(), alice, "wamid.1"); err == nil || !strings.Contains(err.Error(), "success=false") {
		t.Errorf("error = %v, want one about success=false", err)
	}
}

// Messages without text get a placeholder, and their file or place an
// attachment.
func TestMessagesWithoutText(t *testing.T) {
	tests := []struct {
		kind, content, text string
		attachment          chat.Attachment
	}{
		{"image", `{"id":"m","mime_type":"image/jpeg"}`, "[Image]", chat.Attachment{Type: chat.AttachmentImage, MIMEType: "image/jpeg"}},
		{"video", `{"id":"m","caption":"watch"}`, "watch", chat.Attachment{Type: chat.AttachmentVideo}},
		{"document", `{"id":"m","filename":"a.pdf"}`, "[Document: a.pdf]", chat.Attachment{Type: chat.AttachmentFile, Name: "a.pdf"}},
		{"audio", `{"id":"m"}`, "[Audio message]", chat.Attachment{Type: chat.AttachmentAudio}},
		{"voice", `{"id":"m"}`, "[Voice message]", chat.Attachment{Type: chat.AttachmentAudio, Name: "voice"}},
		{"sticker", `{"id":"m"}`, "[Sticker]", chat.Attachment{Type: chat.AttachmentImage, Name: "sticker"}},
		{"location", `{"latitude":52.5,"longitude":13.25}`, "[Location: 52.5, 13.25]", chat.Attachment{Type: chat.AttachmentFile, Name: "Location", MIMEType: "application/geo+json", URL: "https://www.google.com/maps?q=52.5,13.25"}},
		{"location", `{"latitude":1,"longitude":2,"name":"Cafe","address":"Main St"}`, "[Location: Cafe - Main St]", chat.Attachment{Type: chat.AttachmentFile, Name: "Cafe", MIMEType: "application/geo+json", URL: "https://www.google.com/maps?q=1,2"}},
	}
	for _, tt := range tests {
		b := newTestBot(t, Config{})
		var got *chat.Message
		b.chat.OnDirectMessage(func(_ context.Context, _ *chat.Thread, m *chat.Message) error { got = m; return nil })
		b.mustServe(webhook(map[string]any{
			"id": "wamid.1", "from": "15551234567", "timestamp": "1766300000", "type": tt.kind, tt.kind: json.RawMessage(tt.content),
		}))
		if got == nil || got.Text != tt.text || len(got.Attachments) != 1 {
			t.Errorf("%s %s = %+v", tt.kind, tt.content, got)
			continue
		}
		att, want := got.Attachments[0], tt.attachment
		if att.Type != want.Type || att.Name != want.Name || att.MIMEType != want.MIMEType || att.URL != want.URL || (att.Fetch == nil) != (tt.kind == "location") {
			t.Errorf("%s %s has %+v, want %+v", tt.kind, tt.content, att, want)
		}
	}
}

// After a change of number WhatsApp gives the user a new business-scoped ID,
// which must lead to the same conversation.
func TestNewUserIDKeepsTheConversation(t *testing.T) {
	b := newTestBot(t, Config{})
	var threads []string
	b.chat.OnDirectMessage(func(_ context.Context, th *chat.Thread, _ *chat.Message) error {
		threads = append(threads, th.ID())
		return nil
	})
	from := func(messageID, userID string) {
		b.mustServeValue(map[string]any{
			"metadata": map[string]any{"phone_number_id": "1234567890"},
			"contacts": []any{map[string]any{"profile": map[string]any{"name": "Alice"}, "user_id": userID}},
			"messages": []any{map[string]any{"id": messageID, "from_user_id": userID, "timestamp": "1766300000", "type": "text", "text": map[string]any{"body": "hi"}}},
		})
	}
	from("wamid.1", "US.old")
	b.mustServe(mustJSON(map[string]any{
		"object": "whatsapp_business_account",
		"entry": []any{map[string]any{"id": "waba", "changes": []any{map[string]any{"field": "user_id_update", "value": map[string]any{
			"metadata":       map[string]any{"phone_number_id": "1234567890"},
			"user_id_update": []any{map[string]any{"user_id": map[string]any{"previous": "US.old", "current": "US.new"}}, map[string]any{}},
		}}}}},
	}))
	from("wamid.2", "US.new")
	if len(threads) != 2 || threads[0] != threads[1] {
		t.Errorf("threads = %q", threads)
	}
	if dm, err := b.adapter.OpenDM(t.Context(), "US.new"); err != nil || dm != threads[0] {
		t.Errorf("OpenDM = %q, %v", dm, err)
	}
	if err := b.adapter.AddReaction(t.Context(), threads[0], "wamid.2", chat.EmojiHeart); err != nil {
		t.Fatal(err)
	}
	if calls := b.api.callsTo(messages); calls[0].Body["recipient"] != "US.new" {
		t.Errorf("sent to %v", calls[0].Body)
	}
}

func TestAttachments(t *testing.T) {
	gone := errors.New("gone")
	fetch := func(data string, err error) func(context.Context) (io.ReadCloser, error) {
		return func(context.Context) (io.ReadCloser, error) { return io.NopCloser(strings.NewReader(data)), err }
	}
	tests := []struct {
		name string
		att  chat.Attachment
		kind string // "" when it must be refused
		err  error
	}{
		{"uploaded", chat.Attachment{Name: "a.png", Fetch: fetch("PNG", nil)}, "image", nil},
		{"by link", chat.Attachment{Type: chat.AttachmentVideo, URL: "https://x.test/a"}, "video", nil},
		{"audio by link", chat.Attachment{Type: chat.AttachmentAudio, URL: "https://x.test/a"}, "audio", nil},
		{"image by link", chat.Attachment{Type: chat.AttachmentImage, URL: "https://x.test/a"}, "image", nil},
		{"file by link", chat.Attachment{Type: chat.AttachmentFile, URL: "https://x.test/a.png"}, "document", nil},
		{"known by its extension", chat.Attachment{URL: "https://x.test/a.mp4?token=1"}, "video", nil},
		{"known by its MIME type", chat.Attachment{MIMEType: "image/jpeg", URL: "https://x.test/a"}, "image", nil},
		{"without data", chat.Attachment{Name: "a.png"}, "", nil},
		{"insecure link", chat.Attachment{URL: "http://x.test/a.png"}, "", nil},
		{"empty", chat.Attachment{Name: "a.png", Fetch: fetch("", nil)}, "", nil},
		{"failing", chat.Attachment{Name: "a.png", Fetch: fetch("", gone)}, "", gone},
		{"too large", chat.Attachment{Name: "a.png", Fetch: fetch(strings.Repeat("x", 6<<20), nil)}, "", ErrMediaTooLarge},
		{"too large by link", chat.Attachment{MIMEType: "image/png", URL: "https://x.test/a", Size: 6 << 20}, "", ErrMediaTooLarge},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := newTestBot(t, Config{})
			_, err := b.adapter.PostMessage(t.Context(), alice, chat.PostableMessage{Attachments: []chat.Attachment{tt.att}, Body: chat.TextBody("see")})
			if tt.kind == "" {
				if err == nil || tt.err != nil && !errors.Is(err, tt.err) {
					t.Errorf("error = %v, want %v", err, tt.err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			sent := false
			for _, c := range b.api.callsTo(messages) {
				sent = sent || c.Body["type"] == tt.kind
			}
			if !sent {
				t.Errorf("no %s in %v", tt.kind, b.api.callsTo(messages))
			}
		})
	}
}

func TestThreadInfo(t *testing.T) {
	b := newTestBot(t, Config{})
	info, err := b.adapter.FetchThread(t.Context(), alice)
	if err != nil {
		t.Fatal(err)
	}
	if info.ChannelID != alice || !info.IsDM || info.Metadata["userWaId"] != "15551234567" {
		t.Errorf("info = %+v", info)
	}
	if page, err := b.adapter.FetchMessages(t.Context(), alice, chat.FetchOptions{}); err != nil || len(page.Messages) != 0 {
		t.Errorf("messages = %+v, %v", page, err)
	}
	for name, call := range map[string]func(id string) error{
		"FetchThread": func(id string) error { _, err := b.adapter.FetchThread(t.Context(), id); return err },
		"FetchMessages": func(id string) error {
			_, err := b.adapter.FetchMessages(t.Context(), id, chat.FetchOptions{})
			return err
		},
		"ChannelID":  func(id string) error { _, err := b.adapter.ChannelID(id); return err },
		"OpenDM":     func(id string) error { _, err := b.adapter.OpenDM(t.Context(), id); return err },
		"MarkAsRead": func(id string) error { return b.adapter.MarkAsRead(t.Context(), id, "wamid.1") },
	} {
		if err := call("slack:C1:1"); !errors.Is(err, chat.ErrInvalidThreadID) {
			t.Errorf("%s of a Slack thread = %v", name, err)
		}
	}
}

func TestToMarkdown(t *testing.T) {
	if got := markdown.PlainText(markdown.Parse(ToMarkdown("*bold* and ~gone~"))); got != "bold and gone" {
		t.Errorf("ToMarkdown reads %q", got)
	}
}
