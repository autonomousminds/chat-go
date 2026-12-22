package chat_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/card"
	"github.com/autonomousminds/chat-go/chattest"
	"github.com/autonomousminds/chat-go/state/memory"
)

func TestButtonCallbackURL(t *testing.T) {
	ctx := t.Context()
	receiver := newReceiver(t)
	a := chattest.New("test")
	bot, _ := newBot(t, a, chat.Concurrency{})
	seen := make(chan string, 4)
	bot.OnAction("ok", func(_ context.Context, e *chat.ActionEvent) error {
		seen <- e.Value
		return nil
	})
	c := &card.Card{Children: []card.Child{
		card.Text{Content: "Deploy?"},
		card.Section{card.Actions{
			card.Button{ID: "ok", Label: "OK", Value: "build-7", CallbackURL: receiver.URL},
			card.Button{ID: "no", Label: "No", Value: "plain"},
		}},
	}}
	th, err := bot.Thread("test:C1:T1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := th.Post(ctx, chat.CardMessage(c)); err != nil {
		t.Fatal(err)
	}
	if b := button(c, 1, 0); b.Value != "build-7" || b.CallbackURL == "" {
		t.Errorf("Post changed the caller's card: %+v", b)
	}
	posted := postedCard(a)
	token := button(posted, 1, 0).Value
	if button(posted, 1, 0).CallbackURL != "" || !strings.HasPrefix(token, "__cb:") {
		t.Errorf("posted button = %+v, want a token for its value and no URL", button(posted, 1, 0))
	}
	if v := button(posted, 1, 1).Value; v != "plain" {
		t.Errorf("value of the other button = %q", v)
	}

	press := func(threadID, actionID string) string {
		a.Host().ProcessAction(ctx, chat.ActionEvent{
			Adapter: a, ThreadID: threadID, MessageID: "m1", ActionID: actionID, Value: token,
			Values: map[string]string{"why": "tested"}, User: chat.Author{UserID: "U1", UserName: "ann"},
		})
		if actionID != "ok" {
			return ""
		}
		return <-seen
	}
	// A token is only good for its own button in its own thread.
	press("test:C1:T1", "no")
	if v := press("test:C1:T2", "ok"); v != token {
		t.Errorf("value in another thread = %q", v)
	}
	if v := press("test:C1:T1", "ok"); v != "build-7" {
		t.Errorf("handler got value %q, want the button's own", v)
	}
	// A second press gets the value too but does not call back again.
	if v := press("test:C1:T1", "ok"); v != "build-7" {
		t.Errorf("handler got value %q for the second press, want the button's own", v)
	}
	shutdown(t, bot)

	calls := receiver.received()
	if len(calls) != 1 {
		t.Fatalf("callback URL called %d times, want once: %v", len(calls), calls)
	}
	id, _ := calls[0]["receipt"].(string)
	delete(calls[0], "receipt")
	want := map[string]any{
		"type": "action", "actionId": "ok", "value": "build-7", "threadId": "test:C1:T1", "messageId": "m1",
		"values": map[string]any{"why": "tested"}, "user": map[string]any{"id": "U1", "name": "ann"},
	}
	if !reflect.DeepEqual(calls[0], want) {
		t.Errorf("payload = %v\nwant %v", calls[0], want)
	}

	for name, args := range map[string][3]string{
		"another URL":    {id, "https://example.com", "test:C1:T1"},
		"another thread": {id, receiver.URL, "test:C1:T2"},
		"unknown":        {"00000000-0000-4000-8000-000000000000", receiver.URL, "test:C1:T1"},
		"malformed":      {"../x", receiver.URL, "test:C1:T1"},
	} {
		if r, err := bot.CallbackReceipt(ctx, args[0], args[1], args[2]); r != nil || err != nil {
			t.Errorf("receipt for %s = %v, %v; want nil", name, r, err)
		}
	}
	r, err := bot.CallbackReceipt(ctx, id, receiver.URL, "test:C1:T1")
	if err != nil || r == nil || r.User.ID != "U1" || r.Value != "build-7" || r.Values["why"] != "tested" {
		t.Fatalf("receipt = %+v, %v", r, err)
	}
	for _, id := range []string{id, "malformed"} {
		if err := bot.DeleteCallbackReceipt(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	if r, _ := bot.CallbackReceipt(ctx, id, receiver.URL, "test:C1:T1"); r != nil {
		t.Error("the deleted receipt is still there")
	}
}

func TestDoubleClickCallsBackOnce(t *testing.T) {
	receiver := newReceiver(t)
	a := chattest.New("test")
	bot, _ := newBot(t, a, chat.Concurrency{})
	var mu sync.Mutex
	var values []string
	bot.OnAction("ok", func(_ context.Context, e *chat.ActionEvent) error {
		mu.Lock()
		defer mu.Unlock()
		values = append(values, e.Value)
		return nil
	})
	c := &card.Card{Children: []card.Child{card.Actions{card.Button{ID: "ok", Value: "v", CallbackURL: receiver.URL}}}}
	if _, err := thread(t, bot, "test:C1:T1").Post(t.Context(), chat.CardMessage(c)); err != nil {
		t.Fatal(err)
	}
	token := button(postedCard(a), 0, 0).Value
	for range 20 {
		a.Host().ProcessAction(t.Context(), chat.ActionEvent{Adapter: a, ThreadID: "test:C1:T1", ActionID: "ok", Value: token})
	}
	shutdown(t, bot)
	if want := slices.Repeat([]string{"v"}, 20); !slices.Equal(values, want) {
		t.Errorf("handlers got %q", values)
	}
	if n := len(receiver.received()); n != 1 {
		t.Errorf("callback URL called %d times, want once", n)
	}
}

func TestCallbackSurvivesAFailedCleanup(t *testing.T) {
	receiver := newReceiver(t)
	a := chattest.New("test")
	errs := &errorLog{}
	bot, _ := newBotWith(t, a, chat.Config{State: noDelete{memory.New()}, OnError: errs.add})
	c := &card.Card{Children: []card.Child{card.Actions{card.Button{ID: "ok", CallbackURL: receiver.URL}}}}
	if _, err := thread(t, bot, "test:C1:T1").Post(t.Context(), chat.CardMessage(c)); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		a.Host().ProcessAction(t.Context(), chat.ActionEvent{Adapter: a, ThreadID: "test:C1:T1", ActionID: "ok", Value: button(postedCard(a), 0, 0).Value})
	}
	shutdown(t, bot)
	if n, got := len(receiver.received()), errs.all(); n != 1 || len(got) != 1 || !errors.Is(got[0], errStore) {
		t.Errorf("callback URL called %d times, reported %v; want one call and the store's error", n, got)
	}
}

func TestChannelCallbackWorksInTheThreadItStarts(t *testing.T) {
	receiver := newReceiver(t)
	a := chattest.New("test")
	bot, _ := newBot(t, a, chat.Concurrency{})
	ch, err := bot.Channel("test:C1")
	if err != nil {
		t.Fatal(err)
	}
	c := &card.Card{Children: []card.Child{card.Actions{card.Button{ID: "ok", CallbackURL: receiver.URL}}}}
	if _, err := ch.Post(t.Context(), chat.CardMessage(c)); err != nil {
		t.Fatal(err)
	}
	a.Host().ProcessAction(t.Context(), chat.ActionEvent{Adapter: a, ThreadID: "test:C1:T9", ActionID: "ok", Value: button(postedCard(a), 0, 0).Value})
	shutdown(t, bot)
	if n := len(receiver.received()); n != 1 {
		t.Errorf("callback URL called %d times, want once", n)
	}
}

// Chat.Thread takes a channel's ID too, and posting there starts a thread.
func TestCallbackPostedAtTheTopLevel(t *testing.T) {
	for _, id := range []string{"test:C1", "test:C1:"} {
		receiver := newReceiver(t)
		a := chattest.New("test")
		bot, _ := newBot(t, a, chat.Concurrency{})
		c := &card.Card{Children: []card.Child{card.Actions{card.Button{ID: "ok", CallbackURL: receiver.URL}}}}
		if _, err := thread(t, bot, id).Post(t.Context(), chat.CardMessage(c)); err != nil {
			t.Fatal(err)
		}
		a.Host().ProcessAction(t.Context(), chat.ActionEvent{Adapter: a, ThreadID: "test:C1:T9", ActionID: "ok", Value: button(postedCard(a), 0, 0).Value})
		shutdown(t, bot)
		if n := len(receiver.received()); n != 1 {
			t.Errorf("%s: callback URL called %d times, want once", id, n)
		}
	}
}

// OpenDM returns a thread without a message; a press names one.
func TestCallbackInAnOpenedDM(t *testing.T) {
	receiver := newReceiver(t)
	a := newFullAdapter()
	bot, _ := newFullBot(t, a, chat.Config{})
	dm, err := bot.OpenDM(t.Context(), "test", "U1")
	if err != nil {
		t.Fatal(err)
	}
	c := &card.Card{Children: []card.Child{card.Actions{card.Button{ID: "ok", CallbackURL: receiver.URL}}}}
	if _, err := dm.Post(t.Context(), chat.CardMessage(c)); err != nil {
		t.Fatal(err)
	}
	a.Host().ProcessAction(t.Context(), chat.ActionEvent{
		Adapter: a, ThreadID: "test:DU1:T9", MessageID: "secret", Ephemeral: true, ActionID: "ok",
		Value:       button(postedCard(a.Adapter), 0, 0).Value,
		MultiValues: map[string][]string{"days": {"mon", "tue"}},
	})
	shutdown(t, bot)
	calls := receiver.received()
	if len(calls) != 1 {
		t.Fatalf("callback URL called %d times, want once", len(calls))
	}
	if id, ok := calls[0]["messageId"]; ok {
		t.Errorf("the callback has the ID of an ephemeral message: %v", id)
	}
	if got := fmt.Sprint(calls[0]["multiValues"]); got != "map[days:[mon tue]]" {
		t.Errorf("multiValues = %s", got)
	}
}

func TestCallbackFailuresAreReported(t *testing.T) {
	refusing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "not today", http.StatusTeapot)
	}))
	defer refusing.Close()
	tests := []struct {
		name, url string
		state     chat.StateStore
		want      string
		again     bool // the button can be pressed again
	}{
		{name: "refused", url: refusing.URL + "/secret", want: "HTTP 418: not today"},
		{name: "unreachable", url: "http://127.0.0.1:1/secret", want: "calling back 127.0.0.1:1"},
		{name: "not a URL", url: "://secret", want: "an invalid URL"},
		{name: "no receipt", url: refusing.URL, state: failingStore{memory.New(), "chat:callback-receipt:"}, want: "storing the callback receipt", again: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := chattest.New("test")
			errs := &errorLog{}
			bot, state := newBotWith(t, a, chat.Config{OnError: errs.add, State: tt.state})
			th, _ := bot.Thread("test:C1:T1")
			c := &card.Card{Children: []card.Child{card.Actions{card.Button{ID: "ok", CallbackURL: tt.url}}}}
			if _, err := th.Post(t.Context(), chat.CardMessage(c)); err != nil {
				t.Fatal(err)
			}
			token := button(postedCard(a), 0, 0).Value
			a.Host().ProcessAction(t.Context(), chat.ActionEvent{Adapter: a, ThreadID: "test:C1:T1", ActionID: "ok", Value: token})
			shutdown(t, bot)
			got := errs.all()
			if len(got) == 0 || !strings.Contains(got[len(got)-1].Error(), tt.want) {
				t.Fatalf("reported %v, want %q at last", got, tt.want)
			}
			if strings.Contains(errors.Join(got...).Error(), "secret") {
				t.Errorf("an error shows the URL: %v", got)
			}
			left, err := state.Get(t.Context(), "chat:callback:"+strings.TrimPrefix(token, "__cb:"))
			if err != nil || (left != nil) != tt.again {
				t.Errorf("token left in the store: %s, %v", left, err)
			}
			claim, err := state.Get(t.Context(), "chat:callback-pressed:"+strings.TrimPrefix(token, "__cb:"))
			if err != nil || (claim == nil) != tt.again {
				t.Errorf("claim left in the store: %s, %v", claim, err)
			}
		})
	}
}

