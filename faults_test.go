package chat_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/card"
	"github.com/autonomousminds/chat-go/state/memory"
)

// TestStoreFailuresAreReported runs scenarios again and again, each time with
// another call to the state store failing. Every failure must reach the
// caller or OnError.
func TestStoreFailuresAreReported(t *testing.T) {
	// Failures that change nothing for the user are only logged: a marker
	// that is left behind expires by itself, and a lock is extended again.
	logged := []string{
		"Set active-turn:test:C1:T1", "Get active-turn:test:C1:T1", "Get abort-turn:test:C1:T1", "Delete active-turn:test:C1:T1",
		"Delete modal-context",
	}
	scenarios := map[string]struct {
		cfg chat.Config
		run func(t *testing.T, bot *chat.Chat, a *fullAdapter) error
	}{
		"drop":     {chat.Config{}, receive},
		"queue":    {chat.Config{Concurrency: chat.Concurrency{Strategy: chat.Queue, DropNewestWhenFull: true}}, receiveTwo},
		"debounce": {chat.Config{Concurrency: chat.Concurrency{Strategy: chat.Debounce, Debounce: 2 * time.Millisecond}}, receiveTwo},
		"burst":    {chat.Config{Concurrency: chat.Concurrency{Strategy: chat.Burst, Debounce: 2 * time.Millisecond}}, receiveTwo},
		"force": {chat.Config{OnLockConflict: func(context.Context, string, *chat.Message) chat.LockConflict { return chat.ForceLock }},
			func(t *testing.T, bot *chat.Chat, a *fullAdapter) error {
				if _, err := a.Host().State().AcquireLock(t.Context(), "test:C1:T1", time.Minute); err != nil {
					return err
				}
				return receive(t, bot, a)
			}},
		"events": {chat.Config{}, func(t *testing.T, bot *chat.Chat, a *fullAdapter) error {
			return errors.Join(
				a.Host().ProcessReaction(t.Context(), chat.ReactionEvent{Adapter: a, DeliveryID: "1"}),
				a.Host().ProcessSlashCommand(t.Context(), chat.SlashCommandEvent{Adapter: a, DeliveryID: "1"}),
				a.Host().ProcessAction(t.Context(), chat.ActionEvent{Adapter: a, DeliveryID: "1"}),
			)
		}},
		"callback": {chat.Config{}, func(t *testing.T, bot *chat.Chat, a *fullAdapter) error {
			c := &card.Card{Children: []card.Child{card.Actions{card.Button{ID: "ok", CallbackURL: a.receiver}}}}
			if _, err := thread(t, bot, "test:C1:T1").Post(t.Context(), chat.CardMessage(c)); err != nil {
				return err
			}
			press := chat.ActionEvent{Adapter: a, ThreadID: "test:C1:T1", ActionID: "ok", Value: button(postedCard(a.Adapter), 0, 0).Value}
			return errors.Join(a.Host().HandleAction(t.Context(), press), a.Host().HandleAction(t.Context(), press))
		}},
		"modal": {chat.Config{}, func(t *testing.T, bot *chat.Chat, a *fullAdapter) error {
			for _, submit := range []bool{true, false} {
				if err := a.Host().HandleAction(t.Context(), chat.ActionEvent{Adapter: a, ThreadID: "test:C1:T1", ActionID: "open", TriggerID: "tr"}); err != nil {
					return err
				}
				id := a.modals[len(a.modals)-1].contextID
				if !submit {
					a.Host().ProcessModalClose(t.Context(), chat.ModalCloseEvent{Adapter: a, ContextID: id})
				} else if _, err := a.Host().ProcessModalSubmit(t.Context(), chat.ModalSubmitEvent{Adapter: a, ContextID: id}); err != nil {
					return err
				}
			}
			return nil
		}},
		"thread": {chat.Config{}, func(t *testing.T, bot *chat.Chat, _ *fullAdapter) error {
			th := thread(t, bot, "test:C1:T1")
			var v map[string]int
			_, stateErr := th.State(t.Context(), &v)
			_, subscribedErr := th.IsSubscribed(t.Context())
			_, historyErr := th.FetchMessages(t.Context(), chat.FetchOptions{})
			_, sendErr := th.Post(t.Context(), chat.Text("hi"))
			for _, err := range th.Messages(t.Context()) {
				historyErr = errors.Join(historyErr, err)
			}
			return errors.Join(stateErr, subscribedErr, historyErr, sendErr, th.Refresh(t.Context()),
				th.SetState(t.Context(), v), th.MergeState(t.Context(), map[string]any{"a": 1}),
				th.Subscribe(t.Context()), th.Unsubscribe(t.Context()), bot.AbortTurn(t.Context(), th.ID()))
		}},
	}
	for name, sc := range scenarios {
		t.Run(name, func(t *testing.T) {
			for n, more := 1, true; more; n++ {
				synctest.Test(t, func(t *testing.T) {
					store := &faultyStore{StateStore: memory.New(), failAt: n}
					errs := &errorLog{}
					a := newFullAdapter()
					a.receiver = "https://example.com/callback"
					a.TraitsValue = chat.Traits{PersistThreadHistory: true, TurnCancellation: true}
					cfg := sc.cfg
					cfg.State, cfg.OnError = store, errs.add
					cfg.HTTPClient = &http.Client{Transport: roundTrip(func(*http.Request) (*http.Response, error) {
						return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
					})}
					bot, _ := newFullBot(t, a, cfg)
					bot.OnMessage(nil, func(context.Context, *chat.Thread, *chat.Message) error {
						time.Sleep(time.Millisecond)
						return nil
					})
					bot.OnAction("open", func(_ context.Context, e *chat.ActionEvent) error {
						_, err := e.OpenModal(&card.Modal{CallbackURL: a.receiver})
						return err
					})
					err := sc.run(t, bot, a)
					shutdown(t, bot)
					failed := store.failedCall()
					if failed == "" {
						if n < 3 {
							t.Fatalf("the scenario only made %d calls", n-1)
						}
						more = false
						return
					}
					if all := errors.Join(append(errs.all(), err)...); !errors.Is(all, errStore) && !slices.ContainsFunc(logged, func(l string) bool { return len(failed) >= len(l) && failed[:len(l)] == l }) {
						t.Errorf("nobody heard of the failure of call %d, %s; reported: %v", n, failed, all)
					}
				})
			}
		})
	}
}

