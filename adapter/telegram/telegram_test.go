package telegram

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/card"
	"github.com/autonomousminds/chat-go/internal/cutcall"
	"github.com/autonomousminds/chat-go/internal/failstore"
	"github.com/autonomousminds/chat-go/internal/once"
	"github.com/autonomousminds/chat-go/internal/pause"
	"github.com/autonomousminds/chat-go/internal/utf16"
	"github.com/autonomousminds/chat-go/markdown"
	"github.com/autonomousminds/chat-go/state/memory"
)

func TestThreadIDMatchesTypeScript(t *testing.T) {
	tests := []struct {
		id   ThreadID
		want string
	}{
		{ThreadID{ChatID: "123"}, "telegram:123"},
		{ThreadID{ChatID: "-100123", TopicID: 42}, "telegram:-100123:42"},
		{ThreadID{ChatID: "123", BusinessConnectionID: "conn"}, "telegram:biz:conn:123"},
	}
	for _, tt := range tests {
		if got := tt.id.String(); got != tt.want {
			t.Errorf("%+v encodes as %q, want %q", tt.id, got, tt.want)
		}
		if back, err := DecodeThreadID(tt.want); err != nil || back != tt.id {
			t.Errorf("DecodeThreadID(%q) = %+v, %v", tt.want, back, err)
		}
	}
	for _, bad := range []string{"", "telegram", "telegram:", "slack:C1", "telegram:1:x", "telegram:1:2:3"} {
		if _, err := DecodeThreadID(bad); !errors.Is(err, chat.ErrInvalidThreadID) {
			t.Errorf("DecodeThreadID(%q) error %v", bad, err)
		}
	}
}

func TestWebhookSecret(t *testing.T) {
	b := newTestBot(t, Config{SecretToken: "s3cret"})
	update := []byte(`{"update_id":1,"message":` + groupMessage(10, "hi") + `}`)
	for name, secret := range map[string]string{"missing": "", "wrong": "nope"} {
		if w := b.post(update, secret); w.Code != http.StatusUnauthorized {
			t.Errorf("%s secret: status %d", name, w.Code)
		}
	}

	open := newTestBot(t, Config{})
	if w := open.post(update, ""); w.Code != http.StatusUnauthorized {
		t.Errorf("no secret configured: status %d", w.Code)
	}
	unverified := newTestBot(t, Config{AllowUnverifiedWebhooks: true})
	if w := unverified.post(update, ""); w.Code != http.StatusOK {
		t.Errorf("unverified allowed: status %d", w.Code)
	}
}

func TestMentionIsAnsweredOnce(t *testing.T) {
	b := newTestBot(t, Config{SecretToken: "s3cret"})
	var got []*chat.Message
	b.chat.OnMention(func(ctx context.Context, th *chat.Thread, m *chat.Message) error {
		got = append(got, m)
		_, err := th.Post(ctx, chat.Markdown("**Done.** Deployed v1.2"))
		return err
	})
	update := []byte(`{"update_id":7,"message":` + groupMessage(10, "@test_bot deploy please") + `}`)
	b.mustPost(update)
	b.mustPost(update) // redelivered: handled once

	if len(got) != 1 {
		t.Fatalf("handled %d times", len(got))
	}
	m := got[0]
	if m.ID != "-100:10" || m.ThreadID != "telegram:-100" || !m.IsMention || m.Author.UserID != "500" || m.Author.UserName != "alice" {
		t.Errorf("message %+v", m)
	}
	// The Bot API has no rich messages, so the reply falls back to
	// MarkdownV2, and later replies skip the rich attempt.
	if n := len(b.api.callsTo("sendRichMessage")); n != 1 {
		t.Errorf("%d rich attempts", n)
	}
	sends := b.api.callsTo("sendMessage")
	if len(sends) != 1 {
		t.Fatalf("%d sends", len(sends))
	}
	if s := sends[0]; s.JSON["text"] != `*Done\.* Deployed v1\.2` || s.JSON["parse_mode"] != "MarkdownV2" || s.JSON["chat_id"] != "-100" {
		t.Errorf("sent %v", s.JSON)
	}
	th, _ := b.chat.Thread("telegram:-100")
	if _, err := th.Post(t.Context(), chat.Markdown("again")); err != nil {
		t.Fatal(err)
	}
	if n := len(b.api.callsTo("sendRichMessage")); n != 1 {
		t.Errorf("rich messages tried again: %d attempts", n)
	}
}

func TestRichMessagesWhenAvailable(t *testing.T) {
	b := newTestBot(t, Config{})
	b.api.richOK = true
	th, _ := b.chat.Thread("telegram:-100:42")
	sent, err := th.Post(t.Context(), chat.Markdown("Pick one"))
	if err != nil {
		t.Fatal(err)
	}
	calls := b.api.callsTo("sendRichMessage")
	if len(calls) != 1 || len(b.api.callsTo("sendMessage")) != 0 {
		t.Fatalf("calls %v", b.api.methods())
	}
	if c := calls[0].JSON; c["message_thread_id"] != float64(42) || c["rich_message"].(map[string]any)["markdown"] != "Pick one" {
		t.Errorf("sent %v", c)
	}
	if sent.ThreadID != "telegram:-100:42" {
		t.Errorf("thread %q", sent.ThreadID)
	}
}

func TestMarkdownThatTelegramCannotParseIsSentAsPlainText(t *testing.T) {
	b := newTestBot(t, Config{})
	b.adapter.richOff.Store(true)
	b.api.failOnce("sendMessage", http.StatusBadRequest, "Bad Request: can't parse entities: Can't find end of Bold entity at offset 0")
	th, _ := b.chat.Thread("telegram:-100")
	if _, err := th.Post(t.Context(), chat.Markdown("**Hi** [docs](https://d.io)")); err != nil {
		t.Fatal(err)
	}
	sends := b.api.callsTo("sendMessage")
	if len(sends) != 2 {
		t.Fatalf("%d sends", len(sends))
	}
	if p := sends[1].JSON; p["parse_mode"] != nil || p["text"] != "Hi docs (https://d.io)" {
		t.Errorf("fallback %v", p)
	}
}

