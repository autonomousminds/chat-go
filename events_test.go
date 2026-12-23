package chat_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/card"
	"github.com/autonomousminds/chat-go/chattest"
	"github.com/autonomousminds/chat-go/markdown"
	"github.com/autonomousminds/chat-go/state/memory"
)

func TestEventsReachTheirHandlers(t *testing.T) {
	ctx := t.Context()
	a := newFullAdapter()
	bot, _ := newFullBot(t, a, chat.Config{Telemetry: &recordingTelemetry{}})
	calls := &callLog{}
	bot.OnReaction(chat.EmojiPizza, func(_ context.Context, e *chat.ReactionEvent) error { return calls.add("pizza in " + e.Thread.ID()) })
	bot.OnReaction(":custom:", func(context.Context, *chat.ReactionEvent) error { return calls.add("custom") })
	bot.OnReaction("", func(context.Context, *chat.ReactionEvent) error { return calls.add("any reaction") })
	bot.OnSlashCommand("/deploy", func(_ context.Context, e *chat.SlashCommandEvent) error {
		return calls.add("deploy " + e.Text + " in " + e.Channel.ID())
	})
	bot.OnSlashCommand("rollback", func(context.Context, *chat.SlashCommandEvent) error { return calls.add("rollback") })
	bot.OnMessageUpdated(func(_ context.Context, th *chat.Thread, m, previous *chat.Message) error {
		return calls.add("updated " + previous.Text + " to " + m.Text + " in " + th.ID())
	})
	bot.OnMessageDeleted(func(_ context.Context, e *chat.MessageDeletedEvent) error { return calls.add("deleted " + e.MessageID) })
	chat.On(bot, func(_ context.Context, e *chat.InstallationEvent) error { return calls.add("installed by " + e.UserID) })
	chat.On(bot, func(_ context.Context, e chat.Event) error { return calls.add("event of " + e.EventAdapter().Name()) })

	me := chat.Author{UserID: "UBOT", IsMe: true}
	host := a.Host()
	for _, e := range []chat.ReactionEvent{{Emoji: chat.EmojiPizza}, {RawEmoji: ":custom:"}, {Emoji: chat.EmojiPizza, User: me}} {
		e.Adapter, e.ThreadID = a, "test:C1:T1"
		host.ProcessReaction(ctx, e)
	}
	for _, e := range []chat.SlashCommandEvent{{Command: "/deploy", Text: "staging"}, {Command: "rollback"}, {Command: "/unknown"}, {Command: "/deploy", User: me}} {
		e.Adapter, e.ChannelID = a, "test:C1"
		host.ProcessSlashCommand(ctx, e)
	}
	host.ProcessMessageUpdated(ctx, a, "test:C1:T1", &chat.Message{Text: "new"}, &chat.Message{Text: "old"})
	host.ProcessMessageUpdated(ctx, a, "test:C1:T1", &chat.Message{Author: me}, nil)
	host.ProcessMessageDeleted(ctx, chat.MessageDeletedEvent{Adapter: a, MessageID: "m1"})
	host.ProcessAction(ctx, chat.ActionEvent{Adapter: a, User: me})
	if err := host.HandleAction(ctx, chat.ActionEvent{Adapter: a, User: me}); err != nil {
		t.Error(err)
	}
	for _, e := range []chat.Event{
		&chat.InstallationEvent{Adapter: a, UserID: "U1"},
		&chat.MemberJoinedChannelEvent{Adapter: a},
	} {
		host.ProcessEvent(ctx, e)
	}
	shutdown(t, bot)
	want := append(slices.Repeat([]string{"event of test"}, 2),
		"any reaction", "any reaction", "custom", "deleted m1", "deploy staging in test:C1", "installed by U1",
		"pizza in test:C1:T1", "rollback", "updated old to new in test:C1:T1")
	if got := calls.sorted(); !slices.Equal(got, sorted(want)) {
		t.Errorf("got  %q\nwant %q", got, sorted(want))
	}
}

// Many people have a skin tone set for all their reactions.
func TestReactionWithASkinTone(t *testing.T) {
	r := chat.NewEmojiResolver(nil)
	for _, tt := range []struct {
		key   chat.Emoji // what the handler is for
		emoji chat.Emoji
		raw   string
	}{
		{"raised_hand", r.FromSlack("raised_hand::skin-tone-3"), "raised_hand::skin-tone-3"}, // has no name of its own here
		{"✋", r.FromUnicode("✋🏽"), "✋🏽"},
		{"+1", r.FromSlack("+1::skin-tone-3"), "+1::skin-tone-3"},
		{"👍", r.FromUnicode("👍🏽"), "👍🏽"},
		{"👍🏽", r.FromUnicode("👍🏽"), "👍🏽"},
	} {
		a := chattest.New("test")
		bot, _ := newBot(t, a, chat.Concurrency{})
		calls := &callLog{}
		bot.OnReaction(tt.key, func(_ context.Context, e *chat.ReactionEvent) error { return calls.add(e.RawEmoji) })
		if err := a.Host().ProcessReaction(t.Context(), chat.ReactionEvent{Adapter: a, ThreadID: "test:C1:T1", Emoji: tt.emoji, RawEmoji: tt.raw}); err != nil {
			t.Fatal(err)
		}
		shutdown(t, bot)
		if got := calls.all(); !slices.Equal(got, []string{tt.raw}) {
			t.Errorf("OnReaction(%q) got %q for %q", tt.key, got, tt.raw)
		}
	}
}

func TestHandlerErrorsStopTheEvent(t *testing.T) {
	ctx := t.Context()
	errHandler := errors.New("handler failed")
	a := newFullAdapter()
	errs := &errorLog{}
	bot, _ := newFullBot(t, a, chat.Config{OnError: errs.add})
	later := func() error { t.Error("a handler ran after one failed"); return nil }
	bot.OnReaction("", func(context.Context, *chat.ReactionEvent) error { return errHandler })
	bot.OnReaction("", func(context.Context, *chat.ReactionEvent) error { return later() })
	bot.OnAction("", func(context.Context, *chat.ActionEvent) error { return errHandler })
	bot.OnAction("", func(context.Context, *chat.ActionEvent) error { return later() })
	bot.OnSlashCommand("", func(context.Context, *chat.SlashCommandEvent) error { return errHandler })
	bot.OnSlashCommand("", func(context.Context, *chat.SlashCommandEvent) error { return later() })
	bot.OnMessageUpdated(func(context.Context, *chat.Thread, *chat.Message, *chat.Message) error { return errHandler })
	bot.OnMessageUpdated(func(context.Context, *chat.Thread, *chat.Message, *chat.Message) error { return later() })
	bot.OnMessageDeleted(func(context.Context, *chat.MessageDeletedEvent) error { return errHandler })
	bot.OnMessageDeleted(func(context.Context, *chat.MessageDeletedEvent) error { return later() })
	bot.OnModalClose("", func(context.Context, *chat.ModalCloseEvent) error { return errHandler })
	bot.OnModalClose("", func(context.Context, *chat.ModalCloseEvent) error { return later() })
	chat.On(bot, func(context.Context, chat.Event) error { return errHandler })
	chat.On(bot, func(context.Context, chat.Event) error { return later() })
	host := a.Host()
	host.ProcessReaction(ctx, chat.ReactionEvent{Adapter: a})
	host.ProcessAction(ctx, chat.ActionEvent{Adapter: a})
	host.ProcessSlashCommand(ctx, chat.SlashCommandEvent{Adapter: a})
	host.ProcessMessageUpdated(ctx, a, "test:C1:T1", &chat.Message{}, nil)
	host.ProcessMessageDeleted(ctx, chat.MessageDeletedEvent{Adapter: a})
	host.ProcessModalClose(ctx, chat.ModalCloseEvent{Adapter: a})
	host.ProcessEvent(ctx, &chat.InstallationEvent{Adapter: a})
	shutdown(t, bot)
	got := errs.all()
	for _, err := range got {
		if !errors.Is(err, errHandler) {
			t.Error(err)
		}
	}
	if len(got) != 7 {
		t.Errorf("OnError got %d errors, want 7", len(got))
	}
}

