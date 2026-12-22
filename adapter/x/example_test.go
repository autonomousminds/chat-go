package x_test

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"os"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/adapter/x"
	"github.com/autonomousminds/chat-go/markdown"
	"github.com/autonomousminds/chat-go/state/memory"
)

// A bot on X that answers when it is mentioned or written to directly.
func Example() {
	adapter := x.New(x.Config{
		ConsumerSecret: os.Getenv("X_CONSUMER_SECRET"),
		ClientID:       os.Getenv("X_CLIENT_ID"),
		RefreshToken:   os.Getenv("X_REFRESH_TOKEN"),
		UserName:       "mybot",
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
	http.Handle("/webhooks/x", bot.Webhook("x"))
	log.Fatal(http.ListenAndServe(":8080", nil))
}

// The Markdown of a message is turned into what X shows.
func ExampleAdapter_RenderMarkdown() {
	adapter := x.New(x.Config{})
	fmt.Println(adapter.RenderMarkdown(markdown.Parse("**Deployed** _v2_ to `prod`, see [the log](https://example.com/log).")))
	// Output:
	// Deployed v2 to prod, see the log (https://example.com/log).
}
