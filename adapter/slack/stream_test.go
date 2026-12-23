package slack

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/internal/cutcall"
	"github.com/autonomousminds/chat-go/internal/utf16"
	"github.com/autonomousminds/chat-go/markdown"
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

// The text a model writes before it calls a tool seldom ends its line.
func TestTextBeforeACardStaysAboveIt(t *testing.T) {
	card := func(id string, status chat.TaskStatus) chat.StreamChunk {
		return chat.StreamChunk{Task: &chat.TaskUpdate{ID: id, Title: "Search", Status: status}}
	}
	open := card("1", chat.TaskInProgress)
	tests := []struct {
		name   string
		chunks []chat.StreamChunk
		want   []string // the text and the cards, in order
	}{
		{"line", []chat.StreamChunk{chat.TextChunk("Let me look."), open, chat.TextChunk("\n\nFound it.")}, []string{"Let me look.", "1", "\n\nFound it."}},
		{"blank at the end", []chat.StreamChunk{chat.TextChunk("Let me look: "), open, chat.TextChunk("Found it.")}, []string{"Let me look: ", "1", "Found it."}},
		{"after a paragraph", []chat.StreamChunk{chat.TextChunk("One.\n\nTwo *b*:"), open, chat.TextChunk("\n\nThree.")}, []string{"One.\n\nTwo *b*:", "1", "\n\nThree."}},
		{"plan", []chat.StreamChunk{chat.TextChunk("My plan:"), {PlanTitle: "P"}, chat.TextChunk("\nDone.")}, []string{"My plan:", "P", "\nDone."}},
		{"second card", []chat.StreamChunk{open, chat.TextChunk("Now B."), card("2", chat.TaskInProgress), chat.TextChunk("\nDone.")}, []string{"1", "Now B.", "2", "\nDone."}},
		{"change of a card", []chat.StreamChunk{open, chat.TextChunk("Half a wo"), card("1", chat.TaskComplete), chat.TextChunk("rd.")}, []string{"1", "1", "Half a word."}},
		{"open emphasis", []chat.StreamChunk{chat.TextChunk("so **bo"), open, chat.TextChunk("ld** it")}, []string{"1", "so **bold** it"}},
		{"open name", []chat.StreamChunk{chat.TextChunk("ask @al"), open, chat.TextChunk("ice")}, []string{"1", "ask <@U1>"}},
		{"whole token", []chat.StreamChunk{chat.TextChunk("ask <@U1>"), open, chat.TextChunk("\nDone.")}, []string{"ask <@U1>", "1", "\nDone."}},
		{"whole name", []chat.StreamChunk{chat.TextChunk("ask @alice:"), open, chat.TextChunk("\nDone.")}, []string{"ask <@U1>:", "1", "\nDone."}},
		{"rest of an address", []chat.StreamChunk{chat.TextChunk("write to joe"), open, chat.TextChunk("@example.com or @alice")}, []string{"write to joe", "1", "@example.com or <@U1>"}},
		{"open token", []chat.StreamChunk{chat.TextChunk("see <#C1|my ch"), open, chat.TextChunk("an>")}, []string{"1", "see <#C1|my chan>"}},
		{"open table", []chat.StreamChunk{chat.TextChunk("| a |"), open, chat.TextChunk("\n|---|\n| b |")}, []string{"1", "| a |\n|---|\n| b |"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := newTestBot(t, Config{})
			b.chat.OnMention(func(ctx context.Context, th *chat.Thread, _ *chat.Message) error {
				_, err := th.Stream(ctx, func(yield func(chat.StreamChunk, error) bool) {
					for _, c := range tt.chunks {
						if !yield(c, nil) {
							return
						}
					}
				}, chat.StreamOptions{})
				return err
			})
			b.mustServe(b.signedJSON(mentionEvent("Ev1", "<@UBOT> hello")))
			var got []string
			for _, method := range []string{"chat.startStream", "chat.appendStream", "chat.stopStream"} {
				for _, call := range b.api.callsTo(method) {
					var chunks []struct{ Type, Text, ID, Title string }
					if doc := call.Args.Get("chunks"); doc != "" {
						if err := json.Unmarshal([]byte(doc), &chunks); err != nil {
							t.Fatal(err)
						}
					}
					for _, c := range chunks {
						got = append(got, cmp.Or(c.Text, c.ID, c.Title))
					}
				}
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("got  %q\nwant %q", got, tt.want)
			}
		})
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
			if !tt.lost && !tt.streamed && sent.ID != "1700000000.000501" {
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

// One call that fails in passing must not cost the reader the rest of the
// reply, which the model has yet to write.
func TestStreamOutlivesAFailedCall(t *testing.T) {
	long := strings.Repeat("Some words. ", 30) + "\n\n"
	task := chat.StreamChunk{Task: &chat.TaskUpdate{ID: "1", Title: "Search", Status: chat.TaskInProgress}}
	tests := []struct {
		name, method, code string
		chunks             []chat.StreamChunk
		messages           int
	}{
		{"append", "chat.appendStream", "internal_error", []chat.StreamChunk{chat.TextChunk(long), chat.TextChunk(long), chat.TextChunk("The end.")}, 1},
		{"append after Slack ended the stream", "chat.appendStream", "message_not_in_streaming_state", []chat.StreamChunk{chat.TextChunk(long), chat.TextChunk(long), chat.TextChunk("The end.")}, 2},
		{"task", "chat.appendStream", "internal_error", []chat.StreamChunk{chat.TextChunk(long), task, chat.TextChunk("The end.")}, 1},
		{"task when the message is full", "chat.appendStream", "msg_too_long", []chat.StreamChunk{chat.TextChunk(long), task, chat.TextChunk("The end.")}, 2},
		{"edit", "chat.update", "internal_error", []chat.StreamChunk{chat.TextChunk(long), chat.TextChunk(long), chat.TextChunk("The end.")}, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := newTestBot(t, Config{})
			if tt.method == "chat.update" {
				b.api.respond("chat.startStream", func(url.Values) any { return slackError("unknown_method") })
			}
			ordinary, calls := b.api.responses[tt.method], 0
			b.api.respond(tt.method, func(v url.Values) any {
				if calls++; calls == 1 {
					return slackError(tt.code)
				}
				return ordinary(v)
			})
			want := ""
			chunks := func(yield func(chat.StreamChunk, error) bool) {
				for _, c := range tt.chunks {
					want += c.Markdown
					if !yield(c, nil) {
						return
					}
				}
			}
			sent, err := b.adapter.Stream(t.Context(), "slack:D1:1700000000.000100", chunks, chat.StreamOptions{UpdateInterval: 1})
			if err != nil {
				t.Fatal(err)
			}
			if n := len(sent.Raw.(*StreamResult).MessageIDs); n != tt.messages {
				t.Errorf("%d messages, want %d", n, tt.messages)
			}
			got, tasks := "", 0
			for _, m := range b.api.messages {
				got += m.text
				tasks += len(m.tasks)
			}
			if got != want {
				t.Errorf("Slack has %q, want %q", got, want)
			}
			if slices.ContainsFunc(tt.chunks, func(c chat.StreamChunk) bool { return c.Task != nil }) && tasks != 1 {
				t.Errorf("%d task cards, want 1", tasks)
			}
		})
	}
}

// Slack's short outages last longer than one repeated call.
func TestStreamOutlivesAShortOutage(t *testing.T) {
	paragraph := strings.Repeat("Some words. ", 30) + "\n\n"
	for _, method := range []string{"chat.appendStream", "chat.stopStream", "chat.update"} {
		t.Run(method, func(t *testing.T) {
			b := newTestBot(t, Config{})
			if method == "chat.update" {
				b.api.respond("chat.startStream", func(url.Values) any { return slackError("unknown_method") })
			}
			var waits []time.Duration
			b.adapter.sleep = func(ctx context.Context, d time.Duration) error {
				waits = append(waits, d)
				return ctx.Err()
			}
			ordinary, calls := b.api.responses[method], 0
			b.api.respond(method, func(v url.Values) any {
				if calls++; calls <= 3 {
					return slackError("internal_error")
				}
				return ordinary(v)
			})
			chunks := chat.TextChunks(func(yield func(string, error) bool) {
				for _, text := range []string{paragraph, paragraph, "The end."} {
					if !yield(text, nil) {
						return
					}
				}
			})
			if _, err := b.adapter.Stream(t.Context(), "slack:D1:1700000000.000100", chunks, chat.StreamOptions{UpdateInterval: 1}); err != nil {
				t.Fatal(err)
			}
			got := ""
			for _, m := range b.api.messages {
				got += m.text
			}
			if bareText(got) != bareText(paragraph+paragraph+"The end.") {
				t.Errorf("Slack has %d bytes ending %q", len(got), got[max(0, len(got)-20):])
			}
			// An edit on the way is not repeated: the next one makes up for it.
			if method != "chat.update" && !slices.Equal(waits, []time.Duration{time.Second, 2 * time.Second, 4 * time.Second}) {
				t.Errorf("waits %v", waits)
			}
		})
	}
}

// Stop and Shutdown can come while a call is under way. Slack does its part of
// that call, so the text must not be sent again.
func TestStreamStoppedDuringACallShowsItsTextOnce(t *testing.T) {
	text := strings.Repeat("Some words. ", 30) + "\n\n"
	for _, method := range []string{"chat.startStream", "chat.appendStream", "chat.postMessage"} {
		t.Run(method, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			cut := &cutcall.Transport{Match: func(r *http.Request) bool { return strings.HasSuffix(r.URL.Path, method) }, Cut: cancel}
			b := newTestBot(t, Config{HTTPClient: cut.Client()})
			if method == "chat.postMessage" {
				b.api.respond("chat.startStream", func(url.Values) any { return slackError("unknown_method") })
			}
			want := ""
			chunks := func(yield func(chat.StreamChunk, error) bool) {
				for ctx.Err() == nil {
					want += text
					if !yield(chat.TextChunk(text), nil) {
						return
					}
				}
				yield(chat.StreamChunk{}, ctx.Err())
			}
			if _, err := b.adapter.Stream(ctx, "slack:D1:1700000000.000100", chunks, chat.StreamOptions{}); !errors.Is(err, context.Canceled) {
				t.Errorf("error %v, want the cancellation", err)
			}
			got := ""
			for _, m := range b.api.messages {
				got += m.text
			}
			if bareText(got) != bareText(want) {
				t.Errorf("Slack shows %d bytes of a text of %d", len(got), len(want))
			}
		})
	}
}

// Text that arrives in one piece when a message is due to end may be more
// than that message has room for.
func TestStreamRotatesWithMoreTextThanFits(t *testing.T) {
	b := newTestBot(t, Config{StreamSegmentMaxAge: time.Minute})
	clock := time.Now()
	b.adapter.now = func() time.Time { return clock }
	text := strings.Repeat(strings.Repeat("word ", 60)+"\n\n", 60)
	chunks := func(yield func(chat.StreamChunk, error) bool) {
		if !yield(chat.TextChunk(text), nil) {
			return
		}
		clock = clock.Add(70 * time.Second)
		yield(chat.TextChunk(text), nil)
	}
	if _, err := b.adapter.Stream(t.Context(), "slack:D1:1700000000.000100", chunks, chat.StreamOptions{}); err != nil {
		t.Fatal(err)
	}
	if got := b.api.streamedText(); got != text+text {
		t.Errorf("streamed %d bytes, want %d", len(got), 2*len(text))
	}
}

// Code is sent as it arrives, so the end of a message can fall in the middle
// of a line. The line must be whole in one of the messages.
func TestStreamDoesNotCutALineOfCode(t *testing.T) {
	b := newTestBot(t, Config{StreamSegmentMaxAge: time.Minute})
	clock := time.Now()
	b.adapter.now = func() time.Time { return clock }
	filler := strings.Repeat("x := 1\n", 50)
	chunks := func(yield func(chat.StreamChunk, error) bool) {
		if !yield(chat.TextChunk("```go\n"+filler+"total := fir"), nil) {
			return
		}
		clock = clock.Add(95 * time.Second)
		_ = yield(chat.TextChunk("st + sec"), nil) && yield(chat.TextChunk("ond\nreturn"), nil) && yield(chat.TextChunk(" total\n```\n"), nil)
	}
	if _, err := b.adapter.Stream(t.Context(), "slack:D1:1700000000.000100", chunks, chat.StreamOptions{}); err != nil {
		t.Fatal(err)
	}
	segments := b.api.streamedSegments()
	if len(segments) != 2 || !strings.HasSuffix(segments[0], "\ntotal := first + second\n```") || segments[1] != "```go\nreturn total\n```\n" {
		t.Errorf("messages end and start with %.60q and %.60q", segments[0][max(0, len(segments[0])-60):], segments[1:])
	}
}

// When the text ends together with a message, there is no next message.
func TestStreamPostsNoEmptyMessageAtItsEnd(t *testing.T) {
	b := newTestBot(t, Config{StreamSegmentMaxAge: time.Minute, AgentView: true})
	clock := time.Now()
	b.adapter.now = func() time.Time { return clock }
	chunks := func(yield func(chat.StreamChunk, error) bool) {
		if !yield(chat.TextChunk(strings.Repeat("Some words. ", 30)+"\n\n"), nil) {
			return
		}
		clock = clock.Add(70 * time.Second)
		yield(chat.TextChunk("The end.\n\n"), nil)
	}
	sent, err := b.adapter.Stream(t.Context(), "slack:D1:1700000000.000100", chunks, chat.StreamOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(b.api.messages) != 1 || sent.ID != b.api.messages[0].ts {
		t.Errorf("sent %s of %d messages, want the only one", sent.ID, len(b.api.messages))
	}
	if raw := sent.Raw.(*StreamResult); raw.Raw == nil {
		t.Error("the result lacks Slack's response to finishing the message")
	}
	if calls := b.api.callsTo("agents.sessions.setStatus"); len(calls) != 1 || calls[0].Args.Get("status") != "active" {
		t.Errorf("status calls %v, want the session active again", calls)
	}
}

func TestStreamWithoutTextSetsTheSessionStatus(t *testing.T) {
	b := newTestBot(t, Config{AgentView: true})
	opts := chat.StreamOptions{Platform: StreamOptions{SessionStatus: SessionSuspended}}
	if _, err := b.adapter.Stream(t.Context(), "slack:D1:1700000000.000100", words(""), opts); err != nil {
		t.Fatal(err)
	}
	if len(b.api.messages) != 0 {
		t.Errorf("%d messages, want none", len(b.api.messages))
	}
	if calls := b.api.callsTo("agents.sessions.setStatus"); len(calls) != 1 || calls[0].Args.Get("status") != "suspended" {
		t.Errorf("status calls %v, want the session suspended", calls)
	}
}

// Slack shows at most 50 tasks in a message.
func TestStreamWithManyTasksGoesOnInANewMessage(t *testing.T) {
	for _, status := range []chat.TaskStatus{chat.TaskComplete, chat.TaskInProgress} {
		t.Run(string(status), func(t *testing.T) { testStreamWithManyTasks(t, status) })
	}
}

func testStreamWithManyTasks(t *testing.T, status chat.TaskStatus) {
	b := newTestBot(t, Config{})
	chunks := func(yield func(chat.StreamChunk, error) bool) {
		for i := range 60 {
			if !yield(chat.StreamChunk{Task: &chat.TaskUpdate{ID: strconv.Itoa(i), Title: "Search", Status: status}}, nil) {
				return
			}
		}
		yield(chat.TextChunk("Done."), nil)
	}
	if _, err := b.adapter.Stream(t.Context(), "slack:D1:1700000000.000100", chunks, chat.StreamOptions{}); err != nil {
		t.Fatal(err)
	}
	last := map[string]string{} // the status each task was last shown with
	for _, m := range b.api.messages {
		maps.Copy(last, m.tasks)
	}
	if len(b.api.messages) < 2 || len(last) != 60 {
		t.Errorf("%d messages show %d tasks, want several with all 60", len(b.api.messages), len(last))
	}
	for id, got := range last {
		if got != string(status) {
			t.Errorf("task %s ends up %s, want %s", id, got, status)
		}
	}
}

// A model often starts with blank lines, which Slack refuses as a message.
func TestFallbackStreamWaitsForText(t *testing.T) {
	b := newTestBot(t, Config{})
	b.api.respond("chat.startStream", func(url.Values) any { return slackError("feature_not_enabled") })
	task := chat.StreamChunk{Task: &chat.TaskUpdate{ID: "1", Title: "Search", Status: chat.TaskComplete}}
	chunks := func(yield func(chat.StreamChunk, error) bool) {
		_ = yield(chat.TextChunk(strings.Repeat("\n", 300)), nil) && yield(task, nil) && yield(chat.TextChunk("Hello"), nil)
	}
	sent, err := b.adapter.Stream(t.Context(), "slack:D1:1700000000.000100", chunks, chat.StreamOptions{})
	if err != nil || sent == nil {
		t.Fatalf("sent %+v, %v; want the reply", sent, err)
	}
	if len(b.api.messages) != 1 || strings.TrimSpace(b.api.messages[0].text) != "Hello" {
		t.Errorf("Slack has %d messages, want the reply", len(b.api.messages))
	}
}

// Code is code in a list or a quote too, and its annotations are no mentions.
func TestStreamKeepsCodeInListsLiteral(t *testing.T) {
	for _, text := range []string{
		"- Do this:\n\n    ```java\n    @Override\n    ```\n\nThanks @bob.",
		"> ~~~\n> @Override\n> ~~~\n\nThanks @bob.",
		"> ```\n> @Override\n\nThanks @bob.",
		"- ```\n  @Override\n  - ```\n  @Override\n  ```\n\nThanks @bob.",
		"```\n    ```\n@Override\n```\n\nThanks @bob.",
		"> > ```\n> > @Override\n> Thanks @bob.",
		"> ```\n> > ```\n> @Override\n> ```\n\nThanks @bob.",
		"```a``` for @bob",
		"- ```java\n  @Override\n\nThanks @bob.",
		"- - -\n\n  ```java\n@Override\n  ```\n\nThanks @bob.",
		"> -\t```java\n>   @Override\n>   ```\n\nThanks @bob.",
	} {
		b := newTestBot(t, Config{})
		if _, err := b.adapter.Stream(t.Context(), "slack:D1:1700000000.000100", words(text), chat.StreamOptions{}); err != nil {
			t.Fatal(err)
		}
		if got, want := b.api.streamedText(), strings.Replace(text, "@bob", "<@bob>", 1); got != want {
			t.Errorf("streamed %q, want %q", got, want)
		}
	}
}

// However a reply is cut into messages, its code stays code and its prose
// stays prose.
func TestCutsKeepCodeApartFromProse(t *testing.T) {
	blocks := map[string][3]string{ // the first line, what precedes code, the last line
		"plain":         {"```go", "", "```"},
		"longer fence":  {"````md\n```go", "", "```\n````"},
		"tildes":        {"~~~", "", "~~~"},
		"on an item":    {"1. ```bash", "   ", "   ```"},
		"under an item": {"- step\n\n  ```bash", "  ", "  ```"},
		"nested item":   {"- a\n  - step\n\n    ```bash", "    ", "    ```"},
		"deeper item":   {"10. a\n    - b\n      - step\n\n        ```bash", "        ", "        ```"},
		"quote":         {"> ```bash", "> ", "> ```"},
		"item in quote": {"> 10. step\n>\n>     ```bash", ">     ", ">     ```"},
	}
	for name, block := range blocks {
		t.Run(name, func(t *testing.T) {
			var md strings.Builder
			n := 0
			lines := func(prefix, end string) {
				for range 150 {
					fmt.Fprintf(&md, "%sw%d; w%d; w%d; and more%s", prefix, n, n+1, n+2, end)
					n += 3
				}
			}
			for range 3 {
				lines("", "\n\n")
				md.WriteString(block[0] + "\n")
				lines(block[1], "\n")
				md.WriteString(block[2] + "\n\n")
			}
			want := codeWords(md.String())

			b := newTestBot(t, Config{})
			if _, err := b.adapter.Stream(t.Context(), "slack:D1:1700000000.000100", words(md.String()), chat.StreamOptions{}); err != nil {
				t.Fatal(err)
			}
			for how, messages := range map[string][]string{"split": splitMarkdown(md.String(), 3000), "streamed": b.api.streamedSegments()} {
				if len(messages) < 2 {
					t.Fatalf("%s: %d messages, want several", how, len(messages))
				}
				if got := codeWords(messages...); !maps.Equal(got, want) {
					t.Errorf("%s: code and prose are mixed up", how)
				}
			}
		})
	}
}

// A cancelled context must not cost the reader the end of a short reply, which
// Slack has not seen before the stream ends.
// Without the list around it, a line indented by four columns is code.
func TestStreamCutInANestedListStaysAList(t *testing.T) {
	b := newTestBot(t, Config{})
	var list strings.Builder
	list.WriteString("- a\n    - b\n")
	for i := range 900 {
		fmt.Fprintf(&list, "        - item %d of the list\n", i)
	}
	if _, err := b.adapter.Stream(t.Context(), "slack:D1:1.1", words(list.String()), chat.StreamOptions{}); err != nil {
		t.Fatal(err)
	}
	segments := b.api.streamedSegments()
	if len(segments) < 2 {
		t.Fatalf("%d messages, want the list cut", len(segments))
	}
	var got []string
	for i, segment := range segments {
		if kind := markdown.Parse(segment).Children[0].Kind(); kind != "list" {
			t.Errorf("message %d starts with a %s: %.60q", i, kind, segment)
		}
		got = append(got, strings.Fields(markdown.FromMarkdownToPlainText(segment))...)
	}
	if want := strings.Fields(markdown.FromMarkdownToPlainText(list.String())); !slices.Equal(got, want) {
		t.Errorf("the messages read as %d words, want %d", len(got), len(want))
	}
}

func TestShortReplySurvivesCancellationAtItsEnd(t *testing.T) {
	b := newTestBot(t, Config{})
	ctx, cancel := context.WithCancel(t.Context())
	chunks := func(yield func(chat.StreamChunk, error) bool) {
		yield(chat.TextChunk("Hello"), nil)
		cancel()
	}
	sent, err := b.adapter.Stream(ctx, "slack:D1:1700000000.000100", chunks, chat.StreamOptions{})
	if err != nil || sent == nil {
		t.Fatalf("sent %+v, %v; want the reply", sent, err)
	}
	if got := b.api.streamedText(); got != "Hello" {
		t.Errorf("streamed %q", got)
	}
}

func TestFallbackLeavesNoEmptyStream(t *testing.T) {
	b := newTestBot(t, Config{})
	b.api.respond("chat.stopStream", func(url.Values) any { return map[string]any{"ok": false, "error": "invalid_blocks"} })
	opts := chat.StreamOptions{Platform: StreamOptions{EndWith: []Block{{"type": "nonsense"}}}}
	sent, err := b.adapter.Stream(t.Context(), "slack:D1:1700000000.000100", words("Hello"), opts)
	if err != nil || sent.ID != "1700000000.000500" {
		t.Fatalf("sent %+v, %v; want the posted message", sent, err)
	}
	deleted := b.api.callsTo("chat.delete")
	if len(deleted) != 1 || deleted[0].Args.Get("ts") != "1700000000.000900" {
		t.Errorf("deleted %v, want the empty stream", deleted)
	}
}

func TestFallbackDeletesTheEmptyStreamDespiteAFailure(t *testing.T) {
	b := newTestBot(t, Config{})
	b.api.respond("chat.stopStream", func(url.Values) any { return slackError("invalid_blocks") })
	ordinary, calls := b.api.responses["chat.delete"], 0
	b.api.respond("chat.delete", func(v url.Values) any {
		if calls++; calls == 1 {
			return slackError("internal_error")
		}
		return ordinary(v)
	})
	opts := chat.StreamOptions{Platform: StreamOptions{EndWith: []Block{{"type": "nonsense"}}}}
	if _, err := b.adapter.Stream(t.Context(), "slack:D1:1700000000.000100", words("Hello"), opts); err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Errorf("%d deletions tried, want 2: an empty message stays", calls)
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

// A line of code that only looks like the end of its block must survive a cut
// right before it.
func TestCutKeepsABacktickLineOfCode(t *testing.T) {
	line := strings.Repeat("x", 23) + "\n"
	text := "  ```md\n" + strings.Repeat(line, 458) + "    ```\nlast\n  ```\n"
	b := newTestBot(t, Config{})
	if _, err := b.adapter.Stream(t.Context(), "slack:D1:1700000000.000100", words(text), chat.StreamOptions{}); err != nil {
		t.Fatal(err)
	}
	segments := b.api.streamedSegments()
	if len(segments) != 2 || !strings.HasSuffix(segments[1], "    ```\nlast\n  ```\n") {
		t.Errorf("%d messages, the last is %q", len(segments), segments[len(segments)-1])
	}
}

// The rest of a line of code that was cut in two is code in the next message.
func TestCutWithinALineOfCode(t *testing.T) {
	for _, block := range [][2]string{{"- ```text", "  "}, {"> ```text", "> "}, {"1. a\n   - ```text", "     "}} {
		open, indent := block[0]+"\n", block[1]
		code := open + strings.Repeat(indent+"x\n", (segmentTextMax-len(open)-len(indent+"abcd"))/len(indent+"x\n")) + indent + "abcd"
		rest := strings.Repeat("y", segmentLineMax) + " w1;\n" + indent + "```\n\nAfter w2;\n"
		want := map[string]bool{"w1;": true, "w2;": false}
		reply := func(yield func(chat.StreamChunk, error) bool) {
			_ = yield(chat.TextChunk(code), nil) && yield(chat.TextChunk(rest), nil)
		}

		b := newTestBot(t, Config{})
		if _, err := b.adapter.Stream(t.Context(), "slack:D1:1700000000.000100", reply, chat.StreamOptions{}); err != nil {
			t.Fatal(err)
		}
		if got := codeWords(b.api.streamedSegments()...); !maps.Equal(got, want) {
			t.Errorf("%q: streamed code words = %v, want %v", open, got, want)
		}
		long := open + indent + strings.Repeat("x", 300) + rest
		if got := codeWords(splitMarkdown(long, 250)...); !maps.Equal(got, want) {
			t.Errorf("%q: split code words = %v, want %v", open, got, want)
		}
	}
}

// codeWords returns the numbered words in Markdown messages, and for each
// whether it is code.
func codeWords(messages ...string) map[string]bool {
	found := map[string]bool{}
	var walk func(n markdown.Node)
	walk = func(n markdown.Node) {
		text, isCode := "", false
		switch n := n.(type) {
		case *markdown.Text:
			text = n.Value
		case *markdown.Code:
			text, isCode = n.Value, true
		}
		for _, w := range numberedWord.FindAllString(text, -1) {
			found[w] = isCode
		}
		for _, child := range markdown.Children(n) {
			walk(child)
		}
	}
	for _, m := range messages {
		walk(markdown.Parse(m))
	}
	return found
}

var numberedWord = regexp.MustCompile(`w\d+;`)
