package whatsapp

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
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
	"github.com/autonomousminds/chat-go/internal/oneshot"
	"github.com/autonomousminds/chat-go/internal/utf16"
	"github.com/autonomousminds/chat-go/markdown"
	"github.com/autonomousminds/chat-go/state/memory"
)

func TestThreadIDRoundTrip(t *testing.T) {
	id := ThreadID{PhoneNumberID: "1234567890", UserID: "15551234567"}
	if got := id.String(); got != "whatsapp:1234567890:15551234567" {
		t.Errorf("String() = %q", got)
	}
	back, err := DecodeThreadID(id.String())
	if err != nil || back != id {
		t.Errorf("DecodeThreadID = %+v, %v", back, err)
	}
	for _, bad := range []string{"slack:C1:2", "whatsapp:", "whatsapp:1", "whatsapp::2", "whatsapp:1:2:3"} {
		if _, err := DecodeThreadID(bad); !errors.Is(err, chat.ErrInvalidThreadID) {
			t.Errorf("DecodeThreadID(%q) error = %v", bad, err)
		}
	}
	b := newTestBot(t, Config{})
	if _, err := b.adapter.PostMessage(t.Context(), "whatsapp:../evil:1555", chat.Text("x")); !errors.Is(err, chat.ErrInvalidThreadID) {
		t.Errorf("non-numeric phone number ID: error = %v", err)
	}
}

func TestSubscriptionChallenge(t *testing.T) {
	b := newTestBot(t, Config{})
	get := func(query string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		b.chat.Webhook("whatsapp").ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/webhook?"+query, nil))
		return w
	}
	if w := get("hub.mode=subscribe&hub.verify_token=verify-me&hub.challenge=42"); w.Code != 200 || w.Body.String() != "42" {
		t.Errorf("valid challenge: %d %q", w.Code, w.Body.String())
	}
	if w := get("hub.mode=subscribe&hub.verify_token=wrong&hub.challenge=42"); w.Code != http.StatusForbidden {
		t.Errorf("wrong token: status %d", w.Code)
	}
}

func TestBadSignatureIsRejected(t *testing.T) {
	b := newTestBot(t, Config{})
	body := webhook(textMessage("wamid.1", "hello"))
	r := httptest.NewRequest(http.MethodPost, "/webhook", strings.NewReader(body))
	r.Header.Set("X-Hub-Signature-256", meta.Sign([]byte(body), "not-the-secret"))
	w := httptest.NewRecorder()
	b.chat.Webhook("whatsapp").ServeHTTP(w, r)
	if w.Code != http.StatusUnauthorized {
		t.Errorf("status %d, want 401", w.Code)
	}
}

func TestMessageGetsAReply(t *testing.T) {
	b := newTestBot(t, Config{})
	var got *chat.Message
	b.chat.OnDirectMessage(func(ctx context.Context, th *chat.Thread, m *chat.Message) error {
		got = m
		if err := th.StartTyping(ctx, ""); err != nil {
			return err
		}
		_, err := th.Post(ctx, chat.Markdown("Hi **there** {{emoji:wave}}"))
		return err
	})
	b.mustServe(webhook(textMessage("wamid.1", "hello *world*")))
	if got == nil {
		t.Fatal("handler did not run")
	}
	if got.Text != "hello world" || got.ThreadID != "whatsapp:1234567890:15551234567" {
		t.Errorf("message %q in %s", got.Text, got.ThreadID)
	}
	if got.Author.UserName != "Alice" || got.Author.FullName != "Alice" || got.Author.IsMe {
		t.Errorf("author = %+v", got.Author)
	}
	sends := b.api.callsTo("/v25.0/1234567890/messages")
	if len(sends) != 2 {
		t.Fatalf("%d calls, want typing and a message: %v", len(sends), sends)
	}
	typing := sends[0].Body
	if typing["status"] != "read" || typing["message_id"] != "wamid.1" || typing["typing_indicator"] == nil {
		t.Errorf("typing = %v", typing)
	}
	msg := sends[1].Body
	if msg["to"] != "15551234567" || msg["type"] != "text" || msg["text"].(map[string]any)["body"] != "Hi *there* 👋" {
		t.Errorf("message = %v", msg)
	}
	if sends[1].Auth != "Bearer token" {
		t.Errorf("Authorization = %q", sends[1].Auth)
	}

	// Outside a handler, typing finds the user's message in the history.
	if err := b.adapter.StartTyping(t.Context(), got.ThreadID, chat.TypingOptions{}); err != nil {
		t.Fatal(err)
	}
	sends = b.api.callsTo("/v25.0/1234567890/messages")
	if last := sends[len(sends)-1].Body; last["message_id"] != "wamid.1" || last["typing_indicator"] == nil {
		t.Errorf("typing from history = %v", last)
	}
}

func TestLongTextIsSplit(t *testing.T) {
	b := newTestBot(t, Config{})
	para := strings.Repeat("a", 3000)
	if _, err := b.adapter.PostMessage(t.Context(), "whatsapp:1234567890:15551234567", chat.Text(para+"\n\n"+para)); err != nil {
		t.Fatal(err)
	}
	sends := b.api.callsTo("/v25.0/1234567890/messages")
	if len(sends) != 2 {
		t.Fatalf("%d messages, want 2", len(sends))
	}
	for _, s := range sends {
		if body := s.Body["text"].(map[string]any)["body"]; body != para {
			t.Errorf("piece of %d characters", len(body.(string)))
		}
	}
}

func TestFailureHalfwayReturnsWhatWasSent(t *testing.T) {
	b := newTestBot(t, Config{})
	b.api.failFrom = 2
	const thread = "whatsapp:1234567890:15551234567"
	sent, err := b.adapter.PostMessage(t.Context(), thread, chat.Text(strings.Repeat("word ", 1000)))
	if err == nil || !strings.Contains(err.Error(), "message 2 of 2") || sent == nil || sent.ID != "wamid.sent1" ||
		sent.Delivered == nil || *sent.Delivered != strings.TrimSpace(strings.Repeat("word ", 819)) {
		t.Errorf("text: sent %+v, error %v", sent, err)
	}
	b.api.next = 0
	sent, err = b.adapter.PostMessage(t.Context(), thread, chat.PostableMessage{Body: chat.TextBody("both"), Files: []chat.FileUpload{
		{Filename: "a.pdf", Data: []byte("%PDF")}, {Filename: "b.pdf", Data: []byte("%PDF")},
	}})
	if err == nil || !strings.Contains(err.Error(), "file 2 of 2") || sent == nil || sent.ID != "wamid.sent1" || sent.Delivered == nil || *sent.Delivered != "both" {
		t.Errorf("files: sent %+v, error %v", sent, err)
	}
	if _, err := b.adapter.PostMessage(t.Context(), thread, chat.Text(" \n")); !errors.Is(err, ErrEmptyMessage) {
		t.Errorf("blank text: %v", err)
	}
}

