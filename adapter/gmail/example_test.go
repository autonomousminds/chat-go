package gmail_test

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"os"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/adapter/gmail"
	"github.com/autonomousminds/chat-go/markdown"
	"github.com/autonomousminds/chat-go/state/memory"
)

// A bot on Gmail that answers when it is mentioned or written to directly.
// Mail with the label is the bot's to answer.
func Example() {
	adapter := gmail.New(gmail.Config{
		Mailbox: "agent@example.com",
		LabelID: os.Getenv("GMAIL_LABEL_ID"),
		OAuth: gmail.OAuthConfig{
			ClientID:     os.Getenv("GOOGLE_CLIENT_ID"),
			ClientSecret: os.Getenv("GOOGLE_CLIENT_SECRET"),
			RefreshToken: os.Getenv("GMAIL_REFRESH_TOKEN"),
		},
		Subscription:              "projects/acme/subscriptions/gmail",
		PubSubAudience:            "https://bot.example.com/webhooks/gmail",
		PubSubServiceAccountEmail: os.Getenv("GMAIL_PUSH_SERVICE_ACCOUNT"),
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
	http.Handle("/webhooks/gmail", bot.Webhook("gmail"))
	log.Fatal(http.ListenAndServe(":8080", nil))
}

// The Markdown of a message is turned into what Gmail shows.
func ExampleAdapter_RenderMarkdown() {
	adapter := gmail.New(gmail.Config{})
	fmt.Println(adapter.RenderMarkdown(markdown.Parse("**Deployed** _v2_ to `prod`, see [the log](https://example.com/log).")))
	// Output:
	// **Deployed** *v2* to `prod`, see [the log](https://example.com/log).
}