func TestModals(t *testing.T) {
	ctx := t.Context()
	a := newFullAdapter()
	bot, _ := newFullBot(t, a, chat.Config{})
	errStop := errors.New("no")
	open := func(m *card.Modal, opener interface {
		OpenModal(*card.Modal) (string, error)
	}) error {
		_, err := opener.OpenModal(m)
		return err
	}
	bot.OnAction("edit", func(_ context.Context, e *chat.ActionEvent) error { return open(&card.Modal{CallbackID: "form"}, e) })
	bot.OnSlashCommand("/edit", func(_ context.Context, e *chat.SlashCommandEvent) error {
		return open(&card.Modal{CallbackID: "form"}, e)
	})
	var submits, closes []string
	bot.OnModalSubmit("form", func(_ context.Context, e *chat.ModalSubmitEvent) (chat.ModalResponse, error) {
		from := "nowhere"
		if e.RelatedChannel != nil {
			from = e.RelatedChannel.ID()
		}
		if e.RelatedThread != nil {
			from = e.RelatedThread.ID()
		}
		if e.RelatedMessage != nil {
			from += " " + e.RelatedMessage.Text
		}
		submits = append(submits, from)
		return chat.ModalResponse{Action: chat.ModalAction(e.Values["action"])}, nil
	})
	bot.OnModalSubmit("form", func(context.Context, *chat.ModalSubmitEvent) (chat.ModalResponse, error) {
		return chat.ModalResponse{Action: chat.ModalClear}, nil
	})
	bot.OnModalSubmit("broken", func(context.Context, *chat.ModalSubmitEvent) (chat.ModalResponse, error) {
		return chat.ModalResponse{}, errStop
	})
	bot.OnModalClose("form", func(_ context.Context, e *chat.ModalCloseEvent) error {
		closes = append(closes, e.RelatedThread.ID())
		return nil
	})
	host := a.Host()
	press := func() string {
		if err := host.HandleAction(ctx, chat.ActionEvent{Adapter: a, ThreadID: "test:C1:T1", MessageID: "m1", ActionID: "edit", TriggerID: "tr"}); err != nil {
			t.Fatal(err)
		}
		return a.modals[len(a.modals)-1].contextID
	}
	submit := func(contextID, action string) chat.ModalAction {
		t.Helper()
		resp, err := host.ProcessModalSubmit(ctx, chat.ModalSubmitEvent{Adapter: a, CallbackID: "form", ContextID: contextID, Values: map[string]string{"action": action}})
		if err != nil {
			t.Fatal(err)
		}
		return resp.Action
	}
	id := press()
	if got := submit(id, "update"); got != chat.ModalUpdate {
		t.Errorf("response = %q, want the first handler's", got)
	}
	// The modal is still open, so where it came from is still known; the
	// second handler answers when the first has nothing to say.
	if got := submit(id, ""); got != chat.ModalClear {
		t.Errorf("response = %q, want the second handler's", got)
	}
	submit(id, "")
	closing := press()
	host.ProcessModalClose(ctx, chat.ModalCloseEvent{Adapter: a, CallbackID: "form", ContextID: closing})
	if _, err := host.ProcessModalSubmit(ctx, chat.ModalSubmitEvent{Adapter: a, CallbackID: "broken"}); !errors.Is(err, errStop) {
		t.Errorf("failing submit handler: error = %v", err)
	}
	// It opens its modal in the background, so nothing reads a.modals until the
	// bot has shut down.
	host.ProcessSlashCommand(ctx, chat.SlashCommandEvent{Adapter: a, ChannelID: "test:C2", Command: "/edit", TriggerID: "tr"})
	shutdown(t, bot)
	if want := []string{"test:C1:T1 fetched", "test:C1:T1 fetched", "nowhere"}; !slices.Equal(submits, want) {
		t.Errorf("submitted from %q, want %q", submits, want)
	}
	if !slices.Equal(closes, []string{"test:C1:T1"}) {
		t.Errorf("closed from %q", closes)
	}
	if len(a.modals) != 3 {
		t.Errorf("%d modals opened, want 3", len(a.modals))
	}
}

func TestOpenModalErrors(t *testing.T) {
	full, broken, plain := newFullAdapter(), newFullAdapter(), chattest.New("test")
	fullBot, _ := newFullBot(t, full, chat.Config{})
	plainBot, _ := newBot(t, plain, chat.Concurrency{})
	storeBot, _ := newFullBot(t, broken, chat.Config{State: failingStore{memory.New(), "modal-context:"}})
	for name, tt := range map[string]struct {
		bot     *chat.Chat
		adapter interface {
			chat.Adapter
			Host() chat.Host
		}
		trigger string
		want    string
	}{
		"no trigger ID": {fullBot, full, "", "needs a trigger ID"},
		"no modals":     {plainBot, plain, "tr", "not supported"},
		"store is down": {storeBot, broken, "tr", "store is down"},
	} {
		t.Run(name, func(t *testing.T) {
			var got error
			tt.bot.OnAction(name, func(_ context.Context, e *chat.ActionEvent) error { _, got = e.OpenModal(&card.Modal{}); return nil })
			if err := tt.adapter.Host().HandleAction(t.Context(), chat.ActionEvent{Adapter: tt.adapter, ActionID: name, TriggerID: tt.trigger}); err != nil {
				t.Fatal(err)
			}
			if got == nil || !strings.Contains(got.Error(), tt.want) {
				t.Errorf("OpenModal = %v, want an error with %q", got, tt.want)
			}
		})
	}
	if _, err := (&chat.ActionEvent{Adapter: full}).OpenModal(&card.Modal{}); !errors.Is(err, chat.ErrNotSupported) {
		t.Errorf("event made by hand: %v", err)
	}
	if _, err := (&chat.SlashCommandEvent{}).OpenModal(&card.Modal{}); !errors.Is(err, chat.ErrNotSupported) {
		t.Errorf("command made by hand: %v", err)
	}
}

