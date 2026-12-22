package slack

import (
	"encoding/json"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"

	chat "github.com/autonomousminds/chat-go"
)

func TestFetchedMessagesKeepSlacksJSON(t *testing.T) {
	b := newTestBot(t, Config{})
	b.api.respond("conversations.replies", func(url.Values) any {
		return map[string]any{"ok": true, "messages": []any{map[string]any{"ts": "1.1", "user": "U1", "text": "hi", "client_msg_id": "x1"}}}
	})
	page, err := b.adapter.FetchMessages(t.Context(), "slack:C1:1.1", chat.FetchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	one, err := b.adapter.FetchMessage(t.Context(), "slack:C1:1.1", "1.1")
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range append(page.Messages, one) {
		if raw, _ := m.Raw.(json.RawMessage); !strings.Contains(string(raw), `"client_msg_id":"x1"`) {
			t.Errorf("Raw = %s, want the message as Slack sent it", raw)
		}
	}
}

func TestForwardPagesOfAThreadHaveItsParentOnce(t *testing.T) {
	b := newTestBot(t, Config{})
	b.api.respond("conversations.replies", func(v url.Values) any {
		parent := map[string]any{"ts": "1.0", "user": "U1", "text": "parent"}
		if v.Get("cursor") == "" {
			return map[string]any{"ok": true, "messages": []any{parent, message("1.1")}, "response_metadata": map[string]any{"next_cursor": "c2"}}
		}
		return map[string]any{"ok": true, "messages": []any{parent, message("1.2")}}
	})
	got := fetchAll(t, func(cursor string) (*chat.MessagePage, error) {
		return b.adapter.FetchMessages(t.Context(), "slack:C1:1.0", chat.FetchOptions{Cursor: cursor, Direction: chat.Forward})
	})
	if want := []string{"1.0", "1.1", "1.2"}; !slices.Equal(got, want) {
		t.Errorf("messages %v, want %v", got, want)
	}
}

func TestChannelHistoryPages(t *testing.T) {
	newest := func(v url.Values) any {
		if !v.Has("latest") {
			v.Set("latest", "99")
		}
		return history(5, 0)(v)
	}
	for _, tt := range []struct {
		dir   chat.FetchDirection
		slack func(url.Values) any
	}{
		{chat.Backward, newest}, {chat.Forward, newest}, {chat.Forward, history(5, 0)},
	} {
		dir := tt.dir
		b := newTestBot(t, Config{})
		b.api.respond("conversations.history", tt.slack)
		got := fetchAll(t, func(cursor string) (*chat.MessagePage, error) {
			return b.adapter.FetchChannelMessages(t.Context(), "slack:C1", chat.FetchOptions{Cursor: cursor, Limit: 2, Direction: dir})
		})
		want := []string{"11", "12", "13", "14", "15"}
		if dir != chat.Forward {
			want = []string{"14", "15", "12", "13", "11"}
		}
		if !slices.Equal(got, want) {
			t.Errorf("direction %v: messages %v, want %v", dir, got, want)
		}
	}
}

func TestChannelMessagesHaveTheThreadOfTheirWebhooks(t *testing.T) {
	tests := []struct {
		channel   string
		agentView bool
		want      string
	}{
		{"C1", false, "slack:C1:11"},
		{"D1", false, "slack:D1:"},
		{"D1", true, "slack:D1:11"},
	}
	for _, tt := range tests {
		b := newTestBot(t, Config{AgentView: tt.agentView})
		b.api.respond("conversations.history", history(1, 0))
		page, err := b.adapter.FetchChannelMessages(t.Context(), "slack:"+tt.channel, chat.FetchOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if got := page.Messages[0].ThreadID; got != tt.want {
			t.Errorf("%s, agent view %v: thread %q, want %q", tt.channel, tt.agentView, got, tt.want)
		}
	}
}

func TestReplySentToADMToo(t *testing.T) {
	b := newTestBot(t, Config{})
	b.api.respond("conversations.history", func(url.Values) any {
		return map[string]any{"ok": true, "messages": []any{
			map[string]any{"type": "message", "subtype": "thread_broadcast", "user": "U1", "text": "hi", "ts": "12", "thread_ts": "11"},
			map[string]any{"type": "message", "user": "U1", "text": "hi", "ts": "11", "thread_ts": "11"},
		}}
	})
	page, err := b.adapter.FetchChannelMessages(t.Context(), "slack:D1", chat.FetchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if first, reply := page.Messages[0].ThreadID, page.Messages[1].ThreadID; first != "slack:D1:" || reply != "slack:D1:11" {
		t.Errorf("threads %q and %q, want slack:D1: and slack:D1:11", first, reply)
	}
}

func TestListThreadsPagesThroughAllThreads(t *testing.T) {
	b := newTestBot(t, Config{})
	b.api.respond("conversations.history", history(20, 1))
	var got []string
	cursor := ""
	for range 20 {
		page, err := b.adapter.ListThreads(t.Context(), "slack:C1", cursor, 2)
		if err != nil {
			t.Fatal(err)
		}
		for _, th := range page.Threads {
			got = append(got, th.RootMessage.ID)
		}
		if cursor = page.NextCursor; cursor == "" {
			break
		}
	}
	if len(got) != 20 || !slices.IsSortedFunc(got, func(a, b string) int { return strings.Compare(b, a) }) {
		t.Errorf("listed %v, want all 20 threads, newest first", got)
	}
}

// Slack may say that there is more with a cursor alone.
func TestHistoryGoesOnWhenSlackSendsOnlyACursor(t *testing.T) {
	b := newTestBot(t, Config{})
	b.api.respond("conversations.history", func(url.Values) any {
		return map[string]any{"ok": true, "messages": []any{message("12"), message("11")}, "response_metadata": map[string]any{"next_cursor": "c"}}
	})
	threads, err := b.adapter.ListThreads(t.Context(), "slack:C1", "", 2)
	if err != nil || threads.NextCursor != "11" {
		t.Errorf("threads: %+v, %v; want the next page to start at 11", threads, err)
	}
	page, err := b.adapter.FetchChannelMessages(t.Context(), "slack:C1", chat.FetchOptions{})
	if err != nil || page.NextCursor != "11" {
		t.Errorf("messages: %+v, %v; want the next page to start at 11", page, err)
	}
}

func TestFetchMessageThatIsGone(t *testing.T) {
	b := newTestBot(t, Config{})
	b.api.respond("conversations.replies", func(url.Values) any { return slackError("thread_not_found") })
	if m, err := b.adapter.FetchMessage(t.Context(), "slack:C1:1.1", "1.1"); m != nil || err != nil {
		t.Errorf("got %+v, %v; want nothing", m, err)
	}
	// With replies, a deleted message leaves a stand-in.
	b.api.respond("conversations.replies", func(url.Values) any {
		return map[string]any{"ok": true, "messages": []any{
			map[string]any{"ts": "1.1", "thread_ts": "1.1", "user": "USLACKBOT", "subtype": "tombstone", "text": "This message was deleted."},
		}}
	})
	if m, err := b.adapter.FetchMessage(t.Context(), "slack:C1:1.1", "1.1"); m != nil || err != nil {
		t.Errorf("got %+v, %v for a deleted message with replies; want nothing", m, err)
	}
}

func TestHistoryLeavesOutDeletedMessages(t *testing.T) {
	b := newTestBot(t, Config{})
	history := func(url.Values) any {
		return map[string]any{"ok": true, "messages": []any{
			map[string]any{"ts": "1.1", "thread_ts": "1.1", "user": "USLACKBOT", "subtype": "tombstone", "text": "This message was deleted."},
			map[string]any{"ts": "1.2", "thread_ts": "1.1", "user": "U1", "text": "reply"},
		}}
	}
	b.api.respond("conversations.replies", history)
	b.api.respond("conversations.history", history)
	thread, err := b.adapter.FetchMessages(t.Context(), "slack:C1:1.1", chat.FetchOptions{})
	if err != nil || len(thread.Messages) != 1 || thread.Messages[0].ID != "1.2" {
		t.Errorf("thread = %+v, %v; want only the reply", thread, err)
	}
	channel, err := b.adapter.FetchChannelMessages(t.Context(), "slack:C1", chat.FetchOptions{})
	if err != nil || len(channel.Messages) != 1 {
		t.Errorf("channel = %+v, %v; want only the reply", channel, err)
	}
}

// fetchAll follows a fetch's cursors to the end and returns the IDs of the
// messages.
func fetchAll(t *testing.T, fetch func(cursor string) (*chat.MessagePage, error)) []string {
	t.Helper()
	var ids []string
	cursor := ""
	for range 20 {
		page, err := fetch(cursor)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range page.Messages {
			ids = append(ids, m.ID)
		}
		if cursor = page.NextCursor; cursor == "" {
			return ids
		}
	}
	t.Fatal("the pages never end")
	return nil
}

// history answers conversations.history for a channel of n messages with
// timestamps from 11, each with replies replies. It returns the newest messages
// of the range, newest first, or with only oldest the ones closest to it, as
// Slack once documented; see historyAfter.
func history(n, replies int) func(url.Values) any {
	return func(v url.Values) any {
		var all []any
		for i := range n {
			ts := strconv.Itoa(11 + i)
			if oldest := v.Get("oldest"); oldest != "" && number(ts) <= number(oldest) {
				continue
			}
			if latest := v.Get("latest"); latest != "" && number(ts) >= number(latest) {
				continue
			}
			m := message(ts)
			m["reply_count"] = replies
			all = append(all, m)
		}
		more := false
		if limit := int(number(v.Get("limit"))); len(all) > limit {
			more = true
			if v.Get("oldest") != "" && v.Get("latest") == "" {
				all = all[:limit]
			} else {
				all = all[len(all)-limit:]
			}
		}
		slices.Reverse(all)
		return map[string]any{"ok": true, "messages": all, "has_more": more}
	}
}

func message(ts string) map[string]any {
	return map[string]any{"ts": ts, "user": "U1", "text": "message " + ts}
}

func number(s string) float64 {
	f, _ := strconv.ParseFloat(s, 64)
	return f
}
