package discord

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
	"testing"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/card"
	"github.com/autonomousminds/chat-go/state/memory"
)

func TestCommandAnswersAreChangedThroughTheInteraction(t *testing.T) {
	tests := []struct {
		name  string
		flags int
		// lateToken makes Discord refuse the interaction token.
		lateToken bool
		want      []string
		wantErr   bool
	}{
		{name: "ephemeral", flags: FlagEphemeral, want: []string{
			"PATCH /webhooks/100/tok/messages/@original",
			"PATCH /webhooks/100/tok/messages/900",
			"DELETE /webhooks/100/tok/messages/900",
		}},
		{name: "token expired", lateToken: true, want: []string{
			"PATCH /webhooks/100/tok/messages/@original",
			"POST /channels/222/messages",
			"PATCH /channels/222/messages/900",
			"DELETE /channels/222/messages/900",
		}},
		{name: "ephemeral, token expired", flags: FlagEphemeral, lateToken: true, wantErr: true, want: []string{
			"PATCH /webhooks/100/tok/messages/@original",
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a, calls := newScriptedAPI(t, func(w http.ResponseWriter, r *http.Request) {
				if tt.lateToken && strings.HasPrefix(r.URL.Path, "/webhooks/") {
					w.WriteHeader(http.StatusUnauthorized)
					_, _ = io.WriteString(w, `{"message":"Invalid Webhook Token","code":50027}`)
					return
				}
				_, _ = io.WriteString(w, `{"id":"900"}`)
			})
			ctx := context.WithValue(t.Context(), commandKey{}, &commandReply{channelID: "discord:111:222", token: "tok", flags: tt.flags})
			sent, err := a.PostChannelMessage(ctx, "discord:111:222", chat.Text("working"))
			if (err != nil) != tt.wantErr {
				t.Fatalf("posting: %v", err)
			}
			if err == nil {
				if _, err := a.EditMessage(ctx, sent.ThreadID, sent.ID, chat.Text("done")); err != nil {
					t.Error(err)
				}
				if err := a.DeleteMessage(ctx, sent.ThreadID, sent.ID); err != nil {
					t.Error(err)
				}
			}
			if got := calls(); !slices.Equal(got, tt.want) {
				t.Errorf("calls\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(tt.want, "\n"))
			}
		})
	}
}

func TestCommandAnswersKeepTheirOrder(t *testing.T) {
	// A follow-up that overtook the first answer would take its place.
	started := make(chan struct{})
	var once sync.Once
	a, calls := newScriptedAPI(t, func(w http.ResponseWriter, r *http.Request) {
		once.Do(func() { close(started); time.Sleep(50 * time.Millisecond) })
		_, _ = io.WriteString(w, `{"id":"900"}`)
	})
	ctx := context.WithValue(t.Context(), commandKey{}, &commandReply{channelID: "discord:111:222", token: "tok"})
	inFlight := make(chan int, 1)
	var wg sync.WaitGroup
	wg.Go(func() { _, _ = a.PostMessage(ctx, "discord:111:222", chat.Text("first")) })
	<-started
	wg.Go(func() {
		time.Sleep(20 * time.Millisecond)
		inFlight <- len(calls())
	})
	_, err := a.PostMessage(ctx, "discord:111:222", chat.Text("second"))
	wg.Wait()
	if err != nil {
		t.Fatal(err)
	}
	if n := <-inFlight; n != 1 {
		t.Errorf("%d answers in flight at once", n)
	}
}

func TestAFailedFirstAnswerCanBeRetried(t *testing.T) {
	failed := false
	a, calls := newScriptedAPI(t, func(w http.ResponseWriter, _ *http.Request) {
		if !failed {
			failed = true
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		_, _ = io.WriteString(w, `{"id":"900"}`)
	})
	ctx := context.WithValue(t.Context(), commandKey{}, &commandReply{channelID: "discord:111:222", token: "tok"})
	if _, err := a.PostMessage(ctx, "discord:111:222", chat.Text("x")); err == nil {
		t.Fatal("no error for HTTP 502")
	}
	if _, err := a.PostMessage(ctx, "discord:111:222", chat.Text("x")); err != nil {
		t.Fatal(err)
	}
	const original = "PATCH /webhooks/100/tok/messages/@original"
	if got := calls(); !slices.Equal(got, []string{original, original}) {
		t.Errorf("calls %q", got)
	}
}

func TestSentMessageIsReturnedWhenItsFormatIsNotRecorded(t *testing.T) {
	a, _ := newScriptedAPI(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, `{"id":"900"}`) })
	a.cfg.ContentFormat = ContentComponentsV2
	a.host = brokenStateHost{a.host}
	sent, err := a.PostMessage(t.Context(), "discord:111:222", chat.CardMessage(&card.Card{Title: "Deployed"}))
	if err != nil || sent.ID != "900" {
		t.Errorf("sent %+v, error %v: the caller would post it again", sent, err)
	}
}

