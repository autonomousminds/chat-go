// Command telegram is an echo bot on Telegram. It polls for updates, so it
// needs no public URL: create a bot with @BotFather and run
//
//	TELEGRAM_BOT_TOKEN=... go run ./examples/telegram
package main

import (
	"context"
	"errors"
	"log"
	"os"
	"os/signal"
	"syscall"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/adapter/telegram"
	"github.com/autonomousminds/chat-go/state/memory"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx); err != nil && !errors.Is(err, context.Canceled) {
		log.Fatal(err)
	}
}

func run(ctx context.Context) (err error) {
	tg := telegram.New(telegram.Config{BotToken: os.Getenv("TELEGRAM_BOT_TOKEN")})
	bot, err := chat.New(ctx, chat.Config{
		UserName: "echo",
		Adapters: []chat.Adapter{tg},
		State:    memory.New(),
	})
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, bot.Shutdown(context.WithoutCancel(ctx))) }()

	echo := func(ctx context.Context, t *chat.Thread, m *chat.Message) error {
		_, err := t.Post(ctx, chat.Markdown("You said: **"+m.Text+"**"))
		return err
	}
	bot.OnDirectMessage(echo)
	bot.OnMention(echo) // in groups

	log.Print("polling Telegram; press Ctrl+C to stop")
	return tg.RunPolling(ctx, telegram.PollingConfig{})
}