func TestLongCardWhoseButtonsAreRefused(t *testing.T) {
	b := newTestBot(t, Config{})
	long := strings.TrimSpace(strings.Repeat("word ", 300))
	c := chat.CardMessage(&card.Card{Children: []card.Child{card.Text{Content: long}, card.Actions{card.Button{ID: "ok", Label: "OK"}}}})
	sent, err := b.adapter.PostMessage(t.Context(), "whatsapp:1234567890:15551234567", c)
	if err != nil || sent.ID == "" || sent.Delivered != nil {
		t.Fatalf("sent %+v, %v; want the message with the buttons", sent, err)
	}
	b.api.failFrom = 4 // the buttons of the second card
	sent, err = b.adapter.PostMessage(t.Context(), "whatsapp:1234567890:15551234567", c)
	if err == nil || sent == nil || sent.Delivered == nil || !strings.Contains(*sent.Delivered, "word word") {
		t.Errorf("sent %+v, %v; want an error and the text that was delivered", sent, err)
	}
}

func TestLongCardTextIsSentBeforeItsButtons(t *testing.T) {
	b := newTestBot(t, Config{})
	long := strings.TrimSpace(strings.Repeat("word ", 300))
	_, err := b.adapter.PostMessage(t.Context(), "whatsapp:1234567890:15551234567", chat.CardMessage(&card.Card{Children: []card.Child{
		card.Text{Content: long}, card.Actions{card.Button{ID: "ok", Label: "OK"}},
	}}))
	if err != nil {
		t.Fatal(err)
	}
	sends := b.api.callsTo("/v25.0/1234567890/messages")
	if len(sends) != 2 || sends[0].Body["text"].(map[string]any)["body"] != long {
		t.Fatalf("sends = %+v", sends)
	}
	if got := mustJSON(sends[1].Body["interactive"].(map[string]any)["body"]); got != `{"text":"Please choose an option"}` {
		t.Errorf("body = %s", got)
	}
}

func TestSplitText(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want []int // piece lengths
	}{
		{"short", "hello", []int{5}},
		{"paragraph break", strings.Repeat("a", 3000) + "\n\n" + strings.Repeat("b", 2000), []int{3000, 2000}},
		{"line break", strings.Repeat("a", 3000) + "\n" + strings.Repeat("b", 2000), []int{3000, 2000}},
		{"early break ignored", strings.Repeat("a", 100) + "\n\n" + strings.Repeat("b", 5000), []int{4096, 1006}},
		{"hard cut", strings.Repeat("x", 9000), []int{4096, 4096, 808}},
	}
	for _, tt := range tests {
		got := SplitText(tt.in)
		lens := make([]int, len(got))
		for i, g := range got {
			lens[i] = len(g)
		}
		if !slices.Equal(lens, tt.want) {
			t.Errorf("%s: pieces %v, want %v", tt.name, lens, tt.want)
		}
	}
}

func TestCardSendsReplyButtonsAndPressRoutesBack(t *testing.T) {
	b := newTestBot(t, Config{})
	var got *chat.ActionEvent
	b.chat.OnAction("approve", func(ctx context.Context, e *chat.ActionEvent) error {
		got = e
		if err := e.Thread.MarkAsRead(ctx, ""); err != nil {
			return err
		}
		return e.Thread.StartTyping(ctx, "")
	})
	_, err := b.adapter.PostMessage(t.Context(), "whatsapp:1234567890:15551234567", chat.CardMessage(&card.Card{
		Title:    "Deploy?",
		Children: []card.Child{card.Text{Content: "Ship v2"}, card.Actions{card.Button{ID: "approve", Label: "Approve", Value: "v2"}}},
	}))
	if err != nil {
		t.Fatal(err)
	}
	sent := b.api.callsTo("/v25.0/1234567890/messages")[0].Body
	interactive := sent["interactive"].(map[string]any)
	id := interactive["action"].(map[string]any)["buttons"].([]any)[0].(map[string]any)["reply"].(map[string]any)["id"].(string)
	if sent["type"] != "interactive" || interactive["type"] != "button" {
		t.Fatalf("sent %v", sent)
	}

	press := map[string]any{
		"id": "wamid.2", "from": "15551234567", "timestamp": "1766300000", "type": "interactive",
		"context":     map[string]any{"id": "wamid.card"},
		"interactive": map[string]any{"type": "button_reply", "button_reply": map[string]any{"id": id, "title": "Approve"}},
	}
	b.mustServe(webhook(press))
	first := got
	b.mustServe(webhook(press)) // Meta sending it again
	if got != first {
		t.Error("a press sent twice ran the handler twice")
	}
	if got == nil {
		t.Fatal("action handler did not run")
	}
	if got.Value != "v2" || got.MessageID != "wamid.card" || got.User.UserID != "15551234567" {
		t.Errorf("action = %+v", got)
	}
	// The read receipt and typing go on the press, a message from the user, not
	// on the card.
	calls := b.api.callsTo("/v25.0/1234567890/messages")
	if read := calls[len(calls)-2].Body; read["status"] != "read" || read["message_id"] != "wamid.2" {
		t.Errorf("read receipt %v, want one for the press", read)
	}
	if last := calls[len(calls)-1].Body; last["message_id"] != "wamid.2" || last["typing_indicator"] == nil {
		t.Errorf("typing request %v, want one on the press", last)
	}
}

