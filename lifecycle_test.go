package chat_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/chattest"
	"github.com/autonomousminds/chat-go/state/memory"
)

func TestPanicFailsOnlyItsOwnTurn(t *testing.T) {
	ctx := t.Context()
	errBoom := errors.New("boom")
	for _, strategy := range []chat.Strategy{chat.Drop, chat.Queue, chat.Concurrent, chat.Debounce, chat.Burst} {
		t.Run(string(strategy), func(t *testing.T) {
			a := chattest.New("test")
			errs := &errorLog{}
			bot, _ := newBotWith(t, a, chat.Config{
				Concurrency: chat.Concurrency{Strategy: strategy, Debounce: time.Millisecond},
				OnError:     errs.add,
			})
			var handled atomic.Int32
			bot.OnMessage(nil, func(_ context.Context, _ *chat.Thread, m *chat.Message) error {
				if m.Text == "bad" {
					panic(errBoom)
				}
				handled.Add(1)
				return nil
			})
			a.Receive(ctx, "test:C1:T1", "bad")
			waitFor(t, func() bool { return len(errs.all()) == 1 })
			// The lock must be free again, or this one would be refused.
			waitFor(t, func() bool {
				a.Receive(ctx, "test:C1:T1", "good")
				time.Sleep(5 * time.Millisecond)
				return handled.Load() > 0
			})
			shutdown(t, bot)
			err := errs.all()[0]
			p, ok := errors.AsType[*chat.PanicError](err)
			if !ok || !errors.Is(err, errBoom) || !strings.Contains(err.Error(), "boom") {
				t.Fatalf("reported %v, want a PanicError holding the panic's value", err)
			}
			if !bytes.Contains(p.Stack, []byte("lifecycle_test.go")) {
				t.Errorf("stack does not show the handler:\n%s", p.Stack)
			}
		})
	}
}

func TestPanicsInOtherHandlersAreErrors(t *testing.T) {
	ctx := t.Context()
	a := chattest.New("test")
	errs := &errorLog{}
	bot, _ := newBotWith(t, a, chat.Config{OnError: errs.add})
	bot.OnReaction("", func(context.Context, *chat.ReactionEvent) error { panic("reaction") })
	bot.OnAction("", func(context.Context, *chat.ActionEvent) error { panic("action") })
	bot.OnModalSubmit("", func(context.Context, *chat.ModalSubmitEvent) (chat.ModalResponse, error) { panic("submit") })
	bot.OnOptionsLoad("", func(context.Context, *chat.OptionsLoadEvent) ([]chat.OptionGroup, error) { panic("options") })
	bot.OnMessage(nil, func(context.Context, *chat.Thread, *chat.Message) error { panic("message") })

	host := a.Host()
	host.ProcessReaction(ctx, chat.ReactionEvent{Adapter: a, ThreadID: "test:C1:T1"})
	host.Go(ctx, func(context.Context) error { panic("task") })
	_, submitErr := host.ProcessModalSubmit(ctx, chat.ModalSubmitEvent{Adapter: a})
	_, optionsErr := host.ProcessOptionsLoad(ctx, chat.OptionsLoadEvent{Adapter: a})
	for want, err := range map[string]error{
		"action":  host.HandleAction(ctx, chat.ActionEvent{Adapter: a, ThreadID: "test:C1:T1"}),
		"message": host.HandleMessage(ctx, a, "test:C1:T1", &chat.Message{ID: "m", ThreadID: "test:C1:T1"}),
		"submit":  submitErr,
		"options": optionsErr,
	} {
		if p, ok := errors.AsType[*chat.PanicError](err); !ok || p.Value != want || p.Unwrap() != nil {
			t.Errorf("%s handler: error = %v, want its panic", want, err)
		}
	}
	shutdown(t, bot)
	if got := errs.all(); len(got) != 2 {
		t.Errorf("OnError got %v, want the reaction's and the task's panic", got)
	}
}

// Outside a handler, too, a panic must not end the process.
func TestPanicsInTheBackgroundAreContained(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := chattest.New("test")
		a.TraitsValue.TurnCancellation = true
		var logged bytes.Buffer
		state := &panickyState{StateStore: memory.New()}
		bot, _ := newBotWith(t, a, chat.Config{
			State:       state,
			Concurrency: chat.Concurrency{Strategy: chat.Queue},
			Logger:      slog.New(slog.NewTextHandler(&logged, nil)),
			OnError:     func(context.Context, error) { panic("OnError") },
		})
		bot.OnMessage(nil, func(context.Context, *chat.Thread, *chat.Message) error {
			state.armed.Store(true)
			defer state.armed.Store(false)
			time.Sleep(15 * time.Second)
			return errPlatform
		})
		a.Receive(t.Context(), "test:C1:T1", "hi")
		time.Sleep(time.Minute)
		shutdown(t, bot)
		synctest.Wait() // for the last log line
		for _, want := range []string{"could not poll turn cancellation", "lock heartbeat failed", "OnError panicked", errPlatform.Error()} {
			if !strings.Contains(logged.String(), want) {
				t.Errorf("the log lacks %q:\n%s", want, &logged)
			}
		}
	})
}

