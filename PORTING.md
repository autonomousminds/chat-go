# Porting plan

Source: https://github.com/vercel/chat (TypeScript). Sizes are lines of
non-test TypeScript at the time the port started (December 2026).

## Layout

| TypeScript | Go | Status |
|---|---|---|
| `chat/src/markdown.ts` (mdast, remark) | `markdown` | ✅ tree, GFM parser, writer, plain text, JSON |
| `chat/src/types.ts`, `message.ts`, `errors.ts`, `emoji.ts` | `chat` (root) | ✅ |
| `chat/src/cards.ts`, `modals.ts`, `jsx-runtime.ts` | `card` | ✅ builders, JSON, fallback text |
| `chat/src/chat.ts`, `thread.ts`, `channel.ts` (≈6.5k) | `chat` (root), `chattest` | ✅ routing, dedupe, locks, drop/queue/debounce/burst/concurrent, turns and abort, modals, state |
| `chat/src/streaming-markdown.ts`, `plan.ts`, `streaming-plan.ts` | `chat` (root), `markdown` | 🟡 streaming renderer and post-and-edit fallback done; plans not yet |
| `chat/src/history`, `transcripts.ts`, `thread-history.ts` | `history` | planned |
| `chat/src/ai` | `ai` | planned |
| `chat/src/otel` | `otel` | planned |
| `adapter-shared` | `adapter/internal/shared` | planned |
| `state-memory`, `state-redis`, `state-ioredis`, `state-pg` | `state/memory`, `state/redis`, `state/pg` | ✅ all pass the `statetest` conformance suite; redis uses go-redis (any `UniversalClient`), pg uses `database/sql` with any driver. ioredis needs no port. |
| `adapter-slack` (16.5k) | `adapter/slack` | 🟡 core ported: webhooks, events, interactivity, slash commands, posting, cards, modals, fetching, multi-workspace installs, native streaming |
| `adapter-teams` (9k) | `adapter/teams` | 🟡 core ported: Bot Framework token checks, messages, edits, reactions, card actions, dialogs, typeahead, feedback, installs, posting, DMs, native streaming in 1:1 chats |
| `adapter-whatsapp` (4k), `adapter-twilio` (3k) | `adapter/whatsapp`, `adapter/twilio` | planned |
| `adapter-gchat`, `adapter-discord`, `adapter-telegram` | `adapter/...` | planned |
| `adapter-github`, `adapter-gitlab`, `adapter-linear`, `adapter-notion` | `adapter/...` | planned |
| `adapter-gmail`, `adapter-messenger`, `adapter-instagram`, `adapter-x`, `adapter-twitch`, `adapter-web` | `adapter/...` | planned |
| `catalog`, `create-chat-sdk` | not ported | JavaScript tooling |

## Translation rules

- `Promise<T>` → `(T, error)` with `context.Context` first.
- Optional adapter methods (`stream?`, `openModal?`, …) → separate interfaces
  (`Streamer`, `ModalOpener`, …) discovered with a type assertion.
- `AsyncIterable<string | StreamChunk>` → `iter.Seq2[StreamChunk, error]`.
- `handleWebhook(Request): Response` → `http.Handler`; background work runs on
  a goroutine tied to the Chat's lifetime unless the caller supplies its own
  `WaitUntil`.
- JSX cards → typed builder functions in `card`.
- `null | undefined` → zero values, or pointers where "unset" differs from zero.

## Deferred

Known gaps, to close before calling the core complete:

- A full port of `remend` (vercel/streamdown) for healing partial Markdown.
  `markdown.Heal` covers the common cases only.
- Callback-URL receipts for buttons and modals.
- Cancellation scopes beyond a single turn.
- `PostableObject`, `Plan` and `StreamingPlan`.
- The `history`/transcripts API, `ai` and `otel` packages.
- `state/pg` does not yet check table grants at start-up, as the TypeScript
  adapter's `verifySchema` does.

Slack, not yet ported:

- Socket mode, Slack Code channels and agent view/sessions
  (`session_status` on streams).
- Link unfurl enrichment; parsing rich_text, layout blocks and legacy
  attachments into the message body.
- Channel and user-group names for incoming `<#C…>` and `<!subteam^…>`
  mentions (user mentions are named).
- `member_joined_channel`, `app_uninstalled`, `tokens_revoked` and
  `user_change` events.
- Configurable feedback buttons and caller-supplied stream-end blocks.
- The mrkdwn parse budget beyond the 16 KiB length cap.

Teams, not yet ported:

- Microsoft Graph: message history (FetchMessages, channel messages, thread
  lists, channel info), user lookup with email, and Graph-hosted files.
- Agent 365 (Entra-issued) inbound tokens, and certificate credentials.
- Targeted (ephemeral) messages and the post-ephemeral fallback.
- Raw Adaptive Card messages (`adaptiveCard` postables) and the
  dependency-free `cards-primitives` subpath.
