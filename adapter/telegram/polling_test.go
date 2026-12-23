package telegram

import (
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	chat "github.com/autonomousminds/chat-go"
)

func TestPollingConfirmsTheLastUpdatesWhenStopped(t *testing.T) {
	b := newTestBot(t, Config{})
	ctx, cancel := context.WithCancel(t.Context())
	b.api.updates = func(offset float64) string {
		if offset > 0 {
			return "[]"
		}
		return `[{"update_id":100,"message":` + groupMessage(1, "@test_bot one") + `}]`
	}
	b.chat.OnMention(func(context.Context, *chat.Thread, *chat.Message) error {
		cancel() // the bot is stopped while it handles the update
		return nil
	})
	if err := b.adapter.RunPolling(ctx, PollingConfig{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("RunPolling: %v", err)
	}
	polls := b.api.callsTo("getUpdates")
	if last := polls[len(polls)-1].JSON; last["offset"] != float64(101) || last["timeout"] != float64(0) {
		t.Errorf("last call %v: update 100 will be delivered again", last)
	}
}

// An update the Chat did not take is fetched again.
func TestPollingRepeatsAnUpdateTheChatRefused(t *testing.T) {
	b := newTestBot(t, Config{})
	b.onError = func(error) {} // the refusal is reported too
	if err := b.chat.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
	b.api.updates = func(float64) string {
		return `[{"update_id":100,"message":` + groupMessage(1, "@test_bot one") + `}]`
	}
	if err := b.adapter.RunPolling(t.Context(), PollingConfig{}); !errors.Is(err, chat.ErrShutdown) {
		t.Fatalf("RunPolling: %v", err)
	}
	for _, poll := range b.api.callsTo("getUpdates") {
		if poll.JSON["offset"] == float64(101) {
			t.Error("update 100 was confirmed")
		}
	}
}

func TestPollingSkipsAnUpdateItCannotRead(t *testing.T) {
	b := newTestBot(t, Config{})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	b.api.updates = func(offset float64) string {
		if offset > 100 {
			return "[]"
		}
		return `[{"update_id":100,"message":{"message_id":"not a number"}},{"update_id":101,"message":` + groupMessage(2, "@test_bot two") + `}]`
	}
	got := ""
	b.chat.OnMention(func(_ context.Context, _ *chat.Thread, m *chat.Message) error {
		got = m.ID
		cancel()
		return nil
	})
	_ = b.adapter.RunPolling(ctx, PollingConfig{})
	if got != "-100:2" {
		t.Errorf("handled %q, want the update after the unreadable one", got)
	}
}

func TestPollingRetriesDeletingTheWebhook(t *testing.T) {
	b := newTestBot(t, Config{})
	b.api.failOnce("deleteWebhook", http.StatusBadGateway, "Bad Gateway")
	b.adapter.sleep = func(ctx context.Context, _ time.Duration) error { return ctx.Err() }
	ctx, cancel := context.WithCancel(t.Context())
	b.api.updates = func(float64) string { cancel(); return "[]" }
	if err := b.adapter.RunPolling(ctx, PollingConfig{}); !errors.Is(err, context.Canceled) {
		t.Errorf("RunPolling: %v", err)
	}
	if n := len(b.api.callsTo("deleteWebhook")); n != 2 {
		t.Errorf("%d deleteWebhook calls, want 2", n)
	}
}

func TestPollingWaitsOutARateLimit(t *testing.T) {
	b := newTestBot(t, Config{})
	b.api.failOnce("getUpdates", http.StatusTooManyRequests, "Too Many Requests: retry after 45")
	ctx, cancel := context.WithCancel(t.Context())
	var waited time.Duration
	b.adapter.sleep = func(ctx context.Context, d time.Duration) error {
		waited = d
		cancel()
		return ctx.Err()
	}
	_ = b.adapter.RunPolling(ctx, PollingConfig{})
	if waited != 45*time.Second {
		t.Errorf("waited %v, want the 45s Telegram asked for", waited)
	}
}

// Each failure in a row doubles the wait, and a poll that works ends the row.
func TestPollingBacksOff(t *testing.T) {
	b := newTestBot(t, Config{})
	for _, poll := range []string{"1", "2", "4"} {
		b.api.failOnce("getUpdates#"+poll, http.StatusBadGateway, "Bad Gateway")
	}
	b.api.updates = func(float64) string { return "[]" }
	ctx, cancel := context.WithCancel(t.Context())
	var waits []time.Duration
	b.adapter.sleep = func(ctx context.Context, d time.Duration) error {
		if waits = append(waits, d); len(waits) == 3 {
			cancel()
		}
		return ctx.Err()
	}
	_ = b.adapter.RunPolling(ctx, PollingConfig{RetryDelay: time.Second, KeepWebhook: true})
	if want := []time.Duration{time.Second, 2 * time.Second, time.Second}; !slices.Equal(waits, want) {
		t.Errorf("waited %v, want %v", waits, want)
	}
}

func TestPollingOutlastsTheHTTPClientsTimeout(t *testing.T) {
	// A long poll may last longer than the client allows other calls.
	b := newTestBot(t, Config{HTTPClient: &http.Client{Timeout: 50 * time.Millisecond}})
	ctx, cancel := context.WithCancel(t.Context())
	b.api.updates = func(float64) string {
		time.Sleep(150 * time.Millisecond)
		return "[]"
	}
	polls := 0
	b.adapter.sleep = func(ctx context.Context, _ time.Duration) error {
		t.Error("the poll failed")
		cancel()
		return ctx.Err()
	}
	inner := b.api.updates
	b.api.updates = func(o float64) string {
		if polls++; polls == 2 {
			cancel()
		}
		return inner(o)
	}
	_ = b.adapter.RunPolling(ctx, PollingConfig{Timeout: time.Second})
}

func TestPollingDefaults(t *testing.T) {
	a := New(Config{BotToken: "x"})
	tests := []struct{ in, want time.Duration }{
		{0, 30 * time.Second},
		{200 * time.Millisecond, time.Second}, // never a busy loop
		{time.Hour, 300 * time.Second},
	}
	for _, tt := range tests {
		if got := a.pollingDefaults(PollingConfig{Timeout: tt.in}).Timeout; got != tt.want {
			t.Errorf("Timeout %v becomes %v, want %v", tt.in, got, tt.want)
		}
	}
}

func TestErrorsNeverShowTheToken(t *testing.T) {
	// A token read from a file often ends in a newline, which makes the
	// request's URL invalid.
	const secret = "123:secret"
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"ok":true,"result":{"file_id":"f","file_path":"a\nb"}}`)
	}))
	defer api.Close()
	badToken := New(Config{BotToken: secret + "\n", APIURL: api.URL})
	if err := badToken.call(t.Context(), "getMe", nil, nil); err == nil || strings.Contains(err.Error(), secret) {
		t.Errorf("call: %v", err)
	}
	badPath := New(Config{BotToken: secret, APIURL: api.URL})
	if _, err := badPath.DownloadFile(t.Context(), "f"); err == nil || strings.Contains(err.Error(), secret) {
		t.Errorf("download: %v", err)
	}
}

func TestWebhookSkipsAnUpdateItCannotRead(t *testing.T) {
	b := newTestBot(t, Config{SecretToken: "s"})
	if w := b.post([]byte(`{"update_id":1,"message":{"message_id":"x"}}`), "s"); w.Code != http.StatusOK {
		t.Errorf("status %d: Telegram would send it again", w.Code)
	}
	if w := b.post([]byte(`{`), "s"); w.Code != http.StatusBadRequest {
		t.Errorf("broken JSON: status %d", w.Code)
	}
}

func TestServiceMessagesAreIgnored(t *testing.T) {
	b := newTestBot(t, Config{})
	b.chat.OnDirectMessage(func(_ context.Context, _ *chat.Thread, m *chat.Message) error {
		t.Errorf("handled %q", m.ID)
		return nil
	})
	b.mustPost([]byte(`{"update_id":1,"message":{"message_id":5,"date":1,"chat":{"id":500,"type":"private"},` +
		`"from":{"id":500,"first_name":"Alice"},"pinned_message":{"message_id":4}}}`))
	if n := len(b.api.callsTo("sendChatAction")); n != 0 {
		t.Errorf("typed %d times", n)
	}
}

func TestPollingAsksForBusinessUpdates(t *testing.T) {
	for _, tt := range []struct {
		name     string
		business bool
		asked    []string
		want     []string
	}{
		{"Telegram's choice", false, nil, nil},
		{"business mode", true, nil, slices.Concat(defaultUpdates, businessUpdates)},
		{"business mode with a list", true, []string{"message", "business_message"},
			[]string{"message", "business_message", "business_connection", "edited_business_message"}},
	} {
		a := New(Config{BusinessMode: tt.business})
		if got := a.pollingDefaults(PollingConfig{AllowedUpdates: tt.asked}).AllowedUpdates; !slices.Equal(got, tt.want) {
			t.Errorf("%s: %v, want %v", tt.name, got, tt.want)
		}
	}
}

func TestTypingShowsOnlyInPrivateChats(t *testing.T) {
	for chatType, want := range map[string]int{"private": 1, "group": 0} {
		b := newTestBot(t, Config{})
		b.mustPost([]byte(`{"update_id":1,"message":{"message_id":5,"date":1,"chat":{"id":500,"type":"` + chatType + `"},` +
			`"from":{"id":500,"first_name":"Alice"},"text":"hi"}}`))
		b.wait()
		if got := len(b.api.callsTo("sendChatAction")); got != want {
			t.Errorf("%s: typed %d times, want %d", chatType, got, want)
		}
	}
}

func TestAChecklistIsAnswered(t *testing.T) {
	b := newTestBot(t, Config{})
	var got *chat.Message
	b.chat.OnDirectMessage(func(_ context.Context, _ *chat.Thread, m *chat.Message) error { got = m; return nil })
	b.mustPost([]byte(`{"update_id":1,"message":{"message_id":5,"date":1,"chat":{"id":500,"type":"private"},` +
		`"from":{"id":500,"first_name":"Alice"},"checklist":{"title":"Trip","tasks":[{"id":1,"text":"pack"}]}}}`))
	if got == nil || got.Text != "☑️ Trip\n\n- [ ] pack" {
		t.Errorf("message %+v", got)
	}
}

func TestReactionsReachTheTopicAndNameTheActor(t *testing.T) {
	b := newTestBot(t, Config{})
	topic := strings.Replace(groupMessage(10, "hi"), `"message_id":10`, `"message_id":10,"message_thread_id":7,"is_topic_message":true`, 1)
	b.mustPost([]byte(`{"update_id":1,"message":` + topic + `}`))
	var got *chat.ReactionEvent
	b.chat.OnReaction("", func(_ context.Context, e *chat.ReactionEvent) error { got = e; return nil })
	b.mustPost([]byte(`{"update_id":2,"message_reaction":{"chat":{"id":-100,"type":"supergroup","title":"Ops"},"message_id":10,` +
		`"actor_chat":{"id":-200,"type":"channel","title":"News"},"date":1,"old_reaction":[],"new_reaction":[{"type":"emoji","emoji":"👍"}]}}`))
	if got == nil {
		t.Fatal("no reaction")
	}
	if got.ThreadID != "telegram:-100:7" || got.User.UserID != "chat:-200" {
		t.Errorf("reaction in %s by %s", got.ThreadID, got.User.UserID)
	}
}

func TestChannelHistoryKeepsBusinessChatsApart(t *testing.T) {
	a := New(Config{BotToken: "x"})
	for _, thread := range []string{"telegram:5", "telegram:biz:conn:5"} {
		a.cache.put(&chat.Message{ID: "5:1", ThreadID: thread, Text: thread})
	}
	for _, channel := range []string{"telegram:5", "telegram:biz:conn:5"} {
		page, err := a.FetchChannelMessages(t.Context(), channel, chat.FetchOptions{})
		if err != nil || len(page.Messages) != 1 || page.Messages[0].Text != channel {
			t.Errorf("%s: %d messages, %v", channel, len(page.Messages), err)
		}
	}
}

func TestEditThatChangesNothingSucceeds(t *testing.T) {
	b := newTestBot(t, Config{})
	b.api.failOnce("editMessageText", http.StatusBadRequest, "Bad Request: message is not modified: specified new message content is the same")
	sent, err := b.adapter.EditMessage(t.Context(), "telegram:-100", "-100:3", chat.Text("same"))
	if err != nil || sent.ID != "-100:3" || sent.ThreadID != "telegram:-100" {
		t.Errorf("sent %+v, %v", sent, err)
	}
}

func TestStreamThatFailsBeforeAnyTextLeavesNoPlaceholder(t *testing.T) {
	b := newTestBot(t, Config{})
	failed := errors.New("model failed")
	sent, err := b.adapter.Stream(t.Context(), "telegram:-100", func(yield func(chat.StreamChunk, error) bool) {
		yield(chat.StreamChunk{}, failed)
	}, chat.StreamOptions{})
	if sent != nil || !errors.Is(err, failed) {
		t.Errorf("got %+v, %v", sent, err)
	}
	if deleted := b.api.callsTo("deleteMessage"); len(deleted) != 1 {
		t.Errorf("deleted %v, want the placeholder", deleted)
	}
}

func TestBlankStreamLeavesNoPlaceholder(t *testing.T) {
	b := newTestBot(t, Config{})
	sent, err := b.adapter.Stream(t.Context(), "telegram:-100", chat.TextChunks(textStream("\n")), chat.StreamOptions{})
	if sent != nil || !errors.Is(err, ErrEmptyMessage) {
		t.Errorf("got %+v, %v", sent, err)
	}
	if deleted := b.api.callsTo("deleteMessage"); len(deleted) != 1 {
		t.Errorf("deleted %v, want the placeholder", deleted)
	}
}

func TestStreamWaitsForMoreThanMarkup(t *testing.T) {
	none := ""
	for _, start := range []string{"\n", "#", "```", "> ", "- "} {
		for _, rich := range []bool{true, false} {
			t.Run(fmt.Sprintf("%q rich=%v", start, rich), func(t *testing.T) {
				chunks := chat.TextChunks(textStream(start, start+"\nHi", " there"))
				b := newTestBot(t, Config{StreamingEditInterval: -1})
				b.api.richOK = rich
				if _, err := b.adapter.Stream(t.Context(), "telegram:-100", chunks, chat.StreamOptions{Placeholder: &none}); err != nil {
					t.Error(err)
				}
				b = newTestBot(t, Config{NativeStreaming: true})
				b.api.richOK = rich
				if !rich {
					b.adapter.richOff.Store(true)
				}
				if _, err := b.adapter.Stream(t.Context(), "telegram:500", chunks, chat.StreamOptions{UpdateInterval: time.Nanosecond}); err != nil {
					t.Error(err)
				}
				if n := len(b.api.callsTo("sendRichMessageDraft")) + len(b.api.callsTo("sendMessageDraft")); n < 2 {
					t.Errorf("%d drafts: they stopped", n)
				}
			})
		}
	}
}

