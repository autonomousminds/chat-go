# chat-go

[![Go Reference](https://pkg.go.dev/badge/github.com/autonomousminds/chat-go.svg)](https://pkg.go.dev/github.com/autonomousminds/chat-go)
[![CI](https://github.com/autonomousminds/chat-go/actions/workflows/ci.yml/badge.svg)](https://github.com/autonomousminds/chat-go/actions/workflows/ci.yml)
[![MIT License](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)

A Go SDK for chat bots that run on Slack, Microsoft Teams, Google Chat, Discord,
Telegram, WhatsApp and [more](#adapters). Write the bot once; each platform is
an adapter.

chat-go is an independent port of Vercel's TypeScript
[Chat SDK](https://github.com/vercel/chat) to idiomatic Go. It keeps the SDK's
model and its storage formats, so Go and TypeScript bots can share a state
store, and expresses it the Go way: `context.Context` on every call, `net/http`
handlers, `iter.Seq2` streams, small interfaces and typed errors.

> **Status:** before v1.0.0, the API can still change between releases.
> [PORTING.md](PORTING.md) lists what is not ported yet.

## Install

```sh
go get github.com/autonomousminds/chat-go
```

Requires Go 1.26 or later. The package is named `chat`.

## Quick start

A bot that answers when mentioned on Slack, then follows the thread:

```go
package main

import (
	"context"
	"log"
	"net/http"
	"os"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/adapter/slack"
	"github.com/autonomousminds/chat-go/state/memory"
)

func main() {
	bot, err := chat.New(context.Background(), chat.Config{
		UserName: "mybot",
		Adapters: []chat.Adapter{slack.New(slack.Config{
			BotToken:      os.Getenv("SLACK_BOT_TOKEN"),
			SigningSecret: os.Getenv("SLACK_SIGNING_SECRET"),
		})},
		State: memory.New(),
	})
	if err != nil {
		log.Fatal(err)
	}

	bot.OnMention(func(ctx context.Context, t *chat.Thread, m *chat.Message) error {
		if err := t.Subscribe(ctx); err != nil {
			return err
		}
		_, err := t.Post(ctx, chat.Markdown("Hello, **"+m.Author.FullName+"**!"))
		return err
	})
	bot.OnSubscribedMessage(func(ctx context.Context, t *chat.Thread, m *chat.Message) error {
		_, err := t.Post(ctx, chat.Text("You said: "+m.Text))
		return err
	})

	http.Handle("/webhooks/slack", bot.Webhook("slack"))
	log.Fatal(http.ListenAndServe(":8080", nil))
}
```

To run on another platform too, add its adapter to `Adapters` and mount its
webhook. The handlers stay the same.

## Examples

| Example | What it shows |
|---|---|
| [examples/telegram](examples/telegram) | An echo bot that polls, so it runs on a laptop with no public URL. Start here. |
| [examples/slack](examples/slack) | Cards, buttons, modals, thread subscriptions, streaming and a clean shutdown. |
| [examples/multiplatform](examples/multiplatform) | One bot on Slack, Teams and Discord with shared state in Redis. |

```sh
TELEGRAM_BOT_TOKEN=... go run ./examples/telegram
```

## Guide

### Stream a model's reply

`Thread.Stream` takes an iterator, so any model SDK's stream fits. It uses the
platform's own streaming where the adapter supports it, and otherwise posts a
message and edits it, or posts the finished reply where messages can't be edited.

```go
bot.OnMention(func(ctx context.Context, t *chat.Thread, m *chat.Message) error {
	var tokens iter.Seq2[string, error] = model.Stream(ctx, m.Text) // your model
	_, err := t.Stream(ctx, chat.TextChunks(tokens), chat.StreamOptions{})
	return err
})
```

Package [`ai`](https://pkg.go.dev/github.com/autonomousminds/chat-go/ai) turns a
thread into a model's conversation, and gives an agent tools to read and act in
the chat. It depends on no model SDK.

### Cards, buttons and modals

A card is a Go value, drawn as Block Kit, an Adaptive Card, a Google Chat card,
a Discord embed or plain text:

```go
t.Post(ctx, chat.CardMessage(&card.Card{
	Title: "Deploy finished",
	Children: []card.Child{
		card.Text{Content: "Build 1234 is live."},
		card.Actions{
			card.Button{ID: "rollback", Label: "Roll back", Style: card.Danger, Value: "1234"},
			card.LinkButton{Label: "Open", URL: "https://example.com/1234"},
		},
	},
}))

bot.OnAction("rollback", func(ctx context.Context, e *chat.ActionEvent) error {
	_, err := e.Thread.Post(ctx, chat.Text("Rolling back build "+e.Value))
	return err
})
```

On Slack and Teams a button can open a form with `ActionEvent.OpenModal`, and
`OnModalSubmit` receives it. See [examples/slack](examples/slack).

### Other events

`OnDirectMessage`, `OnMessage` (by regular expression), `OnReaction`,
`OnSlashCommand`, `OnMessageUpdated` and `OnMessageDeleted` register handlers the
same way. `chat.On` handles events that only some platforms send.

### Messages that arrive during a reply

By default a message that arrives while its thread's handler is still running is
**dropped**. Choose another strategy with `Config.Concurrency`:

```go
chat.Config{
	// ...
	Concurrency: chat.Concurrency{Strategy: chat.Queue},
}
```

`Queue` calls the handler once more afterwards, with the newest message and the
earlier ones in `Thread.Skipped`. `Debounce` and `Burst` first wait a moment to
collect messages sent in a row, and `Concurrent` runs handlers in parallel.

With every strategy, a message is lost when the process crashes while its handler
runs: platforms do not send it again once the webhook is answered. A handler that
must finish should hand its work to a durable queue. Stop with `Chat.Shutdown`,
which waits for running handlers.

### State

Subscriptions, locks, deduplication and queues live in a `StateStore`:

| Package | Use it for |
|---|---|
| `state/memory` | Tests and single-process bots. Lost on restart. |
| `state/redis` | Several instances, with any go-redis client. |
| `state/pg` | Several instances on PostgreSQL, with any `database/sql` driver. |

### Errors and shutdown

Handlers run in the background, after the webhook is answered. Their errors go
to `Config.OnError`, or are logged when it is nil. `Chat.Shutdown` waits for the
handlers that are running. Rate limits match `chat.ErrRateLimited`, and a feature
that a platform lacks returns an error matching `chat.ErrNotSupported`.

### Testing a bot

Package `chattest` is a chat platform in memory:

```go
platform := chattest.New("test")
bot, err := chat.New(ctx, chat.Config{Adapters: []chat.Adapter{platform}, State: memory.New()})
// register handlers ...
platform.Receive(ctx, "test:C1:T1", "@bot are you there?")
bot.Shutdown(ctx) // waits for the handler
platform.Posts()  // what the bot posted
```

### Tracing and metrics

```go
tel, err := otel.New(otel.Options{}) // github.com/autonomousminds/chat-go/otel
bot, err := chat.New(ctx, chat.Config{Telemetry: tel /* ... */})
```

[BENCHMARKS.md](BENCHMARKS.md) says what a message costs.

## Adapters

Every adapter is an `http.Handler` that checks its platform's signature or token.
The package documentation covers setup, thread IDs and the platform's limits.

| Package | Platform |
|---|---|
| [`adapter/slack`](https://pkg.go.dev/github.com/autonomousminds/chat-go/adapter/slack) | Slack, in one workspace or many |
| [`adapter/teams`](https://pkg.go.dev/github.com/autonomousminds/chat-go/adapter/teams) | Microsoft Teams |
| [`adapter/gchat`](https://pkg.go.dev/github.com/autonomousminds/chat-go/adapter/gchat) | Google Chat |
| [`adapter/discord`](https://pkg.go.dev/github.com/autonomousminds/chat-go/adapter/discord) | Discord, by interactions and the Gateway |
| [`adapter/telegram`](https://pkg.go.dev/github.com/autonomousminds/chat-go/adapter/telegram) | Telegram, by webhook or polling |
| [`adapter/whatsapp`](https://pkg.go.dev/github.com/autonomousminds/chat-go/adapter/whatsapp) | WhatsApp, through Meta's Cloud API |
| [`adapter/twilio`](https://pkg.go.dev/github.com/autonomousminds/chat-go/adapter/twilio) | SMS, MMS, RCS and WhatsApp, through Twilio |
| [`adapter/messenger`](https://pkg.go.dev/github.com/autonomousminds/chat-go/adapter/messenger) | Facebook Messenger |
| [`adapter/instagram`](https://pkg.go.dev/github.com/autonomousminds/chat-go/adapter/instagram) | Instagram direct messages |
| [`adapter/x`](https://pkg.go.dev/github.com/autonomousminds/chat-go/adapter/x) | X posts and direct messages |
| [`adapter/twitch`](https://pkg.go.dev/github.com/autonomousminds/chat-go/adapter/twitch) | Twitch chat and whispers |
| [`adapter/github`](https://pkg.go.dev/github.com/autonomousminds/chat-go/adapter/github) | GitHub issues and pull requests |
| [`adapter/gitlab`](https://pkg.go.dev/github.com/autonomousminds/chat-go/adapter/gitlab) | GitLab issues and merge requests |
| [`adapter/linear`](https://pkg.go.dev/github.com/autonomousminds/chat-go/adapter/linear) | Linear comments and agent sessions |
| [`adapter/notion`](https://pkg.go.dev/github.com/autonomousminds/chat-go/adapter/notion) | Notion comments |
| [`adapter/gmail`](https://pkg.go.dev/github.com/autonomousminds/chat-go/adapter/gmail) | Gmail |
| [`adapter/outlook`](https://pkg.go.dev/github.com/autonomousminds/chat-go/adapter/outlook) | Outlook mailboxes of Microsoft 365 |
| [`adapter/web`](https://pkg.go.dev/github.com/autonomousminds/chat-go/adapter/web) | A chat UI in the browser, for AI SDK and AG-UI clients |

What a bot can do beyond posting and reading messages depends on the platform.
A call that the platform has nothing for returns an error wrapping
`chat.ErrNotSupported`; a typing indicator is just not shown.

| Adapter | Edit | Delete | React | Typing | Quote reply | Open a DM | Ephemeral | Schedule | Modals |
|---|---|---|---|---|---|---|---|---|---|
| `slack` | ✓ | ✓ | ✓ | ✓ | | ✓ | ✓ | ✓ | ✓ |
| `teams` | ✓ | ✓ | ✓ | ✓ | | ✓ | | | ✓ |
| `gchat` | ✓ | ✓ | ✓ | | | ✓ | ✓ | | |
| `discord` | ✓ | ✓ | ✓ | ✓ | | ✓ | | | |
| `telegram` | ✓ | ✓ | ✓ | ✓ | ✓ | ✓ | | | |
| `whatsapp` | | | ✓ | ✓ | ✓ | ✓ | | | |
| `twilio` | | ✓ | | ✓ | | ✓ | | | |
| `messenger` | | | | ✓ | | ✓ | | | |
| `instagram` | | | | ✓ | | ✓ | | | |
| `x` | ✓ | ✓ | ✓ | | | ✓ | | | |
| `twitch` | | ✓ | | | ✓ | ✓ | | | |
| `github` | ✓ | ✓ | ✓ | | | | | | |
| `gitlab` | ✓ | ✓ | ✓ | | | | | | |
| `linear` | ✓ | ✓ | ✓ | ✓ | | | | | |
| `notion` | ✓ | ✓ | | | | | | | |
| `gmail` | | | | | ✓ | ✓ | | | |
| `outlook` | | | | | ✓ | ✓ | ✓ | | |
| `web` | ✓ | | | | | | | | |

For another platform, implement `chat.Adapter`; see
[CONTRIBUTING.md](CONTRIBUTING.md#writing-an-adapter).

## Contributing

Issues and pull requests are welcome; [CONTRIBUTING.md](CONTRIBUTING.md) has the
checks and style rules. Report security problems as [SECURITY.md](SECURITY.md)
describes.

## License

[MIT](LICENSE). chat-go is derived from the
[Vercel Chat SDK](https://github.com/vercel/chat), © Vercel, Inc., also under the
MIT license. It is not affiliated with or endorsed by Vercel or by any of the
platforms it connects to.
