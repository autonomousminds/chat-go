package chat_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/chattest"
	"github.com/autonomousminds/chat-go/state/memory"
)

// The state store goes down as a turn ends and stays down for longer than a
// call is tried again. The messages that waited for the turn are answered
// once the store is back, without anyone writing again.
func TestQueuedMessagesSurviveAnOutage(t *testing.T) {
	for _, strategy := range queueing {
		t.Run(string(strategy), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a := chattest.New("test")
				state := &downStore{StateStore: memory.New()}
				errs := &errorLog{}
				bot, _ := newBotWith(t, a, chat.Config{State: state, OnError: errs.add, Concurrency: chat.Concurrency{Strategy: strategy, Debounce: time.Second}})
				var turns callLog
				bot.OnMessage(nil, func(ctx context.Context, _ *chat.Thread, m *chat.Message) error {
					if m.Text == "one" {
						a.Receive(ctx, "test:C1:T1", "two")
						time.Sleep(time.Second)
						state.down.Store(true)
						time.AfterFunc(20*time.Second, func() { state.down.Store(false) })
					}
					return turns.add(m.Text)
				})
				a.Receive(t.Context(), "test:C1:T1", "one")
				time.Sleep(time.Minute)
				if got := turns.all(); !slices.Equal(got, []string{"one", "two"}) {
					t.Errorf("turns = %q, want one for each message", got)
				}
				if !errors.Is(errors.Join(errs.all()...), errStoreDown) {
					t.Error("nobody heard of the outage")
				}
				shutdown(t, bot)
			})
		})
	}
}

// A connection to the state store that goes silent makes one call hang for many
// minutes. Whatever call it is, no message waits behind it until it expires.
func TestMessagesSurviveACallThatHangs(t *testing.T) {
	want := []string{"one", "three", "two"}
	for _, strategy := range []chat.Strategy{chat.Drop, chat.Queue} {
		for n := 1; ; n++ {
			hung := ""
			synctest.Test(t, func(t *testing.T) {
				a := chattest.New("test")
				state := &silentStore{StateStore: memory.New(), nth: n}
				bot, _ := newBotWith(t, a, chat.Config{State: state, OnError: (&errorLog{}).add, Concurrency: chat.Concurrency{Strategy: strategy}})
				var turns callLog
				bot.OnMessage(nil, func(_ context.Context, th *chat.Thread, m *chat.Message) error {
					for _, s := range th.Skipped() {
						_ = turns.add(s.Text)
					}
					return turns.add(m.Text)
				})
				start := time.Now()
				for _, text := range want {
					a.Receive(t.Context(), "test:C1:T1", text)
					// Drop turns away what comes in during a turn.
					time.Sleep(map[chat.Strategy]time.Duration{chat.Drop: 10 * time.Second, chat.Queue: 2 * time.Second}[strategy])
				}
				time.Sleep(time.Until(start.Add(80 * time.Second))) // less than QueueEntryTTL
				hung = state.which()
				got := turns.all()
				slices.Sort(got)
				if !slices.Equal(got, want) {
					t.Errorf("%s, call %d (%s) hangs: turns = %q, want each message once", strategy, n, hung, got)
				}
				shutdown(t, bot)
			})
			if hung == "" {
				break // there are no more calls
			}
		}
	}
}

// The store goes down between recording a message, after which the platform
// does not send it again, and giving it a place in the queue.
func TestMessageSurvivesAnOutageOnArrival(t *testing.T) {
	for _, strategy := range queueing {
		for _, op := range []string{"AcquireLock", "Enqueue"} {
			t.Run(string(strategy)+" "+op, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					a := chattest.New("test")
					state := &downStore{StateStore: memory.New(), failing: op}
					bot, _ := newBotWith(t, a, chat.Config{State: state, OnError: (&errorLog{}).add, Concurrency: chat.Concurrency{Strategy: strategy, Debounce: time.Second}})
					turns := recordTurns(bot)
					if op == "Enqueue" { // which only a message in a busy thread needs under Queue
						lock, err := state.AcquireLock(t.Context(), "test:C1:T1", 30*time.Second)
						if err != nil {
							t.Fatal(err)
						}
						time.AfterFunc(time.Second, func() { state.StateStore.ReleaseLock(context.Background(), lock) })
					}
					state.down.Store(true)
					time.AfterFunc(20*time.Second, func() { state.down.Store(false) })
					a.Receive(t.Context(), "test:C1:T1", "one")
					time.Sleep(time.Minute)
					if got := turns.all(); !slices.Equal(got, []string{"T1: one"}) {
						t.Errorf("turns = %q, want one", got)
					}
					shutdown(t, bot)
				})
			})
		}
	}
}

