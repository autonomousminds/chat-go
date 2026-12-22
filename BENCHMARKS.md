# Benchmarks

Measured on 2026-12-22 with Go 1.27.5 on Linux, on four CPUs of a virtual Intel
Xeon at 2.10 GHz, one call at a time where nothing else is said. Redis 7 and PostgreSQL 16 ran on the same machine with their
default settings, so the numbers for them are mostly round trips.

To run them, with the stores if there are servers:

```sh
REDIS_URL=redis://localhost:6379 \
DATABASE_URL='postgres://postgres:postgres@localhost:5432/postgres?sslmode=disable' \
go test -run '^$' -bench . ./...
```

Every pull request shows how it changes them, in the summary of its CI run.

## Handling a message

| Benchmark | Time | Memory | Allocations |
|---|---:|---:|---:|
| `HandleMessage`: a message no handler matches | 10 µs | 2.9 KB | 43 |
| `Reply`: a mention answered with a post | 17 µs | 7.1 KB | 118 |
| `StreamedReply`: a mention answered with 100 streamed words | 77 µs | 11.7 KB | 123 |
| `MessageJSON`: reading and writing a stored message | 15 µs | 5.2 KB | 50 |

### Under load

`ReplyParallel` is `Reply` on all four CPUs at once, each in a thread of its own:
8 µs a reply, or about 126,000 replies a second with the store in memory.

`OpenTurns` starts 10,000 conversations whose handlers all wait for a model, then
lets them answer. An open turn holds 17 KB, its goroutines' stacks included, so
the 10,000 take 168 MB. Starting and finishing them takes 0.16 s.

## Webhooks

A signed webhook with a new message, from the HTTP request to the end of the
handler. It includes checking the signature, except for Google Chat, Slack and
Teams, whose check is turned off.

| Adapter | Time | Memory | Allocations |
|---|---:|---:|---:|
| Telegram | 9 µs | 7.1 KB | 31 |
| Google Chat | 16 µs | 11.1 KB | 107 |
| Teams | 18 µs | 11.6 KB | 139 |
| WhatsApp | 19 µs | 12.2 KB | 123 |
| GitHub | 25 µs | 16.3 KB | 154 |
| Slack | 31 µs | 15.2 KB | 232 |
| Discord (Ed25519) | 81 µs | 9.5 KB | 68 |

## Markdown

| Benchmark | Time | Memory | Allocations |
|---|---:|---:|---:|
| `Parse/short`: 29 bytes | 6 µs | 3.6 KB | 68 |
| `Parse/reply`: 200 bytes with a list, a table and code | 30 µs | 17 KB | 318 |
| `Parse/long`: 10 KB | 1.3 ms | 769 KB | 14,393 |
| `String`: writing the reply | 18 µs | 13 KB | 165 |
| `StreamRenderer`: 47 KB in 8,000 pieces | 1.4 ms | 3.6 MB | 286 |

## State stores

`Turn` is what one message in a quiet thread asks of the store: five calls.
`Queue` puts a message in a queue and takes it out. `History` appends to a list
of 50 and reads it. `ParallelTurns` handles 64 turns at once, each in its own
thread; its time is the average between two turns.

| Store | Turn | Queue | History | ParallelTurns |
|---|---:|---:|---:|---:|
| `state/memory` | 1.4 µs | 0.3 µs | 1.7 µs | 1.8 µs |
| `state/redis` | 174 µs | 85 µs | 90 µs | 32 µs |
| `state/pg` | 467 µs | 647 µs | 1.1 ms | 130 µs |