func TestCorruptModalContextIsAnError(t *testing.T) {
	a := newFullAdapter()
	_, state := newFullBot(t, a, chat.Config{})
	for i, stored := range []string{`"text"`, `{"thread":{"adapterName":"gone"}}`, `{"channel":{"adapterName":"gone"}}`, `{"thread":{"adapterName":"test","id":"test:C1:T1"},"message":"text"}`} {
		if err := state.Set(t.Context(), "modal-context:test:x", json.RawMessage(stored), time.Hour); err != nil {
			t.Fatal(err)
		}
		if _, err := a.Host().ProcessModalSubmit(t.Context(), chat.ModalSubmitEvent{Adapter: a, ContextID: "x"}); err == nil {
			t.Errorf("context %d was accepted", i)
		}
	}
}

func TestOptionsLoad(t *testing.T) {
	a := chattest.New("test")
	bot, _ := newBot(t, a, chat.Concurrency{})
	bot.OnOptionsLoad("city", func(_ context.Context, e *chat.OptionsLoadEvent) ([]chat.OptionGroup, error) {
		if e.Query == "fail" {
			return nil, errPlatform
		}
		if e.Query == "" {
			return nil, nil
		}
		return []chat.OptionGroup{{Label: "cities"}}, nil
	})
	bot.OnOptionsLoad("", func(context.Context, *chat.OptionsLoadEvent) ([]chat.OptionGroup, error) {
		return []chat.OptionGroup{{Label: "fallback"}}, nil
	})
	for _, tt := range []struct {
		action, query, want string
		err                 error
	}{
		{"city", "ber", "cities", nil}, {"city", "", "fallback", nil}, {"other", "", "fallback", nil}, {"city", "fail", "", errPlatform},
	} {
		groups, err := a.Host().ProcessOptionsLoad(t.Context(), chat.OptionsLoadEvent{Adapter: a, ActionID: tt.action, Query: tt.query})
		label := ""
		if len(groups) > 0 {
			label = groups[0].Label
		}
		if label != tt.want || !errors.Is(err, tt.err) {
			t.Errorf("%s %q: %q, %v; want %q, %v", tt.action, tt.query, label, err, tt.want, tt.err)
		}
	}
	quiet := chattest.New("test")
	newBot(t, quiet, chat.Concurrency{})
	if groups, err := quiet.Host().ProcessOptionsLoad(t.Context(), chat.OptionsLoadEvent{Adapter: a}); groups != nil || err != nil {
		t.Errorf("without handlers: %v, %v", groups, err)
	}
}

// An adapter that looked for a mention knows better than the text.
func TestMentionDecidedByTheAdapter(t *testing.T) {
	a := chattest.New("test")
	bot, _ := newBot(t, a, chat.Concurrency{})
	mentions := 0
	bot.OnMention(func(context.Context, *chat.Thread, *chat.Message) error { mentions++; return nil })
	if err := a.Host().HandleMessage(t.Context(), a, "test:C1:T1", &chat.Message{Text: "ask @bot", MentionChecked: true}); err != nil {
		t.Fatal(err)
	}
	if mentions != 0 {
		t.Error("the text overruled the adapter")
	}
}

func TestMentionDetection(t *testing.T) {
	tests := []struct {
		text string
		want bool
	}{
		{"@bot hi", true}, {"hi @BOT", true}, {"hi @bot!", true}, {"(@bot)", true}, {"@bot's", true},
		{"@UBOT hi", true}, {"<@UBOT> hi", true}, {"<@ubot>", true}, {"<@!UBOT> hi", true},
		{"bot", false}, {"me@bot.com", false}, {"@bottom", false}, {"@bot-two", false}, {"@bo", false}, {"@", false}, {"", false},
		{"<@UOTHER>", false}, {"@bots and @bot", true}, {"a@bot @bot", true}, {"@élan @bot", true},
	}
	a := chattest.New("test")
	bot, _ := newBot(t, a, chat.Concurrency{})
	var mentioned bool
	bot.OnMention(func(context.Context, *chat.Thread, *chat.Message) error { mentioned = true; return nil })
	for _, tt := range tests {
		mentioned = false
		if err := a.Host().HandleMessage(t.Context(), a, "test:C1:T1", &chat.Message{Text: tt.text}); err != nil {
			t.Fatal(err)
		}
		if mentioned != tt.want {
			t.Errorf("%q: mention = %v, want %v", tt.text, mentioned, tt.want)
		}
	}
}

func TestBotNameComesFromTheConfigWhenTheAdapterHasNone(t *testing.T) {
	a := chattest.New("test")
	a.BotName = ""
	bot, _ := newBot(t, a, chat.Concurrency{})
	mentioned := false
	bot.OnMention(func(context.Context, *chat.Thread, *chat.Message) error { mentioned = true; return nil })
	if err := a.Host().HandleMessage(t.Context(), a, "test:C1:T1", &chat.Message{Text: "@bot"}); err != nil || !mentioned {
		t.Errorf("mentioned = %v, %v", mentioned, err)
	}
}

func TestIdentity(t *testing.T) {
	a := chattest.New("test")
	bot, _ := newBotWith(t, a, chat.Config{Identity: func(_ context.Context, adapter string, m *chat.Message) (string, error) {
		if m.Author.UserID == "U2" {
			return "", errPlatform
		}
		return adapter + "/" + m.Author.UserID, nil
	}})
	var got []string
	bot.OnMessage(nil, func(_ context.Context, _ *chat.Thread, m *chat.Message) error {
		got = append(got, m.UserKey)
		return nil
	})
	for _, m := range []chat.Message{{Author: chat.Author{UserID: "U1"}}, {Author: chat.Author{UserID: "U2"}}, {UserKey: "known"}} {
		if err := a.Host().HandleMessage(t.Context(), a, "test:C1:T1", &m); err != nil {
			t.Fatal(err)
		}
	}
	if !slices.Equal(got, []string{"test/U1", "", "known"}) {
		t.Errorf("user keys = %q", got)
	}
}

func TestFilterAndStoreErrorsAreReturned(t *testing.T) {
	a := chattest.New("test")
	bot, _ := newBot(t, a, chat.Concurrency{})
	bot.OnMessage(regexp.MustCompile("x"), func(context.Context, *chat.Thread, *chat.Message) error { return nil },
		chat.WithFilter(func(context.Context, *chat.Thread, *chat.Message) (bool, error) { return false, errPlatform }))
	if err := a.Host().HandleMessage(t.Context(), a, "test:C1:T1", &chat.Message{Text: "x"}); !errors.Is(err, errPlatform) {
		t.Errorf("error = %v, want the filter's", err)
	}
	if err := a.Host().HandleMessage(t.Context(), a, "nonsense", &chat.Message{Text: "x"}); !errors.Is(err, chat.ErrInvalidThreadID) {
		t.Errorf("error = %v, want ErrInvalidThreadID", err)
	}
}

