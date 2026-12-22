package chat_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/chattest"
	"github.com/autonomousminds/chat-go/state/memory"
)

// Events about one message that come in a row, as when a connection is back
// after a while, are handled in that order.
func TestEventsInARowKeepTheirOrder(t *testing.T) {
	const threadID = "test:C1:T1"
	user := chat.Author{UserID: "U1"}
	want := []string{"1", "2", "3"}
	for name, deliver := range map[string]func(a *chattest.Adapter, value string) error{
		"edit": func(a *chattest.Adapter, value string) error {
			if value == "3" {
				a.Host().ProcessMessageDeleted(t.Context(), chat.MessageDeletedEvent{Adapter: a, ThreadID: threadID, MessageID: "m"})
				return nil
			}
			a.Host().ProcessMessageUpdated(t.Context(), a, threadID, &chat.Message{ID: "m", Text: value}, nil)
			return nil
		},
		"reaction": func(a *chattest.Adapter, value string) error {
			return a.Host().ProcessReaction(t.Context(), chat.ReactionEvent{Adapter: a, ThreadID: threadID, MessageID: "m", RawEmoji: value, User: user, DeliveryID: value})
		},
		"action": func(a *chattest.Adapter, value string) error {
			return a.Host().ProcessAction(t.Context(), chat.ActionEvent{Adapter: a, ThreadID: threadID, MessageID: "m", Value: value, User: user})
		},
		"command": func(a *chattest.Adapter, value string) error {
			return a.Host().ProcessSlashCommand(t.Context(), chat.SlashCommandEvent{Adapter: a, ChannelID: "test:C1", Text: value, User: user})
		},
		"event": func(a *chattest.Adapter, value string) error {
			a.Host().ProcessEvent(t.Context(), &chat.InstallationEvent{Adapter: a, ID: value})
			return nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			for range 20 { // the scheduler might get it right by chance
				synctest.Test(t, func(t *testing.T) {
					a := chattest.New("test")
					bot, _ := newBot(t, a, chat.Concurrency{})
					log := &callLog{}
					// Work that takes a while, less each time.
					unit := 100 * time.Millisecond
					if name == "event" {
						unit = time.Millisecond // these wait for a moment only
					}
					add := func(value string) error {
						time.Sleep(time.Duration('4'-value[0]) * unit)
						log.add(value)
						return nil
					}
					bot.OnMessageUpdated(func(_ context.Context, _ *chat.Thread, m, _ *chat.Message) error { return add(m.Text) })
					bot.OnMessageDeleted(func(context.Context, *chat.MessageDeletedEvent) error { return add("3") })
					bot.OnReaction("", func(_ context.Context, e *chat.ReactionEvent) error { return add(e.RawEmoji) })
					bot.OnAction("", func(_ context.Context, e *chat.ActionEvent) error { return add(e.Value) })
					bot.OnSlashCommand("", func(_ context.Context, e *chat.SlashCommandEvent) error { return add(e.Text) })
					chat.On(bot, func(_ context.Context, e *chat.InstallationEvent) error { return add(e.ID) })
					for _, value := range want {
						if err := deliver(a, value); err != nil {
							t.Fatal(err)
						}
					}
					shutdown(t, bot)
					if got := log.all(); !slices.Equal(got, want) {
						t.Errorf("handled %q, want %q", got, want)
					}
				})
			}
		})
	}
}

// A handler that takes long holds up the next event about its message for a
// second, those behind that one stay in order, and other messages do not wait.
func TestSlowEventHandlerDoesNotBlockTheNext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := chattest.New("test")
		bot, _ := newBot(t, a, chat.Concurrency{})
		log := &callLog{}
		start := time.Now()
		bot.OnMessageUpdated(func(_ context.Context, _ *chat.Thread, m, _ *chat.Message) error {
			log.add(fmt.Sprintf("%s %s after %v", m.ID, m.Text, time.Since(start)))
			time.Sleep(time.Minute)
			return nil
		})
		for _, text := range []string{"1", "2", "3"} {
			a.Host().ProcessMessageUpdated(t.Context(), a, "test:C1:T1", &chat.Message{ID: "slow", Text: text}, nil)
		}
		synctest.Wait()
		a.Host().ProcessMessageUpdated(t.Context(), a, "test:C1:T1", &chat.Message{ID: "other", Text: "1"}, nil)
		time.Sleep(2 * time.Minute)
		shutdown(t, bot)
		want := []string{"slow 1 after 0s", "other 1 after 0s", "slow 2 after 1s", "slow 3 after 2s"}
		if got := log.all(); !slices.Equal(got, want) {
			t.Errorf("handled %q, want %q", got, want)
		}
	})
}