func TestErrorsAreLoggedWithoutOnError(t *testing.T) {
	var out syncBuffer
	a := chattest.New("test")
	bot, err := chat.New(t.Context(), chat.Config{
		Adapters: []chat.Adapter{a}, State: memory.New(),
		Logger: slog.New(slog.NewTextHandler(&out, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	host := a.Host()
	host.Go(t.Context(), func(context.Context) error { return errors.New("plain failure") })
	host.Go(t.Context(), func(context.Context) error { panic("loud failure") })
	host.Go(t.Context(), func(context.Context) error { return chat.ErrLocked })
	shutdown(t, bot)
	for _, want := range []string{
		`level=ERROR msg="chat: handler failed" error="plain failure"`,
		`level=ERROR msg="chat: handler panicked" error="chat: handler panicked: loud failure" stack=`,
		`level=INFO msg="chat: message dropped, its thread is busy"`,
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("log lacks %s:\n%s", want, out.String())
		}
	}
}

func TestShutdownFinishesAcceptedWorkAndRefusesMore(t *testing.T) {
	ctx := t.Context()
	a := chattest.New("test")
	errs := &errorLog{}
	bot, _ := newBotWith(t, a, chat.Config{OnError: errs.add})
	started, release := make(chan struct{}), make(chan struct{})
	var handled, followUps atomic.Int32
	bot.OnMessage(nil, func(ctx context.Context, th *chat.Thread, m *chat.Message) error {
		close(started)
		<-release
		// Work that accepted work starts is part of it.
		a.Host().Go(ctx, func(ctx context.Context) error {
			followUps.Add(1)
			return ctx.Err()
		})
		handled.Add(1)
		return ctx.Err()
	})
	a.Receive(ctx, "test:C1:T1", "first")
	<-started

	done := make(chan error, 1)
	go func() { done <- bot.Shutdown(context.Background()) }()
	webhook := func() int {
		w := httptest.NewRecorder()
		bot.Webhook("test").ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/", nil))
		return w.Code
	}
	waitFor(t, func() bool { return webhook() == http.StatusServiceUnavailable })
	a.Receive(ctx, "test:C1:T2", "late")
	if err := a.Host().HandleMessage(ctx, a, "test:C1:T2", &chat.Message{ID: "x"}); !errors.Is(err, chat.ErrShutdown) {
		t.Errorf("HandleMessage during Shutdown = %v, want ErrShutdown", err)
	}
	if err := a.Host().Do(ctx, func(context.Context) error { t.Error("Do ran its task"); return nil }); !errors.Is(err, chat.ErrShutdown) {
		t.Errorf("Do during Shutdown = %v, want ErrShutdown", err)
	}
	select {
	case err := <-done:
		t.Fatalf("Shutdown returned %v while a handler was running", err)
	default:
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	a.Receive(ctx, "test:C1:T3", "after")
	if handled.Load() != 1 || followUps.Load() != 1 {
		t.Errorf("%d messages and %d follow-ups handled, want 1 and 1", handled.Load(), followUps.Load())
	}
	got := errs.all()
	if len(got) != 2 || !errors.Is(got[0], chat.ErrShutdown) || !errors.Is(got[1], chat.ErrShutdown) {
		t.Errorf("OnError got %v, want ErrShutdown for each refused message", got)
	}
	if err := bot.Shutdown(ctx); err != nil {
		t.Errorf("second Shutdown = %v", err)
	}
}

// A message that an adapter fetched before Shutdown is not refused halfway
// through its delivery.
func TestShutdownWaitsForDo(t *testing.T) {
	errTask := errors.New("task failed")
	a := chattest.New("test")
	bot, _ := newBot(t, a, chat.Concurrency{})
	var handled atomic.Bool
	bot.OnMessage(nil, func(context.Context, *chat.Thread, *chat.Message) error { handled.Store(true); return nil })
	done := make(chan error, 1)
	err := a.Host().Do(t.Context(), func(ctx context.Context) error {
		go func() { done <- bot.Shutdown(context.Background()) }()
		waitFor(t, func() bool {
			return errors.Is(a.Host().Do(t.Context(), func(context.Context) error { return nil }), chat.ErrShutdown)
		})
		a.Host().ProcessMessage(ctx, a, "test:C1:T1", &chat.Message{ID: "m1", Text: "hi"})
		return errTask
	})
	if !errors.Is(err, errTask) {
		t.Errorf("Do = %v, want the task's error", err)
	}
	if err := <-done; err != nil || !handled.Load() {
		t.Errorf("Shutdown = %v, message handled: %v", err, handled.Load())
	}
}

func TestShutdownGivesUpWhenItsContextEnds(t *testing.T) {
	a := &closingAdapter{Adapter: chattest.New("test")}
	bot, err := chat.New(t.Context(), chat.Config{Adapters: []chat.Adapter{a}, State: memory.New(), OnError: func(context.Context, error) {}})
	if err != nil {
		t.Fatal(err)
	}
	cancelled := make(chan struct{})
	a.Host().Go(t.Context(), func(ctx context.Context) error {
		<-ctx.Done()
		if cause := context.Cause(ctx); !errors.Is(cause, chat.ErrShutdown) {
			t.Errorf("cause = %v, want ErrShutdown", cause)
		}
		close(cancelled)
		return nil
	})
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
	defer cancel()
	if err := bot.Shutdown(ctx); !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, errClose) {
		t.Errorf("Shutdown = %v, want the deadline and the adapter's error", err)
	}
	<-cancelled
	if err := bot.Shutdown(t.Context()); err != nil || a.closed.Load() != 1 {
		t.Errorf("second Shutdown = %v after %d closes, want nil after 1", err, a.closed.Load())
	}
}

// The process may exit as soon as Shutdown returns, so by then a reply that
// it cut short must not be left as a placeholder.
func TestShutdownLetsACutStreamShowItsText(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := chattest.New("test")
		bot, _ := newBotWith(t, a, chat.Config{OnError: (&errorLog{}).add, StreamingUpdateInterval: time.Hour})
		bot.OnMessage(nil, func(ctx context.Context, th *chat.Thread, _ *chat.Message) error {
			_, err := th.Stream(ctx, chat.TextChunks(func(yield func(string, error) bool) {
				if yield("Half an ans", nil) {
					<-ctx.Done()
				}
			}), chat.StreamOptions{})
			return err
		})
		a.Receive(t.Context(), "test:C1:T1", "hi")
		synctest.Wait()
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if err := bot.Shutdown(ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("Shutdown = %v", err)
		}
		if edits := a.Edits(); len(edits) != 1 || edits[0].Message.Body != chat.MarkdownBody("Half an ans") {
			t.Errorf("edits = %+v when Shutdown returned, want the text that arrived", edits)
		}
	})
}

// A handler that ignores its context holds Shutdown up for a moment only.
func TestShutdownDoesNotWaitForADeafHandler(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := chattest.New("test")
		bot, _ := newBot(t, a, chat.Concurrency{})
		a.Host().Go(t.Context(), func(context.Context) error {
			time.Sleep(time.Minute)
			return nil
		})
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		start := time.Now()
		if err := bot.Shutdown(ctx); !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != 3*time.Second {
			t.Errorf("Shutdown = %v after %v, want the deadline after 3s", err, time.Since(start))
		}
		time.Sleep(time.Minute)
	})
}