// The store queues a message, but goes down before it says so. The next try finds
// the lock free, or the queue full of messages that still wait for it.
func TestMessageQueuedWithoutAnAnswerIsHandledOnce(t *testing.T) {
	for _, strategy := range queueing {
		for name, tt := range map[string]struct {
			held    time.Duration // the lock, by another process
			forgets bool          // the store, that it queued the message
		}{
			"free":                    {2 * time.Second, false},
			"busy":                    {8 * time.Second, false},
			"busy, and store forgets": {8 * time.Second, true},
		} {
			t.Run(string(strategy)+" "+name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					a := chattest.New("test")
					state := &silentEnqueue{downStore: downStore{StateStore: memory.New()}, text: "two", forgets: tt.forgets}
					bot, _ := newBotWith(t, a, chat.Config{State: state, OnError: (&errorLog{}).add, Concurrency: chat.Concurrency{Strategy: strategy, Debounce: time.Second, MaxQueueSize: 2}})
					var mu sync.Mutex
					var handled []string
					bot.OnMessage(nil, func(_ context.Context, th *chat.Thread, m *chat.Message) error {
						mu.Lock()
						defer mu.Unlock()
						for _, m := range append(slices.Clone(th.Skipped()), m) {
							handled = append(handled, m.Text)
						}
						return nil
					})
					if _, err := state.AcquireLock(t.Context(), "test:C1:T1", tt.held); err != nil {
						t.Fatal(err)
					}
					a.Receive(t.Context(), "test:C1:T1", "one")
					a.Receive(t.Context(), "test:C1:T1", "two")
					time.Sleep(time.Minute)
					shutdown(t, bot)
					if !slices.Equal(handled, []string{"one", "two"}) {
						t.Errorf("handled %q, want each message once", handled)
					}
				})
			})
		}
	}
}

// More messages than fit in the queue were left behind in it, such as by
// Shutdown. The next one drops none of them, also when the store is down as it
// comes in.
func TestOutageOnArrivalKeepsMessagesLeftBehind(t *testing.T) {
	for _, strategy := range queueing {
		t.Run(string(strategy), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a := chattest.New("test")
				state := &downStore{StateStore: memory.New(), failing: "Enqueue"}
				bot, _ := newBotWith(t, a, chat.Config{State: state, OnError: (&errorLog{}).add, Concurrency: chat.Concurrency{Strategy: strategy, Debounce: time.Second, MaxQueueSize: 1}})
				var handled atomic.Int32
				bot.OnMessage(nil, func(_ context.Context, th *chat.Thread, _ *chat.Message) error {
					handled.Add(int32(len(th.Skipped()) + 1))
					return nil
				})
				for i := range 9 {
					queue(t, state, "test:C1:T1", "test:C1:T1", fmt.Sprint(i))
				}
				state.down.Store(true)
				time.AfterFunc(4*time.Second, func() { state.down.Store(false) })
				a.Receive(t.Context(), "test:C1:T1", "new")
				time.Sleep(time.Minute)
				if got := handled.Load(); got != 10 {
					t.Errorf("handled %d messages, want 10", got)
				}
				shutdown(t, bot)
			})
		})
	}
}

