package slack

import (
	"context"
	"encoding/json"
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
			if tt.lost != (sent.Delivered != "") || strings.Contains(sent.Delivered, theEnd) || !strings.HasPrefix(text, sent.Delivered) {
				t.Errorf("Delivered = %q", sent.Delivered)
			}
			if !tt.lost && !tt.streamed && sent.ID != "1700000000.000500" {
				t.Errorf("ID = %s, want the last message's", sent.ID)
			}
		})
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