func TestShutdownOfAnIdleChatSucceedsAfterItsContextEnds(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for range 50 { // the outcome must not be left to chance
		bot, _ := newBot(t, chattest.New("test"), chat.Concurrency{})
		if err := bot.Shutdown(ctx); err != nil {
			t.Fatalf("Shutdown = %v with nothing to wait for", err)
		}
	}
}

func TestShutdownWaitsForWorkGivenToTheHost(t *testing.T) {
	a := chattest.New("test")
	tasks := make(chan func(), 1)
	bot, _ := newBotWith(t, a, chat.Config{Go: func(task func()) { tasks <- task }})
	ran := false
	a.Host().Go(t.Context(), func(context.Context) error { ran = true; return nil })
	go func() {
		time.Sleep(10 * time.Millisecond)
		(<-tasks)()
	}()
	shutdown(t, bot)
	if !ran {
		t.Error("Shutdown returned before the task ran")
	}
}

// Run with -race.
func TestHandlersCanBeRegisteredWhileEventsArrive(t *testing.T) {
	ctx := t.Context()
	a := chattest.New("test")
	bot, _ := newBot(t, a, chat.Concurrency{Strategy: chat.Concurrent})
	host := a.Host()
	var wg sync.WaitGroup
	wg.Go(func() {
		for range 50 {
			a.Receive(ctx, "test:C1:T1", "hi")
			host.ProcessReaction(ctx, chat.ReactionEvent{Adapter: a, ThreadID: "test:C1:T1", Emoji: chat.EmojiPizza})
			host.ProcessAction(ctx, chat.ActionEvent{Adapter: a, ThreadID: "test:C1:T1"})
			host.ProcessSlashCommand(ctx, chat.SlashCommandEvent{Adapter: a, ChannelID: "test:C1", Command: "/x"})
			host.ProcessMessageDeleted(ctx, chat.MessageDeletedEvent{Adapter: a})
			host.ProcessMessageUpdated(ctx, a, "test:C1:T1", &chat.Message{}, nil)
		}
	})
	for range 50 {
		bot.OnMessage(nil, func(context.Context, *chat.Thread, *chat.Message) error { return nil })
		bot.OnReaction("", func(context.Context, *chat.ReactionEvent) error { return nil })
		bot.OnAction("", func(context.Context, *chat.ActionEvent) error { return nil })
		bot.OnSlashCommand("", func(context.Context, *chat.SlashCommandEvent) error { return nil })
		bot.OnMessageDeleted(func(context.Context, *chat.MessageDeletedEvent) error { return nil })
		bot.OnMessageUpdated(func(context.Context, *chat.Thread, *chat.Message, *chat.Message) error { return nil })
	}
	wg.Wait()
	shutdown(t, bot)
}

