package messenger

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/card"
	"github.com/autonomousminds/chat-go/markdown"
)

func TestConversations(t *testing.T) {
	ctx := t.Context()
	b := newTestBot(t, Config{})
	dm, err := b.adapter.OpenDM(ctx, "USER1")
	if err != nil {
		t.Fatal(err)
	}
	if channel, err := b.adapter.ChannelID(dm); err != nil || channel != dm {
		t.Errorf("ChannelID = %q, %v", channel, err)
	}
	info, err := b.adapter.FetchThread(ctx, dm)
	if err != nil {
		t.Fatal(err)
	}
	if info.ChannelName != "Alice Smith" || !info.IsDM {
		t.Errorf("thread = %+v", info)
	}
	if page, err := b.adapter.FetchMessages(ctx, dm, chat.FetchOptions{}); err != nil || len(page.Messages) != 0 {
		t.Errorf("messages = %+v, %v", page, err)
	}
	// Messenger tells nothing about some people, such as those who left.
	if info, err := b.adapter.FetchThread(ctx, "messenger:GONE"); err != nil || info.ChannelName != "GONE" {
		t.Errorf("unknown person = %+v, %v", info, err)
	}
	for name, call := range map[string]func(id string) error{
		"OpenDM":        func(string) error { _, err := b.adapter.OpenDM(ctx, "a:b"); return err },
		"ChannelID":     func(id string) error { _, err := b.adapter.ChannelID(id); return err },
		"FetchThread":   func(id string) error { _, err := b.adapter.FetchThread(ctx, id); return err },
		"FetchMessages": func(id string) error { _, err := b.adapter.FetchMessages(ctx, id, chat.FetchOptions{}); return err },
	} {
		if err := call("slack:C1:1"); !errors.Is(err, chat.ErrInvalidThreadID) {
			t.Errorf("%s of a bad ID = %v", name, err)
		}
	}
}

func TestIncomingAttachmentTypes(t *testing.T) {
	b := newTestBot(t, Config{})
	var got *chat.Message
	b.chat.OnDirectMessage(func(_ context.Context, _ *chat.Thread, m *chat.Message) error { got = m; return nil })
	event := textEvent("mid.1", "look")
	var files []any
	for _, kind := range []string{"image", "video", "audio", "file"} {
		files = append(files, map[string]any{"type": kind, "payload": map[string]any{"url": "https://cdn.test/" + kind}})
	}
	event["message"].(map[string]any)["attachments"] = files
	b.mustServe(pageWebhook(event))
	if got == nil || len(got.Attachments) != 4 {
		t.Fatalf("message = %+v", got)
	}
	want := []chat.AttachmentType{chat.AttachmentImage, chat.AttachmentVideo, chat.AttachmentAudio, chat.AttachmentFile}
	for i, att := range got.Attachments {
		if att.Type != want[i] {
			t.Errorf("attachment %d is a %s, want %s", i, att.Type, want[i])
		}
		if _, err := att.Fetch(t.Context()); err == nil {
			t.Errorf("a file on a host that is not Meta's was downloaded: %s", att.URL)
		}
	}
	if att := b.adapter.RehydrateAttachment(chat.Attachment{Name: "a"}); att.Fetch != nil {
		t.Error("an attachment without a URL can be fetched")
	}
}

func TestCardAsText(t *testing.T) {
	options := []card.Option{{Label: "One", Value: "1"}}
	c := &card.Card{Title: "Report", Subtitle: "Weekly", ImageURL: "https://x.test/a.png", Children: []card.Child{
		card.Text{Content: "All good"},
		card.Fields{{Label: "Owner", Value: "Alice"}},
		card.Section{card.Text{Content: "Inside"}},
		card.Table{Headers: []string{"A"}, Rows: [][]string{{"1"}}},
		card.Image{URL: "https://x.test/b.png", Alt: "Chart"},
		card.Link{Label: "Docs", URL: "https://x.test"},
		card.Divider{},
		card.Actions{
			card.Button{ID: "ok", Label: "OK"}, card.LinkButton{Label: "Open", URL: "https://x.test/o"},
			card.Select{ID: "s", Label: "Pick", Options: options}, card.RadioSelect{ID: "r", Label: "Choose", Options: options},
			card.Checkboxes{ID: "c", Label: "Tick", Options: options},
		},
	}}
	b := newTestBot(t, Config{})
	if _, err := b.adapter.PostMessage(t.Context(), "messenger:USER1", chat.CardMessage(c)); err != nil {
		t.Fatal(err)
	}
	var sent strings.Builder
	for _, call := range b.api.callsTo("/v25.0/me/messages") {
		sent.WriteString(mustJSON(call.Body))
	}
	for _, want := range []string{"Report", "Weekly", "All good", "Owner", "Alice", "Inside", "Docs", "https://x.test/o"} {
		if !strings.Contains(sent.String(), want) {
			t.Errorf("no %q in %s", want, sent.String())
		}
	}
}

func TestBodiesAsText(t *testing.T) {
	b := newTestBot(t, Config{})
	for _, m := range []chat.PostableMessage{
		chat.Text("hello *you* {{emoji:rocket}}"),
		chat.FromAST(markdown.Doc(markdown.P(markdown.T("from a tree")))),
	} {
		if _, err := b.adapter.PostMessage(t.Context(), "messenger:USER1", m); err != nil {
			t.Fatal(err)
		}
	}
	var got []string
	for _, call := range b.api.callsTo("/v25.0/me/messages") {
		got = append(got, call.Body["message"].(map[string]any)["text"].(string))
	}
	if !slices.Equal(got, []string{"hello *you* 🚀", "from a tree"}) {
		t.Errorf("sent %q", got)
	}
}
