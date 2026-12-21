# chat-go

A Go port of Vercel's TypeScript Chat SDK (https://github.com/vercel/chat).
PORTING.md tracks which TypeScript packages are ported and how they map to Go.

## The quality bar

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

## Porting rules

- Port behaviour, not syntax. Read the TypeScript tests first: they are the
  spec. Port the test cases that pin behaviour as table-driven Go tests.
- Keep wire formats compatible with the TypeScript SDK (mdast JSON, serialised
  messages and threads, state keys) so the two can share a state store.
- Name things the Go way (`ThreadID`, `PostMessage`), keep the TypeScript
  concepts.

## Commands

```sh
gofmt -l .            # must print nothing
go vet ./...
go test -race ./...
```