func TestLockScope(t *testing.T) {
	errScope := errors.New("no scope")
	a := chattest.New("test")
	_, state := newBotWith(t, a, chat.Config{LockScope: func(_ context.Context, _ chat.Adapter, threadID, channelID string, isDM bool) (chat.LockScope, error) {
		if isDM {
			return "", errScope
		}
		return chat.LockChannel, nil
	}})
	if _, err := state.AcquireLock(t.Context(), "test:C1", time.Minute); err != nil {
		t.Fatal(err)
	}
	if err := a.Host().HandleMessage(t.Context(), a, "test:C1:T1", &chat.Message{}); !errors.Is(err, chat.ErrLocked) {
		t.Errorf("message in a busy channel: %v, want ErrLocked", err)
	}
	if err := a.Host().HandleMessage(t.Context(), a, "test:C2:T1", &chat.Message{}); err != nil {
		t.Errorf("message in another channel: %v", err)
	}
	if err := a.Host().HandleMessage(t.Context(), a, "test:D1:T1", &chat.Message{}); !errors.Is(err, errScope) {
		t.Errorf("error = %v, want LockScope's", err)
	}
}

func TestForceLock(t *testing.T) {
	a := chattest.New("test")
	_, state := newBotWith(t, a, chat.Config{OnLockConflict: func(_ context.Context, _ string, m *chat.Message) chat.LockConflict {
		if m.Text == "urgent" {
			return chat.ForceLock
		}
		return chat.DropMessage
	}})
	if _, err := state.AcquireLock(t.Context(), "test:C1:T1", time.Minute); err != nil {
		t.Fatal(err)
	}
	if err := a.Host().HandleMessage(t.Context(), a, "test:C1:T1", &chat.Message{Text: "hi"}); !errors.Is(err, chat.ErrLocked) {
		t.Errorf("ordinary message: %v, want ErrLocked", err)
	}
	if err := a.Host().HandleMessage(t.Context(), a, "test:C1:T1", &chat.Message{Text: "urgent"}); err != nil {
		t.Errorf("urgent message: %v", err)
	}
}

func TestMaxConcurrent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := chattest.New("test")
		bot, _ := newBot(t, a, chat.Concurrency{Strategy: chat.Concurrent, MaxConcurrent: 2})
		var mu sync.Mutex
		running, most, total := 0, 0, 0
		bot.OnMessage(nil, func(context.Context, *chat.Thread, *chat.Message) error {
			mu.Lock()
			running++
			total++
			most = max(most, running)
			mu.Unlock()
			time.Sleep(time.Second)
			mu.Lock()
			running--
			mu.Unlock()
			return nil
		})
		for range 5 {
			a.Receive(t.Context(), "test:C1:T1", "hi")
		}
		synctest.Wait()
		// One that gives up waiting for its turn is not handled.
		ctx, cancel := context.WithTimeout(t.Context(), time.Millisecond)
		defer cancel()
		if err := a.Host().HandleMessage(ctx, a, "test:C1:T1", &chat.Message{}); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("HandleMessage = %v, want DeadlineExceeded", err)
		}
		shutdown(t, bot)
		if most != 2 || total != 5 {
			t.Errorf("%d of %d handlers ran at once, want 2 of 5", most, total)
		}
	})
}

// The queued message's handler runs under the first message's context, so
// request values there are not its own.
func TestMessageFromIsTheMessageBeingHandled(t *testing.T) {
	for _, strategy := range []chat.Strategy{chat.Drop, chat.Queue, chat.Debounce, chat.Concurrent} {
		synctest.Test(t, func(t *testing.T) {
			a := chattest.New("test")
			bot, _ := newBot(t, a, chat.Concurrency{Strategy: strategy, Debounce: time.Millisecond})
			bot.OnMessage(nil, func(ctx context.Context, th *chat.Thread, m *chat.Message) error {
				if got := chat.MessageFrom(ctx); got != m {
					t.Errorf("%s: MessageFrom = %v while handling %q", strategy, got, m.Text)
				}
				if m.Text == "Ann" {
					a.Receive(ctx, th.ID(), "Bob")
					time.Sleep(time.Second)
				}
				return nil
			})
			if strategy == chat.Drop {
				if err := a.Host().HandleMessage(t.Context(), a, "test:C1:T1", &chat.Message{Text: "Bob"}); err != nil {
					t.Error(err)
				}
			} else {
				a.Receive(t.Context(), "test:C1:T1", "Ann")
			}
			synctest.Wait()
			shutdown(t, bot)
		})
	}
	if m := chat.MessageFrom(t.Context()); m != nil {
		t.Errorf("MessageFrom outside a handler = %v", m)
	}
}

func TestQueueFullDropsTheNewest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := chattest.New("test")
		rec := &recordingTelemetry{}
		bot, _ := newBotWith(t, a, chat.Config{Telemetry: rec, Concurrency: chat.Concurrency{Strategy: chat.Queue, MaxQueueSize: 1, DropNewestWhenFull: true}})
		var got []string
		bot.OnMessage(nil, func(_ context.Context, _ *chat.Thread, m *chat.Message) error {
			got = append(got, m.Text)
			time.Sleep(time.Second)
			return nil
		})
		for _, text := range []string{"one", "two", "three"} {
			a.Receive(t.Context(), "test:C1:T1", text)
			synctest.Wait()
		}
		shutdown(t, bot)
		if !slices.Equal(got, []string{"one", "two"}) || !slices.Contains(rec.eventList(), "message.dropped test queue queue_full") {
			t.Errorf("handled %q, events %q", got, rec.eventList())
		}
	})
}

func TestExpiredQueueEntriesAreSkipped(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := chattest.New("test")
		bot, _ := newBot(t, a, chat.Concurrency{Strategy: chat.Queue, QueueEntryTTL: time.Second})
		var got []string
		bot.OnMessage(nil, func(_ context.Context, _ *chat.Thread, m *chat.Message) error {
			got = append(got, m.Text)
			time.Sleep(3 * time.Second)
			return nil
		})
		a.Receive(t.Context(), "test:C1:T1", "one")
		synctest.Wait()
		a.Receive(t.Context(), "test:C1:T1", "stale")
		time.Sleep(2500 * time.Millisecond)
		a.Receive(t.Context(), "test:C1:T1", "fresh")
		shutdown(t, bot)
		if !slices.Equal(got, []string{"one", "fresh"}) {
			t.Errorf("handled %q", got)
		}
	})
}

// A long queue must not count against MaxLockLifetime, which is for a
// handler that hangs.
func TestLockIsKeptWhileHandlersMakeProgress(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := chattest.New("test")
		bot, state := newBot(t, a, chat.Concurrency{Strategy: chat.Queue, MaxLockLifetime: 2 * time.Minute, QueueEntryTTL: time.Hour})
		handled := 0
		bot.OnMessage(nil, func(ctx context.Context, th *chat.Thread, _ *chat.Message) error {
			if handled++; handled < 5 {
				a.Receive(ctx, th.ID(), "more")
			}
			time.Sleep(90 * time.Second)
			if lock, err := state.AcquireLock(ctx, th.ID(), time.Second); err != nil || lock != nil {
				t.Errorf("message %d: the lock was free while its handler ran (%v)", handled, err)
			}
			return nil
		})
		a.Receive(t.Context(), "test:C1:T1", "first")
		synctest.Wait()
		ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
		defer cancel()
		if err := bot.Shutdown(ctx); err != nil || handled != 5 {
			t.Errorf("Shutdown = %v after %d messages", err, handled)
		}
	})
}