func TestMarkupWithoutTextLeavesThePlaceholder(t *testing.T) {
	for _, rich := range []bool{true, false} {
		b := newTestBot(t, Config{StreamingEditInterval: -1})
		b.api.richOK = rich
		b.adapter.richOff.Store(!rich)
		chunks := chat.TextChunks(textStream("#", " ", "Title"))
		if _, err := b.adapter.Stream(t.Context(), "telegram:-100", chunks, chat.StreamOptions{}); err != nil {
			t.Fatal(err)
		}
		if b.adapter.richOff.Load() == rich {
			t.Errorf("rich messages were on = %v, and are off = %v after the stream", rich, rich)
		}
		for _, c := range b.api.callsTo("editMessageText") {
			if d := refusal(c); d != "" {
				t.Errorf("edit %v refused: %s", c.JSON, d)
			}
		}
	}
}

func TestLongStreamsAreSplitWhenTheyEnd(t *testing.T) {
	reply := func(paragraphs int) string {
		return strings.TrimSpace(strings.Repeat(strings.Repeat("a", 999)+"\n\n", paragraphs))
	}
	for name, tt := range map[string]struct {
		config  Config
		thread  string
		richOff bool
		want    string
	}{
		"edited":                           {Config{}, "telegram:-100", true, reply(9)},
		"edited, first long answer":        {Config{}, "telegram:-100", false, reply(9)}, // learns that rich messages are refused
		"edited, more than a rich message": {Config{}, "telegram:-100", false, reply(36)},
		"draft":                            {Config{NativeStreaming: true}, "telegram:500", true, reply(9)},
	} {
		tt.config.LongMessages = LongMessagesSplit
		b := newTestBot(t, tt.config)
		b.adapter.richOff.Store(tt.richOff)
		b.adapter.sleep = func(context.Context, time.Duration) error { return nil }
		sent, err := b.adapter.Stream(t.Context(), tt.thread, chat.TextChunks(textStream("aaaa", tt.want[4:])), chat.StreamOptions{})
		if err != nil {
			t.Fatal(name, err)
		}
		shown := map[string]string{} // what each message shows in the end
		var ids []string
		for _, c := range b.api.callsTo("sendMessage") {
			ids = append(ids, strconv.Itoa(len(ids)+1))
			shown[ids[len(ids)-1]] = c.JSON["text"].(string)
		}
		for _, c := range b.api.callsTo("editMessageText") {
			if text, ok := c.JSON["text"].(string); ok {
				shown[fmt.Sprint(c.JSON["message_id"])] = text
			}
		}
		var got []string
		for _, id := range ids {
			got = append(got, shown[id])
		}
		if strings.Join(got, "\n\n") != tt.want {
			t.Errorf("%s: %d messages do not hold the whole reply", name, len(got))
		}
		if _, last, _ := strings.Cut(sent.ID, ":"); last != ids[len(ids)-1] {
			t.Errorf("%s: returned message %s of %d", name, last, len(ids))
		}
	}
}

