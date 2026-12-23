package discord

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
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

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/card"
	"github.com/autonomousminds/chat-go/internal/utf16"
	"github.com/autonomousminds/chat-go/state/memory"
)

func TestThreadIDMatchesTypeScript(t *testing.T) {
	tests := []struct {
		id   ThreadID
		want string
	}{
		{ThreadID{Guild: "111", Channel: "222"}, "discord:111:222"},
		{ThreadID{Guild: "111", Channel: "222", Thread: "333"}, "discord:111:222:333"},
		{ThreadID{Guild: "@me", Channel: "444"}, "discord:@me:444"},
	}
	for _, tt := range tests {
		if got := tt.id.String(); got != tt.want {
			t.Errorf("%+v encodes as %q, want %q", tt.id, got, tt.want)
		}
		if back, err := DecodeThreadID(tt.want); err != nil || back != tt.id {
			t.Errorf("DecodeThreadID(%q) = %+v, %v", tt.want, back, err)
		}
	}
	for _, bad := range []string{"", "discord:111", "slack:C1:T1", "discord:111:../x", "discord:111:222:333:444", "discord:x:222"} {
		if _, err := DecodeThreadID(bad); !errors.Is(err, chat.ErrInvalidThreadID) {
			t.Errorf("DecodeThreadID(%q) error %v", bad, err)
		}
	}
}

func TestInteractionSignature(t *testing.T) {
	b := newTestBot(t, Config{})
	ping := []byte(`{"type":1,"id":"1","token":"tok"}`)
	w := b.serveSigned(ping)
	if w.Code != http.StatusOK || w.Body.String() != `{"type":1}`+"\n" {
		t.Errorf("ping: %d %q", w.Code, w.Body.String())
	}
	_, otherKey, _ := ed25519.GenerateKey(rand.Reader)
	tests := map[string]http.Header{
		"no headers":    {},
		"bad signature": signedHeaders(otherKey, "1700000000", ping),
		"other body":    signedHeaders(b.key, "1700000000", []byte(`{"type":2}`)),
	}
	for name, h := range tests {
		r := httptest.NewRequest(http.MethodPost, "/discord", strings.NewReader(string(ping)))
		r.Header = h
		w := httptest.NewRecorder()
		b.chat.Webhook("discord").ServeHTTP(w, r)
		if w.Code != http.StatusUnauthorized {
			t.Errorf("%s: status %d", name, w.Code)
		}
	}
}

func TestButtonPressBecomesAnAction(t *testing.T) {
	b := newTestBot(t, Config{})
	var got []*chat.ActionEvent
	b.chat.OnAction("", func(_ context.Context, e *chat.ActionEvent) error {
		got = append(got, e)
		return nil
	})
	press := interaction(InteractionMessageComponent, `{"custom_id":"approve\norder-1","component_type":2}`)
	w := b.serveSigned(press)
	if w.Body.String() != `{"type":6}`+"\n" {
		t.Errorf("response %q", w.Body.String())
	}
	pick := interaction(InteractionMessageComponent, `{"custom_id":"env","component_type":3,"values":["prod"]}`)
	pick = bytes.Replace(pick, []byte(`"id":"1"`), []byte(`"id":"2"`), 1)
	b.serveSigned(pick)
	b.serveSigned(pick) // delivered again
	if len(got) != 2 {
		t.Fatalf("%d actions", len(got))
	}
	want := "discord:111:222:333"
	if e := got[0]; e.ActionID != "approve" || e.Value != "order-1" || e.ThreadID != want || e.MessageID != "900" || e.User.UserID != "500" || e.User.FullName != "Alice" {
		t.Errorf("press %+v", e)
	}
	if e := got[1]; e.ActionID != "env" || e.Value != "prod" || e.Values["env"] != "prod" {
		t.Errorf("pick %+v", e)
	}
}

func TestAClearedSelectHasNoValue(t *testing.T) {
	b := newTestBot(t, Config{})
	var got *chat.ActionEvent
	b.chat.OnAction("tags", func(_ context.Context, e *chat.ActionEvent) error { got = e; return nil })
	b.serveSigned(interaction(InteractionMessageComponent, `{"custom_id":"tags","component_type":3,"values":[]}`))
	if got == nil || got.Value != "" || len(got.MultiValues["tags"]) != 0 {
		t.Errorf("action %+v", got)
	}
}

