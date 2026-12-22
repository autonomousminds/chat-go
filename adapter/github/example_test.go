package github_test

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"os"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/adapter/github"
	"github.com/autonomousminds/chat-go/markdown"
	"github.com/autonomousminds/chat-go/state/memory"
)

// A bot on GitHub that answers when it is mentioned or written to directly.
// The bot is a GitHub App that may be installed on many repositories.
func Example() {
	adapter := github.New(github.Config{
		AppID:         os.Getenv("GITHUB_APP_ID"),
		PrivateKey:    os.Getenv("GITHUB_PRIVATE_KEY"),
		WebhookSecret: os.Getenv("GITHUB_WEBHOOK_SECRET"),
		UserName:      "mybot[bot]",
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
	http.Handle("/webhooks/github", bot.Webhook("github"))
	log.Fatal(http.ListenAndServe(":8080", nil))
}

// The Markdown of a message is turned into what GitHub shows.
func ExampleAdapter_RenderMarkdown() {
	adapter := github.New(github.Config{})
	fmt.Println(adapter.RenderMarkdown(markdown.Parse("**Deployed** _v2_ to `prod`, see [the log](https://example.com/log).")))
	// Output:
	// **Deployed** *v2* to `prod`, see [the log](https://example.com/log).
}