// The token of a pressed button can outlive the press, when deleting it failed,
// here or in a process that runs an earlier version.
func TestCallbackIsMadeOnceThoughItsTokenIsLeft(t *testing.T) {
	receiver := newReceiver(t)
	a := chattest.New("test")
	bot, state := newBotWith(t, a, chat.Config{})
	c := &card.Card{Children: []card.Child{card.Actions{card.Button{ID: "ok", CallbackURL: receiver.URL}}}}
	if _, err := thread(t, bot, "test:C1:T1").Post(t.Context(), chat.CardMessage(c)); err != nil {
		t.Fatal(err)
	}
	value := button(postedCard(a), 0, 0).Value
	token := strings.TrimPrefix(value, "__cb:")
	stored, err := state.Get(t.Context(), "chat:callback:"+token)
	if err != nil {
		t.Fatal(err)
	}
	if err := state.Set(t.Context(), "chat:callback-pressed:"+token, stored, time.Hour); err != nil {
		t.Fatal(err)
	}
	a.Host().ProcessAction(t.Context(), chat.ActionEvent{Adapter: a, ThreadID: "test:C1:T1", ActionID: "ok", Value: value})
	shutdown(t, bot)
	if calls := receiver.received(); len(calls) != 0 {
		t.Errorf("the pressed button called back again: %v", calls)
	}
}