func TestSlashCommandIsAnsweredThroughTheInteraction(t *testing.T) {
	b := newTestBot(t, Config{InteractionFlags: func(c InteractionContext) int {
		if c.Command == "/project issue create" {
			return FlagEphemeral
		}
		return 0
	}})
	var got *chat.SlashCommandEvent
	b.chat.OnSlashCommand("", func(ctx context.Context, e *chat.SlashCommandEvent) error {
		got = e
		if _, err := e.Channel.Post(ctx, chat.Markdown("Created **ISSUE-1**")); err != nil {
			return err
		}
		_, err := e.Channel.Post(ctx, chat.Text("and assigned it"))
		return err
	})
	cmd := interaction(InteractionApplicationCommand, `{"name":"project","options":[{"name":"issue","type":2,"options":[`+
		`{"name":"create","type":1,"options":[{"name":"title","type":3,"value":"Login fails"},{"name":"urgent","type":5,"value":true}]}]}]}`)
	w := b.serveSigned(cmd)
	if w.Body.String() != `{"data":{"flags":64},"type":5}`+"\n" {
		t.Errorf("response %q", w.Body.String())
	}
	if got == nil {
		t.Fatal("slash command handler did not run")
	}
	if got.Command != "/project issue create" || got.Text != "Login fails true" || got.ChannelID != "discord:111:222:333" {
		t.Errorf("command %q %q in %s", got.Command, got.Text, got.ChannelID)
	}
	first := b.api.callsTo(http.MethodPatch, "/webhooks/"+testAppID+"/int-token/messages/@original")
	if len(first) != 1 || first[0].JSON["content"] != "Created **ISSUE-1**" || first[0].JSON["flags"] != float64(FlagEphemeral) || first[0].Auth != "" {
		t.Errorf("first answer %+v", first)
	}
	followUps := b.api.callsTo(http.MethodPost, "/webhooks/"+testAppID+"/int-token")
	if len(followUps) != 1 || followUps[0].Query.Get("wait") != "true" || followUps[0].JSON["content"] != "and assigned it" {
		t.Errorf("follow-ups %+v", followUps)
	}
	if posts := b.api.callsTo(http.MethodPost, "/channels/333/messages"); len(posts) != 0 {
		t.Errorf("posted to the channel as well: %+v", posts)
	}
}

func TestForwardedMentionStartsAThread(t *testing.T) {
	b := newTestBot(t, Config{})
	var got *chat.Message
	b.chat.OnMention(func(ctx context.Context, th *chat.Thread, m *chat.Message) error {
		got = m
		_, err := th.Post(ctx, chat.Markdown("On it @alice {{emoji:rocket}}"))
		return err
	})
	msg := gatewayMessage("700", "222", "<@"+testAppID+"> deploy please")
	b.mustForward("GATEWAY_MESSAGE_CREATE", msg)
	if got == nil {
		t.Fatal("mention handler did not run")
	}
	if got.ThreadID != "discord:111:222:700" || got.Text != "@"+testAppID+" deploy please" || !got.IsMention || got.Author.FullName != "Alice" {
		t.Errorf("message %q in %s, mention %v, by %+v", got.Text, got.ThreadID, got.IsMention, got.Author)
	}
	threads := b.api.callsTo(http.MethodPost, "/channels/222/messages/700/threads")
	if len(threads) != 1 || threads[0].JSON["auto_archive_duration"] != float64(1440) {
		t.Errorf("thread starts %+v", threads)
	}
	posts := b.api.callsTo(http.MethodPost, "/channels/700/messages")
	if len(posts) != 1 || posts[0].JSON["content"] != "On it <@alice> 🚀" || posts[0].Auth != "Bot bot-token" {
		t.Errorf("posts %+v", posts)
	}

	r := b.forward("GATEWAY_MESSAGE_CREATE", msg, "wrong-token")
	if r.Code != http.StatusUnauthorized {
		t.Errorf("wrong gateway token: %d", r.Code)
	}
}

func TestTheMessageAReplyAnswersStaysInItsChannel(t *testing.T) {
	a := New(Config{ApplicationID: testAppID})
	reply := func(id, channel string) *Message {
		return &Message{ID: "700", Type: messageTypeReply, ReferencedMessage: &Message{ID: id, ChannelID: channel}}
	}
	tests := []struct {
		name string
		msg  *Message
		want string
	}{
		{"the reply started the thread", reply("600", "222"), "discord:111:222"},
		{"both are in the thread", reply("601", "333"), "discord:111:222:333"},
		{"the thread started on the message", reply("333", "222"), "discord:111:222:333"},
	}
	for _, tt := range tests {
		if got := a.parseMessage(tt.msg, "discord:111:222:333").ReplyTo.ThreadID; got != tt.want {
			t.Errorf("%s: ReplyTo is in %s, want %s", tt.name, got, tt.want)
		}
	}
}

func TestMessageInAThreadStaysThere(t *testing.T) {
	b := newTestBot(t, Config{})
	var got *chat.Message
	b.chat.OnMention(func(_ context.Context, _ *chat.Thread, m *chat.Message) error {
		got = m
		return nil
	})
	b.mustForward("GATEWAY_MESSAGE_CREATE", gatewayMessage("701", "333", "<@"+testAppID+"> again"))
	if got == nil || got.ThreadID != "discord:111:222:333" {
		t.Fatalf("message %+v", got)
	}
	if n := len(b.api.callsTo(http.MethodPost, "/channels/333/messages/701/threads")); n != 0 {
		t.Errorf("started %d threads inside a thread", n)
	}
	// The thread's parent is cached: a second message needs no lookup.
	b.mustForward("GATEWAY_MESSAGE_CREATE", gatewayMessage("702", "333", "<@"+testAppID+"> more"))
	if n := len(b.api.callsTo(http.MethodGet, "/channels/333")); n != 1 {
		t.Errorf("%d channel lookups", n)
	}
}

