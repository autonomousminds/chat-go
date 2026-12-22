package chat_test

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/chattest"
	"github.com/autonomousminds/chat-go/state/memory"
)

func TestTelemetrySpansAndEvents(t *testing.T) {
	ctx := context.Background()
	rec := &recordingTelemetry{}
	a := chattest.New("test")
	bot, _ := newBotWith(t, a, chat.Config{Telemetry: rec, OnError: func(context.Context, error) {}})
	bot.OnMention(func(ctx context.Context, th *chat.Thread, m *chat.Message) error {
		if m.Text == "@bot fail" {
			return errors.New("boom")
		}
		_, err := th.Post(ctx, chat.Text("hi"))
		return err
	})
	m := a.Receive(ctx, "test:C1:T1", "@bot hello")
	a.Redeliver(ctx, m)
	a.Receive(ctx, "test:C1:T2", "@bot fail")
	shutdown(t, bot)

	want := []string{
		"chat.processMessage chat.platform=test chat.event=message chat.concurrency=drop | ok",
		"chat.deduplicate chat.platform=test | ok chat.duplicate=false",
		"chat.acquireLock chat.platform=test | ok chat.lock.acquired=true",
		"chat.onNewMention chat.platform=test | ok",
		"chat.thread.post chat.platform=test | ok",
		"chat.processMessage chat.platform=test chat.event=message chat.concurrency=drop | ok",
		"chat.deduplicate chat.platform=test | ok chat.duplicate=true",
		"chat.processMessage chat.platform=test chat.event=message chat.concurrency=drop | failed",
		"chat.deduplicate chat.platform=test | ok chat.duplicate=false",
		"chat.acquireLock chat.platform=test | ok chat.lock.acquired=true",
		"chat.onNewMention chat.platform=test | failed",
	}
	if got := rec.ended(); !slices.Equal(sorted(got), sorted(want)) {
		t.Errorf("spans\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if got := rec.eventList(); !slices.Equal(sorted(got), []string{"message.processed test drop error", "message.processed test drop success"}) {
		t.Errorf("events %q", got)
	}
}

func TestTelemetryCountsEveryFailure(t *testing.T) {
	rec := &recordingTelemetry{}
	a := chattest.New("test")
	bot, _ := newBotWith(t, a, chat.Config{Telemetry: rec, OnError: func(context.Context, error) {}})
	bot.OnMessage(nil, func(context.Context, *chat.Thread, *chat.Message) error { panic("bug") })
	a.Receive(t.Context(), "test:C1:T1", "hi")
	shutdown(t, bot)
	if want := "message.processed test drop error"; !slices.Contains(rec.eventList(), want) {
		t.Errorf("events after a panic = %q, want %q", rec.eventList(), want)
	}
}

func TestTelemetryDroppedMessages(t *testing.T) {
	ctx := context.Background()
	rec := &recordingTelemetry{}
	a := chattest.New("test")
	state := memory.New()
	bot, _ := newBotWith(t, a, chat.Config{Telemetry: rec, State: state, OnError: func(context.Context, error) {}})
	if _, err := state.AcquireLock(ctx, "test:C1:T1", time.Minute); err != nil {
		t.Fatal(err)
	}
	a.Receive(ctx, "test:C1:T1", "@bot hello")
	shutdown(t, bot)
	if got := rec.ended(); !slices.Contains(got, "chat.processMessage chat.platform=test chat.event=message chat.concurrency=drop | ok chat.outcome=dropped") {
		t.Errorf("spans %q", got)
	}
	if got := rec.eventList(); !slices.Equal(got, []string{"message.dropped test drop lock_conflict"}) {
		t.Errorf("events %q", got)
	}
}

func TestTelemetryWebhook(t *testing.T) {
	rec := &recordingTelemetry{}
	bot, _ := newBotWith(t, chattest.New("test"), chat.Config{Telemetry: rec})
	w := httptest.NewRecorder()
	bot.Webhook("test").ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/", nil))
	if got := rec.ended(); !slices.Equal(got, []string{"chat.webhook chat.platform=test | failed http.response.status_code=501 chat.outcome=error"}) {
		t.Errorf("spans %q", got)
	}
}

// recordingTelemetry records spans and events as text.
type recordingTelemetry struct {
	mu     sync.Mutex
	spans  []string
	events []string
}

func (r *recordingTelemetry) StartSpan(ctx context.Context, name string, attrs ...slog.Attr) (context.Context, chat.Span) {
	return ctx, &recordedSpan{r: r, start: name + attrText(attrs)}
}

func (r *recordingTelemetry) Record(_ context.Context, e chat.TelemetryEvent) {
	r.mu.Lock()
	defer r.mu.Unlock()
	detail := e.Outcome + e.Reason
	r.events = append(r.events, strings.TrimSpace(string(e.Type)+" "+e.Platform+" "+string(e.Strategy)+" "+detail))
}

func (r *recordingTelemetry) ended() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.spans)
}

func (r *recordingTelemetry) eventList() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.events)
}

type recordedSpan struct {
	r     *recordingTelemetry
	start string
}

func (s *recordedSpan) End(failed bool, attrs ...slog.Attr) {
	status := "ok"
	if failed {
		status = "failed"
	}
	s.r.mu.Lock()
	defer s.r.mu.Unlock()
	s.r.spans = append(s.r.spans, s.start+" | "+status+attrText(attrs))
}

func attrText(attrs []slog.Attr) string {
	var b strings.Builder
	for _, a := range attrs {
		b.WriteString(" " + a.Key + "=" + a.Value.String())
	}
	return b.String()
}

func sorted(s []string) []string {
	s = slices.Clone(s)
	slices.Sort(s)
	return s
}