// Shutdown gives up while the receipt is being stored.
func TestCallbackCutShortCanBePressedAgain(t *testing.T) {
	a := chattest.New("test")
	state := &stuckReceipt{StateStore: memory.New(), stuck: make(chan struct{})}
	errs := &errorLog{}
	bot, _ := newBotWith(t, a, chat.Config{State: state, OnError: errs.add})
	c := &card.Card{Children: []card.Child{card.Actions{card.Button{ID: "ok", CallbackURL: "https://example.com"}}}}
	if _, err := thread(t, bot, "test:C1:T1").Post(t.Context(), chat.CardMessage(c)); err != nil {
		t.Fatal(err)
	}
	token := button(postedCard(a), 0, 0).Value
	a.Host().ProcessAction(t.Context(), chat.ActionEvent{Adapter: a, ThreadID: "test:C1:T1", ActionID: "ok", Value: token})
	<-state.stuck
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := bot.Shutdown(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Shutdown = %v", err)
	}
	shutdown(t, bot) // waits for the callback
	left, err := state.Get(t.Context(), "chat:callback:"+strings.TrimPrefix(token, "__cb:"))
	if err != nil || left == nil {
		t.Errorf("token = %s, %v; want it back in the store after %v", left, err, errs.all())
	}
}

func TestPostFailsWhenACallbackCannotBeStored(t *testing.T) {
	a := chattest.New("test")
	bot, _ := newBotWith(t, a, chat.Config{State: failingStore{memory.New(), "chat:callback:"}})
	th, _ := bot.Thread("test:C1:T1")
	c := &card.Card{Children: []card.Child{card.Actions{card.Button{ID: "ok", CallbackURL: "https://example.com"}}}}
	if _, err := th.Post(t.Context(), chat.CardMessage(c)); !errors.Is(err, errStore) || len(a.Posts()) != 0 {
		t.Errorf("Post = %v with %d messages out, want the store's error and none", err, len(a.Posts()))
	}
}

