package chat_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/card"
	"github.com/autonomousminds/chat-go/state/memory"
)

// Whatever single call to the state store fails, and whether or not the store
// had done its part by then, an event has all its effects, and has them once.
// The platform was told that the event arrived, so it does not come again.
func TestOneStoreFailureLosesNoEvent(t *testing.T) {
	const threadID = "test:C1:T1"
	tests := []struct {
		name string
		cfg  chat.Config
		// prepare returns what happens while the store fails.
		prepare func(t *testing.T, bot *chat.Chat, a *fullAdapter) (event func() error)
		want    []string
	}{
		{
			name: "press of a button with a callback",
			prepare: func(t *testing.T, bot *chat.Chat, a *fullAdapter) func() error {
				c := &card.Card{Children: []card.Child{card.Actions{card.Button{ID: "ok", Value: "v", CallbackURL: "https://example.com/button"}}}}
				if _, err := thread(t, bot, threadID).Post(t.Context(), chat.CardMessage(c)); err != nil {
					t.Fatal(err)
				}
				press := chat.ActionEvent{Adapter: a, ThreadID: threadID, ActionID: "ok", Value: button(postedCard(a.Adapter), 0, 0).Value}
				return func() error { return a.Host().ProcessAction(t.Context(), press) }
			},
			want: []string{"called back /button", "pressed v"},
		},
		{
			name: "submission of a modal",
			prepare: func(t *testing.T, _ *chat.Chat, a *fullAdapter) func() error {
				id := openModal(t, a, threadID)
				return func() error {
					resp, err := a.Host().ProcessModalSubmit(t.Context(), chat.ModalSubmitEvent{Adapter: a, ContextID: id, CallbackID: "form"})
					if resp.Action != chat.ModalPush {
						t.Errorf("the platform is told to %q the modal", resp.Action)
					}
					return err
				}
			},
			want: []string{"called back /modal", "submitted from " + threadID},
		},
		{
			name: "closing of a modal",
			prepare: func(t *testing.T, _ *chat.Chat, a *fullAdapter) func() error {
				id := openModal(t, a, threadID)
				return func() error {
					a.Host().ProcessModalClose(t.Context(), chat.ModalCloseEvent{Adapter: a, ContextID: id, CallbackID: "form"})
					return nil
				}
			},
			want: []string{"closed from " + threadID},
		},
		{
			name: "message in a history",
			prepare: func(t *testing.T, _ *chat.Chat, a *fullAdapter) func() error {
				return func() error { a.Receive(t.Context(), threadID, "hi"); return nil }
			},
			want: []string{"message hi with history hi"},
		},
		{
			name: "message that takes the lock",
			cfg:  chat.Config{OnLockConflict: func(context.Context, string, *chat.Message) chat.LockConflict { return chat.ForceLock }},
			prepare: func(t *testing.T, _ *chat.Chat, a *fullAdapter) func() error {
				if _, err := a.Host().State().AcquireLock(t.Context(), threadID, time.Minute); err != nil {
					t.Fatal(err)
				}
				return func() error { a.Receive(t.Context(), threadID, "hi"); return nil }
			},
			want: []string{"message hi with history hi"},
		},
	}
	for _, tt := range tests {
		for _, lost := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, answer lost %t", tt.name, lost), func(t *testing.T) {
				for n, more := 1, true; more; n++ {
					synctest.Test(t, func(t *testing.T) {
						state := &oneFailure{StateStore: memory.New(), lost: lost}
						var got callLog
						cfg := tt.cfg
						cfg.State, cfg.OnError = state, (&errorLog{}).add
						cfg.HTTPClient = &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
							got.add("called back " + r.URL.Path)
							return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
						})}
						a := newFullAdapter()
						a.TraitsValue = chat.Traits{PersistThreadHistory: true}
						bot, _ := newFullBot(t, a, cfg)
						recordEvents(bot, state, &got)
						event := tt.prepare(t, bot, a)
						state.arm(n)
						if err := event(); err != nil {
							t.Errorf("the event failed: %v", err)
						}
						shutdown(t, bot)
						failed := state.failedCall()
						if calls := slices.Sorted(slices.Values(got.all())); !slices.Equal(calls, tt.want) {
							t.Errorf("failure of call %d, %s:\ngot  %q\nwant %q", n, failed, calls, tt.want)
						}
						more = failed != ""
					})
				}
			})
		}
	}
}

// A press of Stop reaches a handler that runs in another process, whatever call
// to the state store fails.
func TestOneStoreFailureDoesNotKeepATurnGoing(t *testing.T) {
	const threadID = "test:C1:T1"
	for n, more := 1, true; more; n++ {
		synctest.Test(t, func(t *testing.T) {
			state := &oneFailure{StateStore: memory.New()}
			newBot := func() (*chat.Chat, *fullAdapter) {
				a := newFullAdapter()
				a.TraitsValue = chat.Traits{TurnCancellation: true}
				bot, _ := newFullBot(t, a, chat.Config{State: state, OnError: (&errorLog{}).add})
				return bot, a
			}
			busy, a := newBot()
			other, _ := newBot()
			var stopped bool
			busy.OnMessage(nil, func(ctx context.Context, _ *chat.Thread, _ *chat.Message) error {
				select {
				case <-ctx.Done():
					stopped = errors.Is(context.Cause(ctx), chat.ErrTurnAborted)
				case <-time.After(time.Minute):
				}
				return ctx.Err()
			})
			state.arm(n)
			a.Receive(t.Context(), threadID, "hi")
			time.Sleep(3 * time.Second)
			if err := other.AbortTurn(t.Context(), threadID); err != nil {
				t.Errorf("AbortTurn: %v", err)
			}
			time.Sleep(2 * time.Minute) // a handler that is not stopped ends by itself
			shutdown(t, busy)
			shutdown(t, other)
			if !stopped {
				t.Errorf("failure of call %d, %s: the handler was not stopped", n, state.failedCall())
			}
			// The calls after these only watch for the stop, or clean up.
			more = state.failedCall() != "" && n < 12
		})
	}
}

