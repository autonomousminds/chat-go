package chat_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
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

var queueing = []chat.Strategy{chat.Queue, chat.Debounce, chat.Burst}

// The holder of the lock has found the queue empty, but has not let go yet,
// when a message is queued.
func TestMessageQueuedWhileTheLockIsReleasedIsHandled(t *testing.T) {
	for _, strategy := range queueing {
		t.Run(string(strategy), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a := chattest.New("test")
				state := &slowRelease{StateStore: memory.New()}
				bot, _ := newBotWith(t, a, chat.Config{State: state, Concurrency: chat.Concurrency{Strategy: strategy, Debounce: time.Second}})
				state.before = sync.OnceFunc(func() {
					a.Receive(t.Context(), "test:C1:T1", "two")
					time.Sleep(time.Second)
				})
				turns := recordTurns(bot)
				a.Receive(t.Context(), "test:C1:T1", "one")
				time.Sleep(time.Minute)
				shutdown(t, bot)
				if got := turns.sorted(); !slices.Equal(got, []string{"T1: one", "T1: two"}) {
					t.Errorf("turns = %q, want one for each message", got)
				}
			})
		})
	}
}

// A message that was taken from the queue is nowhere else, so it is handled
// even when the store fails right after.
func TestDequeuedMessagesSurviveAStoreFailure(t *testing.T) {
	for _, strategy := range queueing {
		for _, op := range []string{"Dequeue", "QueueDepth"} {
			t.Run(fmt.Sprint(strategy, " ", op), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					a := chattest.New("test")
					errs := &errorLog{}
					state := &failAfterDequeue{StateStore: memory.New(), op: op}
					bot, _ := newBotWith(t, a, chat.Config{State: state, OnError: errs.add, Concurrency: chat.Concurrency{Strategy: strategy, Debounce: time.Second}})
					turns := recordTurns(bot)
					a.Receive(t.Context(), "test:C1:T1", "one")
					synctest.Wait()
					a.Receive(t.Context(), "test:C1:T1", "two")
					time.Sleep(time.Minute)
					shutdown(t, bot)
					if got := strings.Join(turns.sorted(), " "); !strings.Contains(got, "one") || !strings.Contains(got, "two") {
						t.Errorf("turns = %q, want both messages", got)
					}
					if !errors.Is(errors.Join(errs.all()...), errStore) {
						t.Error("nobody heard of the failure")
					}
				})
			})
		}
	}
}

// Under LockChannel the threads of a channel share a queue. Each gets its
// own answer.
func TestChannelQueueAnswersEveryThread(t *testing.T) {
	for _, strategy := range queueing {
		t.Run(string(strategy), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a := chattest.New("test")
				a.TraitsValue.LockScope = chat.LockChannel
				bot, _ := newBot(t, a, chat.Concurrency{Strategy: strategy, Debounce: time.Second})
				turns := recordTurns(bot)
				for _, m := range []string{"T0 first", "T1 a", "T2 b", "T1 c", "T3 d"} {
					thread, text, _ := strings.Cut(m, " ")
					a.Receive(t.Context(), "test:C1:"+thread, text)
					synctest.Wait()
				}
				time.Sleep(time.Minute)
				shutdown(t, bot)
				if got, want := turns.sorted(), []string{"T0: first", "T1: a c", "T2: b", "T3: d"}; !slices.Equal(got, want) {
					t.Errorf("turns = %q, want %q", got, want)
				}
			})
		})
	}
}

// While the turn of one thread outlives the channel's lock, somebody else
// takes it. The batch's other threads must wait for the lock again.
func TestChannelQueueWaitsForALapsedLock(t *testing.T) {
	for _, down := range []bool{false, true} {
		t.Run(fmt.Sprint("store down ", down), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a := chattest.New("test")
				a.TraitsValue.LockScope = chat.LockChannel
				state := &failRelock{StateStore: memory.New()}
				errs := &errorLog{}
				bot, _ := newBotWith(t, a, chat.Config{State: state, OnError: errs.add, Concurrency: chat.Concurrency{
					Strategy: chat.Queue, MaxQueueSize: 2, MaxLockLifetime: time.Minute,
				}})
				var turns callLog
				var running atomic.Int32
				bot.OnMessage(nil, func(ctx context.Context, th *chat.Thread, m *chat.Message) error {
					if running.Add(1) > 1 && !down && m.Text != "d" {
						t.Errorf("%q is handled while another handler has the lock", m.Text)
					}
					defer running.Add(-1)
					turns.add(m.Text + fmt.Sprint(len(th.Skipped())))
					switch m.Text {
					case "a":
						a.Receive(ctx, "test:C1:TB", "b")
						time.Sleep(time.Second)
						a.Receive(ctx, "test:C1:TC", "c1")
						time.Sleep(time.Second)
					case "b":
						time.Sleep(3 * time.Minute) // the lock lapses
						a.Receive(ctx, "test:C1:TD", "d")
						time.Sleep(time.Second)
						a.Receive(ctx, "test:C1:TC", "c2")
						time.Sleep(time.Second)
						a.Receive(ctx, "test:C1:TE", "e")
						time.Sleep(time.Second)
						state.down.Store(down)
					case "d":
						time.Sleep(30 * time.Second)
					}
					return nil
				})
				a.Receive(t.Context(), "test:C1:TA", "a")
				time.Sleep(10 * time.Minute)
				shutdown(t, bot)
				want := []string{"a0", "b0", "c10", "c20", "d0", "e0"}
				if got := turns.sorted(); !slices.Equal(got, want) {
					t.Errorf("turns = %q, want %q", got, want)
				}
				if failed := errors.Is(errors.Join(errs.all()...), errStore); failed != down {
					t.Errorf("errors = %v", errs.all())
				}
			})
		})
	}
}