// A press on a quick reply button of a template has the payload the template
// was sent with, not a callback of this package.
func TestTemplateButtonPress(t *testing.T) {
	b := newTestBot(t, Config{})
	var got *chat.ActionEvent
	b.chat.OnAction("confirm-7", func(ctx context.Context, e *chat.ActionEvent) error {
		got = e
		return e.Thread.MarkAsRead(ctx, "")
	})
	b.mustServe(webhook(map[string]any{
		"id": "wamid.2", "from": "15551234567", "timestamp": "1766300000", "type": "button",
		"context": map[string]any{"id": "wamid.template"},
		"button":  map[string]any{"payload": "confirm-7", "text": "Confirm"},
	}))
	if got == nil {
		t.Fatal("action handler did not run")
	}
	if got.Value != "Confirm" || got.MessageID != "wamid.template" || got.User.UserID != "15551234567" || got.Thread.ID() != "whatsapp:1234567890:15551234567" {
		t.Errorf("action = %+v", got)
	}
	calls := b.api.callsTo("/v25.0/1234567890/messages")
	if len(calls) != 1 || calls[0].Body["status"] != "read" || calls[0].Body["message_id"] != "wamid.2" {
		t.Errorf("read receipt %v, want one for the press", calls)
	}
}

func TestReactionsBothWays(t *testing.T) {
	b := newTestBot(t, Config{})
	var got []chat.ReactionEvent
	b.chat.OnReaction("", func(_ context.Context, e *chat.ReactionEvent) error {
		got = append(got, *e)
		return nil
	})
	for _, emoji := range []string{"👍", ""} {
		b.mustServe(webhook(map[string]any{
			"id": "wamid.r", "from": "15551234567", "timestamp": "1766300000", "type": "reaction",
			"reaction": map[string]any{"message_id": "wamid.bot", "emoji": emoji},
		}))
	}
	if len(got) != 2 || got[0].Emoji != chat.Emoji("thumbs_up") || !got[0].Added || got[1].Added || got[0].MessageID != "wamid.bot" {
		t.Errorf("reactions = %+v", got)
	}

	if err := b.adapter.AddReaction(t.Context(), "whatsapp:1234567890:15551234567", "wamid.1", "thumbs_up"); err != nil {
		t.Fatal(err)
	}
	if err := b.adapter.RemoveReaction(t.Context(), "whatsapp:1234567890:15551234567", "wamid.1", "thumbs_up"); err != nil {
		t.Fatal(err)
	}
	calls := b.api.callsTo("/v25.0/1234567890/messages")
	if r := calls[0].Body["reaction"].(map[string]any); r["emoji"] != "👍" || r["message_id"] != "wamid.1" {
		t.Errorf("add = %v", r)
	}
	if r := calls[1].Body["reaction"].(map[string]any); r["emoji"] != "" {
		t.Errorf("remove = %v", r)
	}
}

func TestUsernameUsersAreAddressedByUserID(t *testing.T) {
	b := newTestBot(t, Config{})
	var threadID string
	b.chat.OnDirectMessage(func(ctx context.Context, th *chat.Thread, m *chat.Message) error {
		threadID = th.ID()
		_, err := th.Post(ctx, chat.Text("hi"))
		return err
	})
	// A user who hides their number: no From, a business-scoped user ID.
	msg := textMessage("wamid.1", "hello")
	delete(msg, "from")
	msg["from_user_id"] = "US.123abc"
	b.mustServeValue(map[string]any{
		"messaging_product": "whatsapp",
		"metadata":          map[string]any{"display_phone_number": "15550000000", "phone_number_id": "1234567890"},
		"contacts":          []any{map[string]any{"profile": map[string]any{"name": "Bob", "username": "bob"}, "user_id": "US.123abc"}},
		"messages":          []any{msg},
	})
	if threadID != "whatsapp:1234567890:US.123abc" {
		t.Fatalf("thread = %q", threadID)
	}
	sent := b.api.callsTo("/v25.0/1234567890/messages")[0].Body
	if sent["recipient"] != "US.123abc" || sent["to"] != nil {
		t.Errorf("sent to %v / %v", sent["to"], sent["recipient"])
	}

	// The user later shares their number: the thread keeps its ID, and
	// messages go to both identifiers.
	msg = textMessage("wamid.2", "again")
	msg["from_user_id"] = "US.123abc"
	b.mustServeValue(map[string]any{
		"messaging_product": "whatsapp",
		"metadata":          map[string]any{"display_phone_number": "15550000000", "phone_number_id": "1234567890"},
		"contacts":          []any{map[string]any{"profile": map[string]any{"name": "Bob"}, "user_id": "US.123abc", "wa_id": "15551234567"}},
		"messages":          []any{msg},
	})
	if threadID != "whatsapp:1234567890:US.123abc" {
		t.Errorf("thread after sharing the number = %q", threadID)
	}
	sent = b.api.callsTo("/v25.0/1234567890/messages")[1].Body
	if sent["recipient"] != "US.123abc" || sent["to"] != "15551234567" {
		t.Errorf("sent to %v / %v", sent["to"], sent["recipient"])
	}
}

func TestChangedNumberIsUnlinked(t *testing.T) {
	b := newTestBot(t, Config{})
	var threadID string
	b.chat.OnDirectMessage(func(ctx context.Context, th *chat.Thread, m *chat.Message) error {
		threadID = th.ID()
		_, err := th.Post(ctx, chat.Text("hi"))
		return err
	})
	from := func(id, phone, userID string) {
		t.Helper()
		msg := textMessage(id, "hello")
		msg["from"] = phone
		contact := map[string]any{"profile": map[string]any{"name": "Someone"}, "wa_id": phone}
		if userID != "" {
			contact["user_id"] = userID
		}
		b.mustServeValue(map[string]any{
			"messaging_product": "whatsapp",
			"metadata":          map[string]any{"display_phone_number": "15550000000", "phone_number_id": "1234567890"},
			"contacts":          []any{contact},
			"messages":          []any{msg},
		})
	}
	const owner = "whatsapp:1234567890:15551111111"
	from("wamid.1", "15551111111", "")
	if threadID != owner {
		t.Fatalf("thread = %q", threadID)
	}
	// The owner moves to a new number.
	b.mustServeValue(map[string]any{
		"messaging_product": "whatsapp",
		"metadata":          map[string]any{"display_phone_number": "15550000000", "phone_number_id": "1234567890"},
		"messages": []any{map[string]any{
			"id": "wamid.2", "from": "15551111111", "timestamp": "1766300000", "type": "system",
			"system": map[string]any{"body": "User changed from 15551111111 to 15552222222", "wa_id": "15552222222", "type": "user_changed_number"},
		}},
	})
	if _, err := b.adapter.OpenDM(t.Context(), "15551111111"); !errors.Is(err, ErrNumberRetired) {
		t.Errorf("OpenDM of the old number: %v", err)
	}
	if id, err := b.adapter.OpenDM(t.Context(), "15552222222"); id != owner || err != nil {
		t.Errorf("OpenDM of the new number = %q, %v", id, err)
	}
	from("wamid.3", "15552222222", "")
	if threadID != owner {
		t.Errorf("the owner's new number reached %q", threadID)
	}
	if sent := b.api.callsTo("/v25.0/1234567890/messages"); sent[len(sent)-1].Body["to"] != "15552222222" {
		t.Errorf("reply went to %v", sent[len(sent)-1].Body["to"])
	}

	// Someone new gets the old number: a conversation of their own.
	from("wamid.4", "15551111111", "US.newcomer")
	if threadID != "whatsapp:1234567890:US.newcomer" {
		t.Errorf("the old number's next user reached %q", threadID)
	}
	if sent := b.api.callsTo("/v25.0/1234567890/messages"); sent[len(sent)-1].Body["to"] != "15551111111" {
		t.Errorf("reply went to %v", sent[len(sent)-1].Body["to"])
	}
	if id, err := b.adapter.OpenDM(t.Context(), "15551111111"); id != "whatsapp:1234567890:US.newcomer" || err != nil {
		t.Errorf("OpenDM of the reassigned number = %q, %v", id, err)
	}
	from("wamid.5", "15552222222", "")
	if threadID != owner {
		t.Errorf("the owner reached %q", threadID)
	}
}