// openModal opens a modal from a press in threadID and returns its context ID.
func openModal(t *testing.T, a *fullAdapter, threadID string) string {
	t.Helper()
	if err := a.Host().HandleAction(t.Context(), chat.ActionEvent{Adapter: a, ThreadID: threadID, ActionID: "open", TriggerID: "tr"}); err != nil {
		t.Fatal(err)
	}
	return a.modals[len(a.modals)-1].contextID
}

// recordEvents has bot note in log what its handlers get.
func recordEvents(bot *chat.Chat, state chat.StateStore, log *callLog) {
	bot.OnAction("open", func(_ context.Context, e *chat.ActionEvent) error {
		_, err := e.OpenModal(&card.Modal{CallbackID: "form", CallbackURL: "https://example.com/modal"})
		return err
	})
	bot.OnAction("ok", func(_ context.Context, e *chat.ActionEvent) error { return log.add("pressed " + e.Value) })
	bot.OnModalSubmit("form", func(_ context.Context, e *chat.ModalSubmitEvent) (chat.ModalResponse, error) {
		next := &card.Modal{CallbackID: "next", CallbackURL: "https://example.com/next"}
		return chat.ModalResponse{Action: chat.ModalPush, Modal: next}, log.add("submitted from " + e.RelatedThread.ID())
	})
	bot.OnModalClose("form", func(_ context.Context, e *chat.ModalCloseEvent) error {
		return log.add("closed from " + e.RelatedThread.ID())
	})
	bot.OnMessage(nil, func(ctx context.Context, th *chat.Thread, m *chat.Message) error {
		history, err := chat.ThreadHistory(ctx, state, th.ID(), 0)
		if err != nil { // it was this call that failed
			history, _ = chat.ThreadHistory(ctx, state, th.ID(), 0)
		}
		var texts []string
		for _, h := range history {
			texts = append(texts, h.Text)
		}
		return log.add("message " + m.Text + " with history " + strings.Join(texts, " "))
	})
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// oneFailure is a state store of which one call fails: the nth after arm(n).
// If lost is set, the store has made that call, but its answer gets lost.
type oneFailure struct {
	chat.StateStore
	lost bool

	mu     sync.Mutex
	armed  bool
	left   int
	failed string
}

func (s *oneFailure) arm(n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.armed, s.left = true, n
}

func (s *oneFailure) failedCall() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.failed
}

func failOnce[T any](s *oneFailure, name string, call func() (T, error)) (T, error) {
	s.mu.Lock()
	fails := false
	if s.armed {
		s.left--
		fails = s.left == 0
	}
	if fails {
		s.failed = name
	}
	s.mu.Unlock()
	if !fails {
		return call()
	}
	if s.lost {
		_, _ = call()
	}
	var none T
	return none, errStore
}

func (s *oneFailure) Get(ctx context.Context, key string) (json.RawMessage, error) {
	return failOnce(s, "Get "+key, func() (json.RawMessage, error) { return s.StateStore.Get(ctx, key) })
}

func (s *oneFailure) Set(ctx context.Context, key string, v json.RawMessage, ttl time.Duration) error {
	_, err := failOnce(s, "Set "+key, func() (any, error) { return nil, s.StateStore.Set(ctx, key, v, ttl) })
	return err
}

func (s *oneFailure) SetIfNotExists(ctx context.Context, key string, v json.RawMessage, ttl time.Duration) (bool, error) {
	return failOnce(s, "SetIfNotExists "+key, func() (bool, error) { return s.StateStore.SetIfNotExists(ctx, key, v, ttl) })
}

func (s *oneFailure) Delete(ctx context.Context, key string) error {
	_, err := failOnce(s, "Delete "+key, func() (any, error) { return nil, s.StateStore.Delete(ctx, key) })
	return err
}

func (s *oneFailure) List(ctx context.Context, key string) ([]json.RawMessage, error) {
	return failOnce(s, "List "+key, func() ([]json.RawMessage, error) { return s.StateStore.List(ctx, key) })
}

func (s *oneFailure) AppendToList(ctx context.Context, key string, v json.RawMessage, maxLen int, ttl time.Duration) error {
	_, err := failOnce(s, "AppendToList "+key, func() (any, error) { return nil, s.StateStore.AppendToList(ctx, key, v, maxLen, ttl) })
	return err
}

func (s *oneFailure) ForceReleaseLock(ctx context.Context, id string) error {
	_, err := failOnce(s, "ForceReleaseLock "+id, func() (any, error) { return nil, s.StateStore.ForceReleaseLock(ctx, id) })
	return err
}