func TestSplitStreamReportsWhatWasDelivered(t *testing.T) {
	b := newTestBot(t, Config{LongMessages: LongMessagesSplit, StreamingEditInterval: -1})
	b.adapter.richOff.Store(true)
	b.adapter.sleep = func(context.Context, time.Duration) error { return nil }
	b.api.failOnce("sendMessage#2", http.StatusForbidden, "Forbidden: bot was kicked")
	first, second := strings.Repeat("a", 3000), strings.Repeat("b", 3000)
	sent, err := b.adapter.Stream(t.Context(), "telegram:-100", chat.TextChunks(textStream("aaaa", first[4:]+"\n\n"+second)), chat.StreamOptions{})
	if err == nil || sent == nil || sent.Delivered == nil || *sent.Delivered != first {
		t.Errorf("got %+v, %v; want the first part and an error", sent, err)
	}
}

func TestStreamThatStartsWithALongChunkIsSplit(t *testing.T) {
	for _, richOff := range []bool{true, false} { // the second learns it from the first send
		b := newTestBot(t, Config{LongMessages: LongMessagesSplit, StreamingEditInterval: -1})
		b.adapter.richOff.Store(richOff)
		b.adapter.sleep = func(context.Context, time.Duration) error { return nil }
		none := ""
		first := strings.Repeat("a", 3000) + "\n\n" + strings.Repeat("b", 3000)
		chunks := chat.TextChunks(textStream(first, "\n\nThe end"))
		if _, err := b.adapter.Stream(t.Context(), "telegram:-100", chunks, chat.StreamOptions{Placeholder: &none}); err != nil {
			t.Fatal(err)
		}
		var sent []string
		for _, c := range b.api.callsTo("sendMessage") {
			sent = append(sent, c.JSON["text"].(string))
		}
		if got := strings.Join(sent, "\n\n"); got != first+"\n\nThe end" {
			t.Errorf("%d messages, ending %q", len(sent), got[max(0, len(got)-20):])
		}
		if edits := b.api.callsTo("editMessageText"); len(edits) != 0 {
			t.Errorf("%d edits", len(edits))
		}
	}
}