// Messages behind one that is stuck keep their order once they stop waiting.
func TestMessagesBehindAStuckOneKeepTheirOrder(t *testing.T) {
	for range 20 {
		synctest.Test(t, func(t *testing.T) {
			a := chattest.New("test")
			bot, _ := newBotWith(t, a, chat.Config{
				Concurrency: chat.Concurrency{Strategy: chat.Queue},
				LockScope: func(_ context.Context, _ chat.Adapter, threadID, _ string, _ bool) (chat.LockScope, error) {
					if threadID == "test:C1:T1" {
						time.Sleep(time.Hour)
					}
					return chat.LockThread, nil
				},
			})
			turns := recordTurns(bot)
			a.Receive(t.Context(), "test:C1:T1", "stuck")
			for _, text := range []string{"one", "two", "three"} {
				a.Receive(t.Context(), "test:C1:T2", text)
			}
			time.Sleep(time.Minute)
			if got, want := turns.all(), []string{"T2: one", "T2: two three"}; !slices.Equal(got, want) {
				t.Errorf("turns = %q, want %q", got, want)
			}
			time.Sleep(time.Hour)
			shutdown(t, bot)
		})
	}
}

// Messages that wait for a free place under MaxConcurrent get it in the order
// they came in, and one that gives up does not keep a place.
func TestMaxConcurrentKeepsTheOrder(t *testing.T) {
	for range 100 { // the scheduler mostly gets it right
		synctest.Test(t, func(t *testing.T) {
			a := chattest.New("test")
			bot, _ := newBot(t, a, chat.Concurrency{Strategy: chat.Concurrent, MaxConcurrent: 1})
			turns := recordTurns(bot)
			want := []string{"T1: 1", "T1: 2", "T1: 3", "T1: 4", "T1: 5"}
			for i := range 4 {
				a.Receive(t.Context(), "test:C1:T1", fmt.Sprint(i+1))
			}
			synctest.Wait()
			ctx, cancel := context.WithTimeout(t.Context(), time.Millisecond)
			defer cancel()
			if err := a.Host().HandleMessage(ctx, a, "test:C1:T1", &chat.Message{}); !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("HandleMessage = %v, want DeadlineExceeded", err)
			}
			a.Receive(t.Context(), "test:C1:T1", "5")
			shutdown(t, bot)
			if got := turns.all(); !slices.Equal(got, want) {
				t.Errorf("turns = %q, want %q", got, want)
			}
		})
	}
}

// A state store that fails once, at whatever call, costs no message its
// answer. It may only fail to record a new message: the platform sends that
// one again.
func TestMessagesSurviveAFailedStoreCall(t *testing.T) {
	for _, strategy := range []chat.Strategy{chat.Drop, chat.Queue, chat.Debounce, chat.Burst, chat.Concurrent} {
		t.Run(string(strategy), func(t *testing.T) {
			for n, failed := 1, "none yet"; failed != ""; n++ {
				synctest.Test(t, func(t *testing.T) {
					store := &faultyStore{StateStore: memory.New(), failAt: n}
					a := chattest.New("test")
					bot, _ := newBotWith(t, a, chat.Config{
						State: store, OnError: (&errorLog{}).add,
						Concurrency: chat.Concurrency{Strategy: strategy, DropNewestWhenFull: true},
					})
					handled := &callLog{}
					bot.OnMessage(nil, func(_ context.Context, th *chat.Thread, m *chat.Message) error {
						for _, m := range append(slices.Clone(th.Skipped()), m) {
							handled.add(m.Text)
						}
						time.Sleep(100 * time.Millisecond)
						return nil
					})
					for _, text := range []string{"one", "two"} {
						before := store.failedCall()
						m := a.Receive(t.Context(), "test:C1:T1", text)
						if f := store.failedCall(); f != before && f == "SetIfNotExists dedupe:test:C1:"+m.ID {
							a.Redeliver(t.Context(), m)
						}
						if strategy == chat.Drop {
							time.Sleep(10 * time.Second) // it drops what comes during a turn
						} else {
							time.Sleep(50 * time.Millisecond)
						}
					}
					time.Sleep(time.Minute)
					shutdown(t, bot)
					failed = store.failedCall()
					// Under Concurrent the second does not wait for the first.
					if got := slices.Sorted(slices.Values(handled.all())); !slices.Equal(got, []string{"one", "two"}) {
						t.Errorf("after call %d, %q, failed: handled %q", n, failed, got)
					}
				})
			}
		})
	}
}