// A message that is queued while Burst's handler runs gets no wait, so it
// expires as in Queue. One that is queued during the wait does not.
func TestBurstExpiresFollowUps(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := chattest.New("test")
		bot, _ := newBot(t, a, chat.Concurrency{Strategy: chat.Burst, Debounce: 5 * time.Second, QueueEntryTTL: 2 * time.Second})
		var turns callLog
		bot.OnMessage(nil, func(_ context.Context, th *chat.Thread, m *chat.Message) error {
			turns.add(m.Text + fmt.Sprint(len(th.Skipped())))
			time.Sleep(5 * time.Second)
			return nil
		})
		for _, m := range []string{"one", "two", "stale", "fresh"} {
			a.Receive(t.Context(), "test:C1:T1", m)
			synctest.Wait()
			switch m {
			case "one":
				time.Sleep(time.Second)
			case "two":
				time.Sleep(5 * time.Second)
			case "stale":
				time.Sleep(3 * time.Second)
			}
		}
		time.Sleep(time.Minute)
		shutdown(t, bot)
		if got := turns.sorted(); !slices.Equal(got, []string{"fresh0", "two1"}) {
			t.Errorf("turns = %q, want the stale message dropped", got)
		}
	})
}

// Nobody else takes the lapsed lock, and the wait is longer than the time to
// live of a queued message.
func TestLapsedLockIsTakenAgain(t *testing.T) {
	for _, strategy := range queueing {
		synctest.Test(t, func(t *testing.T) {
			a := chattest.New("test")
			a.TraitsValue.LockScope = chat.LockChannel
			bot, _ := newBot(t, a, chat.Concurrency{
				Strategy: strategy, Debounce: 5 * time.Second, QueueEntryTTL: 2 * time.Second, MaxLockLifetime: time.Minute,
			})
			var turns callLog
			bot.OnMessage(nil, func(_ context.Context, _ *chat.Thread, m *chat.Message) error {
				turns.add(m.Text)
				if m.Text == "b" {
					time.Sleep(3 * time.Minute)
				}
				time.Sleep(time.Second)
				return nil
			})
			for _, m := range []string{"a", "b", "c"} {
				a.Receive(t.Context(), "test:C1:T"+m, m)
				synctest.Wait()
			}
			time.Sleep(10 * time.Minute)
			shutdown(t, bot)
			if got := turns.sorted(); !slices.Equal(got, []string{"a", "b", "c"}) {
				t.Errorf("%s: turns = %q, want one for each thread", strategy, got)
			}
		})
	}
}

// Shutdown gives up while a message that was taken from the queue waits for
// its turn. Another process can still handle it.
func TestShutdownPutsDequeuedMessagesBack(t *testing.T) {
	for _, name := range []string{"batch cut short", "lock held", "lock just taken", "store that only appends"} {
		t.Run(name, func(t *testing.T) {
			tt, want := name, []string{"c", "c2"}
			appends := name == "store that only appends"
			if appends {
				tt, want = "batch cut short", []string{"c2", "c"}
			}
			synctest.Test(t, func(t *testing.T) {
				a := chattest.New("test")
				a.TraitsValue.LockScope = chat.LockChannel
				store := memory.New()
				state := &slowAcquire{StateStore: store}
				var configured chat.StateStore = state
				if !appends {
					configured = struct {
						*slowAcquire
						chat.QueueRestorer
					}{state, store}
				}
				bot, _ := newBotWith(t, a, chat.Config{State: configured, OnError: (&errorLog{}).add, Concurrency: chat.Concurrency{
					Strategy: chat.Queue, MaxLockLifetime: time.Minute,
				}})
				var turns callLog
				var other *chat.Lock
				bot.OnMessage(nil, func(ctx context.Context, _ *chat.Thread, m *chat.Message) error {
					turns.add(m.Text)
					if m.Text == "a" {
						time.Sleep(time.Second)
						return nil
					}
					time.Sleep(time.Second)
					a.Receive(ctx, "test:C1:Tc", "c2")
					if tt == "batch cut short" {
						<-ctx.Done()
						return ctx.Err()
					}
					time.Sleep(3 * time.Minute)
					if tt == "lock just taken" {
						state.slow.Store(true)
						return nil
					}
					var err error
					other, err = state.AcquireLock(ctx, "test:C1", time.Hour)
					return err
				})
				for _, m := range []string{"a", "b", "c"} {
					a.Receive(t.Context(), "test:C1:T"+m, m)
					synctest.Wait()
				}
				time.Sleep(3*time.Minute + 10*time.Second)
				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				defer cancel()
				if err := bot.Shutdown(ctx); err == nil {
					t.Error("Shutdown did not give up")
				}
				time.Sleep(15 * time.Second) // too short for the lock to lapse
				var queued []string
				for {
					e, err := state.Dequeue(t.Context(), "test:C1")
					if err != nil {
						t.Fatal(err)
					}
					if e == nil {
						break
					}
					queued = append(queued, e.Message.Text)
				}
				if !slices.Equal(queued, want) {
					t.Errorf("the queue has %q, want %q", queued, want)
				}
				if got := turns.sorted(); !slices.Equal(got, []string{"a", "b"}) {
					t.Errorf("turns = %q", got)
				}
				state.slow.Store(false)
				if lock, err := state.AcquireLock(t.Context(), "test:C1", time.Minute); err != nil || (lock == nil) != (other != nil) {
					t.Errorf("AcquireLock = %v, %v after Shutdown; the bot should have let go", lock, err)
				}
			})
		})
	}
}

