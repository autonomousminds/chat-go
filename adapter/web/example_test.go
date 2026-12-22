package web_test

import (
	"context"
	"fmt"
	"log"
	"net/http"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/adapter/web"
	"github.com/autonomousminds/chat-go/markdown"
	"github.com/autonomousminds/chat-go/state/memory"
)

// A bot on the web that answers when it is mentioned or written to directly.
// The endpoint speaks the protocol of the AI SDK's useChat hook.
func Example() {
	adapter := web.New(web.Config{
		UserName: "mybot",
		User: func(r *http.Request) (*web.User, error) {
			// Look the session up as the rest of the site does.
			cookie, _ := r.Cookie("session")
			if cookie == nil {
				return nil, nil // not signed in: 401
			}
			return &web.User{ID: cookie.Value}, nil
		},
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
	http.Handle("/webhooks/web", bot.Webhook("web"))
	log.Fatal(http.ListenAndServe(":8080", nil))
}

// The Markdown of a message is turned into what the web shows.
func ExampleAdapter_RenderMarkdown() {
	adapter := web.New(web.Config{})
	fmt.Println(adapter.RenderMarkdown(markdown.Parse("**Deployed** _v2_ to `prod`, see [the log](https://example.com/log).")))
	// Output:
	// **Deployed** *v2* to `prod`, see [the log](https://example.com/log).
}
