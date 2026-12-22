// Command multiplatform runs one bot on Slack, Microsoft Teams and Discord,
// with its state in Redis so that several instances can share the work. A
// platform whose variables are not set is left out.
//
//	Slack    SLACK_BOT_TOKEN, SLACK_SIGNING_SECRET              /webhooks/slack
//	Teams    TEAMS_APP_ID, TEAMS_APP_PASSWORD, TEAMS_APP_TENANT_ID  /webhooks/teams
//	Discord  DISCORD_BOT_TOKEN, DISCORD_APPLICATION_ID, DISCORD_PUBLIC_KEY  /webhooks/discord
//
// Discord sends messages over its Gateway, which must run in one instance
// only: set DISCORD_GATEWAY=1 there.
//
//	REDIS_URL=redis://localhost:6379 SLACK_BOT_TOKEN=... go run ./examples/multiplatform
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	goredis "github.com/redis/go-redis/v9"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/adapter/discord"
	"github.com/autonomousminds/chat-go/adapter/slack"
	"github.com/autonomousminds/chat-go/adapter/teams"
	"github.com/autonomousminds/chat-go/state/redis"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx); err != nil && !errors.Is(err, context.Canceled) {
		log.Fatal(err)
	}
}

func run(ctx context.Context) error {
	opts, err := goredis.ParseURL(os.Getenv("REDIS_URL"))
	if err != nil {
		return fmt.Errorf("REDIS_URL: %w", err)
	}
	client := goredis.NewClient(opts)
	defer client.Close()

	var adapters []chat.Adapter
	if token := os.Getenv("SLACK_BOT_TOKEN"); token != "" {
		adapters = append(adapters, slack.New(slack.Config{
			BotToken:      token,
			SigningSecret: os.Getenv("SLACK_SIGNING_SECRET"),
		}))
	}
	if id := os.Getenv("TEAMS_APP_ID"); id != "" {
		adapters = append(adapters, teams.New(teams.Config{
			AppID:       id,
			AppPassword: os.Getenv("TEAMS_APP_PASSWORD"),
			AppTenantID: os.Getenv("TEAMS_APP_TENANT_ID"),
		}))
	}
	var dc *discord.Adapter
	if token := os.Getenv("DISCORD_BOT_TOKEN"); token != "" {
		dc = discord.New(discord.Config{
			BotToken:      token,
			ApplicationID: os.Getenv("DISCORD_APPLICATION_ID"),
			PublicKey:     os.Getenv("DISCORD_PUBLIC_KEY"),
		})
		adapters = append(adapters, dc)
	}

	bot, err := chat.New(ctx, chat.Config{
		UserName:    "mybot",
		Adapters:    adapters,
		State:       redis.New(client, redis.Options{}),
		Concurrency: chat.Concurrency{Strategy: chat.Queue},
	})
	if err != nil {
		return err
	}
	bot.OnMention(func(ctx context.Context, t *chat.Thread, m *chat.Message) error {
		if err := t.Subscribe(ctx); err != nil {
			return err
		}
		_, err := t.Post(ctx, chat.Markdown("Hello from **"+t.Adapter().Name()+"**! I'm following this thread."))
		return err
	})
	bot.OnSubscribedMessage(func(ctx context.Context, t *chat.Thread, m *chat.Message) error {
		// Skipped holds the earlier messages that queued up during a reply.
		for _, m := range append(t.Skipped(), m) {
			if _, err := t.Post(ctx, chat.Markdown("You said: "+m.Text)); err != nil {
				return err
			}
		}
		return nil
	})

	mux := http.NewServeMux()
	for _, a := range adapters {
		mux.Handle("/webhooks/"+a.Name(), bot.Webhook(a.Name()))
	}
	srv := &http.Server{Addr: ":8080", Handler: mux, ReadHeaderTimeout: 10 * time.Second}

	failed := make(chan error, 2)
	go func() { failed <- srv.ListenAndServe() }()
	if dc != nil && os.Getenv("DISCORD_GATEWAY") != "" {
		go func() { failed <- dc.RunGateway(ctx) }()
	}
	log.Print("listening on :8080")
	select {
	case err = <-failed:
	case <-ctx.Done():
	}

	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	return errors.Join(err, srv.Shutdown(ctx), bot.Shutdown(ctx))
}