// A stop that comes before the handlers have started, while the store fails,
// stops the turn for good.
func TestStoppedTurnDoesNotStartAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := chattest.New("test")
		state := &downStore{StateStore: memory.New(), failing: "IsSubscribed"}
		errs := &errorLog{}
		bot, _ := newBotWith(t, a, chat.Config{State: state, OnError: errs.add, Concurrency: chat.Concurrency{Strategy: chat.Queue}})
		turns := recordTurns(bot)
		state.down.Store(true)
		a.Receive(t.Context(), "test:C1:T1", "one")
		time.Sleep(100 * time.Millisecond)
		if err := bot.AbortTurn(t.Context(), "test:C1:T1"); err != nil {
			t.Fatal(err)
		}
		state.down.Store(false)
		a.Receive(t.Context(), "test:C1:T1", "two")
		time.Sleep(time.Minute)
		if got := turns.all(); !slices.Equal(got, []string{"T1: two"}) {
			t.Errorf("turns = %q, want only the one that was not stopped", got)
		}
		if !errors.Is(errors.Join(errs.all()...), chat.ErrTurnAborted) {
			t.Error("the stop was not reported")
		}
		shutdown(t, bot)
	})
}

// The store goes down when a message is out of the queue and has the lock, but
// before its handlers have started.
func TestMessageSurvivesAnOutageBeforeItsHandlers(t *testing.T) {
	for _, strategy := range queueing {
		for _, op := range []string{"IsSubscribed", ""} { // "" is all of them
			t.Run(string(strategy)+" "+op, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					a := chattest.New("test")
					state := &downStore{StateStore: memory.New(), failing: op}
					bot, _ := newBotWith(t, a, chat.Config{State: state, OnError: (&errorLog{}).add, Concurrency: chat.Concurrency{Strategy: strategy, Debounce: time.Second}})
					state.subscribed = sync.OnceFunc(func() {
						state.down.Store(true)
						time.AfterFunc(40*time.Second, func() { state.down.Store(false) })
					})
					turns := recordTurns(bot)
					a.Receive(t.Context(), "test:C1:T1", "one")
					time.Sleep(2 * time.Minute)
					if got := turns.all(); !slices.Equal(got, []string{"T1: one"}) {
						t.Errorf("turns = %q, want one", got)
					}
					shutdown(t, bot)
				})
			})
		}
	}
}

// An outage does not make a message live longer than QueueEntryTTL: nobody
// expects the answer any more.
func TestMessageExpiresInALongOutage(t *testing.T) {
	for _, strategy := range queueing {
		for _, op := range []string{"IsSubscribed", ""} { // "" is all of them
			t.Run(string(strategy)+" "+op, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					a := chattest.New("test")
					state := &downStore{StateStore: memory.New(), failing: op}
					bot, _ := newBotWith(t, a, chat.Config{State: state, OnError: (&errorLog{}).add, Concurrency: chat.Concurrency{Strategy: strategy, Debounce: time.Second}})
					state.subscribed = sync.OnceFunc(func() {
						state.down.Store(true)
						time.AfterFunc(100*time.Second, func() { state.down.Store(false) })
					})
					turns := recordTurns(bot)
					a.Receive(t.Context(), "test:C1:T1", "one")
					time.Sleep(5 * time.Minute)
					if got := turns.all(); len(got) != 0 {
						t.Errorf("turns = %q, want none after the message expired", got)
					}
					shutdown(t, bot)
				})
			})
		}
	}
}

// The turn of a message that was left behind takes longer than QueueEntryTTL.
// That does not count against the message after it, which must survive a short
// failure of the store.
func TestLongTurnDoesNotUseUpTheNextMessage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := chattest.New("test")
		state := &downStore{StateStore: memory.New(), failing: "IsSubscribed"}
		bot, _ := newBotWith(t, a, chat.Config{State: state, OnError: (&errorLog{}).add, Concurrency: chat.Concurrency{Strategy: chat.Queue}})
		var turns callLog
		bot.OnMessage(nil, func(_ context.Context, _ *chat.Thread, m *chat.Message) error {
			if m.Text == "left" {
				time.Sleep(2 * time.Minute)
				state.down.Store(true)
				time.AfterFunc(3*time.Second, func() { state.down.Store(false) })
			}
			return turns.add(m.Text)
		})
		queue(t, state, "test:C1:T1", "test:C1:T1", "left")
		a.Receive(t.Context(), "test:C1:T1", "own")
		time.Sleep(5 * time.Minute)
		if got := turns.all(); !slices.Equal(got, []string{"left", "own"}) {
			t.Errorf("turns = %q, want both", got)
		}
		shutdown(t, bot)
	})
}

