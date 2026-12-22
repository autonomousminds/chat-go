package twitch

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/card"
	"github.com/autonomousminds/chat-go/markdown"
)

func TestConversations(t *testing.T) {
	b := newTestBot(t, Config{})
	ctx := t.Context()
	whispers, err := b.adapter.OpenDM(ctx, "42")
	if err != nil || whispers != (ThreadID{Whisper: true, UserID: "42"}).String() {
		t.Fatalf("OpenDM = %q, %v", whispers, err)
	}
	for _, tt := range []struct {
		thread     string
		dm         bool
		visibility chat.ChannelVisibility
		key, value string
	}{
		{"twitch:1234", false, chat.VisibilityExternal, "broadcasterUserId", "1234"},
		{whispers, true, chat.VisibilityPrivate, "userId", "42"},
	} {
		if channel, err := b.adapter.ChannelID(tt.thread); err != nil || channel != tt.thread {
			t.Errorf("ChannelID(%q) = %q, %v", tt.thread, channel, err)
		}
		info, err := b.adapter.FetchThread(ctx, tt.thread)
		if err != nil {
			t.Fatal(err)
		}
		if info.IsDM != tt.dm || info.Visibility != tt.visibility || info.Metadata[tt.key] != tt.value {
			t.Errorf("FetchThread(%q) = %+v", tt.thread, info)
		}
		if page, err := b.adapter.FetchMessages(ctx, tt.thread, chat.FetchOptions{}); err != nil || len(page.Messages) != 0 {
			t.Errorf("FetchMessages(%q) = %+v, %v", tt.thread, page, err)
		}
	}
	for name, call := range map[string]func(id string) error{
		"OpenDM":        func(string) error { _, err := b.adapter.OpenDM(ctx, "a:b"); return err },
		"ChannelID":     func(id string) error { _, err := b.adapter.ChannelID(id); return err },
		"FetchThread":   func(id string) error { _, err := b.adapter.FetchThread(ctx, id); return err },
		"FetchMessages": func(id string) error { _, err := b.adapter.FetchMessages(ctx, id, chat.FetchOptions{}); return err },
		"PostMessage":   func(id string) error { _, err := b.adapter.PostMessage(ctx, id, chat.Text("hi")); return err },
	} {
		if err := call("slack:C1"); !errors.Is(err, chat.ErrInvalidThreadID) {
			t.Errorf("%s with a bad ID: %v", name, err)
		}
	}
}

func TestBodies(t *testing.T) {
	b := newTestBot(t, Config{})
	ctx := t.Context()
	for _, tt := range []struct {
		body chat.PostableMessage
		want string
	}{
		{chat.Text("hi {{emoji:wave}}"), "hi 👋"},
		{chat.FromAST(markdown.Parse("**bold**\n\nnext")), RenderMarkdown(markdown.Parse("**bold**\n\nnext"))},
		{chat.CardMessage(&card.Card{Title: "Deploy", Children: []card.Child{
			card.Text{Content: "Ready"},
			card.Divider{},
			card.Section{card.Text{Content: "Inside"}, card.Divider{}},
			card.Fields{{Label: "Env", Value: "prod"}},
			card.Image{URL: "https://x.dev/i.png"},
			card.Link{Label: "https://x.dev", URL: "https://x.dev"},
			card.Actions{card.LinkButton{Label: "Open", URL: "https://x.dev/o"}, card.Button{ID: "ok", Label: "OK"}},
			card.Table{Headers: []string{"A", ""}, Rows: [][]string{{"1", "2"}, {"", " "}}},
		}}), "Deploy · Ready · Inside · Env: prod · https://x.dev/i.png · https://x.dev · Open: https://x.dev/o · A: 1, 2"},
	} {
		if _, err := b.adapter.PostMessage(ctx, "twitch:1234", tt.body); err != nil {
			t.Fatal(err)
		}
		posts := b.api.callsTo("POST /chat/messages")
		if got := posts[len(posts)-1].Body["message"]; got != tt.want {
			t.Errorf("sent %q, want %q", got, tt.want)
		}
	}
	sent := len(b.api.callsTo("POST /chat/messages"))
	for _, blank := range []chat.PostableMessage{chat.Text(" "), chat.Markdown("\n")} {
		if _, err := b.adapter.PostMessage(ctx, "twitch:1234", blank); err != nil {
			t.Errorf("blank message: %v", err)
		}
	}
	if _, err := b.adapter.PostMessage(ctx, "twitch:1234", chat.FromAST(markdown.Parse(""))); !errors.Is(err, ErrEmptyMessage) {
		t.Errorf("empty tree: %v", err)
	}
	if _, err := b.adapter.PostMessage(ctx, "twitch:1234", chat.NativeMessage("raw", "")); !errors.Is(err, chat.ErrNotSupported) {
		t.Errorf("native message: %v", err)
	}
	if n := len(b.api.callsTo("POST /chat/messages")); n != sent {
		t.Errorf("%d messages reached Twitch that should not have", n-sent)
	}
}

func TestUnknownNotifications(t *testing.T) {
	b := newTestBot(t, Config{})
	b.chat.OnMessage(nil, func(context.Context, *chat.Thread, *chat.Message) error {
		t.Error("an event of an unknown shape became a message")
		return nil
	})
	b.mustServe(notification("channel.chat.message", map[string]any{"message_id": "m1"}))
	b.mustServe(notification("user.whisper.message", map[string]any{"whisper_id": "w1"}))
	b.mustServe(notification("channel.follow", map[string]any{"user_id": "1"}))
}

func TestDamagedRawMessages(t *testing.T) {
	for _, data := range []string{
		`[]`,
		`{"kind":"poll","event":{}}`,
		`{"kind":"chat","event":{},"receivedAt":"yesterday"}`,
		`{"kind":"chat","event":[]}`,
	} {
		if err := json.Unmarshal([]byte(data), &RawMessage{}); err == nil {
			t.Errorf("%s was read", data)
		}
	}
	if _, err := New(Config{}).ParseMessage(&RawMessage{}); !errors.Is(err, ErrInvalidRaw) {
		t.Errorf("empty raw message: %v", err)
	}
}

func TestErrorTexts(t *testing.T) {
	for _, tt := range []struct {
		err  error
		want string
	}{
		{&APIError{Op: "send", StatusCode: 403, Message: "banned"}, "twitch: send: HTTP 403: banned"},
		{&APIError{Op: "send", StatusCode: 500}, "twitch: send: HTTP 500"},
		{&DroppedError{Code: "msg_duplicate", Message: "Sent twice."}, "twitch: Twitch dropped the chat message: Sent twice. (msg_duplicate)"},
		{&DroppedError{}, "twitch: Twitch dropped the chat message: no reason given"},
	} {
		if got := tt.err.Error(); got != tt.want {
			t.Errorf("got %q, want %q", got, tt.want)
		}
	}
}