func TestForwardedReaction(t *testing.T) {
	b := newTestBot(t, Config{})
	var got *chat.ReactionEvent
	b.chat.OnReaction("", func(_ context.Context, e *chat.ReactionEvent) error {
		got = e
		return nil
	})
	b.mustForward("GATEWAY_MESSAGE_REACTION_ADD", map[string]any{
		"user_id": "500", "channel_id": "333", "message_id": "701", "guild_id": "111",
		"member": map[string]any{"user": map[string]any{"id": "500", "username": "alice"}},
		"emoji":  map[string]any{"name": "party", "id": "42", "animated": true},
		"thread": map[string]any{"id": "333", "parent_id": "222"},
	})
	if got == nil || got.RawEmoji != "<a:party:42>" {
		t.Errorf("animated emoji %+v", got)
	}
	b.mustForward("GATEWAY_MESSAGE_REACTION_ADD", map[string]any{
		"user_id": "500", "channel_id": "333", "message_id": "701", "guild_id": "111",
		"member": map[string]any{"user": map[string]any{"id": "500", "username": "alice"}},
		"emoji":  map[string]any{"name": "👍"},
		"thread": map[string]any{"id": "333", "parent_id": "222"},
	})
	if got == nil {
		t.Fatal("reaction handler did not run")
	}
	if got.ThreadID != "discord:111:222:333" || got.Emoji != chat.EmojiThumbsUp || !got.Added || got.User.UserID != "500" {
		t.Errorf("reaction %+v", got)
	}
}

func TestGatewayDeliversMessagesAndReconnects(t *testing.T) {
	gw := newFakeGateway(t)
	b := newTestBot(t, Config{GatewayURL: gw.url()})
	got := make(chan *chat.Message, 4)
	b.chat.OnMention(func(_ context.Context, _ *chat.Thread, m *chat.Message) error {
		got <- m
		return nil
	})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- b.adapter.RunGateway(ctx) }()

	select {
	case m := <-got:
		if m.ID != "801" || m.ThreadID != "discord:111:222:333" {
			t.Errorf("message %s in %s", m.ID, m.ThreadID)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no message from the Gateway")
	}
	// The fake asks for a reconnect after the first message; the adapter
	// resumes the session and gets the second.
	select {
	case m := <-got:
		if m.ID != "802" {
			t.Errorf("second message %s", m.ID)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no message after the reconnect")
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Errorf("RunGateway returned %v", err)
	}
	if first, second := gw.login(0), gw.login(1); first.Op != opIdentify || second.Op != opResume {
		t.Errorf("logins %d then %d", first.Op, second.Op)
	} else if !strings.Contains(string(second.D), `"session_id":"sess-1"`) || !strings.Contains(string(first.D), `"intents":46593`) {
		t.Errorf("logins %s then %s", first.D, second.D)
	}
}

func TestGatewayStopsOnABadToken(t *testing.T) {
	gw := newFakeGateway(t)
	gw.closeCode = 4004
	b := newTestBot(t, Config{GatewayURL: gw.url()})
	err := b.adapter.RunGateway(t.Context())
	if !errors.Is(err, ErrGatewayClosed) || websocket.CloseStatus(err) != 4004 {
		t.Errorf("RunGateway returned %v", err)
	}
}

func TestThreadMustBelongToItsChannel(t *testing.T) {
	b := newTestBot(t, Config{})
	if _, err := b.adapter.PostMessage(t.Context(), "discord:111:999:333", chat.Text("x")); !errors.Is(err, chat.ErrInvalidThreadID) {
		t.Errorf("error %v", err)
	}
	if posts := b.api.callsTo(http.MethodPost, "/channels/333/messages"); len(posts) != 0 {
		t.Errorf("posted %+v", posts)
	}
	if err := b.adapter.DeleteMessage(t.Context(), "discord:111:222", "1/../2"); err == nil {
		t.Error("a malformed message ID was accepted")
	}
}

func TestEditReplacesACardWithText(t *testing.T) {
	b := newTestBot(t, Config{ContentFormat: ContentComponentsV2})
	if _, err := b.adapter.EditMessage(t.Context(), "discord:111:222", "900", chat.Text("done")); err != nil {
		t.Fatal(err)
	}
	if _, err := b.adapter.EditMessage(t.Context(), "discord:111:222", "901", chat.CardMessage(&card.Card{Title: "Done"})); err != nil {
		t.Fatal(err)
	}
	text := b.api.callsTo(http.MethodPatch, "/channels/222/messages/900")
	if len(text) != 1 || string(text[0].Body) != `{"components":[],"content":"done","embeds":[]}` {
		t.Errorf("text edit %s", text[0].Body)
	}
	cardEdit := b.api.callsTo(http.MethodPatch, "/channels/222/messages/901")
	if len(cardEdit) != 1 || !strings.Contains(string(cardEdit[0].Body), `"content":null`) || cardEdit[0].JSON["flags"] != float64(flagIsComponentsV2) {
		t.Errorf("card edit %s", cardEdit[0].Body)
	}
	// The Components v2 flag stays on 901, so text goes in a text display.
	if _, err := b.adapter.EditMessage(t.Context(), "discord:111:222", "901", chat.Text("deployed")); err != nil {
		t.Fatal(err)
	}
	textOnCard := b.api.callsTo(http.MethodPatch, "/channels/222/messages/901")[1]
	if string(textOnCard.Body) != `{"components":[{"type":10,"content":"deployed"}],"content":null,"embeds":[],"flags":32768}` {
		t.Errorf("text edit of a Components v2 card %s", textOnCard.Body)
	}
	// So it does on a card that was posted.
	sent, err := b.adapter.PostMessage(t.Context(), "discord:111:222", chat.CardMessage(&card.Card{Title: "Deploy?"}))
	if err != nil {
		t.Fatal(err)
	}
	if v2, err := b.adapter.isComponentsV2(t.Context(), sent.ID); !v2 || err != nil {
		t.Errorf("isComponentsV2 of a posted card = %t, %v", v2, err)
	}
}

func TestSubcommandWithoutArguments(t *testing.T) {
	tests := []struct {
		options     string
		wantCommand string
	}{
		{`[{"name":"list","type":1}]`, "/project list"},
		{`[{"name":"issue","type":2,"options":[{"name":"list","type":1}]}]`, "/project issue list"},
		{`[{"name":"title","type":3,"value":"x"}]`, "/project"},
	}
	for _, tt := range tests {
		var options []CommandOption
		if err := json.Unmarshal([]byte(tt.options), &options); err != nil {
			t.Fatal(err)
		}
		if got, _ := parseCommand("project", options); got != tt.wantCommand {
			t.Errorf("parseCommand(%s) = %q, want %q", tt.options, got, tt.wantCommand)
		}
	}
}

func TestErrorsDoNotCarryTheInteractionToken(t *testing.T) {
	err := withoutURL(&url.Error{Op: "Post", URL: "https://discord.com/api/v10/webhooks/100/secret-token", Err: context.DeadlineExceeded})
	if strings.Contains(err.Error(), "secret-token") || !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("error %q", err)
	}
}