// Messages that Shutdown put back are handled first when the next one comes
// in, also when they fill the queue.
func TestLeftMessagesAreHandledFirst(t *testing.T) {
	tests := []struct {
		strategy chat.Strategy
		want     []string // as recordTurns logs them
	}{
		// b was waiting for its own turn, so d does not take it over.
		{chat.Queue, []string{"T1: b", "T2: c", "T1: d"}},
		{chat.Burst, []string{"T2: c", "T1: b d"}},
		{chat.Debounce, []string{"T2: c", "T1: b d"}},
	}
	for _, tt := range tests {
		t.Run(string(tt.strategy), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a := chattest.New("test")
				a.TraitsValue.LockScope = chat.LockChannel
				bot, state := newBotWith(t, a, chat.Config{Concurrency: chat.Concurrency{
					Strategy: tt.strategy, MaxQueueSize: 2, Debounce: time.Second,
				}})
				turns := recordTurns(bot)
				queue(t, state, "test:C1", "test:C1:T1", "b")
				queue(t, state, "test:C1", "test:C1:T2", "c")
				time.Sleep(time.Second)
				a.Receive(t.Context(), "test:C1:T1", "d")
				time.Sleep(5 * time.Second)
				if got := turns.all(); !slices.Equal(got, tt.want) {
					t.Errorf("turns = %q, want %q", got, tt.want)
				}
			})
		})
	}
}

// A follow-up that comes in while the first message's worker looks for
// messages left behind is newer than the first message.
func TestFollowUpDuringTheFirstDequeue(t *testing.T) {
	for strategy, want := range map[chat.Strategy][]string{
		chat.Queue:    {"T1: Tuesday", "T1: Wednesday"},
		chat.Burst:    {"T1: Tuesday Wednesday"},
		chat.Debounce: {"T1: Tuesday Wednesday"},
	} {
		t.Run(string(strategy), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a := chattest.New("test")
				state := &slowDequeue{StateStore: memory.New()}
				bot, _ := newBotWith(t, a, chat.Config{State: state, Concurrency: chat.Concurrency{
					Strategy: strategy, Debounce: 5 * time.Second,
				}})
				turns := recordTurns(bot)
				go a.Receive(t.Context(), "test:C1:T1", "Tuesday")
				time.Sleep(time.Second / 2)
				a.Receive(t.Context(), "test:C1:T1", "Wednesday")
				time.Sleep(time.Minute)
				if got := turns.all(); !slices.Equal(got, want) {
					t.Errorf("turns = %q, want %q", got, want)
				}
			})
		})
	}
}

// Such a follow-up expires like one that is still in the queue.
func TestFollowUpDuringTheFirstDequeueExpires(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := chattest.New("test")
		bot, _ := newBotWith(t, a, chat.Config{State: &slowDequeue{StateStore: memory.New()}, Concurrency: chat.Concurrency{
			Strategy: chat.Queue, QueueEntryTTL: 2 * time.Second,
		}})
		var turns callLog
		bot.OnMessage(nil, func(_ context.Context, _ *chat.Thread, m *chat.Message) error {
			time.Sleep(5 * time.Second)
			return turns.add(m.Text)
		})
		go a.Receive(t.Context(), "test:C1:T1", "Tuesday")
		time.Sleep(time.Second / 2)
		a.Receive(t.Context(), "test:C1:T1", "Wednesday")
		time.Sleep(time.Minute)
		if got := turns.all(); !slices.Equal(got, []string{"Tuesday"}) {
			t.Errorf("turns = %q, want only the first message's", got)
		}
	})
}

// slowDequeue is a state store whose queue takes a second to answer.
type slowDequeue struct{ chat.StateStore }

func (s *slowDequeue) Dequeue(ctx context.Context, id string) (*chat.QueueEntry, error) {
	time.Sleep(time.Second)
	return s.StateStore.Dequeue(ctx, id)
}

// queue puts a message in the queue for lockKey.
func queue(t *testing.T, state chat.StateStore, lockKey, threadID, text string) {
	t.Helper()
	now := time.Now()
	m := &chat.Message{ID: text, ThreadID: threadID, Text: text}
	if _, err := state.Enqueue(t.Context(), lockKey, chat.QueueEntry{Message: m, EnqueuedAt: now, ExpiresAt: now.Add(time.Minute)}, 100); err != nil {
		t.Fatal(err)
	}
}

