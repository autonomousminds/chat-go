package chat_test

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"regexp"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/chattest"
	"github.com/autonomousminds/chat-go/state/memory"
)

func TestRouting(t *testing.T) {
	tests := []struct {
		name      string
		thread    string
		text      string
		subscribe bool
		want      string
	}{
		{"mention by name", "test:C1:T1", "hey @bot can you help", false, "mention"},
		{"mention by user ID", "test:C1:T1", "<@UBOT> help", false, "mention"},
		{"email address is not a mention", "test:C1:T1", "mail me at x@bot.com", false, "pattern"},
		{"longer handle is not a mention", "test:C1:T1", "ask @bottle", false, "pattern"},
		{"direct message", "test:D1:T1", "hello", false, "direct"},
		{"subscribed thread", "test:C1:T1", "follow-up", true, "subscribed"},
		{"plain message", "test:C1:T1", "deploy now", false, "pattern"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			a := chattest.New("test")
			bot, state := newBot(t, a, chat.Concurrency{})
			if tt.subscribe {
				if err := state.Subscribe(ctx, tt.thread); err != nil {
					t.Fatal(err)
				}
			}
			var mu sync.Mutex
			var got []string
			record := func(kind string) chat.MessageHandler {
				return func(ctx context.Context, th *chat.Thread, m *chat.Message) error {
					mu.Lock()
					defer mu.Unlock()
					got = append(got, kind)
					return nil
				}
			}
			bot.OnMention(record("mention"))
			bot.OnDirectMessage(record("direct"))
			bot.OnSubscribedMessage(record("subscribed"))
			bot.OnMessage(regexp.MustCompile(`.`), record("pattern"))
			a.Receive(ctx, tt.thread, tt.text)
			shutdown(t, bot)
			if len(got) != 1 || got[0] != tt.want {
				t.Errorf("handlers run: %v, want [%s]", got, tt.want)
			}
		})
	}
}

func TestFilterNarrowsAPattern(t *testing.T) {
	ctx := context.Background()
	a := chattest.New("test")
	bot, _ := newBot(t, a, chat.Concurrency{})
	var mu sync.Mutex
	var got []string
	bot.OnMessage(regexp.MustCompile(`^deploy`), func(_ context.Context, _ *chat.Thread, m *chat.Message) error {
		mu.Lock()
		defer mu.Unlock()
		got = append(got, m.Text)
		return nil
	}, chat.WithFilter(func(context.Context, *chat.Thread, *chat.Message) (bool, error) { return true, nil }))
	a.Receive(ctx, "test:C1:T1", "hello")
	a.Receive(ctx, "test:C1:T2", "deploy now")
	shutdown(t, bot)
	if !slices.Equal(got, []string{"deploy now"}) {
		t.Errorf("handled %q, want only the message that matches the pattern", got)
	}
}

func TestDuplicateDeliveriesAreDropped(t *testing.T) {
	ctx := context.Background()
	a := chattest.New("test")
	bot, _ := newBot(t, a, chat.Concurrency{})
	var mu sync.Mutex
	n := 0
	bot.OnMention(func(context.Context, *chat.Thread, *chat.Message) error {
		mu.Lock()
		defer mu.Unlock()
		n++
		return nil
	})
	m := a.Receive(ctx, "test:C1:T1", "@bot hi")
	a.Redeliver(ctx, m)
	a.Redeliver(ctx, m)
	shutdown(t, bot)
	if n != 1 {
		t.Errorf("handler ran %d times, want 1", n)
	}
}

// Two messages sent in the same instant have the same ID on some platforms.
func TestSameMessageIDInAnotherChannelIsNoDuplicate(t *testing.T) {
	a := chattest.New("test")
	bot, _ := newBot(t, a, chat.Concurrency{})
	turns := recordTurns(bot)
	for _, threadID := range []string{"test:C1:T1", "test:C2:T2", "test:C2:T3"} {
		a.Host().ProcessMessage(t.Context(), a, threadID, &chat.Message{ID: "1", ThreadID: threadID, Text: "hi"})
		waitFor(t, func() bool { return len(turns.sorted()) > 0 && (threadID != "test:C2:T2" || len(turns.sorted()) == 2) })
	}
	shutdown(t, bot)
	if got := turns.sorted(); !slices.Equal(got, []string{"T1: hi", "T2: hi"}) {
		t.Errorf("turns = %q, want one in each channel", got)
	}
}

