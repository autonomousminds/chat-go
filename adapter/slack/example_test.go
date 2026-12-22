package slack_test

import (
	"context"
	"crypto/rand"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/adapter/slack"
	"github.com/autonomousminds/chat-go/markdown"
	"github.com/autonomousminds/chat-go/state/memory"
)

// A bot on Slack that answers when it is mentioned or written to directly.
func Example() {
	adapter := slack.New(slack.Config{
		BotToken:      os.Getenv("SLACK_BOT_TOKEN"),
		SigningSecret: os.Getenv("SLACK_SIGNING_SECRET"),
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
	http.Handle("/webhooks/slack", bot.Webhook("slack"))
	log.Fatal(http.ListenAndServe(":8080", nil))
}

// An app that any workspace can install. The state in the cookie ties the
// callback to the browser that started the flow.
func ExampleAdapter_HandleOAuthCallback() {
	adapter := slack.New(slack.Config{
		SigningSecret: os.Getenv("SLACK_SIGNING_SECRET"),
		ClientID:      os.Getenv("SLACK_CLIENT_ID"),
		ClientSecret:  os.Getenv("SLACK_CLIENT_SECRET"),
		EncryptionKey: os.Getenv("SLACK_ENCRYPTION_KEY"),
	})
	const callback = "https://bot.example.com/slack/callback"
	http.HandleFunc("GET /slack/install", func(w http.ResponseWriter, r *http.Request) {
		state := rand.Text()
		http.SetCookie(w, &http.Cookie{Name: "slack_state", Value: state, Path: "/slack", MaxAge: 600, Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode})
		http.Redirect(w, r, "https://slack.com/oauth/v2/authorize?"+url.Values{
			"client_id":    {os.Getenv("SLACK_CLIENT_ID")},
			"scope":        {"app_mentions:read,chat:write"},
			"redirect_uri": {callback},
			"state":        {state},
		}.Encode(), http.StatusFound)
	})
	http.HandleFunc("GET /slack/callback", func(w http.ResponseWriter, r *http.Request) {
		cookie, err := r.Cookie("slack_state")
		if err != nil || cookie.Value == "" || r.URL.Query().Get("state") != cookie.Value {
			http.Error(w, "start the installation again", http.StatusForbidden)
			return
		}
		installed, err := adapter.HandleOAuthCallback(r.Context(), r, callback)
		if err != nil {
			log.Print(err)
			http.Error(w, "the installation failed", http.StatusBadGateway)
			return
		}
		_, _ = fmt.Fprintf(w, "Installed in %s.", installed.Installation.TeamName)
	})
}

// The Markdown of a message is turned into what Slack shows.
func ExampleAdapter_RenderMarkdown() {
	adapter := slack.New(slack.Config{})
	fmt.Println(adapter.RenderMarkdown(markdown.Parse("**Deployed** _v2_ to `prod`, see [the log](https://example.com/log).")))
	// Output:
	// **Deployed** *v2* to `prod`, see [the log](https://example.com/log).
}