// A handler that overran its share must not cost the next one its lock.
func TestLockRecoversForTheNextHandler(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := chattest.New("test")
		bot, state := newBot(t, a, chat.Concurrency{Strategy: chat.Queue, MaxLockLifetime: time.Minute, QueueEntryTTL: time.Hour})
		var got []string
		bot.OnMessage(nil, func(ctx context.Context, th *chat.Thread, m *chat.Message) error {
			got = append(got, m.Text)
			if m.Text == "slow" {
				a.Receive(ctx, th.ID(), "next")
				time.Sleep(75 * time.Second) // past its minute, before the lock lapses
				return nil
			}
			time.Sleep(50 * time.Second)
			if lock, err := state.AcquireLock(ctx, th.ID(), time.Second); err != nil || lock != nil {
				t.Errorf("the lock was free while the next handler ran (%v)", err)
			}
			return nil
		})
		a.Receive(t.Context(), "test:C1:T1", "slow")
		synctest.Wait()
		ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
		defer cancel()
		if err := bot.Shutdown(ctx); err != nil || !slices.Equal(got, []string{"slow", "next"}) {
			t.Errorf("Shutdown = %v, handled %q", err, got)
		}
	})
}

// MaxLockLifetime is for handlers, not for the wait before them.
func TestDebounceMayBeLongerThanMaxLockLifetime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := chattest.New("test")
		bot, _ := newBot(t, a, chat.Concurrency{Strategy: chat.Debounce, Debounce: 5 * time.Minute, MaxLockLifetime: time.Minute, QueueEntryTTL: time.Hour})
		handled := 0
		bot.OnMessage(nil, func(context.Context, *chat.Thread, *chat.Message) error { handled++; return nil })
		a.Receive(t.Context(), "test:C1:T1", "hi")
		ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
		defer cancel()
		if err := bot.Shutdown(ctx); err != nil || handled != 1 {
			t.Errorf("Shutdown = %v, %d messages handled", err, handled)
		}
	})
}

func TestHungHandlerLosesItsLock(t *testing.T) {
	for _, strategy := range []chat.Strategy{chat.Queue, chat.Debounce} {
		t.Run(string(strategy), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a := chattest.New("test")
				bot, _ := newBot(t, a, chat.Concurrency{Strategy: strategy, MaxLockLifetime: time.Minute, QueueEntryTTL: time.Hour, Debounce: time.Second})
				hang := make(chan struct{})
				var mu sync.Mutex
				var got []string
				bot.OnMessage(nil, func(_ context.Context, th *chat.Thread, m *chat.Message) error {
					mu.Lock()
					got = append(got, m.Text)
					mu.Unlock()
					if m.Text == "hang" {
						<-hang
					}
					return nil
				})
				a.Receive(t.Context(), "test:C1:T1", "hang")
				time.Sleep(3 * time.Minute)
				a.Receive(t.Context(), "test:C1:T1", "next") // gets the lock that lapsed
				time.Sleep(time.Minute)
				close(hang)
				synctest.Wait()
				ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
				defer cancel()
				if err := bot.Shutdown(ctx); err != nil || !slices.Equal(got, []string{"hang", "next"}) {
					t.Errorf("Shutdown = %v, handled %q", err, got)
				}
			})
		})
	}
}

func TestLockHeartbeatFailures(t *testing.T) {
	for _, tt := range []struct {
		name  string
		taken bool
		want  []string
	}{
		{"taken by another holder", true, []string{"first"}}, // who drains the queue
		{"store unreachable", false, []string{"first", "queued"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a := chattest.New("test")
				state := &extendStore{StateStore: memory.New()}
				state.extendLock = func(ctx context.Context, lock *chat.Lock, _ time.Duration) (bool, error) {
					if !tt.taken {
						return false, errStore
					}
					if err := state.ForceReleaseLock(ctx, lock.ID); err != nil {
						return false, err
					}
					_, err := state.AcquireLock(ctx, lock.ID, time.Hour)
					return false, err
				}
				bot, _ := newBotWith(t, a, chat.Config{State: state, Concurrency: chat.Concurrency{Strategy: chat.Queue, QueueEntryTTL: time.Hour}})
				var got []string
				bot.OnMessage(nil, func(ctx context.Context, th *chat.Thread, m *chat.Message) error {
					if got = append(got, m.Text); len(got) == 1 {
						a.Receive(ctx, th.ID(), "queued")
						time.Sleep(time.Minute)
					}
					return nil
				})
				a.Receive(t.Context(), "test:C1:T1", "first")
				synctest.Wait()
				ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
				defer cancel()
				if err := bot.Shutdown(ctx); err != nil {
					t.Fatal(err)
				}
				if !slices.Equal(got, tt.want) {
					t.Errorf("handled %q, want %q", got, tt.want)
				}
			})
		})
	}
}

// A stop reaches every turn that was running, and none that starts later.
func TestAbortTurnReachesOtherProcesses(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		state := memory.New()
		a := chattest.New("test")
		a.TraitsValue.TurnCancellation = true
		here, _ := newBotWith(t, a, chat.Config{State: state, Concurrency: chat.Concurrency{Strategy: chat.Concurrent}})
		there, _ := newBotWith(t, chattest.New("test"), chat.Config{State: state})
		ends := map[string]chan struct{}{"first": make(chan struct{}), "second": make(chan struct{}), "later": make(chan struct{})}
		var mu sync.Mutex
		causes := make(map[string]error)
		here.OnMessage(nil, func(ctx context.Context, _ *chat.Thread, m *chat.Message) error {
			select {
			case <-ctx.Done():
			case <-ends[m.Text]:
			}
			mu.Lock()
			defer mu.Unlock()
			causes[m.Text] = context.Cause(ctx)
			return nil
		})
		stop := func() {
			t.Helper()
			if err := there.AbortTurn(t.Context(), "test:C1:T1"); err != nil {
				t.Fatal(err)
			}
			time.Sleep(time.Second)
		}
		want := func(text string, cause error) {
			t.Helper()
			mu.Lock()
			defer mu.Unlock()
			if got, ended := causes[text]; !ended || !errors.Is(got, cause) {
				t.Errorf("%s: ended %t with %v, want %v", text, ended, got, cause)
			}
		}
		receive := func(text string) {
			a.Receive(t.Context(), "test:C1:T1", text)
			time.Sleep(time.Second)
		}

		// Both turns, though only the newest is published.
		receive("first")
		receive("second")
		stop()
		want("first", chat.ErrTurnAborted)
		want("second", chat.ErrTurnAborted)

		// A turn that starts after the stop runs to its end.
		receive("later")
		close(ends["later"])
		synctest.Wait()
		want("later", nil)

		// The older turn, though the newest has ended.
		receive("first")
		receive("second")
		close(ends["second"])
		synctest.Wait()
		stop()
		want("second", nil)
		want("first", chat.ErrTurnAborted)

		shutdown(t, here)
		if v, err := state.Get(t.Context(), "active-turn:test:C1:T1"); v != nil || err != nil {
			t.Errorf("active turn is still %s, %v", v, err)
		}
		if err := there.AbortTurn(t.Context(), "nonsense"); err == nil {
			t.Error("AbortTurn accepted an invalid thread ID")
		}
	})
}