func TestBusinessChatsStreamByEditing(t *testing.T) {
	b := newTestBot(t, Config{NativeStreaming: true, BusinessMode: true, StreamingEditInterval: -1})
	if _, err := b.adapter.Stream(t.Context(), "telegram:biz:conn:800", chat.TextChunks(textStream("Hi", " there")), chat.StreamOptions{}); err != nil {
		t.Fatal(err)
	}
	for _, c := range b.api.calls {
		if c.Method != "getMe" && c.JSON["business_connection_id"] != "conn" {
			t.Errorf("called %s with %v", c.Method, c.JSON)
		}
	}
}

func TestStreamErrorKeepsTheTextThatArrived(t *testing.T) {
	broken := errors.New("model overloaded")
	chunks := func(yield func(chat.StreamChunk, error) bool) {
		_ = yield(chat.StreamChunk{Markdown: "Partial {{emoji:rocket}} answer"}, nil) && yield(chat.StreamChunk{}, broken)
	}
	tests := []struct {
		name     string
		thread   string
		native   bool
		method   string
		wantText string
	}{
		{"edits", "telegram:-100", false, "editMessageText", `Partial 🚀 answer`},
		{"native draft", "telegram:500", true, "sendRichMessage", `Partial 🚀 answer`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := newTestBot(t, Config{NativeStreaming: tt.native})
			b.api.richOK = tt.native
			b.adapter.sleep = func(ctx context.Context, _ time.Duration) error { return ctx.Err() }
			_, err := b.adapter.Stream(t.Context(), tt.thread, chunks, chat.StreamOptions{})
			if !errors.Is(err, broken) {
				t.Errorf("error %v", err)
			}
			calls := b.api.callsTo(tt.method)
			if len(calls) == 0 {
				t.Fatalf("the text was not written: %v", b.api.methods())
			}
			got, _ := calls[len(calls)-1].JSON["text"].(string)
			if rich, ok := calls[len(calls)-1].JSON["rich_message"].(map[string]any); ok {
				got = rich["markdown"].(string)
			}
			if got != tt.wantText {
				t.Errorf("wrote %q, want %q", got, tt.wantText)
			}
		})
	}
}

func TestOpenDMNeedsAUserID(t *testing.T) {
	a := New(Config{BotToken: "x"})
	if id, err := a.OpenDM(t.Context(), "500"); err != nil || id != "telegram:500" {
		t.Errorf("%q, %v", id, err)
	}
	if id, err := a.OpenDM(t.Context(), "chat:-100"); err == nil {
		t.Errorf("a channel's author ID gave %q", id)
	}
	if a.IsDM("telegram:@news") {
		t.Error("a public channel counts as a direct message")
	}
}

// textStream returns a stream of the parts.
func textStream(parts ...string) iter.Seq2[string, error] {
	return func(yield func(string, error) bool) {
		for _, p := range parts {
			if !yield(p, nil) {
				return
			}
		}
	}
}
