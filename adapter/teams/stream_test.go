package teams

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	chat "github.com/autonomousminds/chat-go"
)

func TestStreamShowsProgressUntilTheText(t *testing.T) {
	b := newTestBot(t, Config{})
	clock := b.fakeClock()
	sent, err := b.adapter.Stream(t.Context(), b.personalThread(), every(clock, 2*time.Second,
		chat.StreamChunk{PlanTitle: "Quarterly report"},
		task("1", "Reading the sales {{emoji:wave}}", chat.TaskInProgress),
		task("2", "Reading the costs", chat.TaskInProgress),
		task("2", "Reading the costs", chat.TaskComplete),
		task("1", "", chat.TaskComplete),
		task("3", "Waiting", chat.TaskPending),
		chat.TextChunk("Sales "),
		task("4", "Drawing a chart", chat.TaskInProgress),
		chat.TextChunk("rose."),
	), chat.StreamOptions{})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"POST typing informative 1: Quarterly report",
		"POST typing informative 2: Reading the sales 👋",
		"POST typing informative 3: Reading the costs",
		"POST typing informative 4: Reading the sales 👋",
		"POST typing informative 5: Quarterly report",
		"POST typing streaming 6: Sales ",
		"POST typing streaming 7: Sales rose.",
		"POST message final: Sales rose.",
	}
	if got := b.streamCalls(); !slices.Equal(got, want) {
		t.Errorf("calls:\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if sent.ID != "act-1" || sent.Delivered == nil || *sent.Delivered != "Sales rose." {
		t.Errorf("sent %+v, want the streamed message with its text only", sent)
	}
}