// The message before it can't start while the store fails, and expires. That
// time does not count against the next one either.
func TestFailedTurnDoesNotUseUpTheNextMessage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := chattest.New("test")
		state := &downStore{StateStore: memory.New(), failing: "IsSubscribed"}
		bot, _ := newBotWith(t, a, chat.Config{State: state, OnError: (&errorLog{}).add, Concurrency: chat.Concurrency{Strategy: chat.Queue, QueueEntryTTL: 8 * time.Second}})
		turns := recordTurns(bot)
		now := time.Now()
		left := chat.QueueEntry{Message: &chat.Message{ID: "left", ThreadID: "test:C1:T1", Text: "left"}, EnqueuedAt: now, ExpiresAt: now.Add(4 * time.Second)}
		if _, err := state.Enqueue(t.Context(), "test:C1:T1", left, 10); err != nil {
			t.Fatal(err)
		}
		state.down.Store(true)
		time.AfterFunc(8*time.Second, func() { state.down.Store(false) })
		a.Receive(t.Context(), "test:C1:T1", "own")
		time.Sleep(time.Minute)
		if got := turns.all(); !slices.Equal(got, []string{"T1: own"}) {
			t.Errorf("turns = %q, want the message that had not expired", got)
		}
		shutdown(t, bot)
	})
}

// A message that comes in just as another one gets the lock waits for its turn
// like any in the queue, and expires during a long one.
func TestMessageExpiresDuringTheTurnBeforeIt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := chattest.New("test")
		state := &busyLock{StateStore: memory.New()}
		bot, _ := newBotWith(t, a, chat.Config{State: state, Concurrency: chat.Concurrency{Strategy: chat.Queue, QueueEntryTTL: 10 * time.Second}})
		state.locked = sync.OnceFunc(func() {
			now := time.Now()
			late := chat.QueueEntry{Message: &chat.Message{ID: "late", ThreadID: "test:C1:T1", Text: "late"}, EnqueuedAt: now, ExpiresAt: now.Add(10 * time.Second)}
			if _, err := state.Enqueue(t.Context(), "test:C1:T1", late, 10); err != nil {
				t.Error(err)
			}
		})
		var turns callLog
		bot.OnMessage(nil, func(_ context.Context, _ *chat.Thread, m *chat.Message) error {
			time.Sleep(20 * time.Second)
			return turns.add(m.Text)
		})
		a.Receive(t.Context(), "test:C1:T1", "own")
		time.Sleep(time.Minute)
		if got := turns.all(); !slices.Equal(got, []string{"own"}) {
			t.Errorf("turns = %q, want only the first", got)
		}
		shutdown(t, bot)
	})
}

// While another process has the lock, the store fails for a moment, just when
// the oldest of the messages that wait for the lock expires. The newer one goes
// on waiting.
func TestExpiringMessageDoesNotTakeOthersPastTheLock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := chattest.New("test")
		a.TraitsValue.LockScope = chat.LockChannel
		state := &downStore{StateStore: memory.New(), failing: "AcquireLock"}
		bot, _ := newBotWith(t, a, chat.Config{State: state, OnError: (&errorLog{}).add, Concurrency: chat.Concurrency{
			Strategy: chat.Queue, QueueEntryTTL: 70 * time.Second, MaxLockLifetime: 2 * time.Minute,
		}})
		var turns callLog
		var other atomic.Bool // whether another process has the lock
		bot.OnMessage(nil, func(ctx context.Context, _ *chat.Thread, m *chat.Message) error {
			if other.Load() {
				t.Errorf("%q is handled while another process has the lock", m.Text)
			}
			switch m.Text {
			case "first":
				time.Sleep(61 * time.Second)
			case "long":
				time.Sleep(3 * time.Minute) // its lock lapses
				lock, err := state.AcquireLock(ctx, "test:C1", 10*time.Minute)
				if err != nil || lock == nil {
					t.Errorf("AcquireLock = %v, %v; want the lapsed lock", lock, err)
					return err
				}
				other.Store(true)
				time.AfterFunc(5*time.Second, func() { state.down.Store(true) })
				time.AfterFunc(20*time.Second, func() { state.down.Store(false) })
				time.AfterFunc(time.Minute, func() {
					other.Store(false)
					if err := state.ReleaseLock(context.Background(), lock); err != nil {
						t.Error(err)
					}
				})
			}
			return turns.add(m.Text)
		})
		a.Receive(t.Context(), "test:C1:T1", "first")
		synctest.Wait()
		a.Receive(t.Context(), "test:C1:T2", "long")
		a.Receive(t.Context(), "test:C1:T3", "old")
		time.Sleep(time.Minute)
		a.Receive(t.Context(), "test:C1:T4", "new")
		time.Sleep(10 * time.Minute)
		if got := turns.all(); !slices.Equal(got, []string{"first", "long", "new"}) {
			t.Errorf("turns = %q, want those of the messages that did not expire", got)
		}
		shutdown(t, bot)
	})
}