func TestHandleMessageRunsInTheRequest(t *testing.T) {
	a := chattest.New("test")
	bot, _ := newBot(t, a, chat.Concurrency{})
	type key struct{}
	failure := errors.New("handler failed")
	var values []any
	bot.OnMention(func(ctx context.Context, _ *chat.Thread, _ *chat.Message) error {
		values = append(values, ctx.Value(key{}))
		return failure
	})
	ctx := context.WithValue(t.Context(), key{}, "request")
	m := &chat.Message{ID: "m1", ThreadID: "test:C1:T1", Text: "@bot hi", Author: chat.Author{UserID: "U1"}}
	for range 2 {
		// The same message twice: HandleMessage does not deduplicate.
		dup := *m
		if err := a.Host().HandleMessage(ctx, a, m.ThreadID, &dup); !errors.Is(err, failure) {
			t.Errorf("HandleMessage = %v", err)
		}
	}
	if len(values) != 2 || values[0] != "request" {
		t.Errorf("handler saw %v", values)
	}
	bot.OnAction("ok", func(ctx context.Context, e *chat.ActionEvent) error {
		if e.Thread == nil || ctx.Value(key{}) != "request" {
			t.Errorf("action %+v", e)
		}
		return failure
	})
	if err := a.Host().HandleAction(ctx, chat.ActionEvent{Adapter: a, ThreadID: "test:C1:T1", ActionID: "ok"}); !errors.Is(err, failure) {
		t.Errorf("HandleAction = %v", err)
	}
	shutdown(t, bot)
}

func TestSubscribeRoutesLaterMessages(t *testing.T) {
	ctx := context.Background()
	a := chattest.New("test")
	bot, _ := newBot(t, a, chat.Concurrency{})
	bot.OnMention(func(ctx context.Context, th *chat.Thread, m *chat.Message) error {
		if err := th.Subscribe(ctx); err != nil {
			return err
		}
		_, err := th.Post(ctx, chat.Text("listening"))
		return err
	})
	bot.OnSubscribedMessage(func(ctx context.Context, th *chat.Thread, m *chat.Message) error {
		_, err := th.Post(ctx, chat.Markdown("you said: "+m.Text))
		return err
	})
	a.Receive(ctx, "test:C1:T1", "@bot start")
	waitFor(t, func() bool { return len(a.Posts()) == 1 })
	a.Receive(ctx, "test:C1:T1", "more")
	shutdown(t, bot)
	posts := a.Posts()
	if len(posts) != 2 || posts[0].Message.Body != chat.TextBody("listening") || posts[1].Message.Body != chat.MarkdownBody("you said: more") {
		t.Errorf("posts = %+v", posts)
	}
}

func TestDropStrategyRejectsMessagesWhileBusy(t *testing.T) {
	ctx := context.Background()
	a := chattest.New("test")
	var errs []error
	var mu sync.Mutex
	bot, _ := newBotWith(t, a, chat.Config{OnError: func(_ context.Context, err error) {
		mu.Lock()
		defer mu.Unlock()
		errs = append(errs, err)
	}})
	release := make(chan struct{})
	started := make(chan struct{}, 1)
	bot.OnMessage(nil, func(context.Context, *chat.Thread, *chat.Message) error {
		started <- struct{}{}
		<-release
		return nil
	})
	a.Receive(ctx, "test:C1:T1", "first")
	<-started
	a.Receive(ctx, "test:C1:T1", "second")
	waitFor(t, func() bool { mu.Lock(); defer mu.Unlock(); return len(errs) == 1 })
	close(release)
	shutdown(t, bot)
	if !errors.Is(errs[0], chat.ErrLocked) {
		t.Errorf("error = %v, want ErrLocked", errs[0])
	}
}

func TestQueueStrategyHandlesLatestWithSkipped(t *testing.T) {
	ctx := context.Background()
	a := chattest.New("test")
	bot, _ := newBot(t, a, chat.Concurrency{Strategy: chat.Queue})
	release := make(chan struct{})
	started := make(chan struct{}, 1)
	var mu sync.Mutex
	var turns [][]string
	bot.OnMessage(nil, func(_ context.Context, th *chat.Thread, m *chat.Message) error {
		var texts []string
		for _, s := range th.Skipped() {
			texts = append(texts, s.Text)
		}
		mu.Lock()
		turns = append(turns, append(texts, m.Text))
		first := len(turns) == 1
		mu.Unlock()
		if first {
			started <- struct{}{}
			<-release
		}
		return nil
	})
	a.Receive(ctx, "test:C1:T1", "one")
	<-started
	for i, text := range []string{"two", "three", "four"} {
		a.Receive(ctx, "test:C1:T1", text)
		// Wait for each enqueue so the queue order is the send order.
		waitFor(t, func() bool { d, _ := a.Host().State().QueueDepth(ctx, "test:C1:T1"); return d == i+1 })
	}
	close(release)
	shutdown(t, bot)
	want := [][]string{{"one"}, {"two", "three", "four"}}
	if !slices.EqualFunc(turns, want, slices.Equal) {
		t.Errorf("turns = %v, want %v", turns, want)
	}
}