// Without the state store the adapter cannot tell whose a number is by now: it
// sends nothing and asks WhatsApp for the message again.
func TestChangedNumberDuringAStateOutage(t *testing.T) {
	b := newTestBot(t, Config{})
	var threads []string
	b.chat.OnDirectMessage(func(_ context.Context, th *chat.Thread, _ *chat.Message) error {
		threads = append(threads, th.ID())
		return nil
	})
	changed := webhook(map[string]any{
		"id": "wamid.2", "from": "15551234567", "timestamp": "1766300000", "type": "system",
		"system": map[string]any{"wa_id": "15559999999", "type": "user_changed_number"},
	})
	const owner = "whatsapp:1234567890:15551234567"
	b.mustServe(webhook(textMessage("wamid.1", "hi")))

	b.state.down.Store(true)
	if status := b.serve(changed); status != http.StatusServiceUnavailable {
		t.Errorf("the change of number is answered %d during the outage", status)
	}
	b.state.down.Store(false)
	b.mustServe(changed)

	b.state.down.Store(true)
	next := webhook(textMessage("wamid.3", "who is this"))
	if status := b.serve(next); status != http.StatusServiceUnavailable {
		t.Errorf("the message of the number's next user is answered %d during the outage", status)
	}
	_, postErr := b.adapter.PostMessage(t.Context(), owner, chat.Text("your invoice"))
	_, templateErr := b.adapter.SendTemplate(t.Context(), owner, Template{Name: "a", Language: "en"})
	_, interactiveErr := b.adapter.SendInteractive(t.Context(), owner, &Interactive{Type: "list"})
	reactErr := b.adapter.AddReaction(t.Context(), owner, "wamid.1", chat.EmojiThumbsUp)
	for i, err := range []error{postErr, templateErr, interactiveErr, reactErr} {
		if !errors.Is(err, errStateDown) {
			t.Errorf("send %d during the outage: %v", i, err)
		}
	}
	if sent := b.api.callsTo("/v25.0/1234567890/messages"); len(sent) != 0 {
		t.Errorf("sent during the outage: %+v", sent)
	}

	b.state.down.Store(false)
	b.mustServe(next)
	if len(threads) != 2 || threads[1] == owner {
		t.Errorf("messages reached %q, want the second in a thread of its own", threads)
	}
	if _, err := b.adapter.PostMessage(t.Context(), owner, chat.Text("your invoice")); err != nil {
		t.Fatal(err)
	}
	if sent := b.api.callsTo("/v25.0/1234567890/messages"); sent[0].Body["to"] != "15559999999" {
		t.Errorf("the owner's message went to %v", sent[0].Body["to"])
	}
}

func TestChangedNumberWithoutUserIDs(t *testing.T) {
	b := newTestBot(t, Config{})
	var threadID string
	b.chat.OnDirectMessage(func(_ context.Context, th *chat.Thread, _ *chat.Message) error { threadID = th.ID(); return nil })
	send := func(m map[string]any) {
		t.Helper()
		b.mustServeValue(map[string]any{
			"messaging_product": "whatsapp",
			"metadata":          map[string]any{"display_phone_number": "15550000000", "phone_number_id": "1234567890"},
			"messages":          []any{m},
		})
	}
	m := textMessage("wamid.1", "hi")
	send(m)
	send(map[string]any{
		"id": "wamid.2", "from": "15551234567", "timestamp": "1766300000", "type": "system",
		"system": map[string]any{"wa_id": "15559999999", "type": "user_changed_number"},
	})
	send(textMessage("wamid.3", "who is this"))
	first, _ := strings.CutPrefix(threadID, "whatsapp:1234567890:15551234567~")
	if first == "" || first == threadID {
		t.Fatalf("the old number's next user reached %q", threadID)
	}
	newcomer := threadID
	send(textMessage("wamid.4", "me again"))
	if threadID != newcomer {
		t.Errorf("the newcomer's second message reached %q, not %q", threadID, newcomer)
	}
}