// The message that waits behind a stopped reply gets its own.
func TestAbortTurnSparesTheNextTurn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := chattest.New("test")
		a.TraitsValue.TurnCancellation = true
		bot, _ := newBotWith(t, a, chat.Config{State: &slowState{StateStore: memory.New(), delay: 100 * time.Millisecond}, Concurrency: chat.Concurrency{Strategy: chat.Queue}})
		causes := make(chan error, 2)
		bot.OnMessage(nil, func(ctx context.Context, _ *chat.Thread, _ *chat.Message) error {
			select {
			case <-ctx.Done():
			case <-time.After(time.Minute):
			}
			causes <- context.Cause(ctx)
			return nil
		})
		a.Receive(t.Context(), "test:C1:T1", "first")
		time.Sleep(time.Second)
		a.Receive(t.Context(), "test:C1:T1", "second")
		time.Sleep(time.Second)
		if err := bot.AbortTurn(t.Context(), "test:C1:T1"); err != nil {
			t.Fatal(err)
		}
		if first, second := <-causes, <-causes; !errors.Is(first, chat.ErrTurnAborted) || second != nil {
			t.Errorf("first ended with %v, second with %v", first, second)
		}
		shutdown(t, bot)
	})
}

// Nor is that reply stopped when the state store fails, so that the stop is
// stored only once the reply has begun.
func TestAbortTurnTriedAgainSparesTheNextTurn(t *testing.T) {
	tests := []struct {
		name     string
		failures int32
		from     time.Duration // the first reply ends this long after the stop
		stopped  bool
	}{
		{"the first reply ends by itself", 1, 100 * time.Millisecond, false},
		{"the first reply still runs", 1, time.Minute, true},
		{"the first reply is stopped", 2, time.Minute, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a := chattest.New("test")
				a.TraitsValue.TurnCancellation = true
				state := &refusedAborts{StateStore: memory.New()}
				state.left.Store(tt.failures)
				bot, _ := newBotWith(t, a, chat.Config{State: state, OnError: (&errorLog{}).add, Concurrency: chat.Concurrency{Strategy: chat.Queue}})
				causes := make(chan error, 2)
				bot.OnMessage(nil, func(ctx context.Context, _ *chat.Thread, m *chat.Message) error {
					wait := time.Minute
					if m.Text == "first" {
						wait = 2*time.Second + tt.from
					}
					select {
					case <-ctx.Done():
					case <-time.After(wait):
					}
					causes <- context.Cause(ctx)
					return nil
				})
				a.Receive(t.Context(), "test:C1:T1", "first")
				time.Sleep(time.Second)
				a.Receive(t.Context(), "test:C1:T1", "second")
				time.Sleep(time.Second)
				// The stop comes from another process, unless the first reply
				// has to be stopped here.
				stopper := bot
				if tt.failures == 1 {
					b := chattest.New("test")
					b.TraitsValue.TurnCancellation = true
					stopper, _ = newBotWith(t, b, chat.Config{State: state, OnError: (&errorLog{}).add})
				}
				if err := stopper.AbortTurn(t.Context(), "test:C1:T1"); err != nil {
					t.Fatal(err)
				}
				first, second := <-causes, <-causes
				if stopped := errors.Is(first, chat.ErrTurnAborted); stopped != tt.stopped || second != nil {
					t.Errorf("first ended with %v, second with %v", first, second)
				}
				shutdown(t, bot)
				shutdown(t, stopper)
			})
		})
	}
}

// A stop that is tried again does not undo the stop of the next reply.
func TestAbortTurnTriedAgainKeepsANewerStop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		state := &refusedAborts{StateStore: memory.New()}
		state.left.Store(1)
		newBot := func() (*chat.Chat, *chattest.Adapter) {
			a := chattest.New("test")
			a.TraitsValue.TurnCancellation = true
			bot, _ := newBotWith(t, a, chat.Config{State: state, OnError: (&errorLog{}).add, Concurrency: chat.Concurrency{Strategy: chat.Queue}})
			return bot, a
		}
		busy, a := newBot()
		other, _ := newBot()
		causes := make(chan error, 2)
		busy.OnMessage(nil, func(ctx context.Context, _ *chat.Thread, m *chat.Message) error {
			wait := time.Minute
			if m.Text == "first" {
				wait = 2100 * time.Millisecond
			}
			select {
			case <-ctx.Done():
			case <-time.After(wait):
			}
			causes <- context.Cause(ctx)
			return nil
		})
		a.Receive(t.Context(), "test:C1:T1", "first")
		time.Sleep(time.Second)
		a.Receive(t.Context(), "test:C1:T1", "second")
		time.Sleep(time.Second)
		stop := func() {
			if err := other.AbortTurn(t.Context(), "test:C1:T1"); err != nil {
				t.Error(err)
			}
		}
		go stop() // it is stored after 200 ms, when the second reply runs
		time.Sleep(150 * time.Millisecond)
		stop()
		if first, second := <-causes, <-causes; first != nil || !errors.Is(second, chat.ErrTurnAborted) {
			t.Errorf("first ended with %v, second with %v", first, second)
		}
		shutdown(t, busy)
		shutdown(t, other)
	})
}

// A state store that hangs does not keep a reply going.
func TestAbortTurnDoesNotWaitForTheStateStore(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := chattest.New("test")
		bot, _ := newBotWith(t, a, chat.Config{State: &slowState{StateStore: memory.New(), delay: time.Hour}})
		var stopped time.Duration
		bot.OnMessage(nil, func(ctx context.Context, _ *chat.Thread, _ *chat.Message) error {
			start := time.Now()
			<-ctx.Done()
			stopped = time.Since(start)
			return nil
		})
		a.Receive(t.Context(), "test:C1:T1", "work")
		synctest.Wait()
		if err := bot.AbortTurn(t.Context(), "test:C1:T1"); err != nil {
			t.Fatal(err)
		}
		shutdown(t, bot)
		if stopped != time.Second {
			t.Errorf("stopped after %v", stopped)
		}
	})
}

func TestUnknownWebhook(t *testing.T) {
	bot, _ := newBot(t, chattest.New("test"), chat.Concurrency{})
	w := httptest.NewRecorder()
	bot.Webhook("other").ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/", nil))
	if w.Code != http.StatusNotFound {
		t.Errorf("status = %d, want 404", w.Code)
	}
}