// A process that crashes leaves its lock behind until it expires. A message
// that comes in before that is answered once it has.
func TestMessageBehindACrashedHolderIsAnswered(t *testing.T) {
	for _, strategy := range queueing {
		t.Run(string(strategy), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a := chattest.New("test")
				bot, state := newBot(t, a, chat.Concurrency{Strategy: strategy, Debounce: time.Second})
				turns := recordTurns(bot)
				if _, err := state.AcquireLock(t.Context(), "test:C1:T1", 30*time.Second); err != nil {
					t.Fatal(err)
				}
				a.Receive(t.Context(), "test:C1:T1", "one")
				a.Receive(t.Context(), "test:C1:T1", "two")
				time.Sleep(time.Minute)
				if got := turns.all(); !slices.Equal(got, []string{"T1: one two"}) {
					t.Errorf("turns = %q, want one for both messages", got)
				}
				shutdown(t, bot)
			})
		})
	}
}

// The store takes the lock but its answer is lost, so nobody knows that the
// lock is theirs.
func TestLockWhoseAnswerWasLostDoesNotBlockItsThread(t *testing.T) {
	for _, strategy := range append(slices.Clone(queueing), chat.Drop) {
		t.Run(string(strategy), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a := chattest.New("test")
				state := &deafLock{StateStore: memory.New()}
				bot, _ := newBotWith(t, a, chat.Config{State: state, OnError: (&errorLog{}).add, Concurrency: chat.Concurrency{Strategy: strategy, Debounce: time.Second}})
				turns := recordTurns(bot)
				a.Receive(t.Context(), "test:C1:T1", "one")
				time.Sleep(time.Minute)
				if got := turns.all(); !slices.Equal(got, []string{"T1: one"}) {
					t.Errorf("turns = %q, want one", got)
				}
				shutdown(t, bot)
			})
		})
	}
}

// Another process handles the message, which must not hold up Shutdown here.
// Nor may this process touch the thread after it.
func TestShutdownDoesNotWaitForAnotherHolder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := chattest.New("test")
		bot, state := newBot(t, a, chat.Concurrency{Strategy: chat.Queue})
		turns := recordTurns(bot)
		lock, err := state.AcquireLock(t.Context(), "test:C1:T1", 10*time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		a.Receive(t.Context(), "test:C1:T1", "one")
		time.Sleep(12 * time.Second)
		start := time.Now()
		shutdown(t, bot)
		if d := time.Since(start); d > 0 {
			t.Errorf("Shutdown took %v", d)
		}
		if err := state.ReleaseLock(t.Context(), lock); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Minute)
		if got := turns.all(); len(got) != 0 {
			t.Errorf("turns after Shutdown = %q", got)
		}
	})
}

// Nor may a message that waits behind another process keep a bot from shutting
// down that still finishes a reply elsewhere.
func TestShutdownTakesUpNoWaitingMessages(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := chattest.New("test")
		bot, state := newBot(t, a, chat.Concurrency{Strategy: chat.Queue})
		var turns callLog
		bot.OnMessage(nil, func(_ context.Context, _ *chat.Thread, m *chat.Message) error {
			time.Sleep(20 * time.Second)
			return turns.add(m.Text)
		})
		if _, err := state.AcquireLock(t.Context(), "test:C1:T1", 12*time.Second); err != nil {
			t.Fatal(err)
		}
		a.Receive(t.Context(), "test:C1:T1", "waiting")
		a.Receive(t.Context(), "test:C1:T2", "running")
		time.Sleep(11 * time.Second)
		if err := bot.Shutdown(t.Context()); err != nil {
			t.Error(err)
		}
		if got := turns.all(); !slices.Equal(got, []string{"running"}) {
			t.Errorf("turns = %q, want only the one that was running", got)
		}
	})
}

