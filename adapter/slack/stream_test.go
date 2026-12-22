package slack

import (
	"context"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/internal/utf16"
)

func TestFallbackStreamSplitsALongReply(t *testing.T) {
	b := newTestBot(t, Config{})
	b.api.respond("chat.startStream", func(url.Values) any { return map[string]any{"ok": false, "error": "unknown_method"} })
	shown := map[string]string{} // the text of each message
	var order []string
	b.api.respond("chat.postMessage", func(v url.Values) any {
		ts := "1700000000." + strconv.Itoa(len(order))
		order = append(order, ts)
		shown[ts] = v.Get("markdown_text")
		return map[string]any{"ok": true, "ts": ts}
	})
	b.api.respond("chat.update", func(v url.Values) any {
		shown[v.Get("ts")] = v.Get("markdown_text")
		return map[string]any{"ok": true, "ts": v.Get("ts")}
	})
	line := strings.Repeat("word ", 19) + "end.\n"
	reply := strings.Repeat(line, 300) // 30,000 characters
	opts := chat.StreamOptions{UpdateInterval: 20 * time.Millisecond}
	sent, err := b.adapter.Stream(t.Context(), "slack:D1:1700000000.000100", words(reply), opts)
	if err != nil {
		t.Fatal(err)
	}
	var all strings.Builder
	for _, ts := range order {
		if n := utf16.Len(shown[ts]); n > maxMarkdownText {
			t.Errorf("message %s has %d characters", ts, n)
		}
		all.WriteString(strings.TrimRight(shown[ts], "\n") + "\n")
	}
	if all.String() != reply {
		t.Errorf("messages hold %d characters, want the reply's %d", all.Len(), len(reply))
	}
	if ids := sent.Raw.(*StreamResult).MessageIDs; len(ids) != 3 || !slices.Equal(ids, order) || sent.ID != order[2] {
		t.Errorf("sent %s of %v, want the last of %v", sent.ID, ids, order)
	}
}

func TestStreamingIsUnavailablePerWorkspace(t *testing.T) {
	b := newMultiWorkspaceBot(t, installations{"T1": {BotToken: "xoxb-t1"}, "T2": {BotToken: "xoxb-t2"}})
	b.api.respond("chat.startStream", func(url.Values) any { return map[string]any{"ok": false, "error": "feature_not_enabled"} })
	stream := func(team string) *chat.SentMessage {
		t.Helper()
		ctx, err := b.adapter.ForWorkspace(t.Context(), team)
		if err != nil {
			t.Fatal(err)
		}
		sent, err := b.adapter.Stream(ctx, "slack:D1:1700000000.000100", words("Hello"), chat.StreamOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return sent
	}
	if stream("T1") == nil || stream("T1") != nil {
		t.Error("want the first stream to T1 posted by the adapter and the second left to the Chat")
	}
	b.api.respond("chat.startStream", func(url.Values) any { return map[string]any{"ok": true, "ts": "1700000000.000900"} })
	if stream("T2") == nil {
		t.Error("T1's missing feature turned streaming off for T2")
	}
}

func TestStreamConvertsEmojiPlaceholders(t *testing.T) {
	b := newTestBot(t, Config{})
	text := "Done " + chat.EmojiThumbsUp.String() + "\n```\n" + chat.EmojiThumbsUp.String() + "\n```\n"
	if _, err := b.adapter.Stream(t.Context(), "slack:D1:1700000000.000100", words(text), chat.StreamOptions{}); err != nil {
		t.Fatal(err)
	}
	want := "Done :+1:\n```\n" + chat.EmojiThumbsUp.String() + "\n```\n"
	if got := b.api.streamedText(); got != want {
		t.Errorf("streamed %q, want %q", got, want)
	}
}

// In a channel shared with another organisation, the reader's workspace is
// not the app's.
func TestStreamIsAddressedToTheSendersWorkspace(t *testing.T) {
	b := newMultiWorkspaceBot(t, installations{"T0": {BotToken: "xoxb-t0", BotUserID: "UBOT"}})
	b.chat.OnMention(func(ctx context.Context, th *chat.Thread, _ *chat.Message) error {
		_, err := th.Stream(ctx, words("Hello"), chat.StreamOptions{})
		return err
	})
	for id, tt := range map[string]struct{ team, want string }{
		"Ev1": {`"team":"T9",`, "T9"},
		"Ev2": {``, "T0"},
	} {
		b.mustServe(b.signedJSON(eventJSON(id, `{"type":"app_mention","user":"U1",`+tt.team+`"channel":"C1","ts":"`+id+`","text":"<@UBOT> hi"}`)))
		calls := b.api.callsTo("chat.startStream")
		if len(calls) == 0 {
			t.Fatal("no stream")
		}
		if got := calls[len(calls)-1].Args.Get("recipient_team_id"); got != tt.want {
			t.Errorf("recipient_team_id = %q, want %q", got, tt.want)
		}
	}
}