func receive(t *testing.T, _ *chat.Chat, a *fullAdapter) error {
	a.Receive(t.Context(), "test:C1:T1", "hi")
	return nil
}

func receiveTwo(t *testing.T, bot *chat.Chat, a *fullAdapter) error {
	a.Receive(t.Context(), "test:C1:T1", "one")
	return receive(t, bot, a)
}

// faultyStore fails the call with number failAt.
type faultyStore struct {
	chat.StateStore
	failAt int

	mu     sync.Mutex
	calls  int
	failed string
}

func (s *faultyStore) failedCall() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.failed
}

func (s *faultyStore) fault(op, key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.calls++; s.calls != s.failAt {
		return nil
	}
	s.failed = op + " " + key
	return errStore
}

func (s *faultyStore) Get(ctx context.Context, key string) (json.RawMessage, error) {
	if err := s.fault("Get", key); err != nil {
		return nil, err
	}
	return s.StateStore.Get(ctx, key)
}

func (s *faultyStore) Set(ctx context.Context, key string, v json.RawMessage, ttl time.Duration) error {
	if err := s.fault("Set", key); err != nil {
		return err
	}
	return s.StateStore.Set(ctx, key, v, ttl)
}

func (s *faultyStore) SetIfNotExists(ctx context.Context, key string, v json.RawMessage, ttl time.Duration) (bool, error) {
	if err := s.fault("SetIfNotExists", key); err != nil {
		return false, err
	}
	return s.StateStore.SetIfNotExists(ctx, key, v, ttl)
}

func (s *faultyStore) Delete(ctx context.Context, key string) error {
	if err := s.fault("Delete", key); err != nil {
		return err
	}
	return s.StateStore.Delete(ctx, key)
}

func (s *faultyStore) AppendToList(ctx context.Context, key string, v json.RawMessage, maxLen int, ttl time.Duration) error {
	if err := s.fault("AppendToList", key); err != nil {
		return err
	}
	return s.StateStore.AppendToList(ctx, key, v, maxLen, ttl)
}

func (s *faultyStore) List(ctx context.Context, key string) ([]json.RawMessage, error) {
	if err := s.fault("List", key); err != nil {
		return nil, err
	}
	return s.StateStore.List(ctx, key)
}

func (s *faultyStore) Subscribe(ctx context.Context, id string) error {
	if err := s.fault("Subscribe", id); err != nil {
		return err
	}
	return s.StateStore.Subscribe(ctx, id)
}

func (s *faultyStore) Unsubscribe(ctx context.Context, id string) error {
	if err := s.fault("Unsubscribe", id); err != nil {
		return err
	}
	return s.StateStore.Unsubscribe(ctx, id)
}

func (s *faultyStore) IsSubscribed(ctx context.Context, id string) (bool, error) {
	if err := s.fault("IsSubscribed", id); err != nil {
		return false, err
	}
	return s.StateStore.IsSubscribed(ctx, id)
}

func (s *faultyStore) AcquireLock(ctx context.Context, id string, ttl time.Duration) (*chat.Lock, error) {
	if err := s.fault("AcquireLock", id); err != nil {
		return nil, err
	}
	return s.StateStore.AcquireLock(ctx, id, ttl)
}

func (s *faultyStore) ReleaseLock(ctx context.Context, l *chat.Lock) error {
	if err := s.fault("ReleaseLock", l.ID); err != nil {
		return err
	}
	return s.StateStore.ReleaseLock(ctx, l)
}

func (s *faultyStore) ForceReleaseLock(ctx context.Context, id string) error {
	if err := s.fault("ForceReleaseLock", id); err != nil {
		return err
	}
	return s.StateStore.ForceReleaseLock(ctx, id)
}

func (s *faultyStore) Enqueue(ctx context.Context, id string, e chat.QueueEntry, maxSize int) (int, error) {
	if err := s.fault("Enqueue", id); err != nil {
		return 0, err
	}
	return s.StateStore.Enqueue(ctx, id, e, maxSize)
}

func (s *faultyStore) Dequeue(ctx context.Context, id string) (*chat.QueueEntry, error) {
	if err := s.fault("Dequeue", id); err != nil {
		return nil, err
	}
	return s.StateStore.Dequeue(ctx, id)
}

func (s *faultyStore) QueueDepth(ctx context.Context, id string) (int, error) {
	if err := s.fault("QueueDepth", id); err != nil {
		return 0, err
	}
	return s.StateStore.QueueDepth(ctx, id)
}
