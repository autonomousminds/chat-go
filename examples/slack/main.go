// Command slack is a Slack bot that shows the main features: it answers a
// mention with a card, follows the thread, streams replies, and opens a
// modal from a button.
//
// Create a Slack app with the bot scopes app_mentions:read, channels:history,
// chat:write and users:read, subscribe it to the app_mention and
// message.channels events, and point both its event and interactivity URLs at
// https://<your host>/slack/events. Then run
//
//	SLACK_BOT_TOKEN=xoxb-... SLACK_SIGNING_SECRET=... go run ./examples/slack
package main

import (
	"context"
	"errors"
	"iter"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/adapter/slack"
	"github.com/autonomousminds/chat-go/card"
	"github.com/autonomousminds/chat-go/state/memory"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx); err != nil {
		log.Fatal(err)
	}
}

func run(ctx context.Context) error {
	bot, err := chat.New(ctx, chat.Config{
		UserName: "mybot",
		Adapters: []chat.Adapter{slack.New(slack.Config{
			BotToken:      os.Getenv("SLACK_BOT_TOKEN"),
			SigningSecret: os.Getenv("SLACK_SIGNING_SECRET"),
		})},
		State: memory.New(),
		// Keep messages that arrive during a reply, instead of dropping them.
		Concurrency: chat.Concurrency{Strategy: chat.Queue},
	})
	if err != nil {
		return err
	}
	register(bot)

	mux := http.NewServeMux()
	mux.Handle("/slack/events", bot.Webhook("slack"))
	srv := &http.Server{Addr: ":8080", Handler: mux, ReadHeaderTimeout: 10 * time.Second}

	failed := make(chan error, 1)
	go func() { failed <- srv.ListenAndServe() }()
	log.Print("listening on :8080")
	select {
	case err := <-failed:
		return err
	case <-ctx.Done():
	}

	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	return errors.Join(srv.Shutdown(ctx), bot.Shutdown(ctx))
}

// register adds the bot's handlers.
func register(bot *chat.Chat) {
	bot.OnMention(func(ctx context.Context, t *chat.Thread, m *chat.Message) error {
		if err := t.Subscribe(ctx); err != nil {
			return err
		}
		_, err := t.Post(ctx, chat.CardMessage(&card.Card{
			Title: "Hello, " + m.Author.FullName,
			Children: []card.Child{
				card.Text{Content: "I'm following this thread. Write something, or tell me how I'm doing."},
				card.Actions{card.Button{ID: "feedback", Label: "Give feedback", Style: card.Primary, OpensModal: true}},
			},
		}))
		return err
	})

	bot.OnSubscribedMessage(func(ctx context.Context, t *chat.Thread, m *chat.Message) error {
		// Skipped holds the earlier messages that queued up during a reply.
		for _, m := range append(t.Skipped(), m) {
			_, err := t.Stream(ctx, chat.TextChunks(answer(ctx, m.Text)), chat.StreamOptions{
				// The default is the newest message's author.
				Platform: slack.StreamOptions{RecipientUserID: m.Author.UserID},
			})
			if err != nil {
				return err
			}
		}
		return nil
	})

	bot.OnAction("feedback", func(_ context.Context, e *chat.ActionEvent) error {
		_, err := e.OpenModal(&card.Modal{
			CallbackID:  "feedback",
			Title:       "Feedback",
			SubmitLabel: "Send",
			Children:    []card.ModalChild{card.TextInput{ID: "text", Label: "How am I doing?", Multiline: true}},
		})
		return err
	})

	bot.OnModalSubmit("feedback", func(ctx context.Context, e *chat.ModalSubmitEvent) (chat.ModalResponse, error) {
		if e.RelatedThread == nil {
			return chat.ModalResponse{}, nil
		}
		_, err := e.RelatedThread.Post(ctx, chat.Markdown("Thanks for the feedback:\n\n> "+e.Values["text"]))
		return chat.ModalResponse{}, err
	})
}

// answer stands in for a language model: it yields a reply word by word.
func answer(ctx context.Context, question string) iter.Seq2[string, error] {
	return func(yield func(string, error) bool) {
		for word := range strings.FieldsSeq("You wrote: " + question) {
			select {
			case <-ctx.Done():
				yield("", ctx.Err())
				return
			case <-time.After(100 * time.Millisecond):
			}
			if !yield(word+" ", nil) {
				return
			}
		}
	}
}