func TestCardButtonsBecomeAKeyboardAndPressesActions(t *testing.T) {
	b := newTestBot(t, Config{})
	b.adapter.richOff.Store(true)
	th, _ := b.chat.Thread("telegram:-100")
	_, err := th.Post(t.Context(), chat.PostableMessage{Body: chat.CardBody{Card: &card.Card{
		Title:    "Deploy?",
		Children: []card.Child{card.Actions{card.Button{ID: "approve", Label: "Approve", Value: "v1.2", Style: card.Primary}}},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	send := b.api.callsTo("sendMessage")[0].JSON
	if !strings.Contains(send["text"].(string), "Deploy?") {
		t.Errorf("text %q", send["text"])
	}
	if got, _ := json.Marshal(send["reply_markup"]); string(got) != `{"inline_keyboard":[[{"callback_data":"chat:{\"a\":\"approve\",\"v\":\"v1.2\"}","style":"primary","text":"Approve"}]]}` {
		t.Errorf("keyboard %s", got)
	}

	var got []*chat.ActionEvent
	b.chat.OnAction("approve", func(_ context.Context, e *chat.ActionEvent) error {
		got = append(got, e)
		return nil
	})
	press := []byte(`{"update_id":2,"callback_query":{"id":"cq1","data":"chat:{\"a\":\"approve\",\"v\":\"v1.2\"}",
		"from":{"id":500,"is_bot":false,"first_name":"Alice","username":"alice"},
		"message":` + groupMessage(11, "Deploy?") + `}}`)
	b.mustPost(press)
	if len(got) != 1 || got[0].Value != "v1.2" || got[0].MessageID != "-100:11" || got[0].ThreadID != "telegram:-100" || got[0].User.UserID != "500" {
		t.Fatalf("actions %+v", got)
	}
	if calls := b.api.callsTo("answerCallbackQuery"); len(calls) != 1 || calls[0].JSON["callback_query_id"] != "cq1" {
		t.Errorf("answered %v", calls)
	}
	b.mustPost(press) // delivered again
	if len(got) != 1 {
		t.Errorf("a redelivered press was handled again")
	}
}

func TestSlashCommand(t *testing.T) {
	b := newTestBot(t, Config{})
	var got []*chat.SlashCommandEvent
	b.chat.OnSlashCommand("/status", func(_ context.Context, e *chat.SlashCommandEvent) error {
		got = append(got, e)
		return nil
	})
	command := func(id int, text string) []byte {
		m := map[string]any{}
		_ = json.Unmarshal([]byte(groupMessage(id, text)), &m)
		name, _, _ := strings.Cut(text, " ")
		m["entities"] = []any{map[string]any{"type": "bot_command", "offset": 0, "length": len(name)}}
		data, _ := json.Marshal(map[string]any{"update_id": id, "message": m})
		return data
	}
	b.mustPost(command(1, "/status@test_bot  prod eu"))
	b.mustPost(command(1, "/status@test_bot  prod eu")) // delivered again
	b.mustPost(command(2, "/status@other_bot prod"))    // for another bot
	if len(got) != 1 || got[0].Command != "/status" || got[0].Text != "prod eu" || got[0].ChannelID != "telegram:-100" {
		t.Fatalf("commands %+v", got)
	}
}

func TestReactionsAreDiffed(t *testing.T) {
	b := newTestBot(t, Config{})
	var got []string
	b.chat.OnReaction("", func(_ context.Context, e *chat.ReactionEvent) error {
		got = append(got, fmt.Sprintf("%s %s %v %s", e.MessageID, e.RawEmoji, e.Added, e.User.UserID))
		return nil
	})
	update := []byte(`{"update_id":3,"message_reaction":{"chat":{"id":-100,"type":"supergroup"},"message_id":10,"date":1,
		"user":{"id":500,"is_bot":false,"first_name":"Alice"},
		"old_reaction":[{"type":"emoji","emoji":"👍"},{"type":"emoji","emoji":"🔥"}],
		"new_reaction":[{"type":"emoji","emoji":"🔥"},{"type":"custom_emoji","custom_emoji_id":"77"}]}}`)
	b.mustPost(update)
	b.mustPost(update) // delivered again
	want := []string{"-100:10 custom:77 true 500", "-100:10 👍 false 500"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("reactions %q, want %q", got, want)
	}
}

func TestReactionsAreWrittenAsTelegramDoes(t *testing.T) {
	b := newTestBot(t, Config{})
	for _, e := range []chat.Emoji{"heart", "\u2764\ufe0f", "\u2764\ufe0f\u200d\U0001f525"} {
		if err := b.adapter.AddReaction(t.Context(), "telegram:-100", "-100:5", e); err != nil {
			t.Fatal(err)
		}
	}
	calls := b.api.callsTo("setMessageReaction")
	for i, want := range []string{"\u2764", "\u2764", "\u2764\ufe0f\u200d\U0001f525"} {
		if got := calls[i].JSON["reaction"].([]any)[0].(map[string]any)["emoji"]; got != want {
			t.Errorf("reaction %d is %+q, want %+q", i, got, want)
		}
	}
}

func TestOnlyAnExplicitReplyHasReplyTo(t *testing.T) {
	a := New(Config{BotToken: "x"})
	message := func(replyTo int64) *Message {
		return &Message{
			MessageID: 50, MessageThreadID: 42, IsTopicMessage: true, Text: "hi",
			Chat:           Chat{ID: -100, Type: "supergroup"},
			ReplyToMessage: &Message{MessageID: replyTo, Text: "before", Chat: Chat{ID: -100, Type: "supergroup"}},
		}
	}
	if m := a.parseMessage(message(42), "telegram:-100:42", nil); m.ReplyTo != nil {
		t.Errorf("a message in a topic replies to %+v", m.ReplyTo)
	}
	if m := a.parseMessage(message(45), "telegram:-100:42", nil); m.ReplyTo == nil || m.ReplyTo.Text != "before" {
		t.Errorf("a reply in a topic has ReplyTo %+v", m.ReplyTo)
	}
}

func TestAllowedUsers(t *testing.T) {
	b := newTestBot(t, Config{AllowedUserIDs: []string{"42"}})
	handled := 0
	b.chat.OnMention(func(context.Context, *chat.Thread, *chat.Message) error {
		handled++
		return nil
	})
	b.mustPost([]byte(`{"update_id":4,"message":` + groupMessage(10, "@test_bot hi") + `}`))
	if handled != 0 {
		t.Error("message from a user not on the list was handled")
	}
}

func TestMediaGroupIsOneMessage(t *testing.T) {
	b := newTestBot(t, Config{}, asyncTasks)
	got := make(chan *chat.Message, 3)
	b.chat.OnDirectMessage(func(_ context.Context, _ *chat.Thread, m *chat.Message) error {
		got <- m
		return nil
	})
	// Time runs ten times faster, so the album settles in 100ms.
	start := time.Now()
	b.adapter.now = func() time.Time { return start.Add(10 * time.Since(start)) }
	b.adapter.sleep = func(ctx context.Context, d time.Duration) error { return pause.For(ctx, d/10) }
	for i, extra := range []string{`"caption":"Holiday"`, `"document":{"file_id":"d2","file_unique_id":"u2","file_name":"b.pdf"}`} {
		media := `"photo":[{"file_id":"p1","file_unique_id":"u1","width":90,"height":90}]`
		if i == 1 {
			media = extra
			extra = ""
		} else {
			extra = "," + extra
		}
		b.mustPost([]byte(fmt.Sprintf(`{"update_id":%d,"message":{"message_id":%d,"date":1,"media_group_id":"g1",
			"chat":{"id":500,"type":"private","first_name":"Alice"},"from":{"id":500,"is_bot":false,"first_name":"Alice"},%s%s}}`, 20+i, 20+i, media, extra)))
	}
	select {
	case m := <-got:
		if m.ID != "500:21" || m.Text != "Holiday" || len(m.Attachments) != 2 {
			t.Errorf("album %q %q with %d attachments", m.ID, m.Text, len(m.Attachments))
		}
	case <-time.After(5 * time.Second):
		t.Fatal("album not delivered")
	}
	b.wait()
	if len(got) != 0 {
		t.Errorf("album delivered %d more times", len(got))
	}
}

// Telegram hears that an update arrived only once it is recorded: when any one
// call to the state store fails, the update is handled all the same, and once.
func TestUpdateSurvivesAFailureOfTheStateStore(t *testing.T) {
	photo := func(id int, extra string) string {
		return fmt.Sprintf(`"message":{"message_id":%d,"date":1,"media_group_id":"g1","chat":{"id":500,"type":"private"},
			"from":{"id":500,"is_bot":false,"first_name":"Alice"},"photo":[{"file_id":"p%d","file_unique_id":"u%d","width":90,"height":90}]%s}`, id, id, id, extra)
	}
	customer := `"chat":{"id":800,"type":"private"},"from":{"id":800,"is_bot":false,"first_name":"Carol"},"business_connection_id":"conn"`
	tests := []struct {
		name    string
		updates []string
		want    string
	}{
		{"message", []string{`"message":` + groupMessage(10, "@test_bot hi")}, "[-100:10 @test_bot hi 0]"},
		{"album", []string{photo(20, `,"caption":"Holiday"`), photo(21, "")}, "[500:21 Holiday 2]"},
		{"edit", []string{`"edited_message":` + groupMessage(10, "new")}, "[edit -100:10 new]"},
		{"business message", []string{`"business_message":{"message_id":5,"date":1,"text":"hi",` + customer + `}`}, "[800:5 hi 0]"},
		{"business edit", []string{`"edited_business_message":{"message_id":5,"date":1,"edit_date":2,"text":"new",` + customer + `}`}, "[edit 800:5 new]"},
	}
	for _, tt := range tests {
		for how, newStore := range map[string]func(n int) *failstore.Store{"refused": failstore.New, "answer lost": failstore.NewLosing} {
			t.Run(tt.name+"/"+how, func(t *testing.T) {
				for n := 1; ; n++ {
					store := newStore(n)
					b := newTestBot(t, Config{BusinessMode: true, AllowUnverifiedWebhooks: true}, asyncTasks, func(b *testBot) {
						b.state = store
						b.onError = func(err error) {
							if !errors.Is(err, failstore.ErrDown) {
								t.Errorf("chat error: %v", err)
							}
						}
					})
					// Time runs twenty times faster, so an album settles in 50ms.
					start := time.Now()
					b.adapter.now = func() time.Time { return start.Add(20 * time.Since(start)) }
					b.adapter.sleep = func(ctx context.Context, d time.Duration) error { return pause.For(ctx, d/20) }
					var mu sync.Mutex
					var got []string
					record := func(s string) {
						mu.Lock()
						defer mu.Unlock()
						got = append(got, s)
					}
					message := func(_ context.Context, _ *chat.Thread, m *chat.Message) error {
						record(fmt.Sprintf("%s %s %d", m.ID, m.Text, len(m.Attachments)))
						return nil
					}
					b.chat.OnMention(message)
					b.chat.OnDirectMessage(message)
					b.chat.OnMessageUpdated(func(_ context.Context, _ *chat.Thread, m, _ *chat.Message) error {
						record("edit " + m.ID + " " + m.Text)
						return nil
					})
					for i, u := range tt.updates {
						body := []byte(fmt.Sprintf(`{"update_id":%d,%s}`, 40+i, u))
						if b.post(body, "").Code != http.StatusOK {
							b.mustPost(body) // Telegram sends it again
						}
					}
					b.wait()
					if fmt.Sprint(got) != tt.want {
						t.Errorf("when %q failed: handled %v, want %s", store.Failed(), got, tt.want)
					}
					if store.Failed() == "" {
						return
					}
				}
			})
		}
	}
}

// An item that comes while the album before it is being recorded, which takes
// long, is delivered too. One that the state store refuses at first does not
// come after the others.
func TestAlbumItemsStayTogether(t *testing.T) {
	photo := func(id int64) *Update {
		return &Update{UpdateID: id, Message: &Message{
			MessageID: id, MediaGroupID: "g1", Chat: Chat{ID: -100, Type: "supergroup"}, From: &User{ID: 1}, Photo: []PhotoSize{{File: File{FileID: "p"}}},
		}}
	}
	tests := []struct {
		name     string
		fail     int           // the call to the state store that fails
		takes    time.Duration // to record a message
		interval time.Duration // between the two items
		want     []int
	}{
		{name: "together", want: []int{2}},
		{name: "refused at first", fail: 7, want: []int{2}},
		{name: "while the first is recorded", takes: 9 * time.Second, interval: 7 * time.Second, want: []int{1, 1}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				store := failstore.New(tt.fail)
				h := &recordingHost{store: store, takes: tt.takes}
				a := New(Config{})
				for id := range int64(2) {
					if err := a.dispatch(t.Context(), h, photo(id+1)); err != nil {
						t.Errorf("item %d: %v", id+1, err)
					}
					time.Sleep(tt.interval)
				}
				h.tasks.Wait()
				if tt.fail != 0 && !strings.HasPrefix(store.Failed(), "Set ") {
					t.Errorf("%q failed, want the second Set", store.Failed())
				}
				if !slices.Equal(h.files, tt.want) {
					t.Errorf("messages with %v files, want %v", h.files, tt.want)
				}
			})
		})
	}
}

// Telegram delivers updates in order, so one that it will never let the adapter
// handle must not hold up those after it.
func TestBusinessMessageOfAnUnknownConnectionIsSkipped(t *testing.T) {
	var failed []error
	b := newTestBot(t, Config{BusinessMode: true}, func(b *testBot) {
		b.onError = func(err error) { failed = append(failed, err) }
	})
	b.api.failOnce("getBusinessConnection", http.StatusBadRequest, "Bad Request: business connection not found")
	b.mustPost([]byte(`{"update_id":30,"business_message":{"message_id":5,"date":1,"business_connection_id":"gone",
		"chat":{"id":800,"type":"private"},"from":{"id":800,"is_bot":false,"first_name":"Carol"},"text":"hi"}}`))
	if len(failed) != 1 || !strings.Contains(failed[0].Error(), "connection not found") {
		t.Errorf("errors %v, want the refusal", failed)
	}
}

func TestSplitLongMessages(t *testing.T) {
	b := newTestBot(t, Config{LongMessages: LongMessagesSplit})
	b.adapter.richOff.Store(true)
	clock := newFakeClock()
	var waits []time.Duration
	b.adapter.now = clock.now
	b.adapter.sleep = func(_ context.Context, d time.Duration) error {
		waits = append(waits, d)
		clock.advance(d)
		return nil
	}
	b.api.failOnce("sendMessage#2", http.StatusTooManyRequests, "Too Many Requests: retry after 1")

	var paragraphs []string
	for i := range 3 {
		paragraphs = append(paragraphs, fmt.Sprintf("Part %d ", i)+strings.Repeat("x", 3000))
	}
	th, _ := b.chat.Thread("telegram:-100")
	sent, err := th.Post(t.Context(), chat.Markdown(strings.Join(paragraphs, "\n\n")))
	if err != nil {
		t.Fatal(err)
	}
	sends := b.api.callsTo("sendMessage")
	if len(sends) != 4 { // three parts, one sent again after a rate limit
		t.Fatalf("%d sends", len(sends))
	}
	for i, want := range []string{"Part 0", "Part 1", "Part 1", "Part 2"} {
		if text := sends[i].JSON["text"].(string); !strings.HasPrefix(text, want) || len(text) > MessageLimit {
			t.Errorf("send %d: %.20q (%d bytes)", i, text, len(text))
		}
	}
	if fmt.Sprint(waits) != "[3.1s 3.1s]" {
		t.Errorf("waits %v", waits)
	}
	if sent.ID != "-100:3" {
		t.Errorf("returned %q, want the last part", sent.ID)
	}
}

func TestEmojiPlaceholdersInMarkdownV2(t *testing.T) {
	b := newTestBot(t, Config{Emoji: chat.NewEmojiResolver(map[chat.Emoji]chat.EmojiFormats{
		"party-parrot": {Unicode: []string{"🦜"}},
		`team\parrot`:  {Unicode: []string{"🐦"}},
	})})
	b.adapter.richOff.Store(true)
	for _, m := range []chat.PostableMessage{
		chat.Markdown("Done! **{{emoji:thumbs_up}}** {{emoji:party-parrot}} {{emoji:team\\parrot}} `{{emoji:rocket}}`"),
		chat.FromAST(markdown.Parse("Done! **{{emoji:thumbs_up}}** {{emoji:party-parrot}} {{emoji:team\\parrot}} `{{emoji:rocket}}`")),
	} {
		if _, err := b.adapter.PostMessage(t.Context(), "telegram:-100", m); err != nil {
			t.Fatal(err)
		}
	}
	for _, call := range b.api.callsTo("sendMessage") {
		if got := call.JSON["text"]; got != "Done\\! *👍* 🦜 🐦 `🚀`" {
			t.Errorf("sent %q", got)
		}
	}
}

func TestTablesAreDrawnAroundTheirEmoji(t *testing.T) {
	const table = "| A | B |\n|---|---|\n| {{emoji:thumbs_up}} | 1 |"
	a := New(Config{})
	for _, m := range []chat.PostableMessage{
		chat.Markdown(table),
		chat.FromAST(markdown.Parse(table)),
		chat.CardMessage(&card.Card{Children: []card.Child{
			card.Table{Headers: []string{"A", "B"}, Rows: [][]string{{"{{emoji:thumbs_up}}", "1"}}},
		}}),
	} {
		if got, want := a.bodies(m).text, "```\nA | B\n--|--\n👍 | 1\n```"; got != want {
			t.Errorf("table = %q, want %q", got, want)
		}
	}
}

func TestSplitFailureReturnsTheLastPartSent(t *testing.T) {
	b := newTestBot(t, Config{LongMessages: LongMessagesSplit})
	b.adapter.richOff.Store(true)
	b.adapter.sleep = func(context.Context, time.Duration) error { return nil }
	b.api.failOnce("sendMessage#2", http.StatusForbidden, "Forbidden: bot was kicked")
	sent, err := b.adapter.PostMessage(t.Context(), "telegram:-100", chat.Text(strings.Repeat("word ", 1500)))
	if err == nil || sent == nil || sent.ID != "-100:1" {
		t.Errorf("got %+v, %v; want the first part and an error", sent, err)
	}
	if n := len(*sent.Delivered); n == 0 || n > MessageLimit || strings.Trim(*sent.Delivered, "word ") != "" {
		t.Errorf("delivered %d bytes, want those of the first part", n)
	}
}

func TestStreamEditsOneMessage(t *testing.T) {
	b := newTestBot(t, Config{StreamingEditInterval: -1})
	b.adapter.richOff.Store(true)
	th, _ := b.chat.Thread("telegram:-100")
	chunks := func(yield func(chat.StreamChunk, error) bool) {
		for _, s := range []string{"Hello", " **wor", "ld**"} {
			if !yield(chat.TextChunk(s), nil) {
				return
			}
		}
	}
	if _, err := th.Stream(t.Context(), chunks, chat.StreamOptions{}); err != nil {
		t.Fatal(err)
	}
	if sends := b.api.callsTo("sendMessage"); len(sends) != 1 || sends[0].JSON["text"] != "..." {
		t.Fatalf("sends %v", sends)
	}
	edits := b.api.callsTo("editMessageText")
	if len(edits) == 0 || edits[len(edits)-1].JSON["text"] != "Hello *world*" {
		t.Fatalf("edits %v", edits)
	}
}

func TestRichEditFallsBackOnABotAPIWithoutRichMessages(t *testing.T) {
	b := newTestBot(t, Config{})
	// An older Bot API ignores rich_message and finds no text.
	b.api.failOnce("editMessageText", http.StatusBadRequest, "Bad Request: message text is empty")
	if _, err := b.adapter.EditMessage(t.Context(), "telegram:-100", "-100:7", chat.Markdown("**done**")); err != nil {
		t.Fatal(err)
	}
	edits := b.api.callsTo("editMessageText")
	if len(edits) != 2 || edits[0].JSON["rich_message"] == nil || edits[1].JSON["text"] != "*done*" {
		t.Fatalf("edits %v", edits)
	}
	if !b.adapter.richOff.Load() {
		t.Error("the adapter keeps trying rich messages")
	}
}

func TestStreamWaitsOutARateLimitBeforeTheLastEdit(t *testing.T) {
	b := newTestBot(t, Config{StreamingEditInterval: -1})
	b.adapter.richOff.Store(true)
	clock := newFakeClock()
	var waits []time.Duration
	b.adapter.now = clock.now
	b.adapter.sleep = func(_ context.Context, d time.Duration) error {
		waits = append(waits, d)
		clock.advance(d)
		return nil
	}
	b.api.failOnce("editMessageText", http.StatusTooManyRequests, "Too Many Requests: retry after 1")
	th, _ := b.chat.Thread("telegram:-100")
	chunks := func(yield func(chat.StreamChunk, error) bool) {
		_ = yield(chat.TextChunk("one"), nil) && yield(chat.TextChunk(" two"), nil) && yield(chat.TextChunk(" three"), nil)
	}
	if _, err := th.Stream(t.Context(), chunks, chat.StreamOptions{}); err != nil {
		t.Fatal(err)
	}
	edits := b.api.callsTo("editMessageText")
	if len(edits) != 2 || edits[1].JSON["text"] != "one two three" {
		t.Errorf("edits %v", edits)
	}
	// The Chat's default edit interval; the rate limit is waited out in the
	// call.
	if fmt.Sprint(waits) != "[500ms]" {
		t.Errorf("waits %v", waits)
	}
}

// Neither a failed start nor a failed last edit may cost the reader the reply.
func TestStreamSurvivesAShortOutage(t *testing.T) {
	for _, method := range []string{"sendMessage", "editMessageText"} {
		t.Run(method, func(t *testing.T) {
			b := newTestBot(t, Config{StreamingEditInterval: time.Hour})
			b.adapter.richOff.Store(true)
			b.adapter.sleep = func(ctx context.Context, _ time.Duration) error { return ctx.Err() }
			b.api.failOnce(method, http.StatusBadGateway, "Bad Gateway")
			none := ""
			chunks := chat.TextChunks(textStream("one", " two", " three"))
			if _, err := b.adapter.Stream(t.Context(), "telegram:-100", chunks, chat.StreamOptions{Placeholder: &none}); err != nil {
				t.Fatal(err)
			}
			calls := append(b.api.callsTo("sendMessage"), b.api.callsTo("editMessageText")...)
			if last := calls[len(calls)-1].JSON["text"]; last != "one two three" {
				t.Errorf("the chat shows %q", last)
			}
		})
	}
}

// A placeholder left behind would look like a reply that never comes.
func TestPlaceholderOfAFailedStreamGoesInAShortOutage(t *testing.T) {
	b := newTestBot(t, Config{})
	b.adapter.sleep = func(ctx context.Context, _ time.Duration) error { return ctx.Err() }
	b.api.failOnce("deleteMessage", http.StatusBadGateway, "Bad Gateway")
	errModel := errors.New("the model failed")
	_, err := b.adapter.Stream(t.Context(), "telegram:-100", func(yield func(chat.StreamChunk, error) bool) {
		yield(chat.StreamChunk{}, errModel)
	}, chat.StreamOptions{})
	if n := len(b.api.callsTo("deleteMessage")); n != 2 || !errors.Is(err, errModel) {
		t.Errorf("%d attempts to delete the placeholder, error %v", n, err)
	}
}

// Stop can come while Telegram answers the first message.
func TestStreamStoppedDuringItsFirstPostIsOneMessage(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cut := &cutcall.Transport{Match: func(r *http.Request) bool { return strings.HasSuffix(r.URL.Path, "/sendMessage") }, Cut: cancel}
	b := newTestBot(t, Config{HTTPClient: cut.Client()})
	b.adapter.richOff.Store(true)
	none := ""
	chunks := func(yield func(chat.StreamChunk, error) bool) {
		_ = yield(chat.TextChunk("Hello"), nil) && yield(chat.StreamChunk{}, ctx.Err())
	}
	sent, err := b.adapter.Stream(ctx, "telegram:-100", chunks, chat.StreamOptions{Placeholder: &none})
	if !errors.Is(err, context.Canceled) {
		t.Errorf("error %v, want the cancellation", err)
	}
	if n := len(b.api.callsTo("sendMessage")); n != 1 || sent == nil {
		t.Errorf("%d messages, returned %+v; want one, and that it is returned", n, sent)
	}
}

func TestNativeStreamingDraftsInPrivateChats(t *testing.T) {
	b := newTestBot(t, Config{NativeStreaming: true})
	th, _ := b.chat.Thread("telegram:500")
	chunks := func(yield func(chat.StreamChunk, error) bool) {
		_ = yield(chat.TextChunk("Hi"), nil) && yield(chat.TextChunk(" **there**"), nil)
	}
	if _, err := th.Stream(t.Context(), chunks, chat.StreamOptions{}); err != nil {
		t.Fatal(err)
	}
	// Rich drafts are refused, so drafts and the message are MarkdownV2.
	if n := len(b.api.callsTo("sendRichMessageDraft")); n != 1 {
		t.Errorf("%d rich drafts", n)
	}
	drafts := b.api.callsTo("sendMessageDraft")
	if len(drafts) == 0 || drafts[0].JSON["parse_mode"] != "MarkdownV2" || drafts[0].JSON["draft_id"] == nil {
		t.Fatalf("drafts %v", drafts)
	}
	sends := b.api.callsTo("sendMessage")
	if len(sends) != 1 || sends[0].JSON["text"] != "Hi *there*" || len(b.api.callsTo("editMessageText")) != 0 {
		t.Errorf("calls %v", b.api.methods())
	}
}

func TestBusinessMessagesAreAnsweredThroughTheConnection(t *testing.T) {
	b := newTestBot(t, Config{BusinessMode: true})
	b.adapter.richOff.Store(true)
	var threads []string
	b.chat.OnDirectMessage(func(ctx context.Context, th *chat.Thread, m *chat.Message) error {
		threads = append(threads, th.ID())
		_, err := th.Post(ctx, chat.Text("Thanks!"))
		return err
	})
	customer := `{"id":800,"is_bot":false,"first_name":"Carol"}`
	b.mustPost([]byte(`{"update_id":30,"business_message":{"message_id":5,"date":1,"business_connection_id":"conn",
		"chat":{"id":800,"type":"private","first_name":"Carol"},"from":` + customer + `,"text":"Is it in stock?"}}`))
	// The owner's own message is not the customer's.
	b.mustPost([]byte(`{"update_id":31,"business_message":{"message_id":6,"date":1,"business_connection_id":"conn",
		"chat":{"id":800,"type":"private","first_name":"Carol"},"from":{"id":7,"is_bot":false,"first_name":"Shop"},"text":"Yes"}}`))
	if fmt.Sprint(threads) != "[telegram:biz:conn:800]" {
		t.Fatalf("threads %v", threads)
	}
	if n := len(b.api.callsTo("getBusinessConnection")); n != 1 {
		t.Errorf("connection fetched %d times", n)
	}
	sends := b.api.callsTo("sendMessage")
	if len(sends) != 1 || sends[0].JSON["business_connection_id"] != "conn" || sends[0].JSON["chat_id"] != "800" {
		t.Errorf("sends %v", sends)
	}
}

func TestEditsReachTheUpdateHandler(t *testing.T) {
	b := newTestBot(t, Config{BusinessMode: true})
	var mu sync.Mutex
	var edits []string
	b.chat.OnMessageUpdated(func(_ context.Context, th *chat.Thread, m, previous *chat.Message) error {
		mu.Lock()
		defer mu.Unlock()
		was := "?"
		if previous != nil {
			was = previous.Text
		}
		edits = append(edits, th.ID()+": "+was+" -> "+m.Text)
		return nil
	})
	b.mustPost([]byte(`{"update_id":1,"message":` + groupMessage(10, "deploy east") + `}`))
	b.mustPost([]byte(`{"update_id":2,"edited_message":` + groupMessage(10, "deploy west") + `}`))
	// Telegram sends the edit again before the first delivery is recorded.
	if err := b.adapter.host.State().Delete(t.Context(), "telegram:webhook-update:"+b.adapter.webhookScope()+":2"); err != nil {
		t.Fatal(err)
	}
	b.mustPost([]byte(`{"update_id":2,"edited_message":` + groupMessage(10, "deploy west") + `}`))
	customer := `"chat":{"id":800,"type":"private","first_name":"Carol"},"from":{"id":800,"is_bot":false,"first_name":"Carol"}`
	b.mustPost([]byte(`{"update_id":3,"business_message":{"message_id":5,"date":1,"business_connection_id":"conn",` + customer + `,"text":"red"}}`))
	b.mustPost([]byte(`{"update_id":4,"edited_business_message":{"message_id":5,"date":1,"edit_date":2,"business_connection_id":"conn",` + customer + `,"text":"blue"}}`))
	b.wait()
	slices.Sort(edits)
	want := []string{"telegram:-100: deploy east -> deploy west", "telegram:biz:conn:800: red -> blue"}
	if !slices.Equal(edits, want) {
		t.Errorf("edits %q, want %q", edits, want)
	}
}

// Polling waits for the record of an edit, so a store that hangs must not
// hold it up for good.
func TestRecordingAnEditHasALimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const limit = dispatchTimeout + once.ConfirmTimeout
		start := time.Now()
		err := New(Config{}).dispatch(t.Context(), hangingHost{}, &Update{UpdateID: 1, EditedMessage: &Message{}})
		if took := time.Since(start); !errors.Is(err, context.DeadlineExceeded) || took > limit {
			t.Errorf("dispatch = %v after %v, want a timeout within %v", err, took, limit)
		}
	})
}

