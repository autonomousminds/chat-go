package slack

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/url"
	"strings"
	"testing"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/state/memory"
)

func TestAgentViewDMStartsASession(t *testing.T) {
	b := newTestBot(t, Config{AgentView: true})
	var threadID string
	b.chat.OnDirectMessage(func(ctx context.Context, th *chat.Thread, _ *chat.Message) error {
		threadID = th.ID()
		if err := th.StartTyping(ctx, ""); err != nil {
			return err
		}
		_, err := th.Stream(ctx, words("Here is a plan."), chat.StreamOptions{})
		return err
	})
	b.mustServe(b.signedJSON(dmEvent("Ev1", "1700000000.000300", "Plan my trip\nto Lisbon")))

	if threadID != "slack:D1:1700000000.000300" {
		t.Errorf("thread = %q, want the message's own", threadID)
	}
	statuses := b.api.callsTo("agents.sessions.setStatus")
	if len(statuses) != 2 {
		t.Fatalf("setStatus calls = %v", statuses)
	}
	if s := statuses[0].Args; s.Get("status") != "processing" || s.Get("initiator_user_id") != "U1" || s.Get("thread_ts") != "1700000000.000300" || s.Get("channel_id") != "D1" {
		t.Errorf("typing set %v", s)
	}
	if s := statuses[1].Args; s.Get("status") != "active" {
		t.Errorf("the end of the reply set %v", s)
	}
	if stops := b.api.callsTo("chat.stopStream"); len(stops) != 1 || stops[0].Args.Get("session_status") != "active" {
		t.Errorf("stopStream calls = %v", stops)
	}
	if len(b.api.callsTo("assistant.threads.setStatus")) != 0 {
		t.Error("typing without a status used the assistant status")
	}
	renames := b.api.callsTo("agents.sessions.rename")
	if len(renames) != 1 || renames[0].Args.Get("title") != "Plan my trip" || renames[0].Args.Get("thread_ts") != "1700000000.000300" {
		t.Errorf("rename calls = %v", renames)
	}
}

func TestAgentViewSessionTitleAndStatus(t *testing.T) {
	b := newTestBot(t, Config{AgentView: true, SessionTitle: func(_ context.Context, m *chat.Message) (string, error) {
		return "Trip: " + strings.Repeat("x", 100), nil
	}})
	b.chat.OnDirectMessage(func(ctx context.Context, th *chat.Thread, _ *chat.Message) error {
		if err := th.StartTyping(ctx, "Searching flights..."); err != nil {
			return err
		}
		_, err := th.Stream(ctx, words("Done."), chat.StreamOptions{Platform: &StreamOptions{SessionStatus: SessionSuspended}})
		return err
	})
	b.mustServe(b.signedJSON(dmEvent("Ev1", "1700000000.000300", "Plan my trip")))
	if n := len(b.api.callsTo("assistant.threads.setStatus")); n != 1 {
		t.Errorf("a status line made %d assistant status calls", n)
	}
	statuses := b.api.callsTo("agents.sessions.setStatus")
	if len(statuses) != 1 || statuses[0].Args.Get("status") != "suspended" {
		t.Errorf("setStatus calls = %v", statuses)
	}
	if got := b.api.callsTo("chat.stopStream")[0].Args.Get("session_status"); got != "suspended" {
		t.Errorf("stopStream session_status = %q", got)
	}
	if title := b.api.callsTo("agents.sessions.rename")[0].Args.Get("title"); len([]rune(title)) != 80 || !strings.HasPrefix(title, "Trip: ") {
		t.Errorf("title %q", title)
	}

	quiet := newTestBot(t, Config{AgentView: true, NoSessionTitle: true})
	quiet.mustServe(quiet.signedJSON(dmEvent("Ev2", "1700000000.000400", "hello")))
	if len(quiet.api.callsTo("agents.sessions.rename")) != 0 {
		t.Error("NoSessionTitle titled the session")
	}
	if err := quiet.adapter.SetAssistantTitle(t.Context(), "slack:D1:1700000000.000400", "Renamed"); err != nil {
		t.Fatal(err)
	}
	if got := quiet.api.callsTo("agents.sessions.rename"); len(got) != 1 || got[0].Args.Get("title") != "Renamed" {
		t.Errorf("SetAssistantTitle made %v", got)
	}
}

func TestAgentViewRoutesToASubscribedConversation(t *testing.T) {
	b := newTestBot(t, Config{AgentView: true})
	if err := b.adapter.host.State().Subscribe(t.Context(), "slack:D1:"); err != nil {
		t.Fatal(err)
	}
	var threadID string
	b.chat.OnSubscribedMessage(func(_ context.Context, th *chat.Thread, _ *chat.Message) error {
		threadID = th.ID()
		return nil
	})
	b.mustServe(b.signedJSON(dmEvent("Ev1", "1700000000.000300", "hi")))
	if threadID != "slack:D1:" {
		t.Errorf("thread = %q, want the subscribed conversation", threadID)
	}
}

