# Benchmarks

Measured on 2026-12-23 with Go 1.27.5 on Linux, on four CPUs of a virtual Intel
Xeon at 2.10 GHz, one call at a time where nothing else is said. Redis 7 and
PostgreSQL 16 ran on the same machine with their default settings, so the numbers
for them are mostly round trips.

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
| `HandleMessage`: a message no handler matches | 12 µs | 4.7 KB | 70 |
| `Reply`: a mention answered with a post | 24 µs | 9.0 KB | 145 |
| `StreamedReply`: a mention answered with 100 streamed words | 190 µs | 14.8 KB | 167 |
| `MessageJSON`: reading and writing a stored message | 18 µs | 5.3 KB | 50 |

About 6 µs of handling a message is the goroutine that keeps the thread's lock alive.

### Under load

`ReplyParallel` is `Reply` on all four CPUs at once, each in a thread of its own:
21 µs a reply, or about 48,000 replies a second with the store in memory. More
CPUs do not help here: one alone takes 15 µs. With a store on the network, a reply
mostly waits for the store, and then they do, as `ParallelTurns` below shows.

`OpenTurns` starts 10,000 conversations whose handlers all wait for a model, then
lets them answer. An open turn holds 16 KB, its goroutines' stacks included, so
the 10,000 take 163 MB. Starting and finishing them takes 0.29 s.

## Webhooks

A signed webhook with a new message, from the HTTP request to the end of the
handler. It includes checking the signature, except for Google Chat, Slack and
Teams, whose check is turned off. Slack is answered only once the Chat has
recorded the event, which takes a second goroutine and half of its time.

| Adapter | Time | Memory | Allocations |
|---|---:|---:|---:|
| Telegram | 10 µs | 7.6 KB | 36 |
| Google Chat | 27 µs | 15.0 KB | 170 |
| Teams | 29 µs | 14.9 KB | 182 |
| WhatsApp | 29 µs | 16.5 KB | 179 |
| GitHub | 37 µs | 20.1 KB | 198 |
| Slack | 96 µs | 22.0 KB | 344 |
| Discord (Ed25519) | 102 µs | 12.1 KB | 102 |

## Markdown

| Benchmark | Time | Memory | Allocations |
|---|---:|---:|---:|
| `Parse/short`: 29 bytes | 7 µs | 3.7 KB | 68 |
| `Parse/reply`: 200 bytes with a list, a table and code | 35 µs | 18 KB | 323 |
| `Parse/long`: 10 KB | 1.6 ms | 803 KB | 14,643 |
| `String`: writing the reply | 27 µs | 12 KB | 232 |
| `StreamRenderer`: 47 KB in 8,000 pieces | 1.9 ms | 3.8 MB | 411 |

## State stores

`Turn` is what one message in a quiet thread asks of the store: five calls.
`Queue` puts a message in a queue and takes it out. `History` appends to a list
of 50 and reads it. `ParallelTurns` handles 64 turns at once, each in its own
thread; its time is the average between two turns.

| Store | Turn | Queue | History | ParallelTurns |
|---|---:|---:|---:|---:|
| `state/memory` | 1.6 µs | 0.3 µs | 2.0 µs | 2.0 µs |
| `state/redis` | 216 µs | 116 µs | 113 µs | 43 µs |
| `state/pg` | 618 µs | 969 µs | 2.3 ms | 136 µs |