// Two bots on machines whose clocks differ handle the messages of one thread.
// What the other's clock says must not change the order.
func TestClocksThatDifferKeepTheOrder(t *testing.T) {
	want := map[chat.Strategy][]string{
		chat.Queue:    {"T1: left", "T1: one", "T1: two"},
		chat.Debounce: {"T1: left one two"},
		chat.Burst:    {"T1: left one two"},
	}
	for _, strategy := range queueing {
		for _, ahead := range []time.Duration{-3 * time.Second, 0, 3 * time.Second} {
			t.Run(fmt.Sprintf("%s, %v ahead", strategy, ahead), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					store := memory.New()
					other := &otherClock{StateStore: store, ahead: ahead}
					queue(t, other, "test:C1:T1", "test:C1:T1", "left")
					time.Sleep(time.Second)
					state := &slowLock{StateStore: store}
					state.after = sync.OnceFunc(func() {
						time.Sleep(time.Millisecond)
						queue(t, other, "test:C1:T1", "test:C1:T1", "two")
					})
					a := chattest.New("test")
					bot, _ := newBotWith(t, a, chat.Config{State: state, Concurrency: chat.Concurrency{Strategy: strategy, Debounce: time.Second}})
					turns := recordTurns(bot)
					a.Receive(t.Context(), "test:C1:T1", "one")
					time.Sleep(time.Minute)
					shutdown(t, bot)
					if got := turns.all(); !slices.Equal(got, want[strategy]) {
						t.Errorf("turns = %q, want %q", got, want[strategy])
					}
				})
			})
		}
	}
}

// The order of messages is not worth losing one over.
func TestMessageIsHandledWhenTheQueueCannotBeCounted(t *testing.T) {
	for _, strategy := range queueing {
		t.Run(string(strategy), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a := chattest.New("test")
				errs := &errorLog{}
				bot, _ := newBotWith(t, a, chat.Config{State: &failFirstDepth{StateStore: memory.New()}, OnError: errs.add, Concurrency: chat.Concurrency{Strategy: strategy}})
				turns := recordTurns(bot)
				a.Receive(t.Context(), "test:C1:T1", "one")
				shutdown(t, bot)
				if got := turns.all(); !slices.Equal(got, []string{"T1: one"}) {
					t.Errorf("turns = %q", got)
				}
				if err := errors.Join(errs.all()...); !errors.Is(err, errStore) {
					t.Errorf("reported %v, want the store's failure", err)
				}
			})
		})
	}
}

// failFirstDepth is a state store that fails to count the queue once.
type failFirstDepth struct {
	chat.StateStore
	failed atomic.Bool
}

func (s *failFirstDepth) QueueDepth(ctx context.Context, id string) (int, error) {
	if !s.failed.Swap(true) {
		return 0, errStore
	}
	return s.StateStore.QueueDepth(ctx, id)
}

// otherClock is a state store as a machine whose clock is ahead writes to it.
type otherClock struct {
	chat.StateStore
	ahead time.Duration
}

func (s *otherClock) Enqueue(ctx context.Context, id string, e chat.QueueEntry, maxSize int) (int, error) {
	e.EnqueuedAt, e.ExpiresAt = e.EnqueuedAt.Add(s.ahead), e.ExpiresAt.Add(s.ahead)
	return s.StateStore.Enqueue(ctx, id, e, maxSize)
}

// A message arrives between the moment the one before it gets the lock and the
// moment that one looks at the queue. It is the newer of the two.
func TestMessageQueuedBehindANewHolderStaysBehind(t *testing.T) {
	want := map[chat.Strategy][]string{
		chat.Queue:    {"T1: old", "T1: one", "T1: two"},
		chat.Debounce: {"T1: old one two"},
		chat.Burst:    {"T1: old one two"},
	}
	for _, strategy := range queueing {
		t.Run(string(strategy), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a := chattest.New("test")
				store := memory.New()
				queue(t, store, "test:C1:T1", "test:C1:T1", "old")
				time.Sleep(time.Second)
				state := &slowLock{StateStore: store}
				bot, _ := newBotWith(t, a, chat.Config{State: state, Concurrency: chat.Concurrency{Strategy: strategy, Debounce: time.Second}})
				state.after = sync.OnceFunc(func() {
					time.Sleep(time.Millisecond)
					a.Receive(t.Context(), "test:C1:T1", "two")
					time.Sleep(time.Millisecond)
				})
				turns := recordTurns(bot)
				a.Receive(t.Context(), "test:C1:T1", "one")
				time.Sleep(time.Minute)
				shutdown(t, bot)
				if got := turns.all(); !slices.Equal(got, want[strategy]) {
					t.Errorf("turns = %q, want %q", got, want[strategy])
				}
			})
		})
	}
}

// A process that dies during the wait of Debounce or Burst must not take the
// messages with it.
func TestMessagesWaitInTheStore(t *testing.T) {
	for _, strategy := range []chat.Strategy{chat.Debounce, chat.Burst} {
		t.Run(string(strategy), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a := chattest.New("test")
				bot, state := newBotWith(t, a, chat.Config{Concurrency: chat.Concurrency{Strategy: strategy, Debounce: 30 * time.Second}})
				turns := recordTurns(bot)
				queue(t, state, "test:C1:T1", "test:C1:T1", "old")
				time.Sleep(time.Second)
				a.Receive(t.Context(), "test:C1:T1", "new")
				time.Sleep(15 * time.Second)
				if depth, err := state.QueueDepth(t.Context(), "test:C1:T1"); err != nil || depth != 2 {
					t.Errorf("%d messages in the store during the wait, %v; want 2", depth, err)
				}
				time.Sleep(2 * time.Minute)
				if got := turns.all(); !slices.Equal(got, []string{"T1: old new"}) {
					t.Errorf("turns = %q", got)
				}
			})
		})
	}
}