func TestWithoutAgentViewDMsShareAThread(t *testing.T) {
	b := newTestBot(t, Config{})
	var threadID string
	b.chat.OnDirectMessage(func(ctx context.Context, th *chat.Thread, _ *chat.Message) error {
		threadID = th.ID()
		_, err := th.Post(ctx, chat.Text("hi"))
		return err
	})
	b.mustServe(b.signedJSON(dmEvent("Ev1", "1700000000.000300", "hello")))
	if threadID != "slack:D1:" || len(b.api.callsTo("agents.sessions.setStatus")) != 0 || len(b.api.callsTo("agents.sessions.rename")) != 0 {
		t.Errorf("thread %q, calls %v", threadID, b.api.calls)
	}
	if b.adapter.Traits().TurnCancellation {
		t.Error("turns cancellable without agent view")
	}
}

func TestStopCancelsTheReply(t *testing.T) {
	b := newTestBot(t, Config{AgentView: true})
	// Handlers run in the background here, as in production, so the stop
	// can arrive while one is working.
	bot, err := chat.New(t.Context(), chat.Config{
		UserName: "bot",
		Adapters: []chat.Adapter{b.adapter},
		State:    memory.New(),
		Logger:   slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatal(err)
	}
	b.chat = bot
	started, stopped := make(chan struct{}), make(chan error, 1)
	bot.OnDirectMessage(func(ctx context.Context, _ *chat.Thread, _ *chat.Message) error {
		close(started)
		<-ctx.Done()
		stopped <- context.Cause(ctx)
		return nil
	})
	events := make(chan *AgentSessionStoppedEvent, 1)
	chat.On(bot, func(_ context.Context, e *AgentSessionStoppedEvent) error {
		events <- e
		return nil
	})
	b.mustServe(b.signedJSON(dmEvent("Ev1", "1700000000.000300", "write an essay")))
	waitFor(t, started)
	stop, _ := json.Marshal(map[string]any{
		"type": "event_callback", "team_id": "T0", "event_id": "Ev2",
		"event": map[string]any{
			"type": "agent_session_stopped", "user": "U1", "channel": "D1", "thread_ts": "1700000000.000300",
			"event_ts": "1700000000.000500", "streaming_message_ts": []string{"1700000000.000400"},
		},
	})
	b.mustServe(b.signedJSON(string(stop)))
	select {
	case cause := <-stopped:
		if !errors.Is(cause, chat.ErrTurnAborted) {
			t.Errorf("handler stopped by %v", cause)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the handler was not stopped")
	}
	e := <-events
	if e.ThreadID != "slack:D1:1700000000.000300" || e.UserID != "U1" || len(e.StreamingMessageTS) != 1 {
		t.Errorf("event %+v", e)
	}
	if err := bot.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if s := b.api.callsTo("agents.sessions.setStatus"); len(s) == 0 || s[len(s)-1].Args.Get("status") != "active" {
		t.Errorf("setStatus calls = %v", s)
	}
}

func TestStopIsDeliveredWhenSlackFails(t *testing.T) {
	var errs []error
	b := newTestBot(t, Config{AgentView: true})
	bot, err := chat.New(t.Context(), chat.Config{
		UserName: "bot",
		Adapters: []chat.Adapter{b.adapter},
		State:    memory.New(),
		Go:       func(task func()) { task() },
		Logger:   slog.New(slog.DiscardHandler),
		OnError:  func(_ context.Context, err error) { errs = append(errs, err) },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = bot.Shutdown(context.Background()) })
	b.chat = bot
	b.api.respond("agents.sessions.setStatus", func(url.Values) any { return map[string]any{"ok": false, "error": "internal_error"} })
	delivered := false
	chat.On(bot, func(context.Context, *AgentSessionStoppedEvent) error {
		delivered = true
		return nil
	})
	b.mustServe(b.signedJSON(eventJSON("Ev1", `{"type":"agent_session_stopped","user":"U1","channel":"D1","thread_ts":"1.1"}`)))
	if !delivered {
		t.Error("the stop was not delivered")
	}
	if len(errs) != 1 {
		t.Errorf("errors = %v, want Slack's", errs)
	}
}

func TestSessionRenamedByTheUser(t *testing.T) {
	b := newTestBot(t, Config{AgentView: true})
	var got *AgentSessionTitleChangedEvent
	chat.On(b.chat, func(_ context.Context, e *AgentSessionTitleChangedEvent) error {
		got = e
		return nil
	})
	ev, _ := json.Marshal(map[string]any{
		"type": "event_callback", "team_id": "T0", "event_id": "Ev1",
		"event": map[string]any{
			"type": "agent_session_title_changed", "user": "U1", "channel": "D1", "thread_ts": "1700000000.000300",
			"title": "Lisbon trip", "previous_title": "Plan my trip", "team_id": "T0", "event_ts": "1700000000.000500",
		},
	})
	b.mustServe(b.signedJSON(string(ev)))
	if got == nil || got.Title != "Lisbon trip" || got.PreviousTitle != "Plan my trip" || got.ThreadID != "slack:D1:1700000000.000300" {
		t.Errorf("event %+v", got)
	}
}

// dmEvent is a top-level direct message from U1 in D1.
func dmEvent(eventID, ts, text string) string {
	ev, _ := json.Marshal(map[string]any{
		"type": "event_callback", "team_id": "T0", "event_id": eventID,
		"event": map[string]any{
			"type": "message", "channel_type": "im", "user": "U1", "text": text, "channel": "D1", "ts": ts,
		},
	})
	return string(ev)
}

func waitFor(t *testing.T, c <-chan struct{}) {
	t.Helper()
	select {
	case <-c:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out")
	}
}