func TestChannelPlan(t *testing.T) {
	ctx := t.Context()
	full, plain := newFullAdapter(), chattest.New("test")
	fullBot, _ := newFullBot(t, full, chat.Config{})
	plainBot, _ := newBot(t, plain, chat.Concurrency{})
	for _, bot := range []*chat.Chat{fullBot, plainBot} {
		ch, _ := bot.Channel("test:C1")
		p := chat.NewPlan(chat.PlanText("Ship it"))
		if p.ID() != "" || p.ThreadID() != "" {
			t.Error("a plan that is not posted has a message")
		}
		if err := ch.PostPlan(ctx, p); err != nil || p.ID() == "" || p.ThreadID() != "test:C1" || !strings.Contains(p.FallbackText(), "Ship it") {
			t.Errorf("PostPlan = %v, plan %q in %q: %q", err, p.ID(), p.ThreadID(), p.FallbackText())
		}
	}
	full.sendErr = errPlatform
	p := chat.NewPlan(chat.PlanText("Long"))
	if err := thread(t, fullBot, "test:C1:T1").PostPlan(ctx, p); !errors.Is(err, errPlatform) || p.ID() != "part" {
		t.Errorf("partly sent plan: %v, message %q; want the error and the part", err, p.ID())
	}
	full.nothingSent = true
	p = chat.NewPlan(chat.PlanText("Lost"))
	if err := thread(t, fullBot, "test:C1:T1").PostPlan(ctx, p); !errors.Is(err, errPlatform) || p.ID() != "" {
		t.Errorf("plan that was not sent: %v, message %q", err, p.ID())
	}
}

func TestMessageJSONRoundTrip(t *testing.T) {
	at := time.Date(2026, 12, 22, 1, 2, 3, 0, time.UTC)
	m := &chat.Message{
		ID: "m1", ThreadID: "test:C1:T1", Text: "hi", Formatted: markdown.Parse("**hi**"),
		Raw:      map[string]any{"ts": "1"},
		Author:   chat.Author{UserID: "U1", UserName: "ann", FullName: "Ann", Email: "ann@example.com", IsBot: chat.BotUnknown, IsSystem: true},
		Metadata: chat.MessageMetadata{DateSent: at, Edited: true, EditedAt: at.Add(time.Hour)},
		Attachments: []chat.Attachment{{
			Type: chat.AttachmentImage, URL: "https://example.com/a.png", Name: "a.png", MIMEType: "image/png",
			Size: 10, Width: 1, Height: 2, FetchMetadata: map[string]string{"id": "F1"},
		}},
		Links:   []chat.LinkPreview{{URL: "https://example.com", Title: "T", Description: "D", ImageURL: "I", SiteName: "S"}},
		ReplyTo: &chat.Message{ID: "m0", Formatted: markdown.Doc(), Metadata: chat.MessageMetadata{DateSent: at}, Author: chat.Author{IsBot: chat.Bot}},
	}
	data, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	var back chat.Message
	if err := json.Unmarshal(data, &back); err != nil {
		t.Fatal(err)
	}
	if string(back.Raw.(json.RawMessage)) != `{"ts":"1"}` || back.Markdown() != "**hi**\n" {
		t.Errorf("raw %s, Markdown %q", back.Raw, back.Markdown())
	}
	back.Raw, back.Formatted = m.Raw, m.Formatted
	back.ReplyTo.Formatted = m.ReplyTo.Formatted
	if !reflect.DeepEqual(&back, m) {
		t.Errorf("round trip:\n%+v\nwant\n%+v", &back, m)
	}
	for _, raw := range []any{func() {}, json.RawMessage(`{broken`), json.RawMessage{}} {
		data, err := json.Marshal(&chat.Message{ID: "m1", Raw: raw})
		if err != nil || !strings.Contains(string(data), `"raw":null`) {
			t.Errorf("message with raw payload %T: %s, %v", raw, data, err)
		}
	}
	if err := json.Unmarshal([]byte(`{"id":1}`), &back); err == nil {
		t.Error("a numeric ID was accepted")
	}
	if got := (&chat.Message{Text: "plain"}).Markdown(); got != "plain" {
		t.Errorf("Markdown without a tree = %q", got)
	}
}

func TestQueueEntryJSONRoundTrip(t *testing.T) {
	e := chat.QueueEntry{Message: &chat.Message{ID: "m1"}, EnqueuedAt: time.UnixMilli(1000), ExpiresAt: time.UnixMilli(2000)}
	data, err := json.Marshal(e)
	if err != nil || !strings.Contains(string(data), `"enqueuedAt":1000,"expiresAt":2000`) {
		t.Fatalf("JSON = %s, %v", data, err)
	}
	var back chat.QueueEntry
	if err := json.Unmarshal(data, &back); err != nil || back.Message.ID != "m1" || !back.ExpiresAt.Equal(e.ExpiresAt) {
		t.Errorf("restored %+v, %v", back, err)
	}
	if err := json.Unmarshal([]byte(`[]`), &back); err == nil {
		t.Error("an array was accepted")
	}
}

func TestErrorText(t *testing.T) {
	cause := errors.New("eof")
	limited := &chat.RateLimitError{RetryAfter: 2 * time.Second, Err: cause}
	failed := &chat.PlatformError{Adapter: "slack", Op: "chat.update", Code: "not_found", StatusCode: 404, Err: cause}
	for err, want := range map[error]string{
		limited:                "chat: rate limited (retry after 2s): eof",
		&chat.RateLimitError{}: "chat: rate limited",
		failed:                 "slack: chat.update: not_found (HTTP 404): eof",
		&chat.PlatformError{Adapter: "x", Op: "post"}: "x: post",
	} {
		if err.Error() != want {
			t.Errorf("%q, want %q", err, want)
		}
	}
	if !errors.Is(limited, chat.ErrRateLimited) || !errors.Is(limited, cause) || !errors.Is(failed, cause) {
		t.Error("an error hides its cause")
	}
}

func TestCustomEmojiWinsASharedForm(t *testing.T) {
	custom := map[chat.Emoji]chat.EmojiFormats{
		"deploy": {Slack: []string{"rocket"}, Unicode: []string{"✅"}},
		"arrive": {Slack: []string{"Rocket"}},
	}
	for range 50 { // map order must not matter
		r := chat.NewEmojiResolver(custom)
		if s := r.Slack("✅"); s != "rocket" {
			t.Fatalf("✅ is sent to Slack as %q, want that of deploy", s)
		}
		if u, s := r.FromUnicode("✅"), r.FromSlack("rocket"); u != "deploy" || s != "deploy" {
			t.Fatalf("resolved to %q and %q, want deploy", u, s)
		}
	}
}

