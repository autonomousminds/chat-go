package adapter_test

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"testing/synctest"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/internal/failstore"
)

// Whatever single call to the state store fails, before or after the store has
// done its part, an event is handled once. A platform that sends events again
// does so when the webhook fails; for the others it must not.
func TestOneStoreFailureLosesNoEvent(t *testing.T) {
	sendsOnce := []string{"discord", "github", "gitlab", "twilio"}
	for name, r := range signedReceivers() {
		if name == "web" || name == "gmail" || name == "outlook" {
			continue // the reply is the response, and the webhook only says that there is mail
		}
		for event, bodies := range r.seeds {
			for i, body := range bodies {
				for how, newStore := range map[string]func(n int) *failstore.Store{"refused": failstore.New, "answer lost": failstore.NewLosing} {
					t.Run(fmt.Sprintf("%s/%s%d %s", name, event, i, how), func(t *testing.T) {
						t.Parallel()
						want := handledBy(t, name, event, body, failstore.New(0), 1)
						tries := 3
						if slices.Contains(sendsOnce, name) {
							tries = 1
						}
						for n, failed := 1, "?"; failed != ""; n++ {
							store := newStore(n)
							got := handledBy(t, name, event, body, store, tries)
							if failed = store.Failed(); !slices.Equal(got, want) {
								t.Errorf("failure of call %d, %s: handled %q, want %q", n, failed, got, want)
							}
						}
					})
				}
			}
		}
	}
}

// handledBy sends a webhook up to tries times, until it is accepted, and
// returns what the handlers got.
func handledBy(t *testing.T, name, event, body string, store chat.StateStore, tries int) []string {
	t.Helper()
	var mu sync.Mutex
	var got []string
	synctest.Test(t, func(t *testing.T) {
		r := signedReceivers()[name]
		bot, err := chat.New(t.Context(), chat.Config{
			UserName: "bot", Adapters: []chat.Adapter{r.adapter}, State: store, Logger: slog.New(slog.DiscardHandler),
		})
		if err != nil {
			t.Fatal(err)
		}
		note := func(s string) error {
			mu.Lock()
			defer mu.Unlock()
			got = append(got, s)
			return nil
		}
		onMessage := func(_ context.Context, th *chat.Thread, m *chat.Message) error {
			return note("message " + m.ID + " in " + th.ID())
		}
		bot.OnMessage(nil, onMessage)
		bot.OnMention(onMessage)
		bot.OnReaction("", func(_ context.Context, e *chat.ReactionEvent) error {
			return note("reaction " + e.RawEmoji + " in " + e.ThreadID)
		})
		bot.OnAction("", func(_ context.Context, e *chat.ActionEvent) error { return note("action " + e.ActionID) })
		bot.OnSlashCommand("", func(_ context.Context, e *chat.SlashCommandEvent) error { return note("command " + e.Command) })
		bot.OnMessageUpdated(func(_ context.Context, _ *chat.Thread, m, _ *chat.Message) error { return note("edit of " + m.ID) })
		bot.OnMessageDeleted(func(_ context.Context, e *chat.MessageDeletedEvent) error { return note("deletion of " + e.MessageID) })
		for range tries {
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", bytes.NewReader([]byte(body)))
			req.Header.Set("Content-Type", "application/json")
			if r.sign != nil {
				r.sign(req.Header, event, []byte(body))
			}
			w := httptest.NewRecorder()
			r.adapter.ServeHTTP(w, req)
			if w.Code < 500 {
				break
			}
		}
		if err := bot.Shutdown(t.Context()); err != nil {
			t.Error(err)
		}
	})
	return got
}