// A message that an outage kept waiting past the wait of Debounce does not wait
// again, which could make it expire.
func TestRecoveredMessageDoesNotWaitAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := chattest.New("test")
		bot, state := newBot(t, a, chat.Concurrency{Strategy: chat.Debounce, Debounce: 20 * time.Second, QueueEntryTTL: 25 * time.Second})
		turns := recordTurns(bot)
		if _, err := state.AcquireLock(t.Context(), "test:C1:T1", 38*time.Second); err != nil {
			t.Fatal(err)
		}
		a.Receive(t.Context(), "test:C1:T1", "one")
		time.Sleep(2 * time.Minute)
		if got := turns.all(); !slices.Equal(got, []string{"T1: one"}) {
			t.Errorf("turns = %q, want one", got)
		}
		shutdown(t, bot)
	})
}

// Taking the messages out of the queue takes longer than the lock lasts, and
// another process gets the lock. The messages wait for it.
func TestSlowDequeueDoesNotOutliveTheLock(t *testing.T) {
	for _, strategy := range queueing {
		t.Run(string(strategy), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a := chattest.New("test")
				state := &lapsingDequeue{StateStore: memory.New()}
				bot, _ := newBotWith(t, a, chat.Config{State: state, OnError: (&errorLog{}).add, Concurrency: chat.Concurrency{Strategy: strategy, Debounce: time.Second}})
				var other atomic.Bool // whether another process has the lock
				state.lapsed = func() {
					lock, err := state.AcquireLock(t.Context(), "test:C1:T1", 30*time.Second)
					if err != nil || lock == nil {
						t.Errorf("AcquireLock = %v, %v; want the lapsed lock", lock, err)
						return
					}
					other.Store(true)
					time.AfterFunc(10*time.Second, func() {
						other.Store(false)
						if err := state.ReleaseLock(context.Background(), lock); err != nil {
							t.Error(err)
						}
					})
				}
				var turns callLog
				bot.OnMessage(nil, func(ctx context.Context, _ *chat.Thread, m *chat.Message) error {
					if other.Load() {
						t.Errorf("%q is handled while another process has the lock", m.Text)
					}
					if m.Text == "one" {
						a.Receive(ctx, "test:C1:T1", "two")
						time.Sleep(time.Second)
						state.slow.Store(true)
					}
					return turns.add(m.Text)
				})
				a.Receive(t.Context(), "test:C1:T1", "one")
				time.Sleep(2 * time.Minute)
				if got := turns.all(); !slices.Equal(got, []string{"one", "two"}) {
					t.Errorf("turns = %q, want one for each message", got)
				}
				shutdown(t, bot)
			})
		})
	}
}

// A client of the store may try again by itself when an answer is lost, and
// then finds the record it has just made. The message is still new.
func TestEventIsHandledWhenTheStoresClientTriesAgain(t *testing.T) {
	a := chattest.New("test")
	bot, _ := newBotWith(t, a, chat.Config{State: retryingStore{memory.New()}})
	turns := recordTurns(bot)
	for range 2 {
		if err := a.Host().ProcessMessage(t.Context(), a, "test:C1:T1", &chat.Message{ID: "1", ThreadID: "test:C1:T1", Text: "hi"}); err != nil {
			t.Error(err)
		}
	}
	shutdown(t, bot)
	if got := turns.all(); !slices.Equal(got, []string{"T1: hi"}) {
		t.Errorf("turns = %q, want one", got)
	}
}

// downStore is a state store whose locks and queues fail while it is down, or
// only the method named by failing.
type downStore struct {
	chat.StateStore
	down    atomic.Bool
	failing string
	// subscribed is called before each IsSubscribed, if not nil.
	subscribed func()
}

