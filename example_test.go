package chat_test

import (
	"context"
	"fmt"
	"log"
	"net/http"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/adapter/slack"
	"github.com/autonomousminds/chat-go/card"
	"github.com/autonomousminds/chat-go/chattest"
	"github.com/autonomousminds/chat-go/state/memory"
)

func Example() {
	bot, err := chat.New(context.Background(), chat.Config{
		UserName: "mybot",
		Adapters: []chat.Adapter{slack.New(slack.Config{
			BotToken:      "xoxb-...",
			SigningSecret: "...",
		})},
		State: memory.New(),
	})
	if err != nil {
		log.Fatal(err)
	}
	bot.OnMention(func(ctx context.Context, t *chat.Thread, m *chat.Message) error {
		if err := t.Subscribe(ctx); err != nil {
			return err
		}
		_, err := t.Post(ctx, chat.Markdown("Hello, **"+m.Author.FullName+"**!"))
		return err
	})
	bot.OnSubscribedMessage(func(ctx context.Context, t *chat.Thread, m *chat.Message) error {
		_, err := t.Post(ctx, chat.Text("You said: "+m.Text))
		return err
	})
	http.Handle("/webhooks/slack", bot.Webhook("slack"))
	log.Fatal(http.ListenAndServe(":8080", nil))
}

// A bot can be tested without a platform, on the in-memory one of package
// chattest.
func Example_testing() {
	ctx := context.Background()
	platform := chattest.New("test")
	bot, err := chat.New(ctx, chat.Config{
		Adapters: []chat.Adapter{platform},
		State:    memory.New(),
	})
	if err != nil {
		log.Fatal(err)
	}
	bot.OnMention(func(ctx context.Context, t *chat.Thread, _ *chat.Message) error {
		_, err := t.Post(ctx, chat.Text("Hello!"))
		return err
	})

	platform.Receive(ctx, "test:C1:T1", "@bot are you there?")
	if err := bot.Shutdown(ctx); err != nil { // waits for the handler
		log.Fatal(err)
	}
	for _, p := range platform.Posts() {
		fmt.Println(p.ThreadID, p.Message.Body)
	}
	// Output: test:C1:T1 Hello!
}

func ExampleThread_Stream() {
	ctx := context.Background()
	platform := chattest.New("test")
	bot, err := chat.New(ctx, chat.Config{
		Adapters: []chat.Adapter{platform},
		State:    memory.New(),
	})
	if err != nil {
		log.Fatal(err)
	}
	// tokens stands in for a model's token stream.
	tokens := func(yield func(string, error) bool) {
		for _, s := range []string{"The answer ", "is ", "**42**."} {
			if !yield(s, nil) {
				return
			}
		}
	}
	bot.OnMention(func(ctx context.Context, t *chat.Thread, _ *chat.Message) error {
		reply, err := t.Stream(ctx, chat.TextChunks(tokens), chat.StreamOptions{})
		if err != nil {
			return err
		}
		fmt.Println(reply.Text)
		return nil
	})

	platform.Receive(ctx, "test:C1:T1", "@bot what is the answer?")
	if err := bot.Shutdown(ctx); err != nil {
		log.Fatal(err)
	}
	// Output: The answer is 42.
}

func ExampleCardMessage() {
	m := chat.CardMessage(&card.Card{
		Title: "Deploy finished",
		Children: []card.Child{
			card.Text{Content: "Build 1234 is live."},
			card.Actions{
				card.Button{ID: "rollback", Label: "Roll back", Style: card.Danger, Value: "1234"},
				card.LinkButton{Label: "Open", URL: "https://example.com/1234"},
			},
		},
	})
	// Platforms without cards, and notifications, show its text.
	fmt.Println(card.FallbackText(m.Body.(chat.CardBody).Card))
	// Output:
	// **Deploy finished**
	// Build 1234 is live.
}