func TestThreadStarterMessageIsEditedInTheChannel(t *testing.T) {
	b := newTestBot(t, Config{})
	// A thread started on message 700 has the ID 700, and the message
	// itself lives in the parent channel.
	b.adapter.channels.remember("700", "222")
	if err := b.adapter.AddReaction(t.Context(), "discord:111:222:700", "700", chat.EmojiThumbsUp); err != nil {
		t.Fatal(err)
	}
	inThread := b.api.callsTo(http.MethodPut, "/channels/700/messages/700/reactions/👍/@me")
	inChannel := b.api.callsTo(http.MethodPut, "/channels/222/messages/700/reactions/👍/@me")
	if len(inThread) != 1 || len(inChannel) != 1 {
		t.Errorf("tried the thread %d times and the channel %d times", len(inThread), len(inChannel))
	}
}

// The first message of a thread started on a message has no content of its own.
func TestThreadStarterMessageShowsTheMessageItIsFor(t *testing.T) {
	a := New(Config{ApplicationID: testAppID})
	original := &Message{ID: "600", ChannelID: "222", Content: "What broke?", Author: User{ID: "1"}}
	starter := &Message{ID: "700", ChannelID: "600", Type: messageTypeThreadStarter, ReferencedMessage: original}
	if got := a.parseMessage(starter, "discord:111:222:600"); got.Text != "What broke?" {
		t.Errorf("thread starter reads %q", got.Text)
	}
	reply := &Message{ID: "701", ChannelID: "600", Content: "The build", ReferencedMessage: original}
	if got := a.parseMessage(reply, "discord:111:222:600"); got.Text != "The build" {
		t.Errorf("reply reads %q", got.Text)
	}
	gone := &Message{ID: "702", ChannelID: "600", Type: messageTypeThreadStarter}
	if got := a.parseMessage(gone, "discord:111:222:600"); got.Text != "" {
		t.Errorf("starter of a deleted message reads %q", got.Text)
	}
}

