package messenger_test

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"os"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/adapter/messenger"
	"github.com/autonomousminds/chat-go/markdown"
	"github.com/autonomousminds/chat-go/state/memory"
)

// A bot on Messenger that answers when it is mentioned or written to directly.
func Example() {
	adapter := messenger.New(messenger.Config{
		PageAccessToken: os.Getenv("FACEBOOK_PAGE_ACCESS_TOKEN"),
		AppSecret:       os.Getenv("FACEBOOK_APP_SECRET"),
		VerifyToken:     os.Getenv("FACEBOOK_VERIFY_TOKEN"),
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
	http.Handle("/webhooks/messenger", bot.Webhook("messenger"))
	log.Fatal(http.ListenAndServe(":8080", nil))
}

// The Markdown of a message is turned into what Messenger shows.
func ExampleAdapter_RenderMarkdown() {
	adapter := messenger.New(messenger.Config{})
	fmt.Println(adapter.RenderMarkdown(markdown.Parse("**Deployed** _v2_ to `prod`, see [the log](https://example.com/log).")))
	// Output:
	// **Deployed** *v2* to `prod`, see [the log](https://example.com/log).
}