func TestModalCallbackURL(t *testing.T) {
	ctx := t.Context()
	receiver := newReceiver(t)
	a := newFullAdapter()
	bot, _ := newFullBot(t, a, chat.Config{})
	bot.OnAction("open", func(_ context.Context, e *chat.ActionEvent) error {
		_, err := e.OpenModal(&card.Modal{CallbackID: "form", CallbackURL: receiver.URL})
		return err
	})
	bot.OnModalSubmit("form", func(_ context.Context, e *chat.ModalSubmitEvent) (chat.ModalResponse, error) {
		if e.Values["name"] == "" {
			return chat.ModalResponse{Action: chat.ModalErrors, Errors: map[string]string{"name": "required"}}, nil
		}
		if e.RelatedThread == nil || e.RelatedThread.ID() != "test:C1:T1" {
			t.Errorf("related thread = %v", e.RelatedThread)
		}
		return chat.ModalResponse{}, nil
	})
	if err := a.Host().HandleAction(ctx, chat.ActionEvent{Adapter: a, ThreadID: "test:C1:T1", MessageID: "m1", ActionID: "open", TriggerID: "tr"}); err != nil {
		t.Fatal(err)
	}
	contextID := a.modals[0].contextID
	for _, name := range []string{"", "Ann", "Ann"} { // refused, accepted, delivered again
		if _, err := a.Host().ProcessModalSubmit(ctx, chat.ModalSubmitEvent{
			Adapter: a, CallbackID: "form", ContextID: contextID, Values: map[string]string{"name": name}, User: chat.Author{UserID: "U1"},
		}); err != nil {
			t.Fatal(err)
		}
		if name == "Ann" {
			break
		}
	}
	shutdown(t, bot)
	want := []map[string]any{{"type": "modal_submit", "callbackId": "form", "values": map[string]any{"name": "Ann"}, "user": map[string]any{"id": "U1"}}}
	if got := receiver.received(); !reflect.DeepEqual(got, want) {
		t.Errorf("received %v\nwant %v", got, want)
	}
}