func TestNewRejectsBadConfig(t *testing.T) {
	a := chattest.New("test")
	state := memory.New()
	one := []chat.Adapter{a}
	tests := map[string]struct {
		cfg  chat.Config
		want string
	}{
		"no state":          {chat.Config{Adapters: one}, `State is required`},
		"no adapters":       {chat.Config{State: state}, `Adapters is empty`},
		"same name twice":   {chat.Config{State: state, Adapters: []chat.Adapter{a, a}}, `two adapters are named "test"`},
		"unknown strategy":  {chat.Config{State: state, Adapters: one, Concurrency: chat.Concurrency{Strategy: "qeueu"}}, `unknown Concurrency.Strategy "qeueu"`},
		"negative limit":    {chat.Config{State: state, Adapters: one, Concurrency: chat.Concurrency{MaxConcurrent: -1}}, `MaxConcurrent is negative`},
		"negative debounce": {chat.Config{State: state, Adapters: one, Concurrency: chat.Concurrency{Debounce: -1}}, `Debounce is negative`},
		"negative dedupe":   {chat.Config{State: state, Adapters: one, DedupeTTL: -1}, `DedupeTTL is negative`},
		"negative interval": {chat.Config{State: state, Adapters: one, StreamingUpdateInterval: -1}, `StreamingUpdateInterval is negative`},
		"failing adapter":   {chat.Config{State: state, Adapters: []chat.Adapter{failingAdapter{a}}}, `initialising test: no token`},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			_, err := chat.New(t.Context(), tt.cfg)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("New = %v, want an error saying %s", err, tt.want)
			}
		})
	}
}

func TestNewClosesWhatItOpened(t *testing.T) {
	first := &closingAdapter{Adapter: chattest.New("first")}
	_, err := chat.New(t.Context(), chat.Config{State: memory.New(), Adapters: []chat.Adapter{first, failingAdapter{chattest.New("second")}}})
	if err == nil || !errors.Is(err, errClose) || first.closed.Load() != 1 {
		t.Errorf("New = %v after closing the first adapter %d times, want both errors after 1", err, first.closed.Load())
	}
}