func TestNativePayloadIsNotChanged(t *testing.T) {
	a, _ := newScriptedAPI(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, `{"id":"900"}`) })
	native := &MessagePayload{Flags: flagIsComponentsV2, Components: []Component{{Type: ComponentContainer, Components: []Component{textDisplay("Report")}}}}
	m := chat.PostableMessage{Body: chat.NativeBody{Message: native}, Files: []chat.FileUpload{{Filename: "a.csv", Data: []byte("a")}}}
	if _, err := a.PostMessage(t.Context(), "discord:111:222", m); err != nil {
		t.Fatal(err)
	}
	if n := len(native.Components[0].Components); n != 1 {
		t.Errorf("the caller's container now has %d components, want 1", n)
	}
}

func TestReactWithACustomEmoji(t *testing.T) {
	for _, emoji := range []chat.Emoji{"party:123", "<:party:123>", "<a:party:123>"} {
		a, calls := newScriptedAPI(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
		if err := a.AddReaction(t.Context(), "discord:111:222", "900", emoji); err != nil {
			t.Fatal(err)
		}
		if got := calls(); !slices.Equal(got, []string{"PUT /channels/222/messages/900/reactions/party:123/@me"}) {
			t.Errorf("%s: calls %q", emoji, got)
		}
	}
}

func TestDiscordsOwnMessagesAreIgnored(t *testing.T) {
	const pinned, reply = 6, 19
	b := newTestBot(t, Config{RespondToChannelIDs: []string{"222"}})
	var got []string
	b.chat.OnMention(func(_ context.Context, _ *chat.Thread, m *chat.Message) error {
		got = append(got, m.ID)
		return nil
	})
	for id, typ := range map[string]int{"701": pinned, "702": reply} {
		m := gatewayMessage(id, "222", "")
		m["type"] = typ
		b.mustForward("GATEWAY_MESSAGE_CREATE", m)
	}
	if !slices.Equal(got, []string{"702"}) {
		t.Errorf("handled messages %q, want only the reply", got)
	}
}

func TestListThreadsReadsEveryArchivedPage(t *testing.T) {
	a, _ := newScriptedAPI(t, func(w http.ResponseWriter, r *http.Request) {
		archived := func(id, at string) map[string]any {
			return map[string]any{"id": id, "type": ChannelPublicThread, "parent_id": "222", "thread_metadata": map[string]any{"archive_timestamp": at}}
		}
		var out any
		switch r.URL.Path {
		case "/guilds/111/threads/active":
			active := archived("0", "2026-12-01T00:00:00Z")
			active["last_message_id"] = "1452000000000000000"
			out = map[string]any{"threads": []any{active}}
		case "/channels/222/threads/archived/public":
			if r.URL.Query().Get("before") == "" {
				out = map[string]any{"threads": []any{archived("1", "2026-12-02T00:00:00Z"), archived("2", "2026-12-01T00:00:00Z")}, "has_more": true}
			} else {
				out = map[string]any{"threads": []any{archived("3", "2026-11-01T00:00:00Z")}}
			}
		case "/channels/2/messages":
			w.WriteHeader(http.StatusForbidden)
			out = map[string]any{"message": "Missing Access", "code": 50001}
		default:
			out = []any{}
		}
		_ = json.NewEncoder(w).Encode(out)
	})
	var ids []string
	for cursor := ""; ; {
		page, err := a.ListThreads(t.Context(), "discord:111:222", cursor, 2)
		if err != nil {
			t.Fatal(err)
		}
		for _, th := range page.Threads {
			ids = append(ids, th.ID)
			if th.ID == "discord:111:222:0" && th.LastReplyAt.UnixMilli() != 1452000000000000000>>22+1420070400000 {
				t.Errorf("last reply at %v, want when the last message was sent", th.LastReplyAt)
			}
		}
		if cursor = page.NextCursor; cursor == "" {
			break
		}
	}
	if !slices.Equal(ids, []string{"discord:111:222:0", "discord:111:222:1", "discord:111:222:2", "discord:111:222:3"}) {
		t.Errorf("threads %q", ids)
	}
}

func TestChannelCacheStaysFast(t *testing.T) {
	c := channelCache{now: time.Now}
	started := time.Now()
	for i := range 60000 {
		c.remember(string(rune(i+1)), "")
	}
	if d := time.Since(started); d > 5*time.Second {
		t.Errorf("remembering 60,000 channels took %v", d)
	}
}

func TestHistoryLeavesOutDiscordsOwnMessages(t *testing.T) {
	a, _ := newScriptedAPI(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`[{"id":"3","type":0,"content":"hi"},{"id":"2","type":18,"content":"Thread name"},{"id":"1","type":19,"content":"yes"}]`))
	})
	page, err := a.FetchMessages(t.Context(), "discord:111:222", chat.FetchOptions{Limit: 3})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Messages) != 2 || page.Messages[0].ID != "1" || page.Messages[1].ID != "3" || page.NextCursor != "1" {
		t.Errorf("page %+v", page)
	}
}

