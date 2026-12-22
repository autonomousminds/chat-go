package slack

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/internal/utf16"
)

// Slack rejects a call in another form than the one the stream started with.
func TestStreamKeepsOneModeForTextAndTasks(t *testing.T) {
	b := newTestBot(t, Config{})
	long := strings.Repeat("Some text. ", 40) + "\n\n"
	chunks := func(yield func(chat.StreamChunk, error) bool) {
		_ = yield(chat.TextChunk(long), nil) &&
			yield(chat.StreamChunk{Task: &chat.TaskUpdate{ID: "1", Title: "Search", Status: chat.TaskInProgress}}, nil) &&
			yield(chat.TextChunk(long), nil) &&
			yield(chat.StreamChunk{Task: &chat.TaskUpdate{ID: "1", Title: "Search", Status: chat.TaskComplete}}, nil) &&
			yield(chat.TextChunk("Done."), nil)
	}
	if _, err := b.adapter.Stream(t.Context(), "slack:D1:1700000000.000100", chunks, chat.StreamOptions{}); err != nil {
		t.Fatal(err)
	}
	for _, method := range []string{"chat.startStream", "chat.appendStream", "chat.stopStream"} {
		calls := b.api.callsTo(method)
		if len(calls) == 0 {
			t.Errorf("no %s", method)
		}
		for _, c := range calls {
			if c.Args.Has("markdown_text") {
				t.Errorf("%s has markdown_text beside the chunks of other calls", method)
			}
		}
	}
	if got := b.api.streamedText(); got != long+long+"Done." {
		t.Errorf("streamed %q", got)
	}
}

func TestStreamGoesOnInANewMessageWhenTooLong(t *testing.T) {
	line := strings.Repeat("word ", 19) + "end.\n"
	paragraphs := strings.Repeat(strings.Repeat(line, 5)+"\n", 60)
	code := "```go\n" + strings.Repeat("x := 1 // ünïcode 🎉\n", 1500) + "```\n"
	tests := []struct {
		name   string
		text   string
		chunk  int // bytes per chunk; 0 means all at once
		limit  int // what the fake Slack takes
		strict bool
	}{
		{"in small chunks", paragraphs, 50, maxMarkdownText, true},
		{"all at once", paragraphs, 0, maxMarkdownText, true},
		{"code", code, 500, maxMarkdownText, false},
		{"code all at once", code, 0, maxMarkdownText, false},
		{"one line", strings.Repeat("x", 30_000), 0, maxMarkdownText, true},
		{"Slack takes less", paragraphs, 50, 5000, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := newTestBot(t, Config{})
			size, accepted, open := 0, "", 0
			take := func(v url.Values) map[string]any {
				var chunks []struct{ Text string }
				_ = json.Unmarshal([]byte(v.Get("chunks")), &chunks)
				text := ""
				for _, c := range chunks {
					text += c.Text
				}
				if size+utf16.Len(text) > tt.limit {
					return map[string]any{"ok": false, "error": "msg_too_long"}
				}
				size += utf16.Len(text)
				accepted += text
				return map[string]any{"ok": true, "ts": "1.1"}
			}
			b.api.respond("chat.startStream", func(v url.Values) any {
				size = 0
				res := take(v)
				if res["ok"] == true {
					open++
				}
				return res
			})
			b.api.respond("chat.appendStream", func(v url.Values) any { return take(v) })
			b.api.respond("chat.stopStream", func(v url.Values) any {
				res := take(v)
				if res["ok"] == true {
					open--
				}
				return res
			})
			n := tt.chunk
			if n == 0 {
				n = len(tt.text)
			}
			chunks := func(yield func(chat.StreamChunk, error) bool) {
				for text := tt.text; text != ""; {
					head := truncateBytes(text, n)
					if !yield(chat.TextChunk(head), nil) {
						return
					}
					text = text[len(head):]
				}
			}
			sent, err := b.adapter.Stream(t.Context(), "slack:D1:1700000000.000100", chunks, chat.StreamOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if n := len(sent.Raw.(*StreamResult).MessageIDs); n < 3 {
				t.Errorf("%d messages, want at least 3", n)
			}
			if open != 0 {
				t.Errorf("%d streams left open", open)
			}
			if !tt.strict {
				// Each message closes and reopens the code block.
				accepted = "```go\n" + strings.ReplaceAll(strings.ReplaceAll(accepted, "```go\n", ""), "```", "") + "```\n"
				if strings.HasSuffix(accepted, "\n\n```\n") {
					accepted = strings.TrimSuffix(accepted, "\n```\n") + "```\n"
				}
			}
			if accepted != tt.text {
				t.Errorf("Slack has %d bytes, want the reply's %d", len(accepted), len(tt.text))
			}
		})
	}
}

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

