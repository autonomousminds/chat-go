package instagram_test

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"os"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/adapter/instagram"
	"github.com/autonomousminds/chat-go/markdown"
	"github.com/autonomousminds/chat-go/state/memory"
)

// A bot on Instagram that answers when it is mentioned or written to directly.
func Example() {
	adapter := instagram.New(instagram.Config{
		AccessToken: os.Getenv("INSTAGRAM_ACCESS_TOKEN"),
		AccountID:   os.Getenv("INSTAGRAM_ACCOUNT_ID"),
		AppSecret:   os.Getenv("INSTAGRAM_APP_SECRET"),
		VerifyToken: os.Getenv("INSTAGRAM_VERIFY_TOKEN"),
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
	http.Handle("/webhooks/instagram", bot.Webhook("instagram"))
	log.Fatal(http.ListenAndServe(":8080", nil))
}

// The Markdown of a message is turned into what Instagram shows.
func ExampleAdapter_RenderMarkdown() {
	adapter := instagram.New(instagram.Config{})
	fmt.Println(adapter.RenderMarkdown(markdown.Parse("**Deployed** _v2_ to `prod`, see [the log](https://example.com/log).")))
	// Output:
	// Deployed v2 to prod, see the log (https://example.com/log).
}