// Somebody else takes the lock while Debounce waits again, for a message that
// came in as it emptied the queue. The messages it already has must not be
// handled beside theirs.
func TestDebounceWaitsForALostLock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := chattest.New("test")
		store := memory.New()
		var due atomic.Bool
		state := &hookedDepth{StateStore: store, before: func() {
			if due.CompareAndSwap(true, false) {
				a.Receive(t.Context(), "test:C1:T1", "two")
				time.Sleep(time.Millisecond)
			}
		}}
		bot, _ := newBotWith(t, a, chat.Config{State: state, Concurrency: chat.Concurrency{Strategy: chat.Debounce, Debounce: 20 * time.Second}})
		start := time.Now()
		var turns callLog
		bot.OnMessage(nil, func(_ context.Context, _ *chat.Thread, m *chat.Message) error {
			if since := time.Since(start); since < time.Minute {
				t.Errorf("handled after %v, while somebody else has the lock", since)
			}
			return turns.add(m.Text)
		})
		a.Receive(t.Context(), "test:C1:T1", "one")
		time.Sleep(time.Second)
		due.Store(true)
		time.Sleep(24 * time.Second)
		if err := store.ForceReleaseLock(t.Context(), "test:C1:T1"); err != nil {
			t.Fatal(err)
		}
		if lock, err := store.AcquireLock(t.Context(), "test:C1:T1", time.Minute); err != nil || lock == nil {
			t.Fatal(lock, err)
		}
		time.Sleep(5 * time.Minute)
		shutdown(t, bot)
		if got := turns.all(); !slices.Equal(got, []string{"one", "two"}) {
			t.Errorf("turns = %q, want both messages", got)
		}
	})
}

// A process that shuts down puts back the messages it had taken from the
// queue while it still has the lock. Else another process could handle a newer
// message first.
func TestShutdownPutsMessagesBackUnderTheLock(t *testing.T) {
	for _, strategy := range queueing {
		t.Run(string(strategy), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a := chattest.New("test")
				a.TraitsValue.LockScope = chat.LockChannel
				state := &hookedRestore{Store: memory.New()}
				restored := false
				state.before = func() {
					restored = true
					if lock, err := state.AcquireLock(t.Context(), "test:C1", time.Second); lock != nil || err != nil {
						t.Errorf("AcquireLock = %v, %v; want the lock to be held", lock, err)
					}
				}
				bot, _ := newBotWith(t, a, chat.Config{State: state, OnError: (&errorLog{}).add, Concurrency: chat.Concurrency{Strategy: strategy, Debounce: time.Second}})
				bot.OnMessage(nil, func(ctx context.Context, _ *chat.Thread, _ *chat.Message) error {
					<-ctx.Done()
					return ctx.Err()
				})
				queue(t, state, "test:C1", "test:C1:T1", "one")
				queue(t, state, "test:C1", "test:C1:T2", "two")
				time.Sleep(time.Second)
				a.Receive(t.Context(), "test:C1:T1", "three")
				time.Sleep(5 * time.Second)
				ctx, cancel := context.WithCancel(t.Context())
				cancel()
				bot.Shutdown(ctx)
				synctest.Wait()
				if !restored {
					t.Error("the messages were not put back")
				}
			})
		})
	}
}

// A message loses the functions of its links in the store.
func TestQueuedMessageCanFetchItsLinks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := &linkAdapter{Adapter: chattest.New("test")}
		bot, state := newBotWith(t, a, chat.Config{Concurrency: chat.Concurrency{Strategy: chat.Queue}})
		var got []string
		bot.OnMessage(nil, func(ctx context.Context, _ *chat.Thread, m *chat.Message) error {
			for _, link := range m.Links {
				linked, err := link.FetchMessage(ctx)
				if err != nil {
					return err
				}
				got = append(got, linked.Text)
			}
			return nil
		})
		queued := &chat.Message{ID: "queued", ThreadID: "test:C1:T1", Links: []chat.LinkPreview{{URL: "https://a.com"}}}
		e := chat.QueueEntry{Message: queued, EnqueuedAt: time.Now(), ExpiresAt: time.Now().Add(time.Minute)}
		if _, err := state.Enqueue(t.Context(), "test:C1:T1", e, 10); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Second)
		if err := a.Host().ProcessMessage(t.Context(), a, "test:C1:T1", &chat.Message{ID: "next", ThreadID: "test:C1:T1"}); err != nil {
			t.Fatal(err)
		}
		shutdown(t, bot)
		if !slices.Equal(got, []string{"message at https://a.com"}) {
			t.Errorf("fetched %q", got)
		}
	})
}

// Platforms can deliver messages out of order. Queue handles them as they
// came in.
func TestQueueKeepsTheOrderOfArrival(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := chattest.New("test")
		store := memory.New()
		sent := time.Now()
		time.Sleep(time.Second)
		state := &slowLock{StateStore: store}
		bot, _ := newBotWith(t, a, chat.Config{State: state, Concurrency: chat.Concurrency{Strategy: chat.Queue}})
		state.after = sync.OnceFunc(func() {
			time.Sleep(time.Millisecond)
			m := &chat.Message{ID: "late", ThreadID: "test:C1:T1", Text: "late", Metadata: chat.MessageMetadata{DateSent: sent}}
			e := chat.QueueEntry{Message: m, EnqueuedAt: time.Now(), ExpiresAt: time.Now().Add(time.Minute)}
			if _, err := store.Enqueue(t.Context(), "test:C1:T1", e, 10); err != nil {
				t.Error(err)
			}
		})
		turns := recordTurns(bot)
		a.Receive(t.Context(), "test:C1:T1", "first")
		time.Sleep(time.Minute)
		shutdown(t, bot)
		if got := turns.all(); !slices.Equal(got, []string{"T1: first", "T1: late"}) {
			t.Errorf("turns = %q, want the order of arrival", got)
		}
	})
}