func TestMediaIsDownloadedAndSent(t *testing.T) {
	b := newTestBot(t, Config{})
	var att chat.Attachment
	b.chat.OnDirectMessage(func(ctx context.Context, th *chat.Thread, m *chat.Message) error {
		att = m.Attachments[0]
		_, err := th.Post(ctx, chat.PostableMessage{
			Body:  chat.MarkdownBody("Here it is"),
			Files: []chat.FileUpload{{Filename: "report.pdf", Data: []byte("%PDF")}},
		})
		return err
	})
	b.mustServe(webhook(map[string]any{
		"id": "wamid.img", "from": "15551234567", "timestamp": "1766300000", "type": "image",
		"image": map[string]any{"id": "media-1", "mime_type": "image/jpeg", "caption": "look"},
	}))
	if att.FetchMetadata["mediaId"] != "media-1" || att.Fetch == nil {
		t.Fatalf("attachment = %+v", att)
	}
	rc, err := att.Fetch(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	data, _ := io.ReadAll(rc)
	rc.Close()
	if string(data) != "JPEG" {
		t.Errorf("downloaded %q", data)
	}
	if up := b.api.callsTo("/v25.0/1234567890/media"); len(up) != 1 {
		t.Fatalf("%d uploads", len(up))
	}
	sent := b.api.callsTo("/v25.0/1234567890/messages")[0].Body
	doc := sent["document"].(map[string]any)
	if sent["type"] != "document" || doc["id"] != "uploaded-1" || doc["caption"] != "Here it is" || doc["filename"] != "report.pdf" {
		t.Errorf("sent %v", sent)
	}
}

func TestCardCaptionKeepsItsImages(t *testing.T) {
	b := newTestBot(t, Config{})
	b.chat.OnDirectMessage(func(ctx context.Context, th *chat.Thread, m *chat.Message) error {
		_, err := th.Post(ctx, chat.PostableMessage{
			Body: chat.CardBody{Card: &card.Card{Title: "Report", ImageURL: "https://x.dev/a.png", Children: []card.Child{
				card.Text{Content: "sales_total *final*"}, card.Image{URL: "https://x.dev/b.png", Alt: "Chart"},
			}}},
			Files: []chat.FileUpload{{Filename: "report.pdf", Data: []byte("%PDF")}},
		})
		return err
	})
	b.mustServe(webhook(map[string]any{
		"id": "wamid.1", "from": "15551234567", "timestamp": "1766300000", "type": "text", "text": map[string]any{"body": "hi"},
	}))
	sent := b.api.callsTo("/v25.0/1234567890/messages")[0].Body
	want := "*Report*\n\nhttps://x.dev/a.png\n\nsales_total _final_\n\nChart: https://x.dev/b.png"
	if got := sent["document"].(map[string]any)["caption"]; got != want {
		t.Errorf("caption = %q, want %q", got, want)
	}
}

func TestTableOfATreeLinesUpWithItsEmoji(t *testing.T) {
	b := newTestBot(t, Config{})
	root := markdown.Parse("| A | B |\n|---|---|\n| {{emoji:thumbs_up}} | 1 |")
	if _, err := b.adapter.PostMessage(t.Context(), "whatsapp:1234567890:15551234567", chat.PostableMessage{Body: chat.ASTBody{Root: root}}); err != nil {
		t.Fatal(err)
	}
	got := b.api.callsTo("/v25.0/1234567890/messages")[0].Body["text"].(map[string]any)["body"]
	if want := "```\nA | B\n--|--\n👍 | 1\n```"; got != want {
		t.Errorf("sent %q, want %q", got, want)
	}
	if cell := markdown.PlainText(root); !strings.Contains(cell, "{{emoji:thumbs_up}}") {
		t.Errorf("the caller's tree was changed to %q", cell)
	}
}

func TestMediaTypes(t *testing.T) {
	const docx = "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
	files := []struct{ name, mimeType, data, wantMIME, wantKind string }{
		{"a.DOCX", "", "PK", docx, "document"},
		{"a.csv", "", "a,b", "text/plain", "document"},
		{"a.m4a", "", "x", "audio/mp4", "audio"},
		{"a.wav", "audio/wav", "x", "audio/wav", "document"},
		{"image", "", "\x89PNG\r\n\x1a\n", "image/png", "image"},
		{"note", "", "hello", "text/plain", "document"},
		{"a.pdf", "application/octet-stream", "%PDF", "application/pdf", "document"},
		{"photo.png", "binary/octet-stream", "\x89PNG", "image/png", "image"},
		{"a", "image/jpg", "x", "image/jpeg", "image"},
		{"a", "audio/x-m4a", "x", "audio/mp4", "audio"},
		{"a", "audio/mp3", "x", "audio/mpeg", "audio"},
		{"a", "", "OggS\x00", "audio/ogg", "audio"},
		{"a.ogg", "application/ogg", "OggS\x00", "audio/ogg", "audio"},
	}
	for _, f := range files {
		mimeType := inferMIMEType(f.name, f.mimeType, []byte(f.data))
		if kind := MediaType(mimeType); mimeType != f.wantMIME || kind != f.wantKind {
			t.Errorf("%s is sent as %s %s, want %s %s", f.name, kind, mimeType, f.wantKind, f.wantMIME)
		}
	}
	for want, att := range map[string]chat.Attachment{
		"image":    {URL: "https://example.com/a.webp?sig=1"},
		"audio":    {Name: "a.mp3", MIMEType: "application/octet-stream"},
		"video":    {Name: "a.mp4", URL: "https://example.com/1"},
		"document": {Type: chat.AttachmentFile, Name: "a.png"},
	} {
		if got := attachmentMediaType(att); got != want {
			t.Errorf("attachment %+v is sent as %s, want %s", att, got, want)
		}
	}
	for _, att := range []chat.Attachment{
		{Type: chat.AttachmentImage, URL: "https://example.com/a.gif"},
		{Type: chat.AttachmentImage, Name: "a.GIF", URL: "https://example.com/1"},
		{Type: chat.AttachmentVideo, URL: "https://example.com/a.mov"},
		{Type: chat.AttachmentAudio, URL: "https://example.com/a.wav"},
	} {
		if got := attachmentMediaType(att); got != "document" {
			t.Errorf("attachment %+v is sent as %s, which WhatsApp cannot show", att, got)
		}
	}
}

func TestAttachmentsWithoutANameOrType(t *testing.T) {
	bytesOf := func(s string) func(context.Context) (io.ReadCloser, error) {
		return func(context.Context) (io.ReadCloser, error) { return io.NopCloser(strings.NewReader(s)), nil }
	}
	b := newTestBot(t, Config{})
	m := chat.PostableMessage{Attachments: []chat.Attachment{
		{Type: chat.AttachmentFile, URL: "https://example.com/files/report.pdf?sig=1"},
		{Type: chat.AttachmentImage, Fetch: bytesOf("GIF89a")},
		{Type: chat.AttachmentImage, Fetch: bytesOf("\x89PNG\r\n\x1a\n")},
	}}
	if _, err := b.adapter.PostMessage(t.Context(), "whatsapp:1234567890:15551234567", m); err != nil {
		t.Fatal(err)
	}
	sends := b.api.callsTo("/v25.0/1234567890/messages")
	if len(sends) != 3 || sends[1].Body["type"] != "document" || sends[2].Body["type"] != "image" {
		t.Fatalf("sends %+v", sends)
	}
	if name := sends[0].Body["document"].(map[string]any)["filename"]; name != "report.pdf" {
		t.Errorf("document is named %q", name)
	}
}

func TestFetchedMediaIsSentAsWhatItsBytesShow(t *testing.T) {
	const webm = "\x1a\x45\xdf\xa3\x42\x82\x84webm"
	const mp4 = "\x00\x00\x00\x18ftypM4A \x00\x00\x00\x00mp42isom"
	tests := []struct {
		kind             chat.AttachmentType
		data             string
		wantKind, wantAs string
	}{
		{chat.AttachmentVideo, webm, "document", "video/webm"},
		{chat.AttachmentAudio, "RIFF\x00\x00\x00\x00WAVE", "document", "audio/wave"},
		{chat.AttachmentAudio, mp4, "audio", "audio/mp4"},
		{chat.AttachmentAudio, "\xff\xfb\x90\x64\x00", "audio", "audio/mpeg"},
		{chat.AttachmentAudio, "OggS\x00", "audio", "audio/ogg"},
		{"", "\x89PNG\r\n\x1a\n", "image", "image/png"},
		{"", "%PDF-1.7", "document", "application/pdf"},
		{chat.AttachmentFile, "\x89PNG\r\n\x1a\n", "document", "image/png"},
	}
	for _, tt := range tests {
		b := newTestBot(t, Config{})
		m := chat.PostableMessage{Attachments: []chat.Attachment{{Type: tt.kind, MIMEType: "application/octet-stream", Fetch: func(context.Context) (io.ReadCloser, error) {
			return io.NopCloser(strings.NewReader(tt.data)), nil
		}}}}
		if _, err := b.adapter.PostMessage(t.Context(), "whatsapp:1234567890:15551234567", m); err != nil {
			t.Fatal(err)
		}
		uploadedAs := b.api.callsTo("/v25.0/1234567890/media")[0].FileType
		if kind := b.api.callsTo("/v25.0/1234567890/messages")[0].Body["type"]; kind != tt.wantKind || uploadedAs != tt.wantAs {
			t.Errorf("%s %q is sent as %v %s, want %s %s", tt.kind, tt.data, kind, uploadedAs, tt.wantKind, tt.wantAs)
		}
	}
}

func TestAudioTypedByItsContainerIsSentAsAudio(t *testing.T) {
	for mimeType, wantAs := range map[string]string{"application/ogg": "audio/ogg", "video/mp4": "audio/mp4"} {
		b := newTestBot(t, Config{})
		m := chat.PostableMessage{Attachments: []chat.Attachment{{Type: chat.AttachmentAudio, MIMEType: mimeType, Fetch: func(context.Context) (io.ReadCloser, error) {
			return io.NopCloser(strings.NewReader("x")), nil
		}}}}
		if _, err := b.adapter.PostMessage(t.Context(), "whatsapp:1234567890:15551234567", m); err != nil {
			t.Fatal(err)
		}
		uploadedAs := b.api.callsTo("/v25.0/1234567890/media")[0].FileType
		if kind := b.api.callsTo("/v25.0/1234567890/messages")[0].Body["type"]; kind != "audio" || uploadedAs != wantAs {
			t.Errorf("audio typed %s is sent as %v %s, want audio %s", mimeType, kind, uploadedAs, wantAs)
		}
	}
}

func TestDocumentsHaveAnExtension(t *testing.T) {
	b := newTestBot(t, Config{})
	m := chat.PostableMessage{
		Files: []chat.FileUpload{
			{Filename: "Release 1.2", MIMEType: "application/pdf", Data: []byte("%PDF")},
			{Filename: "data", MIMEType: "text/csv; charset=utf-8", Data: []byte("a,b")},
			{Filename: "a.log", MIMEType: "text/plain", Data: []byte("a")},
		},
		Attachments: []chat.Attachment{
			{Name: "Invoice", URL: "https://example.com/1.pdf"},
			{Name: "Q3 vs. plan", URL: "https://example.com/2", MIMEType: "application/pdf"},
			{Name: "Photo", URL: "https://example.com/3.jpg"},
		},
	}
	if _, err := b.adapter.PostMessage(t.Context(), "whatsapp:1234567890:15551234567", m); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, c := range b.api.callsTo("/v25.0/1234567890/messages") {
		if doc, ok := c.Body["document"].(map[string]any); ok {
			got = append(got, doc["filename"].(string))
		} else {
			got = append(got, c.Body["type"].(string))
		}
	}
	if want := []string{"Release 1.2.pdf", "data.csv", "a.log", "Invoice.pdf", "Q3 vs. plan.pdf", "image"}; !slices.Equal(got, want) {
		t.Errorf("sent %q, want %q", got, want)
	}
}

func TestFailedButtonsAfterAFileLeaveNoTextDelivered(t *testing.T) {
	b := newTestBot(t, Config{})
	b.api.failFrom = 2
	sent, err := b.adapter.PostMessage(t.Context(), "whatsapp:1234567890:15551234567", chat.PostableMessage{
		Body: chat.CardBody{Card: &card.Card{Children: []card.Child{
			card.Text{Content: "Sign?"}, card.Actions{card.Button{ID: "yes", Label: "Yes"}},
		}}},
		Files: []chat.FileUpload{{Filename: "a.pdf", Data: []byte("%PDF")}},
	})
	if err == nil || sent == nil || sent.Delivered == nil || *sent.Delivered != "" {
		t.Errorf("sent = %+v, error = %v; want the file, with no text delivered", sent, err)
	}
}

func TestTextFilesAreUploadedAsPlainText(t *testing.T) {
	b := newTestBot(t, Config{})
	m := chat.PostableMessage{Files: []chat.FileUpload{
		{Filename: "a.csv", MIMEType: "text/csv; charset=utf-8", Data: []byte("a,b")},
		{Filename: "a.json", MIMEType: "application/json", Data: []byte("{}")},
	}}
	if _, err := b.adapter.PostMessage(t.Context(), "whatsapp:1234567890:15551234567", m); err != nil {
		t.Fatal(err)
	}
	if sends := b.api.callsTo("/v25.0/1234567890/messages"); len(sends) != 2 || sends[0].Body["document"].(map[string]any)["filename"] != "a.csv" {
		t.Errorf("sends %+v", sends)
	}
}

func TestContactOfAnotherSenderIsNotUsed(t *testing.T) {
	first, second := textMessage("wamid.1", "a"), textMessage("wamid.2", "b")
	second["from"] = "15557654321"
	b := newTestBot(t, Config{})
	names := map[string]string{}
	b.chat.OnDirectMessage(func(_ context.Context, _ *chat.Thread, m *chat.Message) error {
		names[m.ID] = m.Author.FullName
		return nil
	})
	b.mustServeValue(map[string]any{
		"messaging_product": "whatsapp",
		"metadata":          map[string]any{"display_phone_number": "15550000000", "phone_number_id": "1234567890"},
		"contacts":          []any{map[string]any{"profile": map[string]any{"name": "Alice"}, "wa_id": "15551234567"}},
		"messages":          []any{first, second},
	})
	if names["wamid.1"] != "Alice" || names["wamid.2"] != "15557654321" {
		t.Errorf("names = %v", names)
	}
}

func TestContactIsFoundByParentID(t *testing.T) {
	first, second := textMessage("wamid.1", "a"), textMessage("wamid.2", "b")
	delete(second, "from")
	second["from_parent_user_id"] = "US.ENT.1"
	b := newTestBot(t, Config{})
	names := map[string]string{}
	b.chat.OnDirectMessage(func(_ context.Context, _ *chat.Thread, m *chat.Message) error {
		names[m.ID] = m.Author.UserID + " " + m.Author.FullName
		return nil
	})
	b.mustServeValue(map[string]any{
		"messaging_product": "whatsapp",
		"metadata":          map[string]any{"display_phone_number": "15550000000", "phone_number_id": "1234567890"},
		"contacts": []any{
			map[string]any{"profile": map[string]any{"name": "Alice"}, "wa_id": "15551234567"},
			map[string]any{"profile": map[string]any{"name": "Bob"}, "user_id": "US.2", "parent_user_id": "US.ENT.1"},
		},
		"messages": []any{first, second},
	})
	if names["wamid.2"] != "US.2 Bob" {
		t.Errorf("names = %v", names)
	}
}

func TestMediaURLMustBeTrusted(t *testing.T) {
	b := newTestBot(t, Config{})
	b.api.mediaURL = "https://evil.example.com/steal"
	if _, err := b.adapter.DownloadMedia(t.Context(), "media-1"); !errors.Is(err, graph.ErrUntrustedURL) {
		t.Errorf("error = %v", err)
	}
	if !b.adapter.graph.Trusted("https://lookaside.fbsbx.com/x") || b.adapter.graph.Trusted("https://fbsbx.com.evil.io/x") ||
		b.adapter.graph.Trusted("http://lookaside.fbsbx.com/x") {
		t.Error("trustedMediaURL misjudges a host")
	}
}

func TestStatusesReachOnStatus(t *testing.T) {
	var mu sync.Mutex
	var got []string
	b := newTestBot(t, Config{OnStatus: func(_ context.Context, phone string, s Status) error {
		mu.Lock()
		defer mu.Unlock()
		got = append(got, phone+":"+s.ID+":"+s.Status)
		return nil
	}})
	b.mustServeValue(map[string]any{
		"messaging_product": "whatsapp",
		"metadata":          map[string]any{"display_phone_number": "15550000000", "phone_number_id": "1234567890"},
		"statuses": []any{
			map[string]any{"id": "wamid.a", "status": "delivered", "timestamp": "1"},
			map[string]any{"id": "wamid.a", "status": "read", "timestamp": "2"},
		},
	})
	if strings.Join(got, ",") != "1234567890:wamid.a:delivered,1234567890:wamid.a:read" {
		t.Errorf("statuses = %v", got)
	}
}

func TestAPIErrors(t *testing.T) {
	b := newTestBot(t, Config{})
	b.api.fail = `{"error":{"message":"Too many messages","type":"OAuthException","code":"130429","fbtrace_id":"T1"}}`
	_, err := b.adapter.PostMessage(oneshot.Context(t.Context()), "whatsapp:1234567890:15551234567", chat.Text("x"))
	var apiErr *APIError
	if !errors.Is(err, chat.ErrRateLimited) || !errors.As(err, &apiErr) || apiErr.Code != 130429 || apiErr.TraceID != "T1" {
		t.Errorf("error = %v", err)
	}
	b.api.fail = "<html>bad gateway</html>"
	_, err = b.adapter.PostMessage(t.Context(), "whatsapp:1234567890:15551234567", chat.Text("x"))
	if !errors.As(err, &apiErr) || strings.TrimSpace(apiErr.Body) != "<html>bad gateway</html>" || errors.Is(err, chat.ErrRateLimited) {
		t.Errorf("error = %v", err)
	}
}

type testBot struct {
	t       *testing.T
	chat    *chat.Chat
	adapter *Adapter
	api     *fakeGraph
	state   *flakyStore
}

func newTestBot(t *testing.T, cfg Config) *testBot {
	t.Helper()
	api := newFakeGraph(t)
	cfg.AccessToken = "token"
	cfg.AppSecret = "app-secret"
	cfg.PhoneNumberID = "1234567890"
	cfg.VerifyToken = "verify-me"
	cfg.APIURL = api.srv.URL
	a := New(cfg)
	state := &flakyStore{StateStore: memory.New()}
	c, err := chat.New(t.Context(), chat.Config{
		UserName: "Bot",
		Adapters: []chat.Adapter{a},
		State:    state,
		Go:       func(task func()) { task() },
		Logger:   slog.New(slog.DiscardHandler),
		OnError:  func(_ context.Context, err error) { t.Errorf("chat error: %v", err) },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Shutdown(context.Background()) })
	return &testBot{t: t, chat: c, adapter: a, api: api, state: state}
}

// mustServe posts a signed webhook body.
func (b *testBot) mustServe(body string) {
	b.t.Helper()
	if status := b.serve(body); status != http.StatusOK {
		b.t.Fatalf("webhook status %d", status)
	}
}

// serve posts a signed webhook body and returns the status of the answer.
func (b *testBot) serve(body string) int {
	r := httptest.NewRequest(http.MethodPost, "/webhook", strings.NewReader(body))
	r.Header.Set("X-Hub-Signature-256", meta.Sign([]byte(body), "app-secret"))
	w := httptest.NewRecorder()
	b.chat.Webhook("whatsapp").ServeHTTP(w, r)
	return w.Code
}

// mustServeValue posts a webhook with one "messages" change of value.
func (b *testBot) mustServeValue(value map[string]any) {
	b.t.Helper()
	b.mustServe(mustJSON(map[string]any{
		"object": "whatsapp_business_account",
		"entry":  []any{map[string]any{"id": "waba", "changes": []any{map[string]any{"field": "messages", "value": value}}}},
	}))
}

// webhook wraps a message from Alice in a webhook body.
func webhook(msg map[string]any) string {
	return mustJSON(map[string]any{
		"object": "whatsapp_business_account",
		"entry": []any{map[string]any{"id": "waba", "changes": []any{map[string]any{"field": "messages", "value": map[string]any{
			"messaging_product": "whatsapp",
			"metadata":          map[string]any{"display_phone_number": "15550000000", "phone_number_id": "1234567890"},
			"contacts":          []any{map[string]any{"profile": map[string]any{"name": "Alice"}, "wa_id": "15551234567"}},
			"messages":          []any{msg},
		}}}}},
	})
}

func textMessage(id, text string) map[string]any {
	return map[string]any{"id": id, "from": "15551234567", "timestamp": "1766300000", "type": "text", "text": map[string]any{"body": text}}
}

// fakeGraph is the Graph API, recording the calls it gets.
type fakeGraph struct {
	srv      *httptest.Server
	mediaURL string
	fail     string // when set, every send fails with this body
	failFrom int    // when set, sends fail from this one, counting from 1

	mu    sync.Mutex
	calls []graphCall
	next  int
}

type graphCall struct {
	Path, Auth string
	Body       map[string]any
	FileType   string // of an upload
}

func newFakeGraph(t *testing.T) *fakeGraph {
	f := &fakeGraph{}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		call := graphCall{Path: r.URL.Path, Auth: r.Header.Get("Authorization")}
		switch {
		case r.URL.Path == "/v25.0/media-1":
			u := f.mediaURL
			if u == "" {
				u = f.srv.URL + "/files/media-1"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"url": u, "mime_type": "image/jpeg"})
			return
		case r.URL.Path == "/files/media-1":
			if call.Auth != "Bearer token" {
				http.Error(w, "no token", http.StatusUnauthorized)
				return
			}
			_, _ = io.WriteString(w, "JPEG")
			return
		case strings.HasSuffix(r.URL.Path, "/media"):
			if err := r.ParseMultipartForm(1 << 20); err != nil || r.FormValue("messaging_product") != "whatsapp" {
				http.Error(w, "bad upload", http.StatusBadRequest)
				return
			}
			if t := r.MultipartForm.File["file"][0].Header.Get("Content-Type"); t != "text/plain" && (strings.HasPrefix(t, "text/") || t == "application/json") {
				http.Error(w, `{"error":{"message":"(#100) Param file must be a file with one of the following types","code":100}}`, http.StatusBadRequest)
				return
			}
			call.FileType = r.MultipartForm.File["file"][0].Header.Get("Content-Type")
			f.calls = append(f.calls, call)
			_, _ = io.WriteString(w, `{"id":"uploaded-1"}`)
			return
		}
		_ = json.NewDecoder(r.Body).Decode(&call.Body)
		f.calls = append(f.calls, call)
		if f.fail != "" {
			http.Error(w, f.fail, http.StatusBadRequest)
			return
		}
		if call.Body["status"] == "read" {
			_, _ = io.WriteString(w, `{"success":true}`)
			return
		}
		if msg := messageProblem(call.Body); msg != "" {
			http.Error(w, mustJSON(map[string]any{"error": map[string]any{"message": "(#131009) " + msg, "code": 131009}}), http.StatusBadRequest)
			return
		}
		f.next++
		if f.failFrom != 0 && f.next >= f.failFrom {
			http.Error(w, `{"error":{"message":"refused","code":100}}`, http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"messaging_product": "whatsapp",
			"messages":          []any{map[string]any{"id": "wamid.sent" + string(rune('0'+f.next))}},
		})
	}))
	t.Cleanup(f.srv.Close)
	return f
}