func TestQueuedMessageIsHandledWhenTheHolderLetsGoBeforeTheEnqueue(t *testing.T) {
	ctx := context.Background()
	a := chattest.New("test")
	// The first lock attempt fails as if a holder had the lock, and the
	// holder lets go before the message reaches the queue.
	state := &missFirstLock{StateStore: memory.New()}
	bot, _ := newBotWith(t, a, chat.Config{State: state, Concurrency: chat.Concurrency{Strategy: chat.Queue}})
	var mu sync.Mutex
	var handled []string
	bot.OnMessage(nil, func(_ context.Context, _ *chat.Thread, m *chat.Message) error {
		mu.Lock()
		defer mu.Unlock()
		handled = append(handled, m.Text)
		return nil
	})
	a.Receive(ctx, "test:C1:T1", "reply")
	shutdown(t, bot)
	if !slices.Equal(handled, []string{"reply"}) {
		t.Errorf("handled %q, want the queued reply", handled)
	}
}

func TestDebounceStrategyWaitsForQuiet(t *testing.T) {
	ctx := context.Background()
	a := chattest.New("test")
	bot, _ := newBot(t, a, chat.Concurrency{Strategy: chat.Debounce, Debounce: 50 * time.Millisecond})
	var mu sync.Mutex
	var handled []string
	bot.OnMessage(nil, func(_ context.Context, th *chat.Thread, m *chat.Message) error {
		mu.Lock()
		defer mu.Unlock()
		handled = append(handled, m.Text)
		if len(th.Skipped()) != 2 {
			t.Errorf("skipped %d messages, want 2", len(th.Skipped()))
		}
		return nil
	})
	for _, text := range []string{"a", "b", "c"} {
		a.Receive(ctx, "test:C1:T1", text)
		time.Sleep(10 * time.Millisecond)
	}
	shutdown(t, bot)
	if !slices.Equal(handled, []string{"c"}) {
		t.Errorf("handled %v, want [c]", handled)
	}
}

func TestStreamFallbackPostsAndEdits(t *testing.T) {
	ctx := context.Background()
	a := chattest.New("test")
	bot, _ := newBotWith(t, a, chat.Config{StreamingUpdateInterval: 5 * time.Millisecond})
	th, err := bot.Thread("test:C1:T1")
	if err != nil {
		t.Fatal(err)
	}
	words := func(yield func(string, error) bool) {
		for _, w := range []string{"Hello ", "**wor", "ld**"} {
			if !yield(w, nil) {
				return
			}
			time.Sleep(15 * time.Millisecond)
		}
	}
	sent, err := th.Stream(ctx, chat.TextChunks(iter.Seq2[string, error](words)), chat.StreamOptions{})
	if err != nil {
		t.Fatal(err)
	}
	posts, edits := a.Posts(), a.Edits()
	if len(posts) != 1 || posts[0].Message.Body != chat.TextBody("...") {
		t.Fatalf("posts = %+v, want one placeholder", posts)
	}
	if len(edits) == 0 || edits[len(edits)-1].Message.Body != chat.MarkdownBody("Hello **world**") {
		t.Fatalf("edits = %+v, want the final text last", edits)
	}
	if sent.Text != "Hello world" {
		t.Errorf("sent.Text = %q", sent.Text)
	}
}

func TestStreamErrorKeepsPartialText(t *testing.T) {
	ctx := context.Background()
	a := chattest.New("test")
	bot, _ := newBot(t, a, chat.Concurrency{})
	th, _ := bot.Thread("test:C1:T1")
	boom := errors.New("model failed")
	chunks := func(yield func(chat.StreamChunk, error) bool) {
		if yield(chat.TextChunk("partial"), nil) {
			yield(chat.StreamChunk{}, boom)
		}
	}
	_, err := th.Stream(ctx, chunks, chat.StreamOptions{})
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want %v", err, boom)
	}
	edits := a.Edits()
	if len(edits) == 0 || edits[len(edits)-1].Message.Body != chat.MarkdownBody("partial") {
		t.Errorf("edits = %+v, want the partial text kept", edits)
	}
}