func TestAReplyNamesTheMessageItAnswers(t *testing.T) {
	a, _ := newScriptedAPI(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`[
			{"id":"4","type":19,"content":"yes","referenced_message":{"id":"1","type":0,"content":"Ship it?"}},
			{"id":"3","type":19,"content":"to a deleted message","referenced_message":null},
			{"id":"2","type":0,"content":"hi"}]`))
	})
	page, err := a.FetchMessages(t.Context(), "discord:111:222", chat.FetchOptions{Limit: 3})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Messages) != 3 {
		t.Fatalf("page %+v", page)
	}
	if page.Messages[0].ReplyTo != nil || page.Messages[1].ReplyTo != nil {
		t.Error("ReplyTo is set without a message to reply to")
	}
	if re := page.Messages[2].ReplyTo; re == nil || re.ID != "1" || re.Text != "Ship it?" {
		t.Errorf("ReplyTo = %+v", re)
	}
}

func TestStickersAndPollsAreDescribed(t *testing.T) {
	a := New(Config{ApplicationID: testAppID})
	tests := []struct{ in, text, file string }{
		{`{"id":"1","sticker_items":[{"id":"5","name":"Wave","format_type":1}]}`, "Wave", "https://cdn.discordapp.com/stickers/5.png"},
		{`{"id":"1","content":"hi","sticker_items":[{"id":"5","name":"Wave","format_type":4}]}`, "hi", "https://media.discordapp.net/stickers/5.gif"},
		{`{"id":"1","sticker_items":[{"id":"5","name":"Wave","format_type":3}]}`, "Wave", ""},
		{`{"id":"1","message_snapshots":[{"message":{"content":"","sticker_items":[{"id":"5","name":"Wave","format_type":1}]}}]}`, "Wave", "https://cdn.discordapp.com/stickers/5.png"},
		{`{"id":"1","poll":{"question":{"text":"Lunch?"},"answers":[{"answer_id":1,"poll_media":{"text":"Pizza"}},{"answer_id":2,"poll_media":{"text":"Soup"}}]}}`, "📊 Lunch?\n\nPizza\nSoup", ""},
		{`{"id":"1","poll":{"question":{"text":"Ship?"},"answers":[{"poll_media":{"emoji":{"name":"👍"}}},{"poll_media":{"emoji":{"id":"7","name":"nope"},"text":"No"}}]}}`, "📊 Ship?\n\n👍\n:nope: No", ""},
		{`{"id":"1","poll":{"question":{"text":"*Which*?"},"answers":[{"poll_media":{"text":"2. a_b_"}},{"poll_media":{"emoji":{"id":"7","name":"__yes__"}}}]}}`, "📊 *Which*?\n\n2. a_b_\n:__yes__:", ""},
		{`{"id":"1","sticker_items":[{"id":"5","name":"# Wave","format_type":3}]}`, "# Wave", ""},
	}
	for _, tt := range tests {
		var m Message
		if err := json.Unmarshal([]byte(tt.in), &m); err != nil {
			t.Fatal(err)
		}
		got := a.parseMessage(&m, "discord:111:222")
		file := ""
		if len(got.Attachments) > 0 {
			file = got.Attachments[0].URL
		}
		if got.Text != tt.text || file != tt.file {
			t.Errorf("%s reads %q with file %q, want %q with %q", tt.in, got.Text, file, tt.text, tt.file)
		}
	}
}

func TestFetchUserWhoIsUnknown(t *testing.T) {
	a, _ := newScriptedAPI(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"code":10013,"message":"Unknown User"}`))
	})
	if u, err := a.FetchUser(t.Context(), "42"); u != nil || err != nil {
		t.Errorf("FetchUser = %+v, %v", u, err)
	}
}

// newScriptedAPI returns an adapter whose API is handler, and a function
// that lists the calls it received.
func newScriptedAPI(t *testing.T, handler http.HandlerFunc) (*Adapter, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var calls []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls = append(calls, r.Method+" "+r.URL.Path)
		mu.Unlock()
		handler(w, r)
	}))
	t.Cleanup(srv.Close)
	a := newGatewayAdapter(t, Config{APIURL: srv.URL})
	return a, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(calls)
	}
}

// brokenStateHost is a Host whose state store fails every write.
type brokenStateHost struct{ chat.Host }

func (h brokenStateHost) State() chat.StateStore { return brokenState{memory.New()} }
func (h brokenStateHost) Logger() *slog.Logger   { return slog.New(slog.DiscardHandler) }

type brokenState struct{ chat.StateStore }

func (brokenState) Set(context.Context, string, json.RawMessage, time.Duration) error {
	return errors.New("state store is down")
}