// What comes within a second of the last update may be all there is for a
// long time, such as while a tool runs, so it must not wait for the next chunk.
func TestStreamShowsWhatCameTooSoon(t *testing.T) {
	tests := []struct {
		name   string
		chunks []chat.StreamChunk // the last one comes too soon
		want   string
	}{
		{"progress", []chat.StreamChunk{task("1", "First", chat.TaskInProgress), task("2", "Second", chat.TaskInProgress)}, "Second"},
		{"text", []chat.StreamChunk{chat.TextChunk("Let"), chat.TextChunk(" me check.")}, "Let me check."},
		{"text before a task", []chat.StreamChunk{chat.TextChunk("Let"), chat.TextChunk(" me check."), task("1", "Searching", chat.TaskInProgress)}, "Let me check."},
		{"text after progress", []chat.StreamChunk{task("1", "First", chat.TaskInProgress), chat.TextChunk("Hello.")}, "Hello."},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := newTestBot(t, Config{})
			var mu sync.Mutex
			now := time.Unix(1_700_000_000, 0)
			b.adapter.now = func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
			b.adapter.sleep = func(ctx context.Context, d time.Duration) error {
				mu.Lock()
				defer mu.Unlock()
				now = now.Add(max(d, 0))
				return ctx.Err()
			}
			shown := make(chan struct{})
			b.api.fail = func(_ http.ResponseWriter, c connectorCall) bool {
				if c.Body["type"] == "typing" && c.Body["text"] == tt.want {
					close(shown)
				}
				return false
			}
			chunks := func(yield func(chat.StreamChunk, error) bool) {
				for _, c := range tt.chunks {
					if !yield(c, nil) {
						return
					}
				}
				select {
				case <-shown:
				case <-time.After(5 * time.Second):
					t.Error("the last chunk was not shown while the stream went on")
				}
				yield(chat.TextChunk(" Done."), nil)
			}
			if _, err := b.adapter.Stream(t.Context(), b.personalThread(), chunks, chat.StreamOptions{}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestStreamEndsWhileProgressWaits(t *testing.T) {
	b := newTestBot(t, Config{})
	b.adapter.now = func() time.Time { return time.Unix(1_700_000_000, 0) }
	b.adapter.sleep = func(ctx context.Context, d time.Duration) error {
		if waitsForChunks(ctx) {
			<-ctx.Done()
		}
		return ctx.Err()
	}
	if _, err := b.adapter.Stream(t.Context(), b.personalThread(), chunksOf(
		task("1", "First", chat.TaskInProgress), task("2", "Second", chat.TaskInProgress), chat.TextChunk("Done."),
	), chat.StreamOptions{}); err != nil {
		t.Fatal(err)
	}
	want := []string{"POST typing informative 1: First", "POST message final: Done."}
	if got := b.streamCalls(); !slices.Equal(got, want) {
		t.Errorf("calls %q, want %q", got, want)
	}
}

func TestStreamWithProgressButNoTextLeavesNothing(t *testing.T) {
	const progress, final, remove = "POST typing informative 1: Searching", "POST message final: Searching", "DELETE"
	tests := []struct {
		name    string
		status  map[string]int // the status a call fails with, by method and activity type
		want    []string
		wantErr bool
	}{
		{"ends the stream", nil, []string{progress, final, remove}, false},
		{"Teams ended it", map[string]int{"POST message": 403, "DELETE ": 404}, []string{progress, final, remove}, false},
		{"message cannot be deleted", map[string]int{"DELETE ": 403}, []string{progress, final, remove}, true},
		{"never started", map[string]int{"POST typing": 403}, []string{progress}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := newTestBot(t, Config{})
			clock := b.fakeClock()
			b.failWith(tt.status)
			sent, err := b.adapter.Stream(t.Context(), b.personalThread(), every(clock, 2*time.Second,
				task("1", "Searching", chat.TaskInProgress), task("1", "Searching", chat.TaskComplete)), chat.StreamOptions{})
			if (err != nil) != tt.wantErr || err == nil && sent.ID != "" {
				t.Errorf("sent %+v, %v", sent, err)
			}
			if got := b.streamCalls(); !slices.Equal(got, tt.want) {
				t.Errorf("calls %q, want %q", got, tt.want)
			}
		})
	}
}

func TestStreamThatFailsBeforeTheTextEndsItsProgress(t *testing.T) {
	b := newTestBot(t, Config{})
	clock := b.fakeClock()
	broken := errors.New("model overloaded")
	chunks := func(yield func(chat.StreamChunk, error) bool) {
		for c := range every(clock, 2*time.Second, task("1", "Searching", chat.TaskInProgress)) {
			yield(c, nil)
		}
		yield(chat.StreamChunk{}, broken)
	}
	if sent, err := b.adapter.Stream(t.Context(), b.personalThread(), chunks, chat.StreamOptions{}); sent != nil || !errors.Is(err, broken) {
		t.Errorf("sent %+v, %v; want only the model's error", sent, err)
	}
	if got := b.streamCalls(); len(got) != 3 || got[2] != "DELETE" {
		t.Errorf("calls %q, want the stream ended and deleted", got)
	}
}

// After ten minutes of work Teams takes no more of the stream, and there may
// be no message to update either.
func TestStreamThatTimedOutBeforeTheTextPostsIt(t *testing.T) {
	b := newTestBot(t, Config{})
	clock := b.fakeClock()
	b.api.fail = func(w http.ResponseWriter, c connectorCall) bool {
		cd, _ := c.Body["channelData"].(map[string]any)
		switch {
		case c.Method == http.MethodPut:
			w.WriteHeader(http.StatusNotFound)
		case cd["streamType"] == "streaming" || cd["streamType"] == "final":
			w.WriteHeader(http.StatusForbidden)
		default:
			return false
		}
		return true
	}
	sent, err := b.adapter.Stream(t.Context(), b.personalThread(), every(clock, 11*time.Minute,
		task("1", "Searching", chat.TaskInProgress), chat.TextChunk("Found it.")), chat.StreamOptions{})
	if err != nil || sent.ID == "" || sent.ID == "act-1" {
		t.Errorf("sent %+v, %v; want a new message", sent, err)
	}
	want := []string{
		"POST typing informative 1: Searching",
		"POST typing streaming 2: Found it.",
		"POST message final: Found it.",
		"PUT message: Found it.",
		"POST message: Found it.",
	}
	if got := b.streamCalls(); !slices.Equal(got, want) {
		t.Errorf("calls %q, want %q", got, want)
	}
}

func TestStreamInAChannelAnswersAMessage(t *testing.T) {
	const channel = "19:general@thread.tacv2;messageid=1"
	options := StreamOptions{ReplyToID: "m7"}
	tests := []struct {
		name     string
		platform chat.PlatformOptions
		want     []string
	}{
		{"answering", options, []string{"POST typing streaming 1: one ", "POST typing streaming 2: one two", "POST message final: one two"}},
		{"options by pointer", &options, []string{"POST typing streaming 1: one ", "POST typing streaming 2: one two", "POST message final: one two"}},
		{"answering nothing", nil, []string{"POST message: one two"}},
		{"nil options", (*StreamOptions)(nil), []string{"POST message: one two"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := newTestBot(t, Config{})
			clock := b.fakeClock()
			threadID := ThreadID{ConversationID: channel, ServiceURL: b.api.srv.URL, ConversationType: Channel}.String()
			if _, err := b.adapter.Stream(t.Context(), threadID, textEvery(clock, 2*time.Second, "one ", "two"), chat.StreamOptions{Platform: tt.platform}); err != nil {
				t.Fatal(err)
			}
			if got := b.streamCalls(); !slices.Equal(got, tt.want) {
				t.Errorf("calls %q, want %q", got, tt.want)
			}
			for _, c := range b.api.all() {
				if to, _ := c.Body["replyToId"].(string); (to == "m7") != (len(tt.want) > 1) {
					t.Errorf("replyToId = %q in %v", to, c.Body)
				}
			}
		})
	}
}

func TestStreamAnswersTheMessageBeingHandled(t *testing.T) {
	b := newTestBot(t, Config{})
	clock := b.fakeClock()
	*clock = time.Now() // the webhook's token is checked against it
	b.chat.OnMention(func(ctx context.Context, th *chat.Thread, _ *chat.Message) error {
		_, err := th.Stream(ctx, textEvery(clock, 2*time.Second, "one ", "two"), chat.StreamOptions{})
		return err
	})
	act := b.activity(messageActivity("<at>Bot</at> hello"))
	act["conversation"] = map[string]any{"id": "19:chat@thread.v2", "conversationType": "groupChat"}
	b.mustServe(act)
	want := []string{"POST typing streaming 1: one ", "POST typing streaming 2: one two", "POST message final: one two"}
	if got := b.streamCalls(); !slices.Equal(got, want) {
		t.Errorf("calls %q, want %q", got, want)
	}
	for _, c := range b.api.all() {
		if c.Body["replyToId"] != act["id"] {
			t.Errorf("replyToId = %v, want the message's %v", c.Body["replyToId"], act["id"])
		}
	}
}

func TestStreamRefusedInAChannelIsPostedOnce(t *testing.T) {
	b := newTestBot(t, Config{})
	clock := b.fakeClock()
	b.failWith(map[string]int{"POST typing": 403})
	threadID := ThreadID{ConversationID: "19:chat@thread.v2", ServiceURL: b.api.srv.URL, ConversationType: GroupChat}.String()
	if _, err := b.adapter.Stream(t.Context(), threadID, textEvery(clock, 2*time.Second, "one ", "two"), chat.StreamOptions{Platform: StreamOptions{ReplyToID: "m7"}}); err != nil {
		t.Fatal(err)
	}
	want := []string{"POST typing streaming 1: one ", "POST message: one two"}
	if got := b.streamCalls(); !slices.Equal(got, want) {
		t.Errorf("calls %q, want %q", got, want)
	}
}

func TestLongProgressIsCut(t *testing.T) {
	for _, tt := range []struct{ in, want string }{
		{strings.Repeat("a", 1000), strings.Repeat("a", 1000)},
		{strings.Repeat("a", 1001), strings.Repeat("a", 997) + "…"},
		{strings.Repeat("é", 501), strings.Repeat("é", 498) + "…"},
	} {
		if got := truncate(tt.in, maxProgressSize); got != tt.want {
			t.Errorf("cut %d bytes to %d: %q", len(tt.in), len(got), got)
		}
	}
}

// streamCalls describes the calls to the Bot Connector: method, activity type,
// stream type, sequence number and text.
func (b *testBot) streamCalls() []string {
	var calls []string
	for _, c := range b.api.all() {
		s := c.Method
		if kind, ok := c.Body["type"]; ok {
			s += fmt.Sprint(" ", kind)
		}
		cd, _ := c.Body["channelData"].(map[string]any)
		for _, key := range []string{"streamType", "streamSequence"} {
			if cd[key] != nil {
				s += fmt.Sprint(" ", cd[key])
			}
		}
		if text, ok := c.Body["text"]; ok {
			s += fmt.Sprint(": ", text)
		}
		calls = append(calls, s)
	}
	return calls
}

// failWith makes calls fail with the status given for their method and
// activity type, such as "POST typing".
func (b *testBot) failWith(status map[string]int) {
	b.api.fail = func(w http.ResponseWriter, c connectorCall) bool {
		kind, _ := c.Body["type"].(string)
		code := status[c.Method+" "+kind]
		if code != 0 {
			w.WriteHeader(code)
		}
		return code != 0
	}
}

func task(id, title string, status chat.TaskStatus) chat.StreamChunk {
	return chat.StreamChunk{Task: &chat.TaskUpdate{ID: id, Title: title, Status: status}}
}

// every yields chunks, moving clock on by d after each.
func every(clock *time.Time, d time.Duration, chunks ...chat.StreamChunk) iter.Seq2[chat.StreamChunk, error] {
	return func(yield func(chat.StreamChunk, error) bool) {
		for _, c := range chunks {
			if !yield(c, nil) {
				return
			}
			*clock = clock.Add(d)
		}
	}
}

func chunksOf(chunks ...chat.StreamChunk) iter.Seq2[chat.StreamChunk, error] {
	var clock time.Time
	return every(&clock, 0, chunks...)
}