// Webhooks may be delivered twice; the message case is in chat_test.go.
func TestRedeliveredEventsAreDropped(t *testing.T) {
	ctx := t.Context()
	a := chattest.New("test")
	bot, _ := newBot(t, a, chat.Concurrency{})
	var mu sync.Mutex
	var got []string
	add := func(s string) error {
		mu.Lock()
		defer mu.Unlock()
		got = append(got, s)
		return nil
	}
	bot.OnReaction("", func(_ context.Context, e *chat.ReactionEvent) error { return add("reaction " + e.DeliveryID) })
	bot.OnAction("", func(_ context.Context, e *chat.ActionEvent) error { return add("action " + e.DeliveryID) })
	bot.OnSlashCommand("", func(_ context.Context, e *chat.SlashCommandEvent) error { return add("command " + e.DeliveryID) })
	host := a.Host()
	for _, id := range []string{"1", "1", "2", "", ""} {
		host.ProcessReaction(ctx, chat.ReactionEvent{Adapter: a, ThreadID: "test:C1:T1", DeliveryID: id})
		host.ProcessAction(ctx, chat.ActionEvent{Adapter: a, ThreadID: "test:C1:T1", DeliveryID: id})
		host.ProcessSlashCommand(ctx, chat.SlashCommandEvent{Adapter: a, ChannelID: "test:C1", DeliveryID: id})
	}
	shutdown(t, bot)
	slices.Sort(got)
	want := []string{
		"action ", "action ", "action 1", "action 2",
		"command ", "command ", "command 1", "command 2",
		"reaction ", "reaction ", "reaction 1", "reaction 2",
	}
	if !slices.Equal(got, want) {
		t.Errorf("handled %q\nwant %q", got, want)
	}
}

func TestMessagesWithoutAnIDAreNotDuplicates(t *testing.T) {
	a := chattest.New("test")
	bot, _ := newBot(t, a, chat.Concurrency{Strategy: chat.Concurrent})
	turns := recordTurns(bot)
	for _, text := range []string{"one", "two"} {
		a.Host().ProcessMessage(t.Context(), a, "test:C1:T1", &chat.Message{ThreadID: "test:C1:T1", Text: text})
	}
	shutdown(t, bot)
	if got := turns.sorted(); !slices.Equal(got, []string{"T1: one", "T1: two"}) {
		t.Errorf("turns = %q, want both messages", got)
	}
}

// Many busy threads at once: every message is handled once, and
// nothing keeps running afterwards.
func TestManyBusyThreads(t *testing.T) {
	const threads, messages = 500, 10
	ctx := t.Context()
	before := runtime.NumGoroutine()
	a := chattest.New("test")
	bot, _ := newBotWith(t, a, chat.Config{Concurrency: chat.Concurrency{Strategy: chat.Queue, MaxQueueSize: messages}})
	var mu sync.Mutex
	handled := map[string][]string{}
	bot.OnMessage(nil, func(_ context.Context, th *chat.Thread, m *chat.Message) error {
		mu.Lock()
		defer mu.Unlock()
		for _, m := range append(th.Skipped(), m) {
			handled[th.ID()] = append(handled[th.ID()], m.Text)
		}
		return nil
	})
	var want []string
	for i := range messages {
		want = append(want, strconv.Itoa(i))
	}
	var senders sync.WaitGroup
	for i := range threads {
		senders.Go(func() {
			for _, text := range want {
				a.Receive(ctx, fmt.Sprintf("test:C1:T%d", i), text)
			}
		})
	}
	senders.Wait()
	shutdown(t, bot)
	if len(handled) != threads {
		t.Errorf("%d threads answered, want %d", len(handled), threads)
	}
	for id, got := range handled {
		slices.Sort(got) // the messages race for the lock in the background
		if !slices.Equal(got, want) {
			t.Errorf("%s handled %q, want each message once", id, got)
		}
	}
	for deadline := time.Now().Add(5 * time.Second); runtime.NumGoroutine() > before; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%d goroutines, %d before", runtime.NumGoroutine(), before)
		}
	}
}

// The adapter must learn that an event was not taken, to have it sent again.
func TestEventsThatCannotBeRecordedAreRefused(t *testing.T) {
	ctx := t.Context()
	a := chattest.New("test")
	errs := &errorLog{}
	state := &outageStore{StateStore: memory.New()}
	bot, _ := newBotWith(t, a, chat.Config{State: state, OnError: errs.add})
	var handled atomic.Int32
	bot.OnMessage(nil, func(context.Context, *chat.Thread, *chat.Message) error { handled.Add(1); return nil })
	bot.OnReaction("", func(context.Context, *chat.ReactionEvent) error { handled.Add(1); return nil })
	bot.OnAction("", func(context.Context, *chat.ActionEvent) error { handled.Add(1); return nil })
	bot.OnSlashCommand("", func(context.Context, *chat.SlashCommandEvent) error { handled.Add(1); return nil })
	host := a.Host()
	deliver := func() []error {
		return []error{
			host.ProcessMessage(ctx, a, "test:C1:T1", &chat.Message{ID: "1", ThreadID: "test:C1:T1", Text: "hi"}),
			host.ProcessReaction(ctx, chat.ReactionEvent{Adapter: a, ThreadID: "test:C1:T1", DeliveryID: "1"}),
			host.ProcessAction(ctx, chat.ActionEvent{Adapter: a, ThreadID: "test:C1:T1", DeliveryID: "1"}),
			host.ProcessSlashCommand(ctx, chat.SlashCommandEvent{Adapter: a, ChannelID: "test:C1", DeliveryID: "1"}),
		}
	}

	state.down.Store(true)
	for i, err := range deliver() {
		if !errors.Is(err, errStoreDown) {
			t.Errorf("event %d during the outage: %v", i, err)
		}
	}
	state.down.Store(false)
	if err := errors.Join(deliver()...); err != nil {
		t.Errorf("after the outage: %v", err)
	}
	shutdown(t, bot)
	if n := handled.Load(); n != 4 {
		t.Errorf("%d events handled, want each of the 4 once", n)
	}
	for i, err := range deliver() {
		if !errors.Is(err, chat.ErrShutdown) {
			t.Errorf("event %d after Shutdown: %v", i, err)
		}
	}
	// Three tries for each event of the outage.
	if n := len(errs.all()); n != 4*3+4 {
		t.Errorf("OnError got %d errors, want all 16", n)
	}
}