// A platform delivers two messages at once, such as after a pause. The
// goroutines that handle them must not swap them.
func TestMessagesInARowKeepTheirOrder(t *testing.T) {
	want := map[chat.Strategy][]string{
		chat.Drop:     {"T1: one"},
		chat.Queue:    {"T1: one", "T1: two three"},
		chat.Debounce: {"T1: one two three"},
		chat.Burst:    {"T1: one two three"},
	}
	for strategy, want := range want {
		t.Run(string(strategy), func(t *testing.T) {
			for range 20 { // the scheduler might get it right by chance
				synctest.Test(t, func(t *testing.T) {
					a := chattest.New("test")
					a.TraitsValue.PersistThreadHistory = true
					bot, state := newBotWith(t, a, chat.Config{OnError: (&errorLog{}).add, Concurrency: chat.Concurrency{Strategy: strategy}})
					turns := recordTurns(bot)
					sent := []string{"one", "two", "three"}
					for _, text := range sent {
						a.Receive(t.Context(), "test:C1:T1", text)
					}
					time.Sleep(time.Minute)
					shutdown(t, bot)
					if got := turns.all(); !slices.Equal(got, want) {
						t.Errorf("turns = %q, want %q", got, want)
					}
					history, err := chat.ThreadHistory(t.Context(), state, "test:C1:T1", 0)
					if err != nil {
						t.Fatal(err)
					}
					var recorded []string
					for _, m := range history {
						recorded = append(recorded, m.Text)
					}
					if !slices.Equal(recorded, sent) {
						t.Errorf("history = %q, want %q", recorded, sent)
					}
				})
			}
		})
	}
}

// A message that is stuck on its way to the lock holds up the next one in its
// channel for a while only.
func TestStuckMessageDoesNotBlockItsChannel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := chattest.New("test")
		bot, _ := newBotWith(t, a, chat.Config{LockScope: func(_ context.Context, _ chat.Adapter, threadID, _ string, _ bool) (chat.LockScope, error) {
			if threadID == "test:C1:T1" {
				time.Sleep(time.Hour)
			}
			return chat.LockThread, nil
		}})
		turns := recordTurns(bot)
		a.Receive(t.Context(), "test:C1:T1", "stuck")
		a.Receive(t.Context(), "test:C1:T2", "next")
		time.Sleep(time.Minute)
		if got := turns.all(); !slices.Equal(got, []string{"T2: next"}) {
			t.Errorf("turns = %q after a minute", got)
		}
		time.Sleep(time.Hour)
		shutdown(t, bot)
	})
}

// A message that never gets its lock lets the next one go at once.
func TestFailedMessageDoesNotHoldUpItsChannel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := chattest.New("test")
		errs := &errorLog{}
		bot, _ := newBotWith(t, a, chat.Config{OnError: errs.add, LockScope: func(_ context.Context, _ chat.Adapter, threadID, _ string, _ bool) (chat.LockScope, error) {
			switch threadID {
			case "test:C1:T1":
				panic("no scope")
			case "test:C1:T2":
				return "", errors.New("no scope")
			}
			return chat.LockThread, nil
		}})
		turns := recordTurns(bot)
		start := time.Now()
		for _, thread := range []string{"T1", "T2", "T3"} {
			a.Receive(t.Context(), "test:C1:"+thread, "hi")
		}
		shutdown(t, bot)
		if got := turns.all(); !slices.Equal(got, []string{"T3: hi"}) {
			t.Errorf("turns = %q", got)
		}
		if waited := time.Since(start); waited >= time.Second {
			t.Errorf("the third message waited %v", waited)
		}
	})
}

// One process puts messages back while another is asking for the lock, for a
// message that came in later.
func TestMessagesPutBackGoBeforeOneThatWaitsForTheLock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		state := memory.New()
		a := chattest.New("test")
		a.TraitsValue.LockScope = chat.LockChannel
		old, _ := newBotWith(t, a, chat.Config{State: state, OnError: (&errorLog{}).add, Concurrency: chat.Concurrency{Strategy: chat.Queue}})
		old.OnMessage(nil, func(ctx context.Context, _ *chat.Thread, _ *chat.Message) error {
			<-ctx.Done()
			return ctx.Err()
		})
		queue(t, state, "test:C1", "test:C1:T1", "one")
		queue(t, state, "test:C1", "test:C1:T2", "two")
		time.Sleep(time.Second)
		a.Receive(t.Context(), "test:C1:T1", "three")
		synctest.Wait()

		b := chattest.New("test")
		b.TraitsValue.LockScope = chat.LockChannel
		next, _ := newBotWith(t, b, chat.Config{State: &lateAcquire{state}, Concurrency: chat.Concurrency{Strategy: chat.Queue}})
		turns := recordTurns(next)
		if err := b.Host().ProcessMessage(t.Context(), b, "test:C1:T2", &chat.Message{ID: "four", ThreadID: "test:C1:T2", Text: "four"}); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		time.Sleep(100 * time.Millisecond)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		old.Shutdown(ctx)
		time.Sleep(time.Minute)
		shutdown(t, next)
		if got, want := turns.all(), []string{"T2: two", "T1: three", "T2: four"}; !slices.Equal(got, want) {
			t.Errorf("turns = %q, want %q", got, want)
		}
	})
}