func TestCacheKeepsABusinessChatApartFromTheBotChat(t *testing.T) {
	c := newMessageCache(10, 100)
	direct := ThreadID{ChatID: "800"}.String()
	business := ThreadID{ChatID: "800", BusinessConnectionID: "conn"}.String()
	c.put(&chat.Message{ID: "800:42", ThreadID: direct, Text: "to the bot"})
	c.put(&chat.Message{ID: "800:42", ThreadID: business, Text: "to the shop"})
	if m := c.get(direct, "800:42"); m == nil || m.Text != "to the bot" {
		t.Errorf("direct message %+v", m)
	}
	if m := c.get(business, "800:42"); m == nil || m.Text != "to the shop" {
		t.Errorf("business message %+v", m)
	}
}

func TestPolling(t *testing.T) {
	b := newTestBot(t, Config{})
	var got []string
	b.chat.OnMention(func(_ context.Context, _ *chat.Thread, m *chat.Message) error {
		got = append(got, m.Text)
		return nil
	})
	ctx, cancel := context.WithCancel(t.Context())
	b.api.updates = func(offset float64) string {
		switch offset {
		case 0:
			return `[{"update_id":100,"message":` + groupMessage(10, "@test_bot one") + `},{"update_id":101,"message":` + groupMessage(11, "@test_bot two") + `}]`
		default:
			cancel()
			return `[]`
		}
	}
	if err := b.adapter.RunPolling(ctx, PollingConfig{Timeout: time.Second}); !errors.Is(err, context.Canceled) {
		t.Fatalf("RunPolling: %v", err)
	}
	if fmt.Sprint(got) != "[@test_bot one @test_bot two]" {
		t.Errorf("handled %q", got)
	}
	polls := b.api.callsTo("getUpdates")
	if len(b.api.callsTo("deleteWebhook")) != 1 || len(polls) < 2 || polls[1].JSON["offset"] != float64(102) {
		t.Errorf("calls %v", b.api.methods())
	}
}