func TestFollowUpModalsHaveTheirOwnCallbacks(t *testing.T) {
	ctx := t.Context()
	first, second := newReceiver(t), newReceiver(t)
	a := newFullAdapter()
	bot, _ := newFullBot(t, a, chat.Config{})
	bot.OnAction("open", func(_ context.Context, e *chat.ActionEvent) error {
		_, err := e.OpenModal(&card.Modal{CallbackID: "one", CallbackURL: first.URL})
		return err
	})
	bot.OnModalSubmit("one", func(context.Context, *chat.ModalSubmitEvent) (chat.ModalResponse, error) {
		return chat.ModalResponse{Action: chat.ModalUpdate, Modal: &card.Modal{CallbackID: "two", CallbackURL: second.URL}}, nil
	})
	bot.OnModalSubmit("two", func(_ context.Context, e *chat.ModalSubmitEvent) (chat.ModalResponse, error) {
		if e.Values["again"] == "" {
			return chat.ModalResponse{}, nil
		}
		return chat.ModalResponse{Action: chat.ModalPush, Modal: &card.Modal{CallbackID: "two", CallbackURL: second.URL}}, nil
	})
	host := a.Host()
	if err := host.HandleAction(ctx, chat.ActionEvent{Adapter: a, ActionID: "open", TriggerID: "tr"}); err != nil {
		t.Fatal(err)
	}
	submit := func(contextID, callbackID, again string) error {
		_, err := host.ProcessModalSubmit(ctx, chat.ModalSubmitEvent{Adapter: a, CallbackID: callbackID, ContextID: contextID, Values: map[string]string{"again": again}})
		return err
	}
	id := a.modals[0].contextID
	if err := errors.Join(submit(id, "one", ""), submit(id, "two", "yes"), submit(id, "two", "")); err != nil {
		t.Fatal(err)
	}
	if err := submit("", "one", ""); err == nil {
		t.Error("a follow-up callback that cannot be made was accepted")
	}
	shutdown(t, bot)
	if a, b := len(first.received()), len(second.received()); a != 1 || b != 2 {
		t.Errorf("%d calls for the first modal and %d for the next two, want 1 and 2", a, b)
	}
}

// postedCard returns the card of the bot's first message.
func postedCard(a *chattest.Adapter) *card.Card {
	return a.Posts()[0].Message.Body.(chat.CardBody).Card
}

// button returns a button of the card's child, which is a row of actions or
// a section starting with one.
func button(c *card.Card, child, i int) card.Button {
	row, ok := c.Children[child].(card.Actions)
	if !ok {
		row = c.Children[child].(card.Section)[0].(card.Actions)
	}
	return row[i].(card.Button)
}

// receiver is a server that records the JSON posted to it.
type receiver struct {
	*httptest.Server
	mu    sync.Mutex
	calls []map[string]any
}

func newReceiver(t *testing.T) *receiver {
	r := &receiver{}
	r.Server = httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		var v map[string]any
		if err := json.Unmarshal(body, &v); err != nil || req.Method != http.MethodPost || req.Header.Get("Content-Type") != "application/json" {
			t.Errorf("%s with body %q: %v", req.Method, body, err)
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		r.calls = append(r.calls, v)
	}))
	t.Cleanup(r.Close)
	return r
}

func (r *receiver) received() []map[string]any {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls
}

var errStore = errors.New("store is down")

// noDelete is a state store that cannot delete.
type noDelete struct{ chat.StateStore }

func (noDelete) Delete(context.Context, string) error { return errStore }

// failingStore cannot set keys with the given prefix.
type failingStore struct {
	chat.StateStore
	prefix string
}

func (s failingStore) Set(ctx context.Context, key string, v json.RawMessage, ttl time.Duration) error {
	if strings.HasPrefix(key, s.prefix) {
		return errStore
	}
	return s.StateStore.Set(ctx, key, v, ttl)
}

// stuckReceipt is a state store that never finishes storing a receipt, and
// like one on a network does nothing under a cancelled context.
type stuckReceipt struct {
	chat.StateStore
	stuck chan struct{}
}

func (s *stuckReceipt) Set(ctx context.Context, key string, value json.RawMessage, ttl time.Duration) error {
	if strings.HasPrefix(key, "chat:callback-receipt:") {
		close(s.stuck)
		<-ctx.Done()
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return s.StateStore.Set(ctx, key, value, ttl)
}