func TestFilesInAComponentsV2Card(t *testing.T) {
	b := newTestBot(t, Config{ContentFormat: ContentComponentsV2})
	m := chat.CardMessage(&card.Card{Title: "Report"})
	m.Files = []chat.FileUpload{{Filename: "chart.png", MIMEType: "image/png", Data: []byte("png")}, {Filename: "data.csv", Data: []byte("a,b")}}
	if _, err := b.adapter.PostMessage(t.Context(), "discord:111:222", m); err != nil {
		t.Fatal(err)
	}
	posts := b.api.callsTo(http.MethodPost, "/channels/222/messages")
	if len(posts) != 1 || !strings.HasPrefix(posts[0].ContentType, "multipart/form-data") {
		t.Fatalf("posts %+v", posts)
	}
	payload := posts[0].Form["payload_json"]
	for _, want := range []string{`"url":"attachment://chart.png"`, `"file":{"url":"attachment://data.csv"}`, `"flags":32768`} {
		if !strings.Contains(payload, want) {
			t.Errorf("payload lacks %s: %s", want, payload)
		}
	}
	if posts[0].Form["files[1]"] != "a,b" {
		t.Errorf("files %v", posts[0].Form)
	}
}

func TestFileNamesInAComponentsV2Card(t *testing.T) {
	b := newTestBot(t, Config{ContentFormat: ContentComponentsV2})
	m := chat.CardMessage(&card.Card{Title: "Report"})
	m.Files = []chat.FileUpload{{Filename: "Q3 übersicht.csv", Data: []byte("a")}, {Data: []byte("b")}, {Filename: "a.txt", Data: []byte("c")}, {Filename: "a.txt", Data: []byte("d")}, {Filename: "2-a.txt", Data: []byte("e")}}
	if _, err := b.adapter.PostMessage(t.Context(), "discord:111:222", m); err != nil {
		t.Fatal(err)
	}
	form := b.api.callsTo(http.MethodPost, "/channels/222/messages")[0].Form
	if form["filename 2-a.txt"] != "files[4]" {
		t.Errorf("a duplicate took another file's name: %v", form)
	}
	payload := form["payload_json"]
	for _, want := range []string{"attachment://Q3__bersicht.csv", "attachment://file-2", "attachment://2-a.txt", "attachment://a.txt", "attachment://3-a.txt"} {
		if !strings.Contains(payload, want) {
			t.Errorf("payload lacks %s: %s", want, payload)
		}
	}
}

func TestOwnForwardedMessageStartsNoThread(t *testing.T) {
	b := newTestBot(t, Config{RespondToGlobalMentions: true})
	msg := gatewayMessage("700", "222", "@everyone lunch")
	msg["mention_everyone"] = true
	msg["author"] = map[string]any{"id": testAppID, "username": "Bot", "bot": true}
	b.mustForward("GATEWAY_MESSAGE_CREATE", msg)
	if started := b.api.callsTo(http.MethodPost, "/channels/222/messages/700/threads"); len(started) != 0 {
		t.Errorf("the bot's own message started a thread: %+v", started)
	}
}

func TestLongThreadTitleIsCut(t *testing.T) {
	b := newTestBot(t, Config{})
	if err := b.adapter.SetThreadTitle(t.Context(), "discord:111:222:333", strings.Repeat("ü", 101)); err != nil {
		t.Error(err)
	}
}

func TestFetchMessagesOldestFirst(t *testing.T) {
	b := newTestBot(t, Config{})
	page, err := b.adapter.FetchMessages(t.Context(), "discord:111:222:333", chat.FetchOptions{Limit: 2})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Messages) != 2 || page.Messages[0].ID != "601" || page.Messages[1].ID != "602" || page.NextCursor != "601" {
		t.Fatalf("page %+v", page)
	}
	if !page.Messages[1].Author.IsMe || !page.Messages[1].Metadata.Edited {
		t.Errorf("newest %+v", page.Messages[1])
	}
	q := b.api.callsTo(http.MethodGet, "/channels/333/messages")[0].Query
	if q.Get("limit") != "2" || q.Has("after") {
		t.Errorf("query %v", q)
	}
	if _, err := b.adapter.FetchMessages(t.Context(), "discord:111:222:333", chat.FetchOptions{Limit: 2, Direction: chat.Forward}); err != nil {
		t.Fatal(err)
	}
	if q := b.api.callsTo(http.MethodGet, "/channels/333/messages")[1].Query; q.Get("after") != "0" {
		t.Errorf("reading forward without a cursor: query %v, want after=0", q)
	}
}

func TestRateLimit(t *testing.T) {
	b := newTestBot(t, Config{})
	// The first call is refused for a moment, the second goes through.
	if _, err := b.adapter.PostMessage(t.Context(), "discord:111:429", chat.Text("x")); err != nil {
		t.Errorf("after a short rate limit: %v", err)
	}
	sends := b.api.callsTo(http.MethodPost, "/channels/429/messages")
	if len(sends) != 2 || sends[1].JSON["content"] != "x" {
		t.Errorf("sends %v", sends)
	}
	// A wait of minutes is the caller's to decide.
	_, err := b.adapter.PostMessage(t.Context(), "discord:111:4290", chat.Text("x"))
	if rl, ok := errors.AsType[*chat.RateLimitError](err); !ok || rl.RetryAfter != 300500*time.Millisecond {
		t.Errorf("after a long rate limit: %v", err)
	}
	// An indicator shown late is worth nothing.
	err = b.adapter.StartTyping(t.Context(), "discord:111:429", chat.TypingOptions{})
	if _, ok := errors.AsType[*chat.RateLimitError](err); !ok {
		t.Errorf("typing: %v", err)
	}
}