// Messages that Shutdown put back have their whole time to live again.
func TestMessagesPutBackLiveAsLongAsOthers(t *testing.T) {
	for wait, want := range map[time.Duration][]string{
		89 * time.Second: {"T2: two three", "T2: new"},
		91 * time.Second: {"T2: new"},
	} {
		synctest.Test(t, func(t *testing.T) {
			state := memory.New()
			a := chattest.New("test")
			a.TraitsValue.LockScope = chat.LockChannel
			cfg := chat.Config{State: state, OnError: (&errorLog{}).add, Concurrency: chat.Concurrency{Strategy: chat.Queue}}
			old, _ := newBotWith(t, a, cfg)
			old.OnMessage(nil, func(ctx context.Context, _ *chat.Thread, _ *chat.Message) error {
				<-ctx.Done()
				return ctx.Err()
			})
			queue(t, state, "test:C1", "test:C1:T1", "one")
			queue(t, state, "test:C1", "test:C1:T2", "two")
			time.Sleep(time.Second)
			a.Receive(t.Context(), "test:C1:T2", "three")
			synctest.Wait()
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			old.Shutdown(ctx)
			time.Sleep(wait)
			next, _ := newBotWith(t, a, cfg)
			turns := recordTurns(next)
			a.Receive(t.Context(), "test:C1:T2", "new")
			shutdown(t, next)
			if got := turns.all(); !slices.Equal(got, want) {
				t.Errorf("turns after %v = %q, want %q", wait, got, want)
			}
		})
	}
}

// The handler that Shutdown stops has a message waiting behind it. Handling
// that with a cancelled context would lose it.
func TestShutdownLeavesTheQueueToOthers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := chattest.New("test")
		bot, state := newBotWith(t, a, chat.Config{OnError: (&errorLog{}).add, Concurrency: chat.Concurrency{Strategy: chat.Queue}})
		var turns callLog
		bot.OnMessage(nil, func(ctx context.Context, _ *chat.Thread, m *chat.Message) error {
			turns.add(m.Text)
			<-ctx.Done()
			return ctx.Err()
		})
		for _, text := range []string{"one", "two", "three"} {
			a.Receive(t.Context(), "test:C1:T1", text)
			synctest.Wait()
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if err := bot.Shutdown(ctx); err == nil {
			t.Error("Shutdown did not give up")
		}
		synctest.Wait()
		if got := turns.sorted(); !slices.Equal(got, []string{"one"}) {
			t.Errorf("turns = %q, want only the first message's", got)
		}
		for _, want := range []string{"two", "three"} {
			if e, err := state.Dequeue(t.Context(), "test:C1:T1"); err != nil || e == nil || e.Message.Text != want {
				t.Errorf("dequeued %+v, %v; want %q", e, err, want)
			}
		}
	})
}

func TestWaitDoesNotMakeAMessageStale(t *testing.T) {
	for _, strategy := range []chat.Strategy{chat.Debounce, chat.Burst} {
		synctest.Test(t, func(t *testing.T) {
			a := chattest.New("test")
			bot, _ := newBot(t, a, chat.Concurrency{Strategy: strategy, Debounce: 2 * time.Minute})
			turns := recordTurns(bot)
			a.Receive(t.Context(), "test:C1:T1", "hi")
			time.Sleep(10 * time.Minute)
			shutdown(t, bot)
			if got := turns.sorted(); !slices.Equal(got, []string{"T1: hi"}) {
				t.Errorf("%s: turns = %q, want the message handled", strategy, got)
			}
		})
	}
}

// The store extends the lock at once but takes long to say so, and then
// fails. The next handler must not run under a lock that has lapsed.
func TestSlowHeartbeatDoesNotStretchTheLock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := chattest.New("test")
		state := &extendStore{StateStore: memory.New()}
		calls := 0
		state.extendLock = func(ctx context.Context, lock *chat.Lock, ttl time.Duration) (bool, error) {
			if calls++; calls > 1 && calls < 5 {
				return false, errStore
			}
			ok, err := state.StateStore.ExtendLock(ctx, lock, ttl)
			if calls == 1 {
				time.Sleep(15 * time.Second)
			}
			return ok, err
		}
		bot, _ := newBotWith(t, a, chat.Config{State: state, Concurrency: chat.Concurrency{Strategy: chat.Queue}})
		var got []string
		bot.OnMessage(nil, func(ctx context.Context, th *chat.Thread, m *chat.Message) error {
			got = append(got, m.Text)
			if m.Text == "first" {
				a.Receive(ctx, th.ID(), "second")
				time.Sleep(45 * time.Second) // the lock lapses after 40
				return nil
			}
			if lock, err := state.AcquireLock(ctx, th.ID(), time.Second); err != nil || lock != nil {
				t.Errorf("the lock was free while the second handler ran (%v)", err)
			}
			return nil
		})
		a.Receive(t.Context(), "test:C1:T1", "first")
		time.Sleep(5 * time.Minute)
		shutdown(t, bot)
		if !slices.Equal(got, []string{"first", "second"}) {
			t.Errorf("handled %q", got)
		}
	})
}

