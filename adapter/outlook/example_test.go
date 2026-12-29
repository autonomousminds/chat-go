package outlook_test

import (
	"context"
	"log"
	"os"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/adapter/outlook"
	"github.com/autonomousminds/chat-go/state/memory"
)

// A bot that people write to by email, or put on copy and address by name. It
// answers to everyone, but only when it knows who asks.
func Example() {
	ctx := context.Background()
	adapter := outlook.New(outlook.Config{
		Mailbox:      "agent@example.com",
		TenantID:     os.Getenv("MICROSOFT_TENANT_ID"),
		ClientID:     os.Getenv("MICROSOFT_CLIENT_ID"),
		ClientSecret: os.Getenv("MICROSOFT_CLIENT_SECRET"),
		ReplyAll:     true,
	})
	bot, err := chat.New(ctx, chat.Config{
		UserName: "agent",
		Adapters: []chat.Adapter{adapter},
		State:    memory.New(), // state/redis or state/pg, to go on after a restart
	})
	if err != nil {
		log.Fatal(err)
	}
	bot.OnMention(func(ctx context.Context, t *chat.Thread, m *chat.Message) error {
		email, ok := m.Raw.(*outlook.Email)
		if !ok || !email.IsSenderVerified() || email.IsAutomatic() {
			return nil
		}
		_, err := t.Post(ctx, chat.Markdown("Hello, **"+m.Author.FullName+"**!"))
		return err
	})
	for range time.Tick(time.Minute) {
		if err := adapter.Sync(ctx); err != nil {
			log.Print(err)
		}
	}
}