// One failed call to the store does not lose an event, as not every platform
// sends it again: Discord's Gateway does not, nor does GitHub.
func TestEventsAreRecordedOnTheNextTry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := chattest.New("test")
		state := &outageStore{StateStore: memory.New()}
		bot, _ := newBotWith(t, a, chat.Config{State: state, OnError: (&errorLog{}).add})
		var handled atomic.Int32
		bot.OnMessage(nil, func(context.Context, *chat.Thread, *chat.Message) error { handled.Add(1); return nil })
		bot.OnReaction("", func(context.Context, *chat.ReactionEvent) error { handled.Add(1); return nil })
		state.down.Store(true)
		time.AfterFunc(time.Second, func() { state.down.Store(false) })
		host := a.Host()
		if err := host.ProcessMessage(t.Context(), a, "test:C1:T1", &chat.Message{ID: "1", ThreadID: "test:C1:T1", Text: "hi"}); err != nil {
			t.Errorf("message: %v", err)
		}
		state.down.Store(true)
		time.AfterFunc(time.Second, func() { state.down.Store(false) })
		if err := host.ProcessReaction(t.Context(), chat.ReactionEvent{Adapter: a, ThreadID: "test:C1:T1", DeliveryID: "1"}); err != nil {
			t.Errorf("reaction: %v", err)
		}
		shutdown(t, bot)
		if n := handled.Load(); n != 2 {
			t.Errorf("%d events handled, want each of the 2 once", n)
		}
	})
}

// A store that has written the record and then fails must not lose the event:
// the platform's next delivery would count as a duplicate.
func TestEventIsHandledWhenOnlyTheStoresAnswerIsLost(t *testing.T) {
	a := chattest.New("test")
	state := &deafStore{StateStore: memory.New()}
	bot, _ := newBotWith(t, a, chat.Config{State: state})
	var handled atomic.Int32
	bot.OnMessage(nil, func(context.Context, *chat.Thread, *chat.Message) error { handled.Add(1); return nil })
	bot.OnReaction("", func(context.Context, *chat.ReactionEvent) error { handled.Add(1); return nil })
	host := a.Host()
	for range 2 {
		err := errors.Join(
			host.ProcessMessage(t.Context(), a, "test:C1:T1", &chat.Message{ID: "1", ThreadID: "test:C1:T1", Text: "hi"}),
			host.ProcessReaction(t.Context(), chat.ReactionEvent{Adapter: a, ThreadID: "test:C1:T1", DeliveryID: "1"}),
		)
		if err != nil {
			t.Error(err)
		}
		state.healed.Store(true)
	}
	shutdown(t, bot)
	if n := handled.Load(); n != 2 {
		t.Errorf("%d events handled, want each of the 2 once", n)
	}
}

// A store that hangs must not hold the platform's request for good.
func TestRecordingAnEventHasALimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := chattest.New("test")
		bot, _ := newBotWith(t, a, chat.Config{State: hangingStore{memory.New()}, OnError: (&errorLog{}).add})
		start := time.Now()
		err := a.Host().ProcessMessage(t.Context(), a, "test:C1:T1", &chat.Message{ID: "1", ThreadID: "test:C1:T1", Text: "hi"})
		if took := time.Since(start); !errors.Is(err, context.DeadlineExceeded) || took > 10*time.Second {
			t.Errorf("ProcessMessage = %v after %v, want a timeout within 10s", err, took)
		}
		shutdown(t, bot)
	})
}