// However the end of a stream fails, the end of the text must arrive, or the
// caller must learn that it did not.
func TestStreamThatFailsToEndKeepsItsText(t *testing.T) {
	const theEnd = "The end."
	text := strings.Repeat("Some words. ", 55) + "\n\n" + theEnd
	feedback := chat.StreamOptions{FeedbackButtons: true}
	tests := []struct {
		name     string
		opts     chat.StreamOptions
		stop     func(call int, v url.Values) string // Slack's error, or ""
		post     string                              // the error of chat.postMessage
		wantErr  string
		streamed bool // the end is in the stream, not in a new message
		lost     bool
	}{
		{"once", feedback, func(call int, _ url.Values) string {
			if call == 1 {
				return "internal_error"
			}
			return ""
		}, "", "", true, false},
		{"because of its blocks", feedback, func(_ int, v url.Values) string {
			if v.Has("blocks") {
				return "invalid_blocks"
			}
			return ""
		}, "", "invalid_blocks", true, false},
		{"always", chat.StreamOptions{}, func(int, url.Values) string { return "internal_error" }, "", "internal_error", false, false},
		{"as does posting", chat.StreamOptions{}, func(int, url.Values) string { return "internal_error" }, "is_archived", "internal_error", false, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := newTestBot(t, Config{})
			calls, streamed := 0, ""
			b.api.respond("chat.stopStream", func(v url.Values) any {
				calls++
				if code := tt.stop(calls, v); code != "" {
					return map[string]any{"ok": false, "error": code}
				}
				streamed += v.Get("chunks")
				return map[string]any{"ok": true, "ts": "1700000000.000900"}
			})
			if tt.post != "" {
				b.api.respond("chat.postMessage", func(url.Values) any { return map[string]any{"ok": false, "error": tt.post} })
			}
			sent, err := b.adapter.Stream(t.Context(), "slack:D1:1700000000.000100", words(text), tt.opts)
			if platformCode(err) != tt.wantErr {
				t.Errorf("err = %v, want %q", err, tt.wantErr)
			}
			if sent == nil {
				t.Fatal("no message")
			}
			if got := strings.Count(streamed, theEnd) == 1; got != tt.streamed {
				t.Errorf("the end is in the stream: %v, want %v", got, tt.streamed)
			}
			posts := b.api.callsTo("chat.postMessage")
			if got := len(posts) == 1 && strings.HasSuffix(posts[0].Args.Get("markdown_text"), theEnd); got == tt.streamed {
				t.Errorf("posted %v", posts)
			}
			if tt.lost != (sent.Delivered != nil) {
				t.Errorf("Delivered = %v", sent.Delivered)
			}
			if d := sent.Delivered; d != nil && (strings.Contains(*d, theEnd) || !strings.HasPrefix(text, *d)) {
				t.Errorf("Delivered = %q", *d)
			}
			if !tt.lost && !tt.streamed && sent.ID != "1700000000.000500" {
				t.Errorf("ID = %s, want the last message's", sent.ID)
			}
		})
	}
}

func TestStreamKeepsTextThatNoLongerFits(t *testing.T) {
	const theEnd = "The end."
	b := newTestBot(t, Config{})
	starts, stops, delivered := 0, 0, ""
	b.api.respond("chat.startStream", func(v url.Values) any {
		starts++
		delivered += v.Get("chunks")
		return map[string]any{"ok": true, "ts": fmt.Sprintf("1700000000.00090%d", starts)}
	})
	// The first message has no room for the end, and Slack fails once to
	// finish it without.
	b.api.respond("chat.stopStream", func(v url.Values) any {
		stops++
		switch {
		case starts == 1 && v.Has("chunks"):
			return map[string]any{"ok": false, "error": "msg_too_long"}
		case stops == 2:
			return map[string]any{"ok": false, "error": "internal_error"}
		}
		delivered += v.Get("chunks")
		return map[string]any{"ok": true, "ts": v.Get("ts")}
	})
	text := strings.Repeat("Some words. ", 55) + "\n\n" + theEnd
	if _, err := b.adapter.Stream(t.Context(), "slack:D1:1700000000.000100", words(text), chat.StreamOptions{}); err != nil {
		t.Fatal(err)
	}
	if strings.Count(delivered, theEnd) != 1 {
		t.Errorf("Slack has %q, want the end of the reply once", delivered)
	}
}

