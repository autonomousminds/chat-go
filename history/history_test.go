package history

import (
	"context"
	"encoding/json"
	"slices"
	"testing"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/chattest"
	"github.com/autonomousminds/chat-go/markdown"
	"github.com/autonomousminds/chat-go/state/memory"
)

func TestAppendAndList(t *testing.T) {
	ctx := t.Context()
	s, slack, teams := newTestStore(t, Config{})

	if _, ok, err := s.AppendMessage(ctx, slack, &chat.Message{ID: "m0", Text: "anonymous"}); ok || err != nil {
		t.Errorf("a message without a user key: %v, %v", ok, err)
	}
	e, ok, err := s.AppendMessage(ctx, slack, &chat.Message{ID: "m1", Text: "hello", UserKey: "u1", Formatted: markdown.Parse("hello")})
	if !ok || err != nil {
		t.Fatal(ok, err)
	}
	if e.Role != User || e.Platform != "slack" || e.ThreadID != "slack:C1:T1" || e.PlatformMessageID != "m1" || e.Formatted != nil || e.ID == "" {
		t.Errorf("entry %+v", e)
	}
	mustAppend(t, s, slack, "u1", Input{Role: Assistant, Text: "hi there", PlatformMessageID: "m2"})
	mustAppend(t, s, teams, "u1", Input{Role: User, Text: "from teams"})
	mustAppend(t, s, teams, "u1", Input{Role: System, Text: ""})
	mustAppend(t, s, teams, "u2", Input{Role: User, Text: "someone else"})
	if _, err := s.Append(ctx, teams, "", Input{Role: User, Text: "x"}); err == nil {
		t.Error("Append without a user key succeeded")
	}

	tests := []struct {
		q    Query
		want []string
	}{
		{Query{UserKey: "u1"}, []string{"hello", "hi there", "from teams", ""}},
		{Query{UserKey: "u1", Limit: 2}, []string{"from teams", ""}},
		{Query{UserKey: "u1", Platforms: []string{"slack"}}, []string{"hello", "hi there"}},
		{Query{UserKey: "u1", ThreadID: "teams:C2:T2"}, []string{"from teams", ""}},
		{Query{UserKey: "u1", Roles: []Role{User}}, []string{"hello", "from teams"}},
		{Query{UserKey: "nobody"}, nil},
	}
	for _, tt := range tests {
		entries, err := s.List(ctx, tt.q)
		if err != nil {
			t.Fatal(err)
		}
		if got := texts(entries); !slices.Equal(got, tt.want) {
			t.Errorf("List(%+v) = %q, want %q", tt.q, got, tt.want)
		}
	}

	entries, _ := s.List(ctx, Query{UserKey: "u1"})
	want := []PromptEntry{{User, "hello"}, {Assistant, "hi there"}, {User, "from teams"}}
	if got := PromptEntries(entries); !slices.Equal(got, want) {
		t.Errorf("PromptEntries = %+v", got)
	}
}

func TestDelete(t *testing.T) {
	ctx := t.Context()
	s, slack, _ := newTestStore(t, Config{})
	mustAppend(t, s, slack, "u1", Input{Role: User, Text: "one"})
	mustAppend(t, s, slack, "u1", Input{Role: User, Text: "two"})
	if n, err := s.Delete(ctx, "u1"); n != 2 || err != nil {
		t.Errorf("Delete = %d, %v", n, err)
	}
	if n, _ := s.Count(ctx, "u1"); n != 0 {
		t.Errorf("Count after Delete = %d", n)
	}
	mustAppend(t, s, slack, "u1", Input{Role: User, Text: "three"})
	if entries, _ := s.List(ctx, Query{UserKey: "u1"}); !slices.Equal(texts(entries), []string{"three"}) {
		t.Errorf("after a new append: %q", texts(entries))
	}
}

func TestLimitsAndFormat(t *testing.T) {
	ctx := t.Context()
	state := memory.New()
	s, slack, _ := newTestStoreOn(t, state, Config{MaxPerUser: 2, StoreFormatted: true})
	s.now = func() time.Time { return time.UnixMilli(1700000000123) }
	for _, text := range []string{"a", "b", "c"} {
		mustAppend(t, s, slack, "u1", Input{Role: User, Text: text, Formatted: markdown.Parse(text)})
	}
	if n, _ := s.Count(ctx, "u1"); n != 2 {
		t.Errorf("kept %d entries, want 2", n)
	}

	// The stored form is the TypeScript SDK's TranscriptEntry.
	raw, _ := state.List(ctx, "transcripts:user:u1")
	var stored map[string]any
	if err := json.Unmarshal(raw[1], &stored); err != nil {
		t.Fatal(err)
	}
	if stored["timestamp"] != float64(1700000000123) || stored["userKey"] != "u1" || stored["threadId"] != "slack:C1:T1" || stored["formatted"] == nil {
		t.Errorf("stored %v", stored)
	}
	entries, _ := s.List(ctx, Query{UserKey: "u1"})
	if !entries[1].Timestamp.Equal(time.UnixMilli(1700000000123)) || markdown.PlainText(entries[1].Formatted) != "c" {
		t.Errorf("read back %+v", entries[1])
	}

	unlimited := New(state, Config{MaxPerUser: -1})
	for range DefaultMaxPerUser + 1 {
		if _, err := unlimited.Append(ctx, slack, "u2", Input{Role: User, Text: "x"}); err != nil {
			t.Fatal(err)
		}
	}
	if n, _ := unlimited.Count(ctx, "u2"); n != DefaultMaxPerUser+1 {
		t.Errorf("an unlimited store kept %d", n)
	}
}

func newTestStore(t *testing.T, cfg Config) (*Store, *chat.Thread, *chat.Thread) {
	return newTestStoreOn(t, memory.New(), cfg)
}

// newTestStoreOn returns a Store on state and threads slack:C1:T1 and
// teams:C2:T2.
func newTestStoreOn(t *testing.T, state chat.StateStore, cfg Config) (*Store, *chat.Thread, *chat.Thread) {
	t.Helper()
	bot, err := chat.New(context.Background(), chat.Config{UserName: "bot", State: state, Adapters: []chat.Adapter{chattest.New("slack"), chattest.New("teams")}})
	if err != nil {
		t.Fatal(err)
	}
	slack, err := bot.Thread("slack:C1:T1")
	if err != nil {
		t.Fatal(err)
	}
	teams, err := bot.Thread("teams:C2:T2")
	if err != nil {
		t.Fatal(err)
	}
	return New(state, cfg), slack, teams
}

func mustAppend(t *testing.T, s *Store, in Conversation, userKey string, input Input) {
	t.Helper()
	if _, err := s.Append(t.Context(), in, userKey, input); err != nil {
		t.Fatal(err)
	}
}

func texts(entries []Entry) []string {
	var out []string
	for _, e := range entries {
		out = append(out, e.Text)
	}
	return out
}