// messageProblem returns why the Cloud API would refuse a message, or "".
//
// See https://developers.facebook.com/docs/whatsapp/cloud-api/reference/messages
func messageProblem(body map[string]any) string {
	field := func(path ...string) string {
		var v any = body
		for _, p := range path {
			m, _ := v.(map[string]any)
			v = m[p]
		}
		s, _ := v.(string)
		return s
	}
	switch kind := field("type"); kind {
	case "text":
		if n := utf16.Len(field("text", "body")); n == 0 || n > 4096 {
			return "text body length"
		}
	case "image", "video", "document", "audio":
		if utf16.Len(field(kind, "caption")) > 1024 || kind == "audio" && field(kind, "caption") != "" {
			return "caption"
		}
	case "interactive":
		if n := utf16.Len(field("interactive", "body", "text")); n == 0 || n > 1024 {
			return "interactive body length"
		}
		if utf16.Len(field("interactive", "header", "text")) > 60 {
			return "header text length"
		}
		action, _ := body["interactive"].(map[string]any)["action"].(map[string]any)
		buttons, _ := action["buttons"].([]any)
		seen := map[string]bool{}
		for _, b := range buttons {
			reply := b.(map[string]any)["reply"].(map[string]any)
			title, id := reply["title"].(string), reply["id"].(string)
			if n := utf16.Len(title); n == 0 || n > 20 || seen["title "+title] || seen["id "+id] || utf16.Len(id) > 256 {
				return "button " + title
			}
			seen["title "+title], seen["id "+id] = true, true
		}
		if len(buttons) > 3 {
			return "too many buttons"
		}
	}
	return ""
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

// flakyStore fails to read and write user identities while it is down.
type flakyStore struct {
	chat.StateStore
	down atomic.Bool
}

var errStateDown = errors.New("connection refused")

func (s *flakyStore) Get(ctx context.Context, key string) (json.RawMessage, error) {
	if s.down.Load() && strings.HasPrefix(key, "whatsapp:identity:") {
		return nil, errStateDown
	}
	return s.StateStore.Get(ctx, key)
}

func (s *flakyStore) Set(ctx context.Context, key string, value json.RawMessage, ttl time.Duration) error {
	if s.down.Load() && strings.HasPrefix(key, "whatsapp:identity:") {
		return errStateDown
	}
	return s.StateStore.Set(ctx, key, value, ttl)
}