func TestSkippedMentionDoesNotMarkTheNewestMessage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := chattest.New("test")
		bot, _ := newBotWith(t, a, chat.Config{
			Concurrency: chat.Concurrency{Strategy: chat.Burst},
			Identity:    func(_ context.Context, _ string, m *chat.Message) (string, error) { return "key-" + m.Text, nil },
		})
		handled := false
		bot.OnMention(func(_ context.Context, th *chat.Thread, m *chat.Message) error {
			handled = true
			skipped := th.Skipped()
			if m.IsMention || len(skipped) != 1 || !skipped[0].IsMention {
				t.Errorf("IsMention = %v, skipped %v; want only the skipped message to be a mention", m.IsMention, skipped)
			}
			if m.UserKey != "key-please" || skipped[0].UserKey != "key-@bot hi" {
				t.Errorf("user keys %q and %q; want one on every message", m.UserKey, skipped[0].UserKey)
			}
			return nil
		})
		a.Receive(t.Context(), "test:C1:T1", "@bot hi")
		synctest.Wait()
		a.Receive(t.Context(), "test:C1:T1", "please")
		time.Sleep(time.Minute)
		shutdown(t, bot)
		if !handled {
			t.Error("the mention was not handled")
		}
	})
}

// recordTurns registers a handler that logs, for each turn, the thread and
// the messages in it.
func recordTurns(bot *chat.Chat) *callLog {
	turns := &callLog{}
	bot.OnMessage(nil, func(_ context.Context, th *chat.Thread, m *chat.Message) error {
		var texts []string
		for _, s := range th.Skipped() {
			texts = append(texts, s.Text)
		}
		id := th.ID()
		turns.add(id[strings.LastIndex(id, ":")+1:] + ": " + strings.Join(append(texts, m.Text), " "))
		time.Sleep(100 * time.Millisecond)
		return nil
	})
	return turns
}

// slowRelease is a state store that calls before when a lock is about to be
// released.
type slowRelease struct {
	chat.StateStore
	before func()
}

func (s *slowRelease) ReleaseLock(ctx context.Context, lock *chat.Lock) error {
	s.before()
	return s.StateStore.ReleaseLock(ctx, lock)
}

// slowLock is a state store that calls after when a lock was taken, before
// its holder knows.
type slowLock struct {
	chat.StateStore
	after func()
}

func (s *slowLock) AcquireLock(ctx context.Context, id string, ttl time.Duration) (*chat.Lock, error) {
	lock, err := s.StateStore.AcquireLock(ctx, id, ttl)
	if lock != nil {
		s.after()
	}
	return lock, err
}

// lateAcquire is a state store that a request for a lock takes a second to
// reach.
type lateAcquire struct{ *memory.Store }

func (s *lateAcquire) AcquireLock(ctx context.Context, id string, ttl time.Duration) (*chat.Lock, error) {
	time.Sleep(time.Second)
	return s.Store.AcquireLock(ctx, id, ttl)
}

// hookedRestore is a state store that calls before when messages are put back.
type hookedRestore struct {
	*memory.Store
	before func()
}

func (s *hookedRestore) RestoreQueue(ctx context.Context, id string, entries []chat.QueueEntry) error {
	s.before()
	return s.Store.RestoreQueue(ctx, id, entries)
}

// linkAdapter is an adapter whose links all point to messages.
type linkAdapter struct{ *chattest.Adapter }

func (a *linkAdapter) RehydrateLink(l chat.LinkPreview) chat.LinkPreview {
	l.FetchMessage = func(context.Context) (*chat.Message, error) {
		return &chat.Message{Text: "message at " + l.URL}, nil
	}
	return l
}

// hookedDepth is a state store that calls before when asked for the depth of
// a queue.
type hookedDepth struct {
	chat.StateStore
	before func()
}

func (s *hookedDepth) QueueDepth(ctx context.Context, id string) (int, error) {
	s.before()
	return s.StateStore.QueueDepth(ctx, id)
}

// failAfterDequeue is a state store whose operation op fails once, right
// after a message was dequeued.
type failAfterDequeue struct {
	chat.StateStore
	op string

	mu            sync.Mutex
	armed, failed bool
}

func (s *failAfterDequeue) fault(op string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if op != s.op || !s.armed || s.failed {
		return nil
	}
	s.failed = true
	return errStore
}

func (s *failAfterDequeue) Dequeue(ctx context.Context, id string) (*chat.QueueEntry, error) {
	if err := s.fault("Dequeue"); err != nil {
		return nil, err
	}
	e, err := s.StateStore.Dequeue(ctx, id)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.armed = s.armed || e != nil
	return e, err
}

func (s *failAfterDequeue) QueueDepth(ctx context.Context, id string) (int, error) {
	if err := s.fault("QueueDepth"); err != nil {
		return 0, err
	}
	return s.StateStore.QueueDepth(ctx, id)
}

// failRelock is a state store whose AcquireLock fails while it is down.
type failRelock struct {
	chat.StateStore
	down atomic.Bool
}

func (s *failRelock) AcquireLock(ctx context.Context, id string, ttl time.Duration) (*chat.Lock, error) {
	if s.down.Load() {
		return nil, errStore
	}
	return s.StateStore.AcquireLock(ctx, id, ttl)
}

// slowAcquire is a state store that, while slow, takes long to say that it
// has given out a lock.
type slowAcquire struct {
	chat.StateStore
	slow atomic.Bool
}

func (s *slowAcquire) AcquireLock(ctx context.Context, id string, ttl time.Duration) (*chat.Lock, error) {
	lock, err := s.StateStore.AcquireLock(ctx, id, ttl)
	if s.slow.Load() {
		time.Sleep(20 * time.Second)
	}
	return lock, err
}