const testAppID = "100"

type testBot struct {
	t       *testing.T
	chat    *chat.Chat
	adapter *Adapter
	api     *fakeDiscord
	key     ed25519.PrivateKey
}

func newTestBot(t *testing.T, cfg Config) *testBot {
	t.Helper()
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	api := newFakeDiscord(t)
	cfg.BotToken = "bot-token"
	cfg.ApplicationID = testAppID
	cfg.PublicKey = hex.EncodeToString(pub)
	cfg.UserName = "Bot"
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
	return &testBot{t: t, chat: c, adapter: a, api: api, key: key}
}

// serveSigned posts a signed interaction.
func (b *testBot) serveSigned(body []byte) *httptest.ResponseRecorder {
	b.t.Helper()
	r := httptest.NewRequest(http.MethodPost, "/discord", strings.NewReader(string(body)))
	r.Header = signedHeaders(b.key, "1700000000", body)
	w := httptest.NewRecorder()
	b.chat.Webhook("discord").ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		b.t.Fatalf("status %d: %s", w.Code, w.Body.String())
	}
	return w
}

func (b *testBot) forward(eventType string, data any, token string) *httptest.ResponseRecorder {
	raw, _ := json.Marshal(data)
	body, _ := json.Marshal(ForwardedEvent{Type: eventType, Timestamp: 1700000000000, Data: raw})
	r := httptest.NewRequest(http.MethodPost, "/discord", strings.NewReader(string(body)))
	r.Header.Set("X-Discord-Gateway-Token", token)
	w := httptest.NewRecorder()
	b.chat.Webhook("discord").ServeHTTP(w, r)
	return w
}

func (b *testBot) mustForward(eventType string, data any) {
	b.t.Helper()
	if w := b.forward(eventType, data, "bot-token"); w.Code != http.StatusOK {
		b.t.Fatalf("status %d: %s", w.Code, w.Body.String())
	}
}

func signedHeaders(key ed25519.PrivateKey, timestamp string, body []byte) http.Header {
	sig := ed25519.Sign(key, append([]byte(timestamp), body...))
	return http.Header{
		"X-Signature-Ed25519":   {hex.EncodeToString(sig)},
		"X-Signature-Timestamp": {timestamp},
		"Content-Type":          {"application/json"},
	}
}

// interaction is one by Alice in thread 333 of channel 222, on message 900.
func interaction(typ int, data string) []byte {
	b, _ := json.Marshal(map[string]any{
		"id": "1", "application_id": testAppID, "type": typ, "token": "int-token",
		"guild_id": "111", "channel_id": "333",
		"channel": map[string]any{"id": "333", "type": ChannelPublicThread, "parent_id": "222"},
		"member":  map[string]any{"user": map[string]any{"id": "500", "username": "alice", "global_name": "Alice"}},
		"message": map[string]any{"id": "900", "channel_id": "333"},
		"data":    json.RawMessage(data),
	})
	return b
}

// gatewayMessage is a message from Alice in guild 111.
func gatewayMessage(id, channel, content string) map[string]any {
	m := map[string]any{
		"id": id, "channel_id": channel, "guild_id": "111", "content": content,
		"timestamp": "2026-12-21T10:00:00.000000+00:00", "type": 0,
		"author": map[string]any{"id": "500", "username": "alice", "global_name": "Alice"},
	}
	if strings.Contains(content, "<@"+testAppID+">") {
		m["mentions"] = []any{map[string]any{"id": testAppID, "username": "Bot", "bot": true}}
	}
	return m
}

// fakeDiscord is the Discord REST API: channel 222 in guild 111 has thread
// 333, channel 429 is rate limited, and calls are recorded.
type fakeDiscord struct {
	srv *httptest.Server

	mu    sync.Mutex
	calls []apiCall
}

type apiCall struct {
	Method, Path, Auth, ContentType string
	Query                           url.Values
	Body                            []byte
	JSON                            map[string]any
	Form                            map[string]string
}