// A message is handled once when the store queued it but its answer got lost,
// so that the Chat queues it again.
func TestMessageQueuedTwiceIsHandledOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := chattest.New("test")
		bot, _ := newBotWith(t, a, chat.Config{
			State: &lostAnswerStore{StateStore: memory.New()}, OnError: (&errorLog{}).add,
			Concurrency: chat.Concurrency{Strategy: chat.Debounce, Debounce: 5 * time.Second},
		})
		turns := recordTurns(bot)
		a.Receive(t.Context(), "test:C1:T1", "one")
		time.Sleep(time.Minute)
		shutdown(t, bot)
		if got := turns.all(); !slices.Equal(got, []string{"T1: one"}) {
			t.Errorf("turns = %q", got)
		}
	})
}

// The second try to queue a message pushes no other out of a full queue.
func TestMessageQueuedTwiceKeepsTheOthers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := chattest.New("test")
		store := &lostAnswerStore{StateStore: memory.New(), lost: true}
		bot, _ := newBotWith(t, a, chat.Config{
			State: store, OnError: (&errorLog{}).add,
			Concurrency: chat.Concurrency{Strategy: chat.Queue, MaxQueueSize: 2, DropNewestWhenFull: true},
		})
		turns := &callLog{}
		bot.OnMessage(nil, func(_ context.Context, th *chat.Thread, m *chat.Message) error {
			for _, m := range append(slices.Clone(th.Skipped()), m) {
				turns.add(m.Text)
			}
			time.Sleep(10 * time.Second)
			return nil
		})
		a.Receive(t.Context(), "test:C1:T1", "one")
		synctest.Wait()
		a.Receive(t.Context(), "test:C1:T1", "two")
		synctest.Wait()
		store.lost = false
		a.Receive(t.Context(), "test:C1:T1", "three")
		time.Sleep(time.Minute)
		shutdown(t, bot)
		if got := turns.all(); !slices.Equal(got, []string{"one", "two", "three"}) {
			t.Errorf("handled %q", got)
		}
	})
}

// While the store loses its answers, no more than one message goes with them.
func TestFailedDequeueRisksOneMessage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := chattest.New("test")
		// It goes down during the first turn, which takes 100 ms.
		store := &leakyStore{StateStore: memory.New(), down: time.Now().Add(50 * time.Millisecond)}
		bot, _ := newBotWith(t, a, chat.Config{State: store, OnError: (&errorLog{}).add, Concurrency: chat.Concurrency{Strategy: chat.Queue}})
		turns := recordTurns(bot)
		a.Receive(t.Context(), "test:C1:T1", "one")
		synctest.Wait()
		for _, text := range []string{"two", "three", "four"} {
			a.Receive(t.Context(), "test:C1:T1", text)
		}
		time.Sleep(time.Minute)
		shutdown(t, bot)
		if got := turns.all(); !slices.Equal(got, []string{"T1: one", "T1: three four"}) {
			t.Errorf("turns = %q", got)
		}
	})
}

// leakyStore loses the answers to the calls about its queues for a second from down on.
type leakyStore struct {
	chat.StateStore
	down time.Time
}

func (s *leakyStore) isDown() bool {
	d := time.Since(s.down)
	return d >= 0 && d < time.Second
}

func (s *leakyStore) Dequeue(ctx context.Context, id string) (*chat.QueueEntry, error) {
	e, err := s.StateStore.Dequeue(ctx, id)
	if s.isDown() {
		return nil, errStore
	}
	return e, err
}

func (s *leakyStore) QueueDepth(ctx context.Context, id string) (int, error) {
	if s.isDown() {
		return 0, errStore
	}
	return s.StateStore.QueueDepth(ctx, id)
}

// lostAnswerStore reports its first Enqueue as failed, though it was made.
type lostAnswerStore struct {
	chat.StateStore
	lost bool
}

func (s *lostAnswerStore) Enqueue(ctx context.Context, id string, e chat.QueueEntry, maxSize int) (int, error) {
	n, err := s.StateStore.Enqueue(ctx, id, e, maxSize)
	if !s.lost {
		s.lost = true
		return 0, errStore
	}
	return n, err
}
