package teams_test

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"os"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/adapter/teams"
	"github.com/autonomousminds/chat-go/markdown"
	"github.com/autonomousminds/chat-go/state/memory"
)

// A bot on Teams that answers when it is mentioned or written to directly.
func Example() {
	adapter := teams.New(teams.Config{
		AppID:       os.Getenv("TEAMS_APP_ID"),
		AppPassword: os.Getenv("TEAMS_APP_PASSWORD"),
		AppTenantID: os.Getenv("TEAMS_APP_TENANT_ID"),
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
	http.Handle("/webhooks/teams", bot.Webhook("teams"))
	log.Fatal(http.ListenAndServe(":8080", nil))
}

// The Markdown of a message is turned into what Teams shows.
func ExampleAdapter_RenderMarkdown() {
	adapter := teams.New(teams.Config{})
	fmt.Println(adapter.RenderMarkdown(markdown.Parse("**Deployed** _v2_ to `prod`, see [the log](https://example.com/log).")))
	// Output:
	// **Deployed** _v2_ to `prod`, see [the log](https://example.com/log).
}
