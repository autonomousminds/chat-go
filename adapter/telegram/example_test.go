package telegram_test

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"os"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/adapter/telegram"
	"github.com/autonomousminds/chat-go/markdown"
	"github.com/autonomousminds/chat-go/state/memory"
)

// A bot on Telegram that answers when it is mentioned or written to directly.
func Example() {
	adapter := telegram.New(telegram.Config{
		BotToken:    os.Getenv("TELEGRAM_BOT_TOKEN"),
		SecretToken: os.Getenv("TELEGRAM_WEBHOOK_SECRET"),
	})
	bot, err := chat.New(context.Background(), chat.Config{
		UserName: "mybot",
		Adapters: []chat.Adapter{adapter},
		State:    memory.New(), // state/redis or state/pg for more than one process
	})
	if err != nil {
		log.Fatal(err)
	}
	bot.OnMention(func(ctx context.Context, t *chat.Thread, m *chat.Message) error {
		_, err := t.Post(ctx, chat.Markdown("Hello, **"+m.Author.FullName+"**!"))
		return err
	})
	http.Handle("/webhooks/telegram", bot.Webhook("telegram"))
	log.Fatal(http.ListenAndServe(":8080", nil))
}

// The Markdown of a message is turned into what Telegram shows.
func ExampleAdapter_RenderMarkdown() {
	adapter := telegram.New(telegram.Config{})
	fmt.Println(adapter.RenderMarkdown(markdown.Parse("**Deployed** _v2_ to `prod`, see [the log](https://example.com/log).")))
	// Output:
	// *Deployed* _v2_ to `prod`, see [the log](https://example.com/log)\.
}