func TestMessageKeepsDecisionsOverJSON(t *testing.T) {
	roundTrip := func(t *testing.T, m chat.Message) chat.Message {
		t.Helper()
		data, err := json.Marshal(&m)
		if err != nil {
			t.Fatal(err)
		}
		var back chat.Message
		if err := json.Unmarshal(data, &back); err != nil {
			t.Fatal(err)
		}
		return back
	}
	tests := []struct {
		name             string
		mention, checked bool
		want             bool // MentionChecked afterwards
	}{
		{"undecided", false, false, false},
		{"decided not a mention", false, true, true},
		{"decided a mention", true, true, true},
		{"found in the text", true, false, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := roundTrip(t, chat.Message{ID: "1", IsMention: tt.mention, MentionChecked: tt.checked, UserKey: "u1"})
			if got.IsMention != tt.mention || got.MentionChecked != tt.want || got.UserKey != "u1" {
				t.Errorf("IsMention=%v MentionChecked=%v UserKey=%q", got.IsMention, got.MentionChecked, got.UserKey)
			}
		})
	}
}

func BenchmarkHandleMessage(b *testing.B) {
	a := chattest.New("test")
	bot, err := chat.New(b.Context(), chat.Config{UserName: "bot", Adapters: []chat.Adapter{a}, State: memory.New()})
	if err != nil {
		b.Fatal(err)
	}
	bot.OnMessage(regexp.MustCompile(`^deploy`), func(context.Context, *chat.Thread, *chat.Message) error { return nil })
	text := strings.Repeat("a message that is not for the bot ", 10)
	b.ReportAllocs()
	for b.Loop() {
		if err := a.Host().HandleMessage(b.Context(), a, "test:C1:T1", &chat.Message{ID: "1", ThreadID: "test:C1:T1", Text: text}); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkReply is a mention answered with a post, from the event to the
// adapter.
func BenchmarkReply(b *testing.B) {
	benchmarkReply(b, func(ctx context.Context, t *chat.Thread) error {
		_, err := t.Post(ctx, chat.Markdown("Hello, **Ann**!"))
		return err
	})
}

// BenchmarkStreamedReply is a mention answered with 100 streamed words on a
// platform that edits a message.
func BenchmarkStreamedReply(b *testing.B) {
	benchmarkReply(b, func(ctx context.Context, t *chat.Thread) error {
		_, err := t.Stream(ctx, func(yield func(chat.StreamChunk, error) bool) {
			for range 100 {
				if !yield(chat.TextChunk("word "), nil) {
					return
				}
			}
		}, chat.StreamOptions{})
		return err
	})
}

// BenchmarkReplyParallel is BenchmarkReply on every CPU at once, each in a
// thread of its own.
func BenchmarkReplyParallel(b *testing.B) {
	a := chattest.New("test")
	bot, err := chat.New(b.Context(), chat.Config{UserName: "bot", Adapters: []chat.Adapter{discard{a}}, State: memory.New()})
	if err != nil {
		b.Fatal(err)
	}
	bot.OnMention(func(ctx context.Context, t *chat.Thread, _ *chat.Message) error {
		_, err := t.Post(ctx, chat.Markdown("Hello, **Ann**!"))
		return err
	})
	var threads atomic.Int64
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		id := fmt.Sprintf("test:C1:T%d", threads.Add(1))
		for pb.Next() {
			if err := a.Host().HandleMessage(b.Context(), discard{a}, id, &chat.Message{ID: "1", ThreadID: id, Text: "@bot hi"}); err != nil {
				b.Error(err)
				return
			}
		}
	})
}

// BenchmarkOpenTurns is what it costs to keep 10,000 threads waiting for a
// model at once: one operation starts them all and lets them finish.
func BenchmarkOpenTurns(b *testing.B) {
	const threads = 10_000
	a := chattest.New("test")
	bot, err := chat.New(b.Context(), chat.Config{UserName: "bot", Adapters: []chat.Adapter{discard{a}}, State: memory.New()})
	if err != nil {
		b.Fatal(err)
	}
	var waiting, done sync.WaitGroup
	var answer chan struct{} // closed when the model answers
	bot.OnMention(func(ctx context.Context, t *chat.Thread, _ *chat.Message) error {
		defer done.Done()
		waiting.Done()
		<-answer
		_, err := t.Post(ctx, chat.Text("hi"))
		return err
	})
	var perTurn uint64
	for turn := 0; b.Loop(); turn++ {
		before := inUse()
		answer = make(chan struct{})
		waiting.Add(threads)
		done.Add(threads)
		for i := range threads {
			id := fmt.Sprintf("test:C1:T%d", i)
			m := &chat.Message{ID: fmt.Sprintf("%d.%d", turn, i), ThreadID: id, Text: "@bot hi"}
			if err := a.Host().ProcessMessage(b.Context(), discard{a}, id, m); err != nil {
				b.Fatal(err)
			}
		}
		waiting.Wait()
		perTurn = max(perTurn, inUse()-before)
		close(answer)
		done.Wait()
	}
	b.ReportMetric(float64(perTurn)/threads, "B/open-turn")
}

