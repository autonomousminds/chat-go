package slack

import (
	"errors"
	"fmt"
	"iter"
	"math/rand/v2"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	chat "github.com/autonomousminds/chat-go"
)

// Whatever a reply looks like, however it arrives, and even if Slack fails for a
// few seconds or a message expires, its text must reach the reader once and in
// order, or the caller must learn what is missing.
func TestRandomStreamsLoseNothing(t *testing.T) {
	for seed := range uint64(40) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			r := rand.New(rand.NewPCG(seed, 0))
			b := newTestBot(t, Config{})
			clock := time.Now()
			now := func() time.Time { return clock }
			b.adapter.now, b.api.now = now, now
			failed := b.failBriefly(r)
			reply := randomReply(r)
			modelFails := r.IntN(6) == 0
			errModel := errors.New("model failed")
			taken := 0 // bytes of reply that the adapter asked for
			var chunks iter.Seq2[chat.StreamChunk, error] = func(yield func(chat.StreamChunk, error) bool) {
				most := []int{8, 60, 700, 40_000}[r.IntN(4)]
				for taken < len(reply) {
					clock = clock.Add(time.Duration(r.IntN(3000)) * time.Millisecond)
					if r.IntN(40) == 0 {
						clock = clock.Add(time.Duration(r.IntN(15)) * time.Minute)
					}
					if r.IntN(10) == 0 {
						id := r.IntN(80)
						status := []chat.TaskStatus{chat.TaskInProgress, chat.TaskComplete}[r.IntN(2)]
						if !yield(chat.StreamChunk{Task: &chat.TaskUpdate{ID: fmt.Sprint(id), Title: "Task", Status: status}}, nil) {
							return
						}
					}
					if modelFails && r.IntN(20) == 0 {
						yield(chat.StreamChunk{}, errModel)
						return
					}
					n := len(truncateBytes(reply[taken:], most+4))
					n = max(4, r.IntN(n+1))
					n = len(truncateBytes(reply[taken:], n))
					taken += n
					if !yield(chat.TextChunk(reply[taken-n:taken]), nil) {
						return
					}
				}
			}
			sent, err := b.adapter.Stream(t.Context(), "slack:D1:1700000000.000100", chunks, chat.StreamOptions{UpdateInterval: time.Millisecond})
			if err != nil && !errors.Is(err, errModel) && *failed == "" {
				t.Fatalf("err = %v, and no call failed", err)
			}
			if !errors.Is(err, errModel) && taken < len(reply) {
				t.Errorf("after %q failed the reply was cut off: err = %v", *failed, err)
			}
			if sent == nil && strings.TrimSpace(reply[:taken]) != "" {
				t.Fatalf("no message; err = %v", err)
			}
			var shown strings.Builder
			for _, m := range b.api.messages {
				if m.streaming && now().Sub(m.startedAt) < 10*time.Minute {
					t.Errorf("message %s is still streaming", m.ts)
				}
				shown.WriteString(m.text)
			}
			got, want := bareText(shown.String()), bareText(reply[:taken])
			if got != want {
				i := 0
				for i < min(len(got), len(want)) && got[i] == want[i] {
					i++
				}
				t.Errorf("after %q failed (err %v): Slack has %d bytes, want %d; from %d on it has %.80q, want %.80q",
					*failed, err, len(got), len(want), i, got[i:], want[i:])
			}
			if strings.Contains(shown.String(), "<@Override") {
				t.Error("code turned into a mention")
			}
		})
	}
}

// failBriefly makes the fake Slack refuse up to three calls in a row to some
// method, or none, and returns where it notes which.
func (b *testBot) failBriefly(r *rand.Rand) *string {
	failed := new(string)
	method := []string{"", "", "chat.startStream", "chat.appendStream", "chat.stopStream", "chat.update"}[r.IntN(6)]
	if method == "" {
		return failed
	}
	if method == "chat.update" {
		b.api.respond("chat.startStream", func(url.Values) any { return slackError("feature_not_enabled") })
	}
	b.api.mu.Lock()
	ordinary := b.api.responses[method]
	b.api.mu.Unlock()
	code := []string{"internal_error", "fatal_error", "service_unavailable"}[r.IntN(3)]
	at, n, calls := 1+r.IntN(6), 1+r.IntN(3), 0
	b.api.respond(method, func(v url.Values) any {
		if calls++; calls >= at && calls < at+n {
			*failed = method
			return slackError(code)
		}
		return ordinary(v)
	})
	return failed
}

// bareText returns text without what differs when a reply is cut into
// messages: white space, code fences, the list item that a fence is reopened in
// and repeated table headers.
func bareText(text string) string { return repeated.ReplaceAllString(text, "") }

var repeated = regexp.MustCompile("\\s+|(?:- +)?```(?:go|java)?|\\| a \\| b \\|\n?\\|---\\|---\\|")

// randomReply returns Markdown in which every word has a number of its own.
func randomReply(r *rand.Rand) string {
	var b strings.Builder
	words := 0
	word := func() string { words++; return fmt.Sprintf("w%d;", words) }
	line := func(n int) string {
		all := make([]string, n)
		for i := range all {
			all[i] = word()
		}
		return strings.Join(all, " ")
	}
	if r.IntN(4) == 0 {
		b.WriteString("\n\n")
	}
	for range 1 + r.IntN(12) {
		switch r.IntN(7) {
		case 0:
			b.WriteString("```go\n")
			for range r.IntN(120) {
				b.WriteString("\t" + line(r.IntN(9)) + "\n")
			}
			b.WriteString("```\n\n")
		case 1:
			b.WriteString("| a | b |\n|---|---|\n")
			for range r.IntN(150) {
				b.WriteString("| " + word() + " | " + word() + " |\n")
			}
			b.WriteString("\n")
		case 2:
			b.WriteString("- " + line(4) + "\n\n    ```java\n    @Override\n    " + line(3) + "\n    ```\n\n")
		case 3:
			b.WriteString("**" + line(3) + "** and `" + line(2) + "` ünï 🎉\n")
		case 4:
			b.WriteString(line(1+r.IntN(4000)) + "\n\n")
		default:
			b.WriteString(line(r.IntN(200)) + "\n\n")
		}
	}
	return b.String() + line(1+r.IntN(5))
}
