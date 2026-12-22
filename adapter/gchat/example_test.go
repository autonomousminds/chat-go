package gchat_test

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"os"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/adapter/gchat"
	"github.com/autonomousminds/chat-go/markdown"
	"github.com/autonomousminds/chat-go/state/memory"
)

// A bot on Google Chat that answers when it is mentioned or written to directly.
// EndpointURL is the HTTP endpoint set in the app's Google Chat configuration.
func Example() {
	adapter := gchat.New(gchat.Config{
		Credentials: []byte(os.Getenv("GOOGLE_CHAT_CREDENTIALS")),
		EndpointURL: "https://bot.example.com/webhooks/gchat",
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
	http.Handle("/webhooks/gchat", bot.Webhook("gchat"))
	log.Fatal(http.ListenAndServe(":8080", nil))
}

// The Markdown of a message is turned into what Google Chat shows.
func ExampleAdapter_RenderMarkdown() {
	adapter := gchat.New(gchat.Config{})
	fmt.Println(adapter.RenderMarkdown(markdown.Parse("**Deployed** _v2_ to `prod`, see [the log](https://example.com/log).")))
	// Output:
	// *Deployed* _v2_ to `prod`, see <https://example.com/log|the log>.
}