func TestThreadState(t *testing.T) {
	ctx := context.Background()
	bot, _ := newBot(t, chattest.New("test"), chat.Concurrency{})
	th, _ := bot.Thread("test:C1:T1")
	type state struct {
		Step  int    `json:"step"`
		Topic string `json:"topic"`
	}
	var s state
	if found, err := th.State(ctx, &s); err != nil || found {
		t.Fatalf("State of a new thread: found=%v err=%v", found, err)
	}
	if err := th.SetState(ctx, state{Step: 1, Topic: "billing"}); err != nil {
		t.Fatal(err)
	}
	if err := th.MergeState(ctx, map[string]any{"step": 2}); err != nil {
		t.Fatal(err)
	}
	if _, err := th.State(ctx, &s); err != nil {
		t.Fatal(err)
	}
	if s != (state{Step: 2, Topic: "billing"}) {
		t.Errorf("state = %+v", s)
	}
}

func TestAbortTurnCancelsTheHandler(t *testing.T) {
	ctx := context.Background()
	a := chattest.New("test")
	errs := &errorLog{}
	bot, _ := newBotWith(t, a, chat.Config{OnError: errs.add})
	cause := make(chan error, 1)
	started := make(chan struct{})
	bot.OnMessage(nil, func(ctx context.Context, _ *chat.Thread, _ *chat.Message) error {
		close(started)
		<-ctx.Done()
		cause <- context.Cause(ctx)
		return fmt.Errorf("asking the model: %w", ctx.Err())
	})
	a.Receive(ctx, "test:C1:T1", "work")
	<-started
	if err := bot.AbortTurn(ctx, "test:C1:T1"); err != nil {
		t.Fatal(err)
	}
	if err := <-cause; !errors.Is(err, chat.ErrTurnAborted) {
		t.Errorf("cause = %v, want ErrTurnAborted", err)
	}
	shutdown(t, bot)
	if got := errs.all(); len(got) != 1 || !errors.Is(got[0], chat.ErrTurnAborted) || !errors.Is(got[0], context.Canceled) {
		t.Errorf("OnError got %v, want the handler's error marked as an aborted turn", got)
	}
}

func TestThreadJSONRoundTrip(t *testing.T) {
	ctx := context.Background()
	a := chattest.New("test")
	bot, _ := newBot(t, a, chat.Concurrency{})
	got := make(chan []byte, 1)
	bot.OnMention(func(_ context.Context, th *chat.Thread, _ *chat.Message) error {
		data, err := th.MarshalJSON()
		got <- data
		return err
	})
	a.Receive(ctx, "test:D1:T1", "@bot hi")
	data := <-got
	shutdown(t, bot)
	th, err := bot.ThreadFromJSON(data)
	if err != nil {
		t.Fatal(err)
	}
	if th.ID() != "test:D1:T1" || th.ChannelID() != "test:D1" || !th.IsDM() {
		t.Errorf("restored thread: id=%s channel=%s dm=%v", th.ID(), th.ChannelID(), th.IsDM())
	}
}

func newBot(t *testing.T, a chat.Adapter, cc chat.Concurrency) (*chat.Chat, chat.StateStore) {
	return newBotWith(t, a, chat.Config{Concurrency: cc})
}

func newBotWith(t *testing.T, a chat.Adapter, cfg chat.Config) (*chat.Chat, chat.StateStore) {
	t.Helper()
	cfg.UserName = "bot"
	cfg.Adapters = []chat.Adapter{a}
	if cfg.State == nil {
		cfg.State = memory.New()
	}
	if cfg.OnError == nil {
		cfg.OnError = func(_ context.Context, err error) { t.Errorf("handler error: %v", err) }
	}
	bot, err := chat.New(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	return bot, cfg.State
}

func shutdown(t *testing.T, bot *chat.Chat) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := bot.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
}

// missFirstLock is a state store whose first AcquireLock reports the lock
// as taken.
type missFirstLock struct {
	chat.StateStore
	missed atomic.Bool
}

func (s *missFirstLock) AcquireLock(ctx context.Context, id string, ttl time.Duration) (*chat.Lock, error) {
	if s.missed.CompareAndSwap(false, true) {
		return nil, nil
	}
	return s.StateStore.AcquireLock(ctx, id, ttl)
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met within 5s")
		}
		time.Sleep(2 * time.Millisecond)
	}
}