func TestStreamStoppedByTheUserPostsNothing(t *testing.T) {
	long := strings.Repeat("Some words. ", 55) + "\n\nThe end."
	tests := []struct {
		name, text string
		codes      []string
	}{
		{"at once", "Hello", []string{"stopped_by_user"}},
		{"before the retry", long, []string{"internal_error", "stopped_by_user"}},
		{"before the retry without blocks", long, []string{"invalid_blocks", "stopped_by_user"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := newTestBot(t, Config{})
			calls := 0
			b.api.respond("chat.stopStream", func(url.Values) any {
				calls++
				return map[string]any{"ok": false, "error": tt.codes[min(calls, len(tt.codes))-1]}
			})
			_, err := b.adapter.Stream(t.Context(), "slack:D1:1700000000.000100", words(tt.text), chat.StreamOptions{FeedbackButtons: true})
			if platformCode(err) != "stopped_by_user" {
				t.Errorf("err = %v, want stopped_by_user", err)
			}
			if posts := b.api.callsTo("chat.postMessage"); len(posts) > 0 {
				t.Errorf("posted %v", posts)
			}
		})
	}
}

func TestFailedStreamReportsWhatWasPosted(t *testing.T) {
	b := newTestBot(t, Config{})
	fail := func(url.Values) any { return map[string]any{"ok": false, "error": "internal_error"} }
	b.api.respond("chat.appendStream", fail)
	b.api.respond("chat.stopStream", fail)
	posts := 0
	b.api.respond("chat.postMessage", func(url.Values) any {
		if posts++; posts > 1 {
			return map[string]any{"ok": false, "error": "is_archived"}
		}
		return map[string]any{"ok": true, "ts": "1700000000.000500"}
	})
	chunks := func(yield func(chat.StreamChunk, error) bool) {
		_ = yield(chat.TextChunk(strings.Repeat("First. ", 50)+"\n\n"), nil) &&
			yield(chat.TextChunk(strings.Repeat("Second. ", 50)+"\n\n"+strings.Repeat(strings.Repeat("Third. ", 50)+"\n\n", 60)), nil)
	}
	sent, err := b.adapter.Stream(t.Context(), "slack:D1:1700000000.000100", chunks, chat.StreamOptions{})
	if err == nil || sent == nil {
		t.Fatalf("sent %+v, %v; want a message and an error", sent, err)
	}
	if posts != 2 || sent.ID != "1700000000.000500" {
		t.Fatalf("%d posts, ID %s; want 2 and the first post's", posts, sent.ID)
	}
	if !strings.HasPrefix(*sent.Delivered, "First. ") || !strings.Contains(*sent.Delivered, "Second. ") {
		t.Errorf("Delivered = %.40q (%d bytes), want the stream's text and the first post's", *sent.Delivered, len(*sent.Delivered))
	}
}

func TestFailedReplyKeepsSlacksResponse(t *testing.T) {
	b := newTestBot(t, Config{})
	cause := errors.New("model failed")
	chunks := func(yield func(chat.StreamChunk, error) bool) {
		_ = yield(chat.TextChunk("Hello"), nil) && yield(chat.StreamChunk{}, cause)
	}
	sent, err := b.adapter.Stream(t.Context(), "slack:D1:1700000000.000100", chunks, chat.StreamOptions{})
	if !errors.Is(err, cause) || sent == nil {
		t.Fatalf("sent %+v, %v; want a message and the model's error", sent, err)
	}
	if res, _ := sent.Raw.(*StreamResult).Raw.(*streamResponse); res == nil {
		t.Errorf("Raw = %#v, want Slack's response", sent.Raw)
	}
}

func TestFallbackLeavesNoEmptyStream(t *testing.T) {
	b := newTestBot(t, Config{})
	b.api.respond("chat.stopStream", func(url.Values) any { return map[string]any{"ok": false, "error": "invalid_blocks"} })
	opts := chat.StreamOptions{EndWith: []Block{{"type": "nonsense"}}}
	sent, err := b.adapter.Stream(t.Context(), "slack:D1:1700000000.000100", words("Hello"), opts)
	if err != nil || sent.ID != "1700000000.000500" {
		t.Fatalf("sent %+v, %v; want the posted message", sent, err)
	}
	deleted := b.api.callsTo("chat.delete")
	if len(deleted) != 1 || deleted[0].Args.Get("ts") != "1700000000.000900" {
		t.Errorf("deleted %v, want the empty stream", deleted)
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