func newFakeDiscord(t *testing.T) *fakeDiscord {
	f := &fakeDiscord{}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		call := apiCall{Method: r.Method, Path: r.URL.Path, Auth: r.Header.Get("Authorization"), ContentType: r.Header.Get("Content-Type"), Query: r.URL.Query()}
		if strings.HasPrefix(call.ContentType, "multipart/") {
			if err := r.ParseMultipartForm(1 << 20); err == nil {
				call.Form = map[string]string{}
				for k, v := range r.MultipartForm.Value {
					call.Form[k] = v[0]
				}
				for k, files := range r.MultipartForm.File {
					fh, _ := files[0].Open()
					data, _ := io.ReadAll(fh)
					call.Form[k] = string(data)
					call.Form["filename "+files[0].Filename] = k
				}
			}
		} else {
			call.Body, _ = io.ReadAll(r.Body)
			_ = json.Unmarshal(call.Body, &call.JSON)
		}
		f.mu.Lock()
		f.calls = append(f.calls, call)
		f.mu.Unlock()
		path := r.URL.Path
		if why := refusal(call); why != "" {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"message": "Invalid Form Body: " + why, "code": 50035})
			return
		}
		switch {
		case r.Method == http.MethodGet && path == "/channels/333":
			_, _ = io.WriteString(w, `{"id":"333","type":11,"parent_id":"222","guild_id":"111","name":"deploys"}`)
		case r.Method == http.MethodGet && path == "/channels/222":
			_, _ = io.WriteString(w, `{"id":"222","type":0,"guild_id":"111","name":"general"}`)
		case path == "/channels/429/typing", path == "/channels/429/messages" && len(f.callsTo(r.Method, path)) == 1:
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"message":"You are being rate limited.","retry_after":0.01,"global":false}`)
		case path == "/channels/4290/messages":
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"message":"You are being rate limited.","retry_after":300.5,"global":false}`)
		case r.Method == http.MethodGet && path == "/channels/333/messages":
			_, _ = io.WriteString(w, `[`+
				`{"id":"602","channel_id":"333","content":"second","timestamp":"2026-12-21T10:01:00+00:00","edited_timestamp":"2026-12-21T10:02:00+00:00","author":{"id":"`+testAppID+`","username":"Bot","bot":true}},`+
				`{"id":"601","channel_id":"333","content":"first","timestamp":"2026-12-21T10:00:00+00:00","author":{"id":"500","username":"alice"}}]`)
		case r.Method == http.MethodPost && strings.HasSuffix(path, "/threads"):
			parts := strings.Split(path, "/")
			_ = json.NewEncoder(w).Encode(map[string]any{"id": parts[4], "type": ChannelPublicThread, "parent_id": parts[2]})
		case r.Method == http.MethodPut && path == "/channels/700/messages/700/reactions/👍/@me":
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"message":"Unknown Message","code":10008}`)
		case r.Method == http.MethodPost && strings.HasSuffix(path, "/messages"),
			r.Method == http.MethodPatch, strings.HasPrefix(path, "/webhooks/"):
			_, _ = io.WriteString(w, `{"id":"sent-1","channel_id":"1","content":"","timestamp":"2026-12-21T10:00:00+00:00","author":{"id":"`+testAppID+`","username":"Bot"}}`)
		case r.Method == http.MethodPut, r.Method == http.MethodDelete, strings.HasPrefix(path, "/interactions/"):
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"message":"404: Not Found","code":0}`)
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

// refusal returns why Discord would refuse the message in a call, or "".
//
// See https://docs.discord.com/developers/resources/message and
// https://docs.discord.com/developers/components/reference
func refusal(call apiCall) string {
	if name, ok := call.JSON["name"].(string); ok && (name == "" || utf16.Len(name) > 100) {
		return "name must be 1 to 100 characters"
	}
	if call.Method != http.MethodPost && call.Method != http.MethodPatch || !strings.Contains(call.Path, "/messages") && !strings.HasPrefix(call.Path, "/webhooks/") || strings.HasSuffix(call.Path, "/threads") {
		return ""
	}
	body := call.Body
	if call.Form != nil {
		body = []byte(call.Form["payload_json"])
	}
	var p MessagePayload
	if err := json.Unmarshal(body, &p); err != nil {
		return err.Error()
	}
	files := false
	for name := range call.Form {
		files = files || strings.HasPrefix(name, "files[")
	}
	v2 := p.Flags&flagIsComponentsV2 != 0
	switch {
	case strings.TrimSpace(p.Content) == "" && len(p.Embeds) == 0 && len(p.Components) == 0 && !files:
		return "cannot send an empty message"
	case utf16.Len(p.Content) > 2000:
		return "content over 2000 characters"
	case v2 && (p.Content != "" || len(p.Embeds) > 0):
		return "content and embeds cannot be used with components v2"
	case !v2 && len(p.Components) > 5:
		return "more than 5 action rows"
	}
	total := 0
	for _, e := range p.Embeds {
		texts := []struct {
			s     string
			limit int
		}{{e.Title, 256}, {e.Description, 4096}}
		if strings.TrimSpace(e.Title+e.Description) == "" && e.Image == nil && len(e.Fields) == 0 {
			return "embeds[0].description: this field is required"
		}
		if len(e.Fields) > 25 {
			return "more than 25 fields"
		}
		for _, f := range e.Fields {
			if strings.TrimSpace(f.Name) == "" || strings.TrimSpace(f.Value) == "" {
				return "a field's name and value are required"
			}
			texts = append(texts, []struct {
				s     string
				limit int
			}{{f.Name, 256}, {f.Value, 1024}}...)
		}
		for _, t := range texts {
			total += utf16.Len(t.s)
			if utf16.Len(t.s) > t.limit {
				return fmt.Sprintf("embed text over %d characters", t.limit)
			}
		}
	}
	if total > 6000 {
		return "embeds over 6000 characters"
	}
	return componentRefusal(p.Components, call.Form)
}