func TestPollingStopsOnABadToken(t *testing.T) {
	b := newTestBot(t, Config{})
	b.api.failOnce("getUpdates", http.StatusUnauthorized, "Unauthorized")
	var api *APIError
	if err := b.adapter.RunPolling(t.Context(), PollingConfig{KeepWebhook: true}); !errors.As(err, &api) || api.Code != 401 {
		t.Fatalf("RunPolling: %v", err)
	}
	if strings.Contains(fmt.Sprint(api), "bot-token") {
		t.Errorf("error shows the token: %v", api)
	}
}

func TestMessagesAreRememberedForHistory(t *testing.T) {
	b := newTestBot(t, Config{})
	b.chat.OnMention(func(context.Context, *chat.Thread, *chat.Message) error { return nil })
	b.mustPost([]byte(`{"update_id":5,"message":` + groupMessage(10, "@test_bot first") + `}`))
	b.mustPost([]byte(`{"update_id":6,"message":` + groupMessage(11, "@test_bot second") + `}`))
	page, err := b.adapter.FetchMessages(t.Context(), "telegram:-100", chat.FetchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if ids := messageIDs(page.Messages); ids != "[-100:10 -100:11]" {
		t.Errorf("messages %s", ids)
	}
}

// The state store keeps the messages of a chat's topics with those of the chat.
func TestRecordedHistoryKeepsTopicsApart(t *testing.T) {
	before := newTestBot(t, Config{})
	before.mustPost([]byte(`{"update_id":5,"message":{"message_id":10,"date":1,"chat":{"id":-100,"type":"supergroup","is_forum":true},"from":{"id":5,"first_name":"Al"},"text":"general"}}`))
	before.mustPost([]byte(`{"update_id":6,"message":{"message_id":11,"message_thread_id":7,"is_topic_message":true,"date":2,"chat":{"id":-100,"type":"supergroup","is_forum":true},"from":{"id":5,"first_name":"Al"},"document":{"file_id":"file-1","file_unique_id":"u"}}}`))

	topic, err := before.chat.Thread("telegram:-100:7")
	if err != nil {
		t.Fatal(err)
	}
	// The fake numbers what the bot sends from 1, so it comes first.
	answer, err := topic.Post(t.Context(), chat.Text("answer"))
	if err != nil {
		t.Fatal(err)
	}

	restarted := newTestBot(t, Config{}, func(b *testBot) { b.state = before.state })
	for thread, want := range map[string]string{"telegram:-100": "[-100:10]", "telegram:-100:7": "[" + answer.ID + " -100:11]"} {
		page, err := restarted.adapter.FetchMessages(t.Context(), thread, chat.FetchOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if got := messageIDs(page.Messages); got != want {
			t.Errorf("%s has %s, want %s", thread, got, want)
		}
	}
	page, err := restarted.adapter.FetchChannelMessages(t.Context(), "telegram:-100", chat.FetchOptions{})
	if err != nil || messageIDs(page.Messages) != "["+answer.ID+" -100:10 -100:11]" {
		t.Errorf("the chat has %s, %v", messageIDs(page.Messages), err)
	}
	m, err := restarted.adapter.FetchMessage(t.Context(), "telegram:-100:7", "11")
	if err != nil || m == nil || len(m.Attachments) != 1 || m.Attachments[0].Fetch == nil {
		t.Errorf("the message with a file is %+v, %v", m, err)
	}

	unrecorded := newTestBot(t, Config{DisableThreadHistory: true}, func(b *testBot) { b.state = before.state })
	if page, err := unrecorded.adapter.FetchMessages(t.Context(), "telegram:-100", chat.FetchOptions{}); err != nil || len(page.Messages) != 0 {
		t.Errorf("with DisableThreadHistory: %s, %v", messageIDs(page.Messages), err)
	}
}

func messageIDs(msgs []*chat.Message) string {
	ids := make([]string, len(msgs))
	for i, m := range msgs {
		ids[i] = m.ID
	}
	return fmt.Sprint(ids)
}

// testBot is a Chat with the Telegram adapter, talking to a fake Bot API.
type testBot struct {
	t       *testing.T
	chat    *chat.Chat
	adapter *Adapter
	api     *fakeTelegram
	state   chat.StateStore
	tasks   *sync.WaitGroup
	onError func(error) // for the Chat's errors, which fail the test by default
}

// asyncTasks runs the Chat's background tasks on goroutines.
func asyncTasks(b *testBot) { b.tasks = &sync.WaitGroup{} }

func newTestBot(t *testing.T, cfg Config, opts ...func(*testBot)) *testBot {
	t.Helper()
	b := &testBot{t: t, api: newFakeTelegram(t), state: memory.New(), onError: func(err error) { t.Errorf("chat error: %v", err) }}
	for _, opt := range opts {
		opt(b)
	}
	cfg.BotToken = "bot-token"
	cfg.APIURL = b.api.srv.URL
	b.adapter = New(cfg)
	run := func(task func()) { task() }
	if b.tasks != nil {
		run = func(task func()) { b.tasks.Go(task) }
	}
	c, err := chat.New(t.Context(), chat.Config{
		UserName: "test_bot",
		Adapters: []chat.Adapter{b.adapter},
		State:    b.state,
		Go:       run,
		Logger:   slog.New(slog.DiscardHandler),
		OnError:  func(_ context.Context, err error) { b.onError(err) },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		b.wait()
		_ = c.Shutdown(context.Background())
	})
	b.chat = c
	return b
}

func (b *testBot) wait() {
	if b.tasks != nil {
		b.tasks.Wait()
	}
}

func (b *testBot) post(body []byte, secret string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, "/telegram", strings.NewReader(string(body)))
	if secret != "" {
		r.Header.Set("X-Telegram-Bot-Api-Secret-Token", secret)
	}
	w := httptest.NewRecorder()
	b.chat.Webhook("telegram").ServeHTTP(w, r)
	return w
}

func (b *testBot) mustPost(body []byte) {
	b.t.Helper()
	secret := b.adapter.cfg.SecretToken
	if secret == "" {
		b.adapter.cfg.AllowUnverifiedWebhooks = true
	}
	if w := b.post(body, secret); w.Code != http.StatusOK {
		b.t.Fatalf("status %d: %s", w.Code, w.Body.String())
	}
}

// recordingHost notes how many files the messages delivered to it have.
type recordingHost struct {
	chat.Host
	store chat.StateStore
	takes time.Duration
	tasks sync.WaitGroup

	mu    sync.Mutex
	files []int
}

func (h *recordingHost) State() chat.StateStore { return h.store }

func (h *recordingHost) Go(ctx context.Context, task func(context.Context) error) {
	h.tasks.Go(func() { _ = task(context.WithoutCancel(ctx)) })
}

func (h *recordingHost) ProcessMessage(_ context.Context, _ chat.Adapter, _ string, m *chat.Message) error {
	time.Sleep(h.takes)
	h.mu.Lock()
	defer h.mu.Unlock()
	h.files = append(h.files, len(m.Attachments))
	return nil
}

// hangingHost has a state store that never answers.
type hangingHost struct{ chat.Host }

func (hangingHost) State() chat.StateStore { return hangingStore{} }

type hangingStore struct{ chat.StateStore }

func (hangingStore) SetIfNotExists(ctx context.Context, _ string, _ json.RawMessage, _ time.Duration) (bool, error) {
	<-ctx.Done()
	return false, ctx.Err()
}

func (hangingStore) Get(ctx context.Context, _ string) (json.RawMessage, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// groupMessage is a message from Alice in supergroup -100.
func groupMessage(id int, text string) string {
	m := map[string]any{
		"message_id": id, "date": 1766300000 + id, "text": text,
		"chat": map[string]any{"id": -100, "type": "supergroup", "title": "Ops"},
		"from": map[string]any{"id": 500, "is_bot": false, "first_name": "Alice", "username": "alice"},
	}
	if strings.HasPrefix(text, "@test_bot") {
		m["entities"] = []any{map[string]any{"type": "mention", "offset": 0, "length": len("@test_bot")}}
	}
	data, _ := json.Marshal(m)
	return string(data)
}

// fakeTelegram is the Bot API for bot 999 (@test_bot). Sent messages get
// IDs counting from 1; sendRichMessage is a 404, as on a Bot API without
// rich messages, unless richOK is set.
type fakeTelegram struct {
	srv *httptest.Server

	mu      sync.Mutex
	calls   []apiCall
	nextID  int
	richOK  bool
	fail    map[string]apiFailure
	updates func(offset float64) string
	// captioned are the IDs of messages sent with a file, which have a
	// caption in place of text.
	captioned map[int]bool
}

// apiCall is a call the bot made: its JSON body, or the fields of its form
// with those that hold JSON decoded.
type apiCall struct {
	Method string
	JSON   map[string]any
	// Files are the names of the uploaded files, by form field.
	Files map[string]string
}

type apiFailure struct {
	status      int
	description string
}

func newFakeTelegram(t *testing.T) *fakeTelegram {
	f := &fakeTelegram{fail: map[string]apiFailure{}, captioned: map[int]bool{}}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method, ok := strings.CutPrefix(r.URL.Path, "/botbot-token/")
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"ok":false,"error_code":404,"description":"Not Found"}`)
			return
		}
		call := readCall(t, method, r)
		result, failure := f.handle(call)
		if failure != nil {
			w.WriteHeader(failure.status)
			resp := map[string]any{"ok": false, "error_code": failure.status, "description": failure.description}
			if failure.status == http.StatusTooManyRequests {
				var secs int
				_, _ = fmt.Sscanf(failure.description, "Too Many Requests: retry after %d", &secs)
				resp["parameters"] = map[string]any{"retry_after": secs}
			}
			_ = json.NewEncoder(w).Encode(resp)
			return
		}
		_, _ = io.WriteString(w, `{"ok":true,"result":`+result+`}`)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeTelegram) handle(call apiCall) (string, *apiFailure) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, call)
	n := 0
	for _, c := range f.calls {
		if c.Method == call.Method {
			n++
		}
	}
	for _, key := range []string{call.Method, fmt.Sprintf("%s#%d", call.Method, n)} {
		if failure, ok := f.fail[key]; ok {
			delete(f.fail, key)
			return "", &failure
		}
	}
	if description := refusal(call); description != "" {
		return "", &apiFailure{http.StatusBadRequest, "Bad Request: " + description}
	}
	switch call.Method {
	case "getMe":
		return `{"id":999,"is_bot":true,"first_name":"Bot","username":"test_bot"}`, nil
	case "getUpdates":
		if f.updates == nil {
			return "[]", nil
		}
		f.mu.Unlock()
		defer f.mu.Lock()
		return f.updates(call.JSON["offset"].(float64)), nil
	case "sendRichMessage":
		if !f.richOK {
			return "", &apiFailure{http.StatusNotFound, "Not Found: method not found"}
		}
		return f.sent(call, call.JSON["rich_message"].(map[string]any)["markdown"].(string)), nil
	case "sendRichMessageDraft":
		if !f.richOK {
			return "", &apiFailure{http.StatusNotFound, "Not Found: method not found"}
		}
		return "true", nil
	case "getBusinessConnection":
		return `{"id":"conn","user":{"id":7,"is_bot":false,"first_name":"Shop"},"user_chat_id":7,"date":1,"is_enabled":true,"rights":{"can_reply":true}}`, nil
	case "sendMessage":
		return f.sent(call, call.JSON["text"].(string)), nil
	case "sendDocument", "sendPhoto", "sendVideo", "sendAudio":
		f.captioned[f.nextID+1] = true
		return f.sent(call, ""), nil
	case "sendMediaGroup":
		var sent []string
		for range call.JSON["media"].([]any) {
			f.captioned[f.nextID+1] = true
			sent = append(sent, f.sent(call, ""))
		}
		return "[" + strings.Join(sent, ",") + "]", nil
	case "editMessageCaption":
		return f.message(call, int(call.JSON["message_id"].(float64)), ""), nil
	case "editMessageText":
		if f.captioned[int(call.JSON["message_id"].(float64))] {
			return "", &apiFailure{http.StatusBadRequest, "Bad Request: there is no text in the message to edit"}
		}
		text, ok := call.JSON["text"].(string)
		if !ok {
			if !f.richOK {
				return "", &apiFailure{http.StatusBadRequest, "Bad Request: message text is empty"}
			}
			text = call.JSON["rich_message"].(map[string]any)["markdown"].(string)
		}
		return f.message(call, int(call.JSON["message_id"].(float64)), text), nil
	default:
		return "true", nil
	}
}

// readCall reads a call's JSON or multipart body. As the Bot API does, it
// takes a part without a file name for a field, not a file.
func readCall(t *testing.T, method string, r *http.Request) apiCall {
	call := apiCall{Method: method, JSON: map[string]any{}, Files: map[string]string{}}
	if !strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/") {
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &call.JSON)
		return call
	}
	if err := r.ParseMultipartForm(1 << 20); err != nil {
		t.Errorf("%s: %v", method, err)
		return call
	}
	for name, values := range r.MultipartForm.Value {
		call.JSON[name] = values[0]
		var v any
		if name != "chat_id" && name != "caption" && json.Unmarshal([]byte(values[0]), &v) == nil {
			call.JSON[name] = v
		}
	}
	for name, files := range r.MultipartForm.File {
		call.Files[name] = files[0].Filename
	}
	return call
}

// refusal returns why the Bot API would refuse a call, or "": text that is
// blank, too long or not valid MarkdownV2, or a file that is missing.
func refusal(call apiCall) string {
	if keyboard, ok := call.JSON["reply_markup"].(map[string]any); ok {
		for _, row := range keyboard["inline_keyboard"].([]any) {
			for _, button := range row.([]any) {
				if s, _ := button.(map[string]any)["text"].(string); strings.TrimSpace(s) == "" {
					return "inline keyboard button text is empty"
				}
			}
		}
	}
	text, limit := call.JSON["text"], MessageLimit
	switch call.Method {
	case "sendMessage", "sendMessageDraft":
		if s, ok := text.(string); !ok || strings.TrimSpace(s) == "" {
			return "message text is empty"
		}
	case "sendRichMessage", "sendRichMessageDraft":
		if s := call.JSON["rich_message"].(map[string]any)["markdown"].(string); strings.TrimSpace(s) == "" {
			return "rich message is empty"
		}
	case "sendDocument":
		if call.JSON["document"] == nil && call.Files["document"] == "" {
			return "there is no document in the request"
		}
	}
	if rich, ok := call.JSON["rich_message"].(map[string]any); ok && call.Method == "editMessageText" {
		if s := markdown.PlainText(markdown.Parse(rich["markdown"].(string))); strings.TrimSpace(s) == "" {
			return "message text is empty"
		}
	}
	if caption, ok := call.JSON["caption"]; ok {
		text, limit = caption, CaptionLimit
	}
	if media, ok := call.JSON["media"].([]any); ok {
		for _, item := range media {
			m := item.(map[string]any)
			if name, ok := strings.CutPrefix(m["media"].(string), "attach://"); ok && call.Files[name] == "" {
				return "file attached to the request is missing"
			}
			if d := refusal(apiCall{JSON: m}); d != "" {
				return d
			}
		}
	}
	s, ok := text.(string)
	if !ok {
		return ""
	}
	if call.JSON["parse_mode"] == "MarkdownV2" {
		var err error
		if s, _, err = parseV2(s); err != nil {
			return err.Error()
		}
	}
	switch {
	case utf16.Len(s) > limit:
		return "message is too long"
	case strings.TrimSpace(s) == "":
		return "message text is empty"
	}
	return ""
}

// sent answers a send with the message it made.
func (f *fakeTelegram) sent(call apiCall, text string) string {
	f.nextID++
	return f.message(call, f.nextID, text)
}

func (f *fakeTelegram) message(call apiCall, id int, text string) string {
	chatID := call.JSON["chat_id"].(string)
	m := map[string]any{
		"message_id": id, "date": 1766300000, "text": text,
		"chat": map[string]any{"id": json.Number(chatID), "type": "supergroup"},
		"from": map[string]any{"id": 999, "is_bot": true, "first_name": "Bot", "username": "test_bot"},
	}
	if topic, ok := call.JSON["message_thread_id"]; ok {
		m["message_thread_id"] = topic
		m["is_topic_message"] = true
	}
	data, _ := json.Marshal(m)
	return string(data)
}

// failOnce makes the next call to method fail, or the nth with "method#n".
func (f *fakeTelegram) failOnce(method string, status int, description string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fail[method] = apiFailure{status, description}
}

func (f *fakeTelegram) callsTo(method string) []apiCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []apiCall
	for _, c := range f.calls {
		if c.Method == method {
			out = append(out, c)
		}
	}
	return out
}

func (f *fakeTelegram) methods() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, c := range f.calls {
		out = append(out, c.Method)
	}
	return out
}

// fakeClock is a clock that moves only when told to.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newFakeClock() *fakeClock { return &fakeClock{t: time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)} }

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(max(d, 0))
}