func TestEmoji(t *testing.T) {
	r := chat.NewEmojiResolver(map[chat.Emoji]chat.EmojiFormats{
		"parrot":             {Slack: []string{"Party_Parrot"}, Unicode: []string{"🦜"}},
		chat.EmojiThumbsDown: {Slack: []string{"nope"}},
		"pride":              {Unicode: []string{"\U0001F3F3\uFE0F\u200D\U0001F308"}},
		"text-warning":       {Unicode: []string{"⚠"}},
		"Rocket":             {Slack: []string{"company-launch"}},
		"dark-ok":            {Unicode: []string{"👌🏿"}},
		"blush":              {Slack: []string{"team_blush"}, Unicode: []string{"🌸"}},
		"Partying_Face":      {Slack: []string{"team_party"}, Unicode: []string{"🪅"}},
	})
	for _, tt := range []struct{ got, want string }{
		{string(r.FromSlack(":+1:")), "thumbs_up"}, {string(r.FromSlack("party_parrot")), "parrot"}, {string(r.FromSlack("ours")), "ours"},
		{string(r.FromUnicode("👍")), "thumbs_up"}, {string(r.FromUnicode("❤")), "heart"}, {string(r.FromUnicode("🫥")), "🫥"},
		{string(r.FromSlack("+1::skin-tone-3")), "thumbs_up"}, {string(r.FromSlack("ours::skin-tone-3")), "ours"}, {string(r.FromSlack(":Ours:")), "Ours"},
		{string(r.FromUnicode("👍🏽")), "thumbs_up"}, {string(r.FromUnicode("⚠")), "text-warning"}, {string(r.FromUnicode("⚠️")), "warning"}, {string(r.FromUnicode("⚙")), "gear"}, {string(r.FromUnicode("🫱🏽")), "🫱"}, {string(r.FromUnicode("🏽")), "🏽"},
		{string(r.FromTeams("like")), "thumbs_up"}, {string(r.FromTeams("heart")), "heart"}, {string(r.FromTeams("custom")), "custom"},
		{r.Slack(chat.EmojiThumbsUp), "+1"}, {r.Slack(chat.EmojiThumbsDown), "nope"}, {r.Slack("ours"), "ours"},
		{r.Unicode(chat.EmojiThumbsUp), "👍"}, {r.Unicode("ours"), "ours"},
		// An agent writes an emoji as it knows it.
		{r.Slack("👍"), "+1"}, {r.Slack("👍🏽"), "+1"}, {r.Slack("❤"), "heart"}, {r.Slack("🦜"), "Party_Parrot"}, {r.Slack("🫥"), "🫥"}, {r.Slack("joy"), "joy"},
		{r.Unicode("white_check_mark"), "✅"}, {r.Unicode(":+1:"), "👍"}, {r.Unicode("party_parrot"), "🦜"}, {r.Unicode("😆"), "😆"}, {r.Unicode(":ours:"), ":ours:"},
		{r.Unicode("blush"), "🌸"}, {r.Unicode(":blush:"), "🌸"}, {r.Unicode("Partying_Face"), "🪅"}, {r.Unicode(":Partying_Face:"), "🪅"}, {r.Unicode(":cry:"), "😢"},
		// One that shares a name with another stays what it is.
		{r.Slack("🥳"), "partying_face"}, {r.Slack("🎉"), "tada"}, {r.Slack("✔"), "heavy_check_mark"}, {r.Slack("✅"), "white_check_mark"},
		{r.Unicode(":partying_face:"), "🥳"}, {r.Unicode("tada"), "🎉"}, {r.Unicode("heavy_check_mark"), "✔️"}, {r.Unicode("party"), "🎉"},
		{chat.EmojiPizza.String(), "{{emoji:pizza}}"},
		{chat.ReplaceEmojiPlaceholders("a {{emoji:thumbs_up}} {{EMOJI:Pizza}} b", r.Slack), "a +1 pizza b"},
		{chat.ReplaceEmojiPlaceholders(chat.Emoji("party-parrot").String()+" "+chat.Emoji("LGTM").String(), r.Slack), "party-parrot LGTM"},
		{chat.ReplaceEmojiPlaceholders("{{emoji:Rocket}} {{emoji:rocket}} {{emoji:Parrot}}", r.Slack), "company-launch rocket Party_Parrot"},
		{string(r.FromUnicode("\U0001F3F3\u200D\U0001F308")), "pride"},
		{string(r.FromUnicode("👌🏿")), "dark-ok"}, {string(r.FromUnicode("👌🏽")), "ok_hand"},
		{chat.ReplaceEmojiPlaceholders("{{Emoji:pizza}}", r.Slack), "pizza"},
		{chat.ReplaceEmojiPlaceholders("no {{emoji: placeholder", r.Slack), "no {{emoji: placeholder"},
	} {
		if tt.got != tt.want {
			t.Errorf("got %q, want %q", tt.got, tt.want)
		}
	}
	for raw, want := range map[string]bool{":THUMBSUP:": true, "👍": true, "👍🏽": true, "+1::skin-tone-3": true, "👎": false} {
		if r.Matches(raw, chat.EmojiThumbsUp) != want {
			t.Errorf("Matches(%q) = %v", raw, !want)
		}
	}
	if r.Matches("👌🏽", "dark-ok") {
		t.Error("an emoji mapped with a skin tone matches another tone")
	}
	for _, raw := range []string{"ours", ":ours::skin-tone-3:"} {
		if !r.Matches(raw, "ours") {
			t.Errorf("%q does not match an emoji without a mapping", raw)
		}
	}
}

func TestPostableConstructors(t *testing.T) {
	root := markdown.Parse("*hi*")
	if m := chat.FromAST(root); m.Body.(chat.ASTBody).Root != root {
		t.Errorf("FromAST = %+v", m)
	}
	a := chattest.New("test")
	bot, _ := newBot(t, a, chat.Concurrency{})
	th := thread(t, bot, "test:C1:T1")
	for want, m := range map[string]chat.PostableMessage{
		"hi":       chat.FromAST(root),
		"fallback": {Body: chat.CardBody{Card: &card.Card{Title: "T"}, FallbackText: "fallback"}},
		"native":   chat.NativeMessage(struct{}{}, "native"),
		"T":        chat.CardMessage(&card.Card{Title: "T"}),
	} {
		if sent, err := th.Post(t.Context(), m); err != nil || !strings.Contains(sent.Text, want) {
			t.Errorf("Text = %q, %v; want %q", sent.Text, err, want)
		}
	}
}

// callLog collects what handlers did.
type callLog struct {
	mu    sync.Mutex
	calls []string
}

func (l *callLog) add(s string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.calls = append(l.calls, s)
	return nil
}

// all returns the calls in order.
func (l *callLog) all() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.calls)
}

func (l *callLog) sorted() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return sorted(l.calls)
}

// extendStore is a state store that extends locks with extendLock.
type extendStore struct {
	chat.StateStore
	extendLock func(ctx context.Context, lock *chat.Lock, ttl time.Duration) (bool, error)
}

func (s *extendStore) ExtendLock(ctx context.Context, lock *chat.Lock, ttl time.Duration) (bool, error) {
	return s.extendLock(ctx, lock, ttl)
}

// slowState takes a while to store an abort marker.
type slowState struct {
	chat.StateStore
	delay time.Duration
}

func (s *slowState) Set(ctx context.Context, key string, value json.RawMessage, ttl time.Duration) error {
	if strings.HasPrefix(key, "abort-turn:") {
		time.Sleep(s.delay)
	}
	return s.StateStore.Set(ctx, key, value, ttl)
}

// refusedAborts does not store the first left abort markers.
type refusedAborts struct {
	chat.StateStore
	left atomic.Int32
}

func (s *refusedAborts) Set(ctx context.Context, key string, value json.RawMessage, ttl time.Duration) error {
	if strings.HasPrefix(key, "abort-turn:") && s.left.Add(-1) >= 0 {
		return errStore
	}
	return s.StateStore.Set(ctx, key, value, ttl)
}