func componentRefusal(components []Component, form map[string]string) string {
	for _, c := range components {
		media := []*Media{c.File}
		for i := range c.Items {
			media = append(media, &c.Items[i].Media)
		}
		for _, m := range media {
			if m == nil {
				continue
			}
			if name, ok := strings.CutPrefix(m.URL, "attachment://"); ok && form["filename "+name] == "" {
				return "no file named " + name
			}
		}
		switch {
		case c.Type == ComponentTextDisplay && c.Content == "":
			return "content is required"
		case c.Type == ComponentButton && (c.Label == "" || utf16.Len(c.Label) > 80):
			return "a button's label must be 1 to 80 characters"
		case c.Type == ComponentActionRow && (len(c.Components) == 0 || len(c.Components) > 5):
			return "an action row holds 1 to 5 components"
		case utf16.Len(c.Placeholder) > 150:
			return "placeholder over 150 characters"
		case utf16.Len(c.CustomID) > 100:
			return "custom_id over 100 characters"
		}
		for _, o := range c.Options {
			if o.Label == "" || o.Value == "" || max(utf16.Len(o.Label), utf16.Len(o.Value), utf16.Len(o.Description)) > 100 {
				return "an option's label and value must be 1 to 100 characters"
			}
		}
		if why := componentRefusal(c.Components, form); why != "" {
			return why
		}
	}
	return ""
}

func (f *fakeDiscord) callsTo(method, path string) []apiCall {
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

// fakeGateway is a Discord Gateway. On its first connection it sends READY,
// a bot's message (to be ignored), a mention in thread 333 and then asks
// for a reconnect; on its second it sends another mention. With closeCode
// set it closes every connection with that code after hello.
type fakeGateway struct {
	srv       *httptest.Server
	closeCode websocket.StatusCode

	mu     sync.Mutex
	logins []payload
}

func newFakeGateway(t *testing.T) *fakeGateway {
	g := &fakeGateway{}
	g.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		ctx := r.Context()
		_ = wsjson.Write(ctx, conn, map[string]any{"op": opHello, "d": map[string]any{"heartbeat_interval": 45000}})
		if g.closeCode != 0 {
			conn.Close(g.closeCode, "Authentication failed.")
			return
		}
		var login payload
		if err := wsjson.Read(ctx, conn, &login); err != nil {
			return
		}
		g.mu.Lock()
		g.logins = append(g.logins, login)
		n := len(g.logins)
		g.mu.Unlock()
		seq := int64(0)
		send := func(t string, d any) {
			seq++
			raw, _ := json.Marshal(d)
			_ = wsjson.Write(ctx, conn, payload{Op: opDispatch, T: t, S: &seq, D: raw})
		}
		if n == 1 {
			send("READY", map[string]any{"session_id": "sess-1", "resume_gateway_url": g.url()})
			send("GUILD_CREATE", map[string]any{"id": "111", "threads": []any{map[string]any{"id": "333", "type": ChannelPublicThread, "parent_id": "222"}}})
			bot := gatewayMessage("800", "333", "<@"+testAppID+"> from a bot")
			bot["author"] = map[string]any{"id": "999", "username": "otherbot", "bot": true}
			send("MESSAGE_CREATE", bot)
			send("MESSAGE_CREATE", gatewayMessage("801", "333", "<@"+testAppID+"> first"))
			_ = wsjson.Write(ctx, conn, map[string]any{"op": opReconnect})
		} else {
			send("RESUMED", map[string]any{})
			send("MESSAGE_CREATE", gatewayMessage("802", "333", "<@"+testAppID+"> second"))
		}
		// Answer heartbeats until the client goes away.
		for {
			var p payload
			if err := wsjson.Read(ctx, conn, &p); err != nil {
				return
			}
			if p.Op == opHeartbeat {
				_ = wsjson.Write(ctx, conn, map[string]any{"op": opHeartbeatACK})
			}
		}
	}))
	t.Cleanup(g.srv.Close)
	return g
}

func (g *fakeGateway) url() string { return "ws" + strings.TrimPrefix(g.srv.URL, "http") }

func (g *fakeGateway) login(i int) payload {
	g.mu.Lock()
	defer g.mu.Unlock()
	if i >= len(g.logins) {
		return payload{Op: -1}
	}
	return g.logins[i]
}
