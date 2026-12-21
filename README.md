# chat-go

A Go SDK for building chat bots that run on Slack, Microsoft Teams, Google Chat,
Discord, Telegram, WhatsApp and more. Write the bot once; each platform is an
adapter.

chat-go is a port of Vercel's TypeScript [Chat SDK](https://github.com/vercel/chat)
to idiomatic Go. It keeps the SDK's model (a `Chat` with handlers, `Thread`s you
post to, cards, modals, streaming, pluggable state) and expresses it the Go way:
`context.Context` on every call, small interfaces, `net/http` handlers, `iter.Seq`
streams and typed errors.

> **Status:** early. The port is under way; see [PORTING.md](PORTING.md) for what
> is done and what comes next. APIs will change until v0.1.0.

## Packages

| Package | What it is |
|---|---|
| `markdown` | The message format every adapter shares: an mdast-compatible Markdown tree, a GFM parser, a writer and plain-text extraction. |

## Development

```sh
go test -race ./...
go vet ./...
```

Requires Go 1.24 or later.

## License

MIT. Portions are derived from the Vercel Chat SDK, © Vercel, Inc., also under
the MIT license.