// inUse returns the memory in use, stacks included.
func inUse() uint64 {
	runtime.GC()
	var s runtime.MemStats
	runtime.ReadMemStats(&s)
	return s.HeapAlloc + s.StackInuse
}

func benchmarkReply(b *testing.B, reply func(context.Context, *chat.Thread) error) {
	a := chattest.New("test")
	bot, err := chat.New(b.Context(), chat.Config{UserName: "bot", Adapters: []chat.Adapter{discard{a}}, State: memory.New()})
	if err != nil {
		b.Fatal(err)
	}
	bot.OnMention(func(ctx context.Context, t *chat.Thread, _ *chat.Message) error { return reply(ctx, t) })
	b.ReportAllocs()
	for b.Loop() {
		if err := a.Host().HandleMessage(b.Context(), discard{a}, "test:C1:T1", &chat.Message{ID: "1", ThreadID: "test:C1:T1", Text: "@bot hi"}); err != nil {
			b.Fatal(err)
		}
	}
}

// discard is an adapter that keeps no record of what it posts.
type discard struct{ *chattest.Adapter }

func (discard) PostMessage(_ context.Context, threadID string, _ chat.PostableMessage) (*chat.SentMessage, error) {
	return &chat.SentMessage{ID: "1", ThreadID: threadID}, nil
}

func (discard) EditMessage(_ context.Context, threadID, messageID string, _ chat.PostableMessage) (*chat.SentMessage, error) {
	return &chat.SentMessage{ID: messageID, ThreadID: threadID}, nil
}

// errorLog collects the errors given to Config.OnError.
type errorLog struct {
	mu   sync.Mutex
	errs []error
}

func (l *errorLog) add(_ context.Context, err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.errs = append(l.errs, err)
}

func (l *errorLog) all() []error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.errs)
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

var errClose = errors.New("close failed")

// closingAdapter is an adapter that holds a connection.
type closingAdapter struct {
	*chattest.Adapter
	closed atomic.Int32
}

func (a *closingAdapter) Close(context.Context) error {
	a.closed.Add(1)
	return errClose
}

type failingAdapter struct{ *chattest.Adapter }

func (failingAdapter) Initialize(context.Context, chat.Host) error { return errors.New("no token") }

// panickyState is a state store that panics while armed, where a goroutine
// other than the handler's calls it.
type panickyState struct {
	chat.StateStore
	armed atomic.Bool
}

func (s *panickyState) ExtendLock(context.Context, *chat.Lock, time.Duration) (bool, error) {
	panic("ExtendLock")
}

func (s *panickyState) Get(ctx context.Context, key string) (json.RawMessage, error) {
	if s.armed.Load() && strings.HasPrefix(key, "abort-turn:") {
		panic("Get")
	}
	return s.StateStore.Get(ctx, key)
}

var errStoreDown = errors.New("store down")

// deafStore is a store that writes a record and then loses the connection,
// until it is healed.
type deafStore struct {
	chat.StateStore
	healed atomic.Bool
}

func (s *deafStore) SetIfNotExists(ctx context.Context, key string, value json.RawMessage, ttl time.Duration) (bool, error) {
	first, err := s.StateStore.SetIfNotExists(ctx, key, value, ttl)
	if err == nil && !s.healed.Load() {
		return false, errStoreDown
	}
	return first, err
}

// hangingStore is a store that never answers a write.
type hangingStore struct{ chat.StateStore }

func (hangingStore) SetIfNotExists(ctx context.Context, _ string, _ json.RawMessage, _ time.Duration) (bool, error) {
	<-ctx.Done()
	return false, ctx.Err()
}

// outageStore is a store that can go down for writes.
type outageStore struct {
	chat.StateStore
	down atomic.Bool
}

func (s *outageStore) SetIfNotExists(ctx context.Context, key string, value json.RawMessage, ttl time.Duration) (bool, error) {
	if s.down.Load() {
		return false, errStoreDown
	}
	return s.StateStore.SetIfNotExists(ctx, key, value, ttl)
}
