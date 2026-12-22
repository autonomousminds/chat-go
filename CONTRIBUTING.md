# Contributing

Bug reports, fixes and new adapters are welcome. For anything larger than a
fix, open an issue first so we can agree on the approach. Report security
problems privately, as [SECURITY.md](SECURITY.md) describes.

By contributing you agree that your work is released under the
[MIT License](LICENSE).

## Checks

```sh
gofmt -l .            # must print nothing
go vet ./...
go test -race ./...
golangci-lint run     # v2, configured in .golangci.yml
govulncheck ./...
```

The Redis and Postgres state store tests are skipped unless they have a server:

```sh
REDIS_URL=redis://localhost:6379 \
DATABASE_URL='postgres://postgres:postgres@localhost:5432/postgres?sslmode=disable' \
go test -race ./state/...
```

CI runs all of this, with both servers, on every pull request.

## Style

This code should read like the Go standard library: plain, obvious and
documented. Prefer the boring construct.

- `context.Context` is the first parameter of anything that does I/O or waits.
- Small interfaces, defined where they are used. Optional adapter features are
  separate interfaces checked with a type assertion, not methods that return
  "not implemented".
- Errors: wrap with `%w`, compare with `errors.Is`/`errors.As`. Exported
  sentinel errors and error types live in `errors.go` of their package. Never
  log and continue in place of returning an error.
- No reflection, no `interface{}` in public APIs where a type would do, no
  global mutable state, no init() side effects.
- Streams are `iter.Seq`/`iter.Seq2`; HTTP entry points are `http.Handler`.
- Every exported identifier has a doc comment that starts with its name.
- Order each file by importance: exported API first, helpers last.
- Dependencies: standard library first. A third-party module needs a reason
  (goldmark for Markdown, official platform SDKs only where they save real work).

## Porting from the TypeScript SDK

chat-go follows [vercel/chat](https://github.com/vercel/chat).
[PORTING.md](PORTING.md) tracks which packages are ported, how they map to Go
and where the two differ. Update it with your change.

- Port behaviour, not syntax. Read the TypeScript tests first: they are the
  spec. Port the test cases that pin behaviour as table-driven Go tests.
- Keep wire formats compatible with the TypeScript SDK (mdast JSON, serialised
  messages and threads, state keys) so the two can share a state store.
- Name things the Go way (`ThreadID`, `PostMessage`), keep the TypeScript
  concepts.

## Writing an adapter

Implement `chat.Adapter`, plus the optional interfaces in
[adapter.go](adapter.go) that the platform supports (`Streamer`, `ModalOpener`,
`DMOpener` and so on). Verify every webhook's signature, and test the adapter
end to end against a fake platform API, as the existing ones do. A new
`StateStore` should pass the suite in `state/statetest`.
