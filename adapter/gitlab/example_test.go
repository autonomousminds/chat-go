package gitlab_test

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"os"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/adapter/gitlab"
	"github.com/autonomousminds/chat-go/markdown"
	"github.com/autonomousminds/chat-go/state/memory"
)

// A bot on GitLab that answers when it is mentioned or written to directly.
// The webhook sends comment events, and emoji events for reactions.
func Example() {
	adapter := gitlab.New(gitlab.Config{
		Token:       os.Getenv("GITLAB_TOKEN"),
		SecretToken: os.Getenv("GITLAB_WEBHOOK_SECRET"),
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
	http.Handle("/webhooks/gitlab", bot.Webhook("gitlab"))
	log.Fatal(http.ListenAndServe(":8080", nil))
}

// The Markdown of a message is turned into what GitLab shows.
func ExampleAdapter_RenderMarkdown() {
	adapter := gitlab.New(gitlab.Config{})
	fmt.Println(adapter.RenderMarkdown(markdown.Parse("**Deployed** _v2_ to `prod`, see [the log](https://example.com/log).")))
	// Output:
	// **Deployed** *v2* to `prod`, see [the log](https://example.com/log).
}