func (s *downStore) err(op string) error {
	if s.down.Load() && (s.failing == "" || s.failing == op) {
		return errStoreDown
	}
	return nil
}

func (s *downStore) IsSubscribed(ctx context.Context, id string) (bool, error) {
	if s.subscribed != nil {
		s.subscribed()
	}
	if err := s.err("IsSubscribed"); err != nil {
		return false, err
	}
	return s.StateStore.IsSubscribed(ctx, id)
}

func (s *downStore) AcquireLock(ctx context.Context, id string, ttl time.Duration) (*chat.Lock, error) {
	if err := s.err("AcquireLock"); err != nil {
		return nil, err
	}
	return s.StateStore.AcquireLock(ctx, id, ttl)
}

func (s *downStore) ExtendLock(ctx context.Context, lock *chat.Lock, ttl time.Duration) (bool, error) {
	if err := s.err("ExtendLock"); err != nil {
		return false, err
	}
	return s.StateStore.ExtendLock(ctx, lock, ttl)
}

func (s *downStore) ReleaseLock(ctx context.Context, lock *chat.Lock) error {
	if err := s.err("ReleaseLock"); err != nil {
		return err
	}
	return s.StateStore.ReleaseLock(ctx, lock)
}

func (s *downStore) Enqueue(ctx context.Context, id string, e chat.QueueEntry, maxSize int) (int, error) {
	if err := s.err("Enqueue"); err != nil {
		return 0, err
	}
	return s.StateStore.Enqueue(ctx, id, e, maxSize)
}

func (s *downStore) Dequeue(ctx context.Context, id string) (*chat.QueueEntry, error) {
	if err := s.err("Dequeue"); err != nil {
		return nil, err
	}
	return s.StateStore.Dequeue(ctx, id)
}

func (s *downStore) QueueDepth(ctx context.Context, id string) (int, error) {
	if err := s.err("QueueDepth"); err != nil {
		return 0, err
	}
	return s.StateStore.QueueDepth(ctx, id)
}

// silentEnqueue is a downStore that queues the message with the given text and
// goes down for four seconds before it answers. It knows the message again when
// it gets it a second time, unless it forgets.
type silentEnqueue struct {
	downStore
	text    string
	forgets bool
	queued  atomic.Bool
}

func (s *silentEnqueue) Enqueue(ctx context.Context, id string, e chat.QueueEntry, maxSize int) (int, error) {
	if e.Message.Text == s.text && s.queued.Load() && !s.forgets {
		return s.QueueDepth(ctx, id)
	}
	depth, err := s.downStore.Enqueue(ctx, id, e, maxSize)
	if err == nil && e.Message.Text == s.text && s.queued.CompareAndSwap(false, true) {
		s.down.Store(true)
		time.AfterFunc(4*time.Second, func() { s.down.Store(false) })
		return 0, errStoreDown
	}
	return depth, err
}

// silentStore is a state store whose nth call gets no answer for as long as TCP
// may take to give up.
type silentStore struct {
	chat.StateStore
	mu    sync.Mutex
	calls int
	nth   int
	hung  string // the name of the call that hung
}

func (s *silentStore) call(ctx context.Context, op string) error {
	s.mu.Lock()
	s.calls++
	hangs := s.calls == s.nth
	if hangs {
		s.hung = op
	}
	s.mu.Unlock()
	if !hangs {
		return nil
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(15 * time.Minute):
		return errStoreDown
	}
}

func (s *silentStore) which() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.hung
}

func (s *silentStore) IsSubscribed(ctx context.Context, id string) (bool, error) {
	if err := s.call(ctx, "IsSubscribed"); err != nil {
		return false, err
	}
	return s.StateStore.IsSubscribed(ctx, id)
}

func (s *silentStore) AcquireLock(ctx context.Context, id string, ttl time.Duration) (*chat.Lock, error) {
	if err := s.call(ctx, "AcquireLock"); err != nil {
		return nil, err
	}
	return s.StateStore.AcquireLock(ctx, id, ttl)
}

func (s *silentStore) ReleaseLock(ctx context.Context, lock *chat.Lock) error {
	if err := s.call(ctx, "ReleaseLock"); err != nil {
		return err
	}
	return s.StateStore.ReleaseLock(ctx, lock)
}

func (s *silentStore) Get(ctx context.Context, key string) (json.RawMessage, error) {
	if err := s.call(ctx, "Get"); err != nil {
		return nil, err
	}
	return s.StateStore.Get(ctx, key)
}

func (s *silentStore) Set(ctx context.Context, key string, value json.RawMessage, ttl time.Duration) error {
	if err := s.call(ctx, "Set"); err != nil {
		return err
	}
	return s.StateStore.Set(ctx, key, value, ttl)
}

func (s *silentStore) SetIfNotExists(ctx context.Context, key string, value json.RawMessage, ttl time.Duration) (bool, error) {
	if err := s.call(ctx, "SetIfNotExists"); err != nil {
		return false, err
	}
	return s.StateStore.SetIfNotExists(ctx, key, value, ttl)
}

func (s *silentStore) Delete(ctx context.Context, key string) error {
	if err := s.call(ctx, "Delete"); err != nil {
		return err
	}
	return s.StateStore.Delete(ctx, key)
}

func (s *silentStore) Enqueue(ctx context.Context, id string, e chat.QueueEntry, maxSize int) (int, error) {
	if err := s.call(ctx, "Enqueue"); err != nil {
		return 0, err
	}
	return s.StateStore.Enqueue(ctx, id, e, maxSize)
}

func (s *silentStore) Dequeue(ctx context.Context, id string) (*chat.QueueEntry, error) {
	if err := s.call(ctx, "Dequeue"); err != nil {
		return nil, err
	}
	return s.StateStore.Dequeue(ctx, id)
}

func (s *silentStore) QueueDepth(ctx context.Context, id string) (int, error) {
	if err := s.call(ctx, "QueueDepth"); err != nil {
		return 0, err
	}
	return s.StateStore.QueueDepth(ctx, id)
}

// busyLock is a state store that calls locked once somebody has a lock.
type busyLock struct {
	chat.StateStore
	locked func()
}

func (s *busyLock) AcquireLock(ctx context.Context, id string, ttl time.Duration) (*chat.Lock, error) {
	lock, err := s.StateStore.AcquireLock(ctx, id, ttl)
	if lock != nil {
		s.locked()
	}
	return lock, err
}

// deafLock is a state store that loses the answer to the first AcquireLock.
type deafLock struct {
	chat.StateStore
	lost atomic.Bool
}

func (s *deafLock) AcquireLock(ctx context.Context, id string, ttl time.Duration) (*chat.Lock, error) {
	lock, err := s.StateStore.AcquireLock(ctx, id, ttl)
	if s.lost.CompareAndSwap(false, true) {
		return nil, errStoreDown
	}
	return lock, err
}

// lapsingDequeue is a state store in which, once slow is set, one Dequeue
// takes longer than a lock lasts. It calls lapsed before it answers.
type lapsingDequeue struct {
	chat.StateStore
	slow   atomic.Bool
	busy   atomic.Bool
	lapsed func()
}

func (s *lapsingDequeue) Dequeue(ctx context.Context, id string) (*chat.QueueEntry, error) {
	e, err := s.StateStore.Dequeue(ctx, id)
	if e != nil && s.slow.CompareAndSwap(true, false) {
		s.busy.Store(true)
		time.Sleep(45 * time.Second)
		s.busy.Store(false)
		s.lapsed()
	}
	return e, err
}

func (s *lapsingDequeue) ExtendLock(ctx context.Context, lock *chat.Lock, ttl time.Duration) (bool, error) {
	if s.busy.Load() {
		return false, errStoreDown
	}
	return s.StateStore.ExtendLock(ctx, lock, ttl)
}

// retryingStore is a state store whose client makes each SetIfNotExists again,
// because the first answer was lost.
type retryingStore struct{ chat.StateStore }

func (s retryingStore) SetIfNotExists(ctx context.Context, key string, v json.RawMessage, ttl time.Duration) (bool, error) {
	if _, err := s.StateStore.SetIfNotExists(ctx, key, v, ttl); err != nil {
		return false, err
	}
	return s.StateStore.SetIfNotExists(ctx, key, v, ttl)
}
