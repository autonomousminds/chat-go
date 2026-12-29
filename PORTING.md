# Porting notes

How the TypeScript packages map to Go, what is not ported yet, and where chat-go
differs on purpose.

Source: https://github.com/vercel/chat (TypeScript). Sizes are lines of
non-test TypeScript at the time the port started (December 2026).

## Layout

| TypeScript | Go | Status |
|---|---|---|
| `chat/src/markdown.ts` (mdast, remark) | `markdown` | ✅ tree, GFM parser, writer, plain text, JSON |
| `chat/src/types.ts`, `message.ts`, `errors.ts`, `emoji.ts` | `chat` (root) | ✅ |
| `chat/src/cards.ts`, `modals.ts`, `jsx-runtime.ts` | `card` | ✅ builders, JSON, fallback text |
| `chat/src/chat.ts`, `thread.ts`, `channel.ts` (≈6.5k) | `chat` (root), `chattest` | ✅ routing, dedupe, locks, drop/queue/debounce/burst/concurrent, turns and abort, modals, state |
| `chat/src/streaming-markdown.ts`, `plan.ts`, `streaming-plan.ts` | `chat` (root), `markdown` | ✅ streaming renderer, post-and-edit fallback, `Plan` (native on Slack, edited text elsewhere); `StreamingPlan` is `StreamOptions` |
| `chat/src/history`, `transcripts.ts`, `thread-history.ts` | `history`, `chat` (root) | ✅ per-user history across platforms (`history.Store`: append, list with filters, count, delete, prompt entries) in the TypeScript storage format; thread history in the root package. Thread and channel listing is `Thread.Messages`, `Channel.Messages` and `Channel.Threads` |
| `chat/src/ai` | `ai` | 🟡 `Messages` (chat messages to a model conversation, with images, text files and fenced link details) and `Tools` (the 17 agent tools with JSON Schemas, presets, approval flags and conversation scope), with no model SDK. `decide` is not yet ported |
| `chat/src/otel`, `telemetry.ts` | `otel`, `chat` (root) | ✅ `chat.Telemetry` (spans and decision events, no dependency) and `otel.New` on OpenTelemetry: the same span names, metric names, buckets and attributes as TypeScript |
| `adapter-shared` | `internal/...` | 🟡 per helper, as adapters need them: `callback` (button data), `codefence`, `meta` (Meta webhooks), `secret`, `utf16` (platform length limits) |
| `state-memory`, `state-redis`, `state-ioredis`, `state-pg` | `state/memory`, `state/redis`, `state/pg` | ✅ all pass the `statetest` conformance suite; redis uses go-redis (any `UniversalClient`), pg uses `database/sql` with any driver. ioredis needs no port. |
| `adapter-slack` (16.5k) | `adapter/slack` | 🟡 core ported: webhooks, events, interactivity, slash commands, posting, cards, modals, fetching, multi-workspace installs, native streaming, agent view (agent sessions: per-message DM threads, processing/active states, Stop cancelling the turn, session titles and renames) |
| `adapter-teams` (9k) | `adapter/teams` | 🟡 core ported: Bot Framework token checks, messages, edits, reactions, card actions, dialogs, typeahead, feedback, installs, posting, DMs, native streaming in 1:1 chats and, as the answer to a message, in channels and group chats |
| `adapter-whatsapp` (4k) | `adapter/whatsapp` | ✅ webhooks with signature checks, messages, media both ways, reply buttons and call-to-action cards, templates, reactions, typing and read receipts, delivery statuses, user-ID (BSUID) identity linking |
| `adapter-twilio` (3k) | `adapter/twilio` | ✅ SMS, MMS, RCS and WhatsApp over Programmable Messaging: signed webhooks, media both ways, rich cards through the Content API (cached by hash, plain-text fallback), templates, button taps, typing on WhatsApp/RCS, two-way history. Voice (TwiML) not yet ported |
| `adapter-gchat` (≈5k) | `adapter/gchat` | ✅ HTTP endpoint (add-on event format) and Pub/Sub pushes of Workspace Events, each verified by its own token check (endpoint ID token, project-number token, push ID token); mentions, card clicks with form inputs, reactions, cards v2, posting in threads, ephemeral messages, edits, DMs (find or set up), history and thread listing, Workspace Events subscriptions kept alive per space, user name cache |
| `adapter-discord` (≈4.4k) | `adapter/discord` | ✅ Ed25519-signed interactions (buttons, selects, slash commands answered through the interaction), a native Gateway client (`RunGateway`: identify, heartbeats, resume, per-channel ordering), forwarded Gateway events from a TypeScript listener, mentions that start threads, reactions, embeds and Components v2 cards, files, edits, DMs, history and thread listing |
| `adapter-telegram` (≈7.3k) | `adapter/telegram` | ✅ Webhook with secret token and update dedupe, long polling (`RunPolling`), mentions and bot commands, inline-keyboard cards and callback queries, reactions, albums collected into one message, Telegram Business accounts, rich messages with MarkdownV2 and plain-text fallbacks, long messages truncated or split, streaming by edits or native drafts, files and albums, forum topics, history from a message cache and the state store |
| `adapter-github` (≈2.4k) | `adapter/github` | ✅ Signed webhooks; new issues, issue and pull request comments, review comment threads; personal access token, GitHub App (one installation or learnt per repository) or installation tokens from a function; cards as Markdown, reactions, edits, history with page cursors, open pull requests as threads |
| `adapter-gitlab` (≈1.9k) | `adapter/gitlab` | ✅ Webhooks verified by signing token (Standard Webhooks), secret token or a function; comments routed to their discussion, reactions (award emoji) both ways, internal and confidential notes kept out, file uploads, cards as Markdown, history, open merge requests as threads, `Request` for other API calls |
| `adapter-linear` (≈2.7k) | `adapter/linear` | ✅ Signed webhooks with timestamp check, or a verifier function; comment threads (new, edited and deleted comments, reactions both ways) or agent sessions (prompts as mentions, response activities, thoughts as typing, streamed actions, errors and plans); API key, OAuth token, token function, client credentials (renewed, also after a 401), or OAuth installs per organization with encrypted, refreshed tokens; comment ownership checks, history, `GraphQL` for other calls. Every query is checked against Linear's published schema |
| `adapter-notion` (≈2k) | `adapter/notion` | ✅ Signed webhooks with event dedupe and the verification handshake; comments on pages and on blocks, followed to their page; mention by name, every comment, or keywords; posting new discussions or replies (split at 1,900 characters), files and imported URLs as attachments, edits and deletes after an ownership check, streaming by timed edits, history both ways, a rate limiter and 429/529 retries, `Request` for other API calls |
| `adapter-messenger` (≈1.4k) | `adapter/messenger` | ✅ Signed Page webhooks and the subscription handshake; messages, postbacks (chat callback data or legacy payloads) and reactions; text over 2,000 characters split over several messages; cards as generic or button templates, or text; streaming sent once complete; typing and mark-seen; profiles for thread names; history recorded by the Chat |
| `adapter-instagram` (≈1.5k) | `adapter/instagram` | ✅ Signed webhooks and the subscription handshake; messages with attachments and story replies, quick replies and postbacks as actions, reactions; plain text with links written out, split over several messages at 1,000 bytes; deletions; cards as quick replies, generic or button templates, or text; files uploaded and sent first; `PostHumanAgentMessage`; `ErrWindowClosed` for the 24-hour window; profiles; history recorded by the Chat |
| `adapter-gmail` (≈2.1k) | `adapter/gmail` | ✅ Label-based handoff: Pub/Sub pushes verified by ID token (or a custom verifier), `Watch` and `Sync` with the saved cursor, coalescing to the newest email of a conversation, durable delivered and failed receipts under the TypeScript state keys, a renewed sync lock, rescan of an expired cursor; replies with In-Reply-To and References, reply-all, recipient routes, `PostPrivate`, `Reply`, history paging, attachments restored from Gmail; the API client, MIME parsing and composing, and `Continuation` work without a Chat |
| `adapter-x` (≈1.7k, without XChat) | `adapter/x` | ✅ Activity API webhooks with the CRC check and signature verification; mentions and DMs (batched DM deliveries, the bot's own echoes recognised without memory); replies chained under the latest mention and the bot's own replies, top-level posts on `x:public`, DMs by participant; plain text with links written out, cards as text; chunked image uploads for posts and DMs; edits, deletes and likes; streaming posted once complete; DM history from X, post history from a bounded cache; static token, token function or managed OAuth refresh with rotated tokens saved (optionally encrypted) in the state store |
| `adapter-twitch` (≈1.8k) | `adapter/twitch` | ✅ EventSub webhooks with signature and age checks, the subscription challenge and revocations; chat messages (structured mentions and replies to the bot, reply parents, shared-chat copies and the bot's own messages dropped) and whispers; one-line plain text cut at a word, tables as "Header: value" pairs, cards joined by " · "; replies, Twitch's drop reasons as `DroppedError`, moderator deletes, longer whispers to people who whispered first; app tokens minted and shared through the state store, user tokens static, from a function or refreshed and shared; renewal and one retry on a 401; `SubscribeToChat` and `SubscribeToWhispers` |
| `adapter-web` (≈1.5k server side) | `adapter/web` | ✅ The browser's request runs the handlers (`Host.HandleMessage`/`HandleAction`) and their replies stream back as server-sent events in the AI SDK UI message stream or AG-UI protocol; only the newest user message is read, with tool parts dropped; text, reasoning, task and plan parts; cards as data-card parts, with buttons hidden from other users and callback URLs removed; card edits in the same or an action request; action requests checked against the controls each user was sent; history recorded by the Chat. The client helpers (`/react`, `/vue`, `/svelte`, `sendWebAction`) are browser code and stay TypeScript |
| none | `adapter/outlook` | ✅ Only in Go: Outlook mailboxes of Microsoft 365 through Microsoft Graph. `Sync` hands off new mail of the inbox once each, on a timer or after change notifications (`Subscribe`); the whole conversation is the thread; answers quote the email and go to its sender or, with `ReplyAll`, to everyone, or with `ReplyTo` to chosen people; HTML from Markdown, or with it (`HTML`, cleaned), files, pictures in the text, history, recipient routes, `Email.IsSenderVerified` from Exchange's own checks |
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
- `PostableObject` → typed methods: `Thread.PostPlan` and `Channel.PostPlan`
  take a `*Plan`, and adapters draw plans through `PlanPoster` (typed
  `PlanModel`, no `kind` string). Plan methods return `ErrPlanNotPosted`
  where TypeScript returns `null`, and return edit errors instead of
  logging them. The text list is posted as Markdown with hard line breaks, not
  as raw text, which Teams and GitLab show on one line. `addTask({autoCompletePrevious: false})` is
  `AddTaskOptions{KeepPrevious: true}`.
- `createChatTools` / `createTanStackTools` → `ai.Tools(chat, opts)`,
  returning SDK-neutral `ai.Tool` values (name, description, JSON Schema,
  `NeedsApproval`, `Run`). The scope is explicit: `Scope`, or `Unscoped`;
  there is no "conversation being handled" default. `getUser` and
  `sendDirectMessage` take an optional `adapter` argument, defaulting to the
  scope's adapter, in place of detecting it from the user ID. Tool
  `overrides` are plain struct edits on the returned values. `Approval`
  can also make a reading tool ask first, and `Run` refuses a call without
  its required arguments.
- `toAiMessages` → `ai.Messages`, returning `ai.Message{Role, Content,
  Files}`; a failed attachment download is an error, not a logged skip,
  unless `OnAttachmentError` is set.
- `ChatTelemetry` → `chat.Telemetry`: `StartSpan` returns the span's
  context, attributes are `slog.Attr`, and there is no `runDetached`
  (background work already runs on its own context).
- `new StreamingPlan(stream, opts)` → `Thread.Stream(ctx, chunks,
  StreamOptions{...})`: `groupTasks` is `TaskDisplay`, `endWith` and
  `sessionStatus` are in `slack.StreamOptions`, set as `StreamOptions.Platform`.
- Events only Slack has (assistant threads, agent sessions, App Home) are
  types of `adapter/slack`, handled with `chat.On` instead of a method each.
- What only adapters call (`processMessage`, `getState`, …) is `chat.Host`,
  which `Initialize` receives, and not part of `Chat`.
- `null | undefined` → zero values, or pointers where "unset" differs from zero.

## Deferred

Known gaps, to close before calling the core complete:

- `chat/workflow` (durable workflows) and the approvals built on it.
- Per-installation isolation of state and locks, for one bot installed in
  many workspaces.
- Cancellation scopes beyond a single thread.
- `ai.decide` (it needs the AI SDK's decision model). `history.channel.listThreadsWithMessages`
  is not ported (`Channel.Threads` then `Thread.Messages` does the same).
- `state/pg` does not yet check table grants at start-up, as the TypeScript
  adapter's `verifySchema` does.

The core differs from the TypeScript SDK in these ways:

- Under a channel-wide lock, each thread with queued messages gets a turn.
  TypeScript handles the newest message of the whole channel and drops those
  of its other threads.
- A message queued just as the lock is let go is handled at once, not when the
  next one arrives, and messages already taken from the queue are handled when
  the state store then fails.
- The key that drops duplicate messages has the channel's ID in it
  (`dedupe:<channel ID>:<message ID>`), because Slack's and Teams' message IDs
  repeat across channels. While a Go and a TypeScript bot share a store, both
  could handle the same message.
- A link to a message can still fetch it after the message was queued or stored.
  In TypeScript `fetchMessage` is gone then.
- `queueEntryTtlMs` does not count the wait of `debounce` and `burst`.
- A message queued just after another got the lock counts as the newer of the
  two, also when the processes that took them have clocks that differ.
- When a handler outlives its lock, the messages of other threads that were
  taken from the same queue wait until the lock is free again.
- Messages that a cut-short `Shutdown` had taken from the queue go back to its
  front, in stores that implement `QueueRestorer`, as all three here do.
- Messages delivered right after each other keep their order: each waits until
  the one before it in its channel has the lock or its place in the queue, for
  at most 10 seconds. With several processes, that order is kept in the state
  store, so messages that come in while it fails can change places.
- Reactions, button presses and slash commands of one user, and edits and the
  deletion of one message, are handled in the order they came in: each waits
  for the handlers of the one before it, for at most a second. Other events
  start in order, 10 milliseconds apart when their handlers take longer.
- A call to the state store that a message depends on is made up to three times
  before the message counts as failed. If the store queued a message but its
  answer got lost, and another handler takes the message before the second try,
  it is handled twice.
- With `Drop`, a message whose first try to lock the thread failed, and that then
  finds it locked, cannot tell another handler's lock from its own. It waits for
  up to 30 seconds, so it may be answered after the handler before it instead of
  being dropped.
- When storing the stop of `AbortTurn` for other processes fails and the next
  turn starts before the second try, the stop is given up so that it does not
  hit that turn. With `Concurrent`, older turns in other processes then go on.
- Messages wait in the queue for whoever has the lock. Every 5 seconds the
  process that queued them checks that somebody has it, so they are also
  answered when the holder crashed or the store was down for a while, unless
  they have expired by then. A message that the store kept from the queue, or
  a turn that it kept from starting, is tried again for as long.
- The recorded history leaves out messages the bot deleted, listed under
  `msg-history-deleted:{id}`, which TypeScript does not read. The bot's posts
  are recorded for the channel as well as the thread, as incoming messages are.
  A post to a channel is also recorded for the thread it starts, a command
  that was sent as a message (Telegram) like any message, and a direct message
  in place of an ephemeral one for the direct conversation. A thread that
  shares its ID with its channel is read without the channel's other threads.
  An edited message keeps its recorded text, as in TypeScript, unless the edit
  gave it another ID. Such an edit is a new entry among the 100 that are kept,
  so in a full history the oldest message makes room for it.
- A message whose history cannot be recorded is still handled; the failure goes
  to `Config.OnError`.
- A `Shutdown` that is cut short waits two seconds more for the handlers it
  cancelled, so that a streamed reply gets the text that arrived.
- A cancelled stream ends at once, not at the source's next chunk.
- When the last edit of a streamed reply fails, other than for a rate limit,
  the reply is posted as a new message and the unfinished one deleted. Slack
  refuses edits longer than one message, which used to lose the reply.
- When a streamed reply has no text and the platform refuses to blank the
  placeholder, the placeholder is deleted, and the history does not record a
  message.
- A streamed reply without text and without a placeholder posts nothing.
  TypeScript posts a space, which most platforms refuse.
- The callback of a button posted with `Chat.Thread` at the top level of a
  channel works in the thread that the message starts.
- Messages without an ID are never duplicates.
- An emoji can also be given as its character or its Slack shortcode, on every
  platform. TypeScript passes on what is not one of its names.
- `MentionUser` gives Google Chat's own markup, `<users/{id}>`. TypeScript gives
  `<@users/{id}>`, which Google Chat shows as text.
- A reaction with a skin tone is the emoji without it, also when the emoji has
  no mapping, and one that lacks the
  U+FE0F selector is recognised; `RawEmoji` keeps the platform's form. Emoji
  placeholders may hold any name, such as `party-parrot`.
- The identity resolver also runs for skipped messages.
- The context of a modal outlives the modals pushed over it.
- `Reply` and `PostEphemeral` clear the typing indicator, and a thread knows
  that its handler has unsubscribed it.
- A stream whose first post was cut short does not post its text again.
- When the first text of a stream cannot be posted, the whole reply is posted
  once it is complete, instead of leaving only its first words. Telegram and
  Notion do the same. A last edit, or the deletion of a placeholder, that fails
  in passing is repeated for up to seven seconds.
- A call that is under way when a stream is cancelled gets a second to finish.
  The platform would do its part anyway, and the text would show twice. This
  includes the post of a complete reply, on the platforms that cannot edit too.
- A call to the state store fails after five seconds, and is made again where a
  message depends on it. A connection that goes silent could hang for many
  minutes, and the messages behind it would expire.
- An access token is renewed before it expires; if that fails, Teams, Google
  Chat, GitHub and Linear go on with the old one while it lasts. Without one, a
  token request that fails in passing is made again, up to three times in seven
  seconds, also on Gmail, Twitch and X: the message would be lost.

Slack, not yet ported:

- Socket mode and Slack Code channels.
- Suggested prompts set from the configuration on thread open (the
  adapter's `SetSuggestedPrompts` does it by hand), and the configured
  default loading messages.
- Agent view: a session's state is set and its errors returned, not
  logged and skipped; the turn of a stopped session is cancelled before
  the stop handlers run.
- Waiting for Slack's link previews: a link has the preview only when the
  message already carries it.
- Channel and user-group names for incoming `<#C…>` and `<!subteam^…>`
  mentions (user mentions are named).
- Configurable feedback buttons and caller-supplied stream-end blocks.
- The mrkdwn parse budget beyond the 16 KiB length cap.

Slack differs from the TypeScript adapter in these ways:

- Links in rich text lists are in `Links`, and a link to a reply in a thread
  can fetch it.
- `ListThreads` pages by timestamp, so threads beyond a page's limit are on
  the next one, and paging a channel forward starts at its beginning, whether
  Slack answers with the oldest or the newest messages first.
- `FetchMessage` returns nil for a message that is gone, also when Slack keeps
  a stand-in for it because it has replies.
- Cards split fields and actions over as many blocks as Slack's limits need,
  leave out empty texts, and refuse a menu with too many options.
- An edit, ephemeral or scheduled message with more text than Slack takes is
  `ErrTooLong`; a new message, and a streamed reply that is posted and
  edited, is split.
- An upload whose message Slack does not report is sent, with an ID that
  starts with `file-`; only a failure before the files are shared is an error.
- Streaming that one workspace rejects stays on for the others.
- A native stream sends its text as chunks only, as Slack rejects a stream
  that mixes them with `markdown_text`, and goes on in a new message before it
  reaches Slack's 12,000 characters or 50 tasks.
- A streaming call that fails in passing is made up to three more times, over
  seven seconds, and a stream that Slack ended early goes on in a new message,
  instead of ending the reply.
- A streamed reply is not cut within a line of code unless the line takes
  longer than a minute, and `@names` in code in lists and quotes stay as they
  are.
- The time, date-time, user, channel and conversation pickers of native
  blocks have their values in actions and modal submissions.
- An installation store that fails is a 500 to Slack, also for interactions
  and slash commands.
- `MemberJoinedChannelEvent.ChannelID` is a channel ID, `slack:C1`.
- `UpdateModal` keeps the context of a modal, by a record of open views in the
  state store. TypeScript's `updateModal` drops it, so the submission does not
  know its thread.
- A message typed in Slack is read from its rich text blocks, so punctuation
  that looks like Markdown, such as `__init__` or `2.`, stays in its text.
- Rich text between other blocks, such as a header and buttons, is read with
  them, where the TypeScript adapter falls back to the notification text.
- An attachment with blocks is read from them, and a message that the author
  forwards is a quote after their own text, with its files in `Attachments`.
  Users named in a forwarded message are not mentioned by it.
- History leaves out Slack's stand-ins for deleted messages.
- Markdown links in the texts and fields of cards are links.
- Slack's refusal of a request to a `response_url` is an error.
- Addresses that Slack links inside code are read as the text Slack shows, and
  a date token as its fallback.
- `@names` in any fenced code block stay as they are, and names may have
  accents.
- A code block in a list or a quote is closed and opened again when a reply is
  cut inside it. Where it is indented by four columns or more, the next message
  opens it in a list item.
- A list cut before a line that is indented by four columns or more goes on in
  list items, as the line would be code by itself.
- The text before a new task card or plan is sent first, even if its line is not
  complete, so that it stays above the card.
- Pins, reminders and changes of who can see or post in a channel are notices,
  not messages, and reach no handler.
- Markdown sent with files or as an edit of an ephemeral message has its `&`,
  `<` and `>` escaped, except in Slack's own tokens such as `<@U1>`.
- A disabled button is left out, as Slack would let it be pressed.
- Buttons that share an action ID go in separate rows, table rows are filled up
  to the same length, and a table may have 200 rows and 20,000 characters, as
  Slack's documentation says.
- Table cells, names and dates are text, so a column named `#`, a cell `- 5` or
  a user `_sam_` reads as it does in Slack.
- An edit with more than 4,000 characters of plain text is `ErrTooLong`, and a
  card's notification text is cut to that length in an edit.
- An edit or deletion of a direct message has the thread of the message, also
  once it has replies or when the app subscribed to the conversation.
- A streamed reply without any text leaves no message.
- Attachments by URL, and files in edits and in ephemeral messages, are
  `ErrNotSupported` instead of being left out.

WhatsApp differs from the TypeScript adapter in these ways:

- A message's `Text` is plain text, as on every Go adapter, and emoji
  placeholders in a card are converted before its text is cut to
  WhatsApp's limits, not after.
- `2*3*4` and inline code are read literally, as WhatsApp shows them.
- A card's tables, charts, links and images are in its text, and the buttons
  of every row are used, not only the first row's. A body over 1,024
  characters is sent as text before the buttons instead of being cut.
- Card text escapes only the characters that would format it, since WhatsApp
  shows the backslash, and a card that captions a file keeps its images. The
  Markdown of a `card.Text` becomes WhatsApp's markup.
- A code block loses its language, which WhatsApp would show as code.
  Formatting inside a word (`**un**do`) loses its markers and formatting over
  several lines has them on each, since WhatsApp would show them otherwise.
- An image, video or sound in a format WhatsApp has no such message for, such
  as a GIF, is sent as a document, also when only its name or bytes tell.
  Meta does not list such documents as supported, so it may refuse them. A
  WebP is sent as an image, which Meta now takes. A MIME type that says
  nothing, `application/octet-stream`, counts as none.
- Incoming text that is markup only to Markdown, such as "# 1", a line of
  dashes or tildes, or a backslash, stays text in `Message.Formatted`.
- A fence inside a code block has a zero-width space between its backticks,
  since it would end the block. Inline code that holds a backtick is sent as
  text.
- A code block that is split over two messages is closed and opened again.
- Links are written "label (url)", since WhatsApp shows `[label](url)` as it
  is.
- A webhook's contact card is only taken for a message's sender when their
  IDs match or there is one of each.
- Audio WhatsApp cannot play, such as WAV, is sent as a document, and text
  files such as CSV and JSON are uploaded as `text/plain`, the only text type
  WhatsApp takes.
- Buttons whose titles are the same once cut are numbered, since WhatsApp
  refuses a message with two alike.
- A phone number its user changes away from is unlinked from them and
  marked retired, since WhatsApp reassigns numbers: its next user gets a
  conversation of their own (keyed by their business-scoped user ID, or the
  number with a suffix) instead of the previous owner's. A message still in
  flight from the old number therefore starts a new conversation.
- When the state store fails, a message is not delivered under the number it
  came from, nor sent to that of the thread, which may be someone else's by
  now: the webhook is answered 503, so WhatsApp sends it again, and sending
  returns the error. TypeScript logs the failure and carries on.
- `OpenDM` follows a known identifier to the user's existing conversation,
  and refuses a retired number with `ErrNumberRetired`.

Teams, not yet ported:

- Microsoft Graph: message history (FetchMessages, channel messages, thread
  lists, channel info), user lookup with email, and Graph-hosted files.
- Agent 365 (Entra-issued) inbound tokens, and certificate credentials.
- Targeted (ephemeral) messages and the post-ephemeral fallback.
- The dependency-free `cards-primitives` subpath. Raw Adaptive Cards are
  posted with `chat.NativeMessage`.
- Deleted messages (`messageDelete`), which the TypeScript adapter ignores
  too.

Teams, different on purpose:

- A reaction arrives as the emoji it shows: `1f525_fire` as `fire`, and
  `1f440_eyes` as `eyes`, which is also what sends it. TypeScript knows only
  the six oldest reactions.
- The emoji in Microsoft's list of reactions are sent under Teams' own names,
  such as `no` for `thumbs_down`. TypeScript knows seven of them.
- Line breaks and blocks in a message's HTML become newlines and table cells
  are kept apart, where TypeScript joins the words on either side.
- Backslashes, entities, lines of dashes and number signs that someone typed
  stay text, and a comparison such as `1 < 2 and 3 > 2` is not a tag. In a
  sent message, text that would read as Markdown is escaped.
- A single line break in card text is sent as an empty line, outside lists,
  since Teams would join the two lines.
- A card select can't have an ID that a button's own data uses.
- Formatted HTML text reads the same as in Teams: nested formatting, spaces
  inside `<b>` and code blocks survive, and formatting Markdown can't express
  is dropped, where TypeScript shows the asterisks.
- Dialogs can have `Checkboxes` and `MultiSelect`, a disabled button is
  drawn as text, since Teams would let it be pressed, and an updated dialog without a title is called "Dialog".

- A streamed reply shows the newest task in progress, or the plan's title,
  until its first text. If no text comes, the stream is ended with that title
  and the message deleted, as only one stream may be open in a conversation.
- Replies stream in channels and group chats too, as the answer to the message
  being handled or `teams.StreamOptions.ReplyToID`. Teams no longer has a stop
  button (Microsoft's SDKs dropped it in November 2026), so there is no
  counterpart to Slack's `stopped_by_user`.
- Text or progress that comes within a second of the last update is shown once
  Teams takes another, even when no further chunk follows for a while.
- A streamed reply survives a failed update: updates are skipped while Teams
  refuses them, `Retry-After` is respected and the final message is retried.
  When the producer fails or the context ends, the text so far is sent and
  `Stream` returns both the message and the error.
- Files, and attachments whose bytes are at hand, go out inline when they are
  PNG, JPEG or GIF images of up to 1 MB and 1024 pixels a side. Any other
  gives `ErrNotSupported`: Teams shows nothing for other images, and takes
  documents only through OneDrive or SharePoint. An edit sends them again,
  since it replaces the message's attachments.
- An image sent by its URL without a MIME type gets that of its name or URL, or
  else PNG, as in TypeScript.
- Calls that fail with 412, 502 or 504 are made up to three more times, as
  Microsoft asks.
- The bot's token is only sent to the connector the message came from.
- A request whose signature can't be checked because the signing keys are out
  of reach gets a 503, so Teams sends it again, instead of a 401.
- A dialog button is answered as soon as its handler is done, and a search
  handler that takes too long gives an empty result.
- A card has a `summary` made from its content when `FallbackText` is empty.

Twilio, not yet ported or different on purpose:

- The `voice` subpath (TwiML call helpers).
- WhatsApp threads get WhatsApp's markup and are read with it; TypeScript
  sends them standard Markdown.
- An SMS has no backslashes, which a phone would show, and bare URLs have no
  angle brackets.
- Cards to a `whatsapp:` recipient are text also from a Messaging Service:
  WhatsApp does not show the body of a `twilio/card`.
- Quick replies are cut to 20 characters and 11 buttons (a rich card when
  there are more than 10), Twilio's documented limits, and a text too long for a template is sent before it.
- Fetched messages of the same second keep the order they were sent in.
  Twilio does not tell which of a received and a sent one came first, so the
  received one goes first.
- `FetchMessages` pages through the whole conversation in both directions.
  TypeScript returns the newest messages and no cursor.
- Each WhatsApp message holds one media file, and text goes with it only
  when it is a JPEG or PNG, since WhatsApp drops the text of other media.
- Rich cards keep their title, attachments, images, tables, links and every
  row of buttons, and a template deleted from the account is made again.
- A card sent as text lists the URLs of its link buttons, and keeps stars
  that are not emphasis.
- `OpenDM` keeps both addresses on one channel: a `whatsapp:` user is reached
  from the `whatsapp:` form of `PhoneNumber`, and an `rcs:` user from the
  Messaging Service or RCS agent.
- A webhook signature is accepted for the URL with and without its port, as
  Twilio's own SDKs do. A WhatsApp user's profile name is their `FullName`.
- Credentials as functions (rotating tokens); the Go config takes strings.
- A typing indicator that fails returns its error instead of being
  swallowed, and `FetchMessage` returns an error for an unknown message
  instead of null.

Google Chat, not yet ported or different on purpose:

- Application Default Credentials and Vercel OIDC: the Go config takes a
  service account key, or a `Token` function for any other source.
- Files and attachments in outgoing messages return `ErrNotSupported`
  instead of being dropped.
- A failed Workspace Events subscription returns its error (to the
  `Host.Go` task) instead of being logged and swallowed.
- `BotUserID` must be a `users/{id}` name; without it the adapter warns.
- Card text is HTML to Google Chat, so Markdown in cards is rendered as
  HTML and everything else is escaped; the TypeScript SDK writes `*bold*`,
  which cards show with its asterisks. Empty sections are left out, since
  Google refuses them, and `fallbackText` describes the card.
- A subscription about to expire is renewed and a suspended one is
  reactivated, since Google allows an app only one per space. A failed
  operation is returned as an error.
- The reminders Google sends before a subscription expires renew it, so that
  a space where nobody writes for a day is still heard. TypeScript ignores
  them.
- All text between code fences is code, also on the line of the opening one,
  and lines of dashes, number signs, backslashes and entities stay text.
  TypeScript drops them. Stars in a URL are part of it.
- A message to the app also renews the subscription of its space, so one that
  lapsed or was suspended comes back.
- A reaction has the cached name of its user, not only the email.
- Editing a message to a card clears the text it had.
- Batched Workspace Events (`message.v1.batchCreated` and those of
  reactions), which Google sends in place of single ones when several happen
  close together, are delivered one by one. TypeScript drops them.
- A pushed message does not say whether its space is a direct message, so
  Google Chat is asked once for each space. When it can't be, the push gets a
  503 and Pub/Sub sends it again.
- A `MultiSelect` without a limit allows every option, where Google Chat's
  default is three, and a card without a title is given a header Google
  accepts.
- App commands of add-ons (`appCommandPayload`) are not handled yet, as in
  TypeScript.
- `PostChannelMessage` returns the ID of the thread it started, and
  `PostMessage` that of the new thread when the old one is gone.
- Listed messages of a direct message have the DM's thread ID, and removing
  a reaction looks through every page of them.
- A request whose signature can't be checked because the signing keys are out
  of reach gets a 503 instead of a 401.
- Card clicks fill `Values` and `MultiValues` from the card's form inputs.
- Channel message and thread pages use a `pageToken|skip` cursor, so a page
  never skips what did not fit on the one before; forward channel fetches
  read one page. Channel info has no member count.
- `chat.NativeMessage` takes `[]gchat.CardV2`.

Discord, not yet ported or different on purpose:

- The Gateway is a client of its own (github.com/coder/websocket), not
  discord.js. `RunGateway` delivers events directly and runs for as long as
  its context; the serverless pattern of a short-lived listener that
  forwards events to the webhook is not ported, but the webhook accepts
  events forwarded by the TypeScript listener.
- Bot token and application ID are strings, not functions.
- Thread IDs are checked to be snowflakes, and a thread must belong to the
  channel its ID names.
- A channel's kind (thread or not) comes from Gateway events or a cached
  channel lookup, so a forwarded message without `channel_type` still finds
  its thread.
- Components v2 cards also draw `Checkboxes` and `MultiSelect` (as
  multi-value selects), and select picks fill `Values` and `MultiValues`.
- Links written `<url>` or `[text](<url>)` keep that form for Markdown
  postables only; the parsed tree does not keep it, so suppression is by URL.
- `ListThreads` pages by offset; `chat.NativeMessage` takes a
  `discord.MessagePayload`; attachments by URL return `ErrNotSupported`.
- Discord's own notices (joins, pins, boosts) are left out of events and of
  history.
- An answer to a slash command is edited and deleted through its interaction;
  once that has expired, posts go to the channel.
- The Gateway stops identifying when no session starts are left, and waits
  for the next window.
- Card titles, labels, field values and image descriptions longer than Discord
  allows are cut, and empty ones filled in or left out; a card that still
  holds too much returns `ErrCardTooLarge` before it is sent.
- A card that shows no text, such as one with only buttons, is sent with an
  invisible description, as Discord refuses an empty embed.
- Characters escaped in Markdown stay escaped, code that holds backticks stays
  code, images become links, and bold in bold stays bold.
- The lines of a list item's first block are indented, as Discord ends an item
  at a line that is not, and a code block's language is cut to its name.
- Incoming messages are read by a parser that follows Discord's own rules, not
  Markdown's: a quote or a list ends where Discord ends it, `**Note:**text` is
  bold, links lead to http(s) only, code is kept as written, and what Discord
  shows as typed, such as `2.` alone, `---`, `| a |`, `&amp;` or a code fence
  that is never closed, stays text.
- A message with only stickers or a poll is described in its text, and sticker
  images are attachments.
- Emoji placeholders in tables become emoji before the table is laid out, here
  and on the other platforms that draw tables in ASCII. There, the addresses of
  a table's links are listed below it, where TypeScript drops them. A message
  that Discord or Telegram would cut because of them, or that X refuses, goes
  without.
- A select that the user cleared has an empty `Value`, not its action ID.
- Neither `@name` nor an image in a link's label becomes a mention or a link.
- A reply sets `ReplyTo` to the message Discord sends with it.
- The bot's own forwarded messages start no thread, thread titles are cut to
  100 characters, and a thread's last reply is dated by its last message.
- Files in a Components v2 card are renamed to letters, digits, dots, dashes
  and underscores, the names an `attachment://` URL can hold.

GitHub, not yet ported or different on purpose:

- Configuration is explicit: no `GITHUB_*` environment variables.
- `fetchSubject` is not ported (the Go core has no subjects); `FetchRepository`
  returns the repository in place of `fetchChannelInfo`, as the Go
  `ChannelFetcher` also needs channel messages, which GitHub has not.
- History pages for real: backward starts with a full page of the newest
  comments, and its cursor counts the older ones left; forward's cursor is
  the page number. TypeScript returns the first page only.
- A message with files returns `ErrNotSupported` instead of dropping them.
- `FetchUser` in multi-tenant mode acts as the installation whose webhook is
  being handled; outside a handler it returns `ErrNoInstallation`, where
  TypeScript returns null.
- An App named `x[bot]` is also mentioned as `@x`. `@name/team` is not a
  mention of `name`.
- Markdown messages are posted as written, not parsed and printed again, so
  alerts and footnotes survive.
- Cards, here and for GitLab and Linear, end their lines with hard breaks and
  escape literal text further: HTML, code, whatever would start a heading,
  list or quote, a dollar sign, which GitLab reads as the start of a formula,
  and a slash that would start a GitLab quick action. An
  address next to an escaped character is written as a link, since GitHub
  takes the backslash as part of a bare one. Tables keep their column
  alignment, and cells beyond the header; as in TypeScript, Markdown and HTML
  in a cell stay live.
- An address such as `https://example.com/@name` is not a mention of `name`.
- Bold and muted card text keeps its lists, tables, headings and quotes, which
  the marker around them would break, and code in a table cell keeps its
  backslashes as written.

GitLab, not yet ported or different on purpose:

- Configuration is explicit: no `GITLAB_*` environment variables. The
  webhook tokens are `SigningToken` and `SecretToken`.
- `fetchSubject` is not ported; `FetchProject` returns the project in place
  of `fetchChannelInfo`, as for GitHub.
- `Request(ctx, method, path, body, out)` takes the query in the path.
- Attachments by URL return `ErrNotSupported`; files are uploaded, in edits
  too.
- Discussion threads are paged, with a page number as cursor, and pages
  without public comments are skipped.
- A message of only quick actions (`/close`) returns `ErrNoComment`.
- `@name.other` and `@name/group` are not mentions of `name`.
- `FetchMessage` in a discussion thread finds only that discussion's notes.
- Skin tones are dropped from a reaction's emoji; `RawEmoji` keeps them.

Linear, not yet ported or different on purpose:

- No `@linear/sdk`: the adapter sends its own GraphQL queries, and `GraphQL`
  replaces the `linearClient` getter. Configuration is explicit: no
  `LINEAR_*` environment variables. `TokenSource` is the function form of
  `accessToken` (Vercel Connect).
- Multi-tenant calls outside a webhook take a context from
  `ForOrganization` in place of `withInstallation(fn)`. An installation
  without an expiry is not refreshed on every use.
- Reactions from webhooks are delivered (the comment is looked up for its
  thread); TypeScript only logs them. `RemoveReaction` removes the bot's
  reaction, where TypeScript only warns.
- Streaming into a comment thread is left to the Chat's post-and-edit
  stream; the adapter remembers the comments it posted, so editing them
  needs no ownership lookup.
- Comments by an external user or a deleted account (author "unknown") are
  returned, where TypeScript fails the fetch. A fetched comment counts as
  edited only when Linear reports `editedAt`.
- `FetchUser` and fetched comments say when a user is an app; TypeScript
  always says it is a person. A reaction from an integration such as Slack
  has the external user's ID.
- As in TypeScript, the first message of an agent session is
  `agentSession.comment`. Linear's schema calls that the thread's root
  comment, so when the agent is mentioned in a reply it may not be the reply;
  `AgentSessionPromptContext` in the raw message has the whole thread. Not
  checked against a live workspace.
- Signed webhooks without a `webhookTimestamp` are refused, and every
  credential type retries learning the bot user on the next webhook.
- A task, plan or thought that Linear does not take is left out, and the reply
  goes on.
- When a stream into an agent session fails, the text that arrived is sent
  as the response.
- The agent `stop` signal cancels the running turn and is confirmed with a
  response; TypeScript delivers it as a prompt.
- Issue thread IDs cannot contain a colon. `fetchSubject` and
  `fetchChannelInfo` are not ported; `FetchThread` has the issue.
- Messages with files return `ErrNotSupported`. `Message.Text` is plain
  text, as everywhere in Go; the Markdown is in `Formatted` and `Raw`.

Messenger, not yet ported or different on purpose:

- Text over the limit is split instead of cut, and the text of a card goes
  first when a template would leave some of it out.
- A template with too many buttons drops link buttons first; their URLs are
  in the text, as are links that are not to web pages, which Meta refuses.
- Markdown is sent without backslash escapes, and tables as monospace blocks.
- A card with only buttons is a template with the text "Choose an option",
  and a sticker is an image.
- Attachments can be downloaded after a message was queued.
- Configuration is explicit: no `FACEBOOK_*` environment variables.
  `Initialize` fails when it cannot learn the Page's ID and name, unless
  `PageID` and `UserName` are given.
- History is recorded by the Chat in the state store
  (`Traits.PersistThreadHistory`), as for WhatsApp, instead of an in-memory
  message cache, so it is shared between instances. Echoes are dropped.
- Files and attachments return `ErrNotSupported` instead of being dropped.
  A raw PSID is not accepted as a thread ID.
- `fetchChannelInfo` is `FetchThread`; a profile the Page may not read
  names the thread by ID, as in TypeScript, but other errors are returned.

Instagram, not yet ported or different on purpose:

- Text over the limit is split instead of cut, and the text of a card goes
  first when a template would leave some of it out.
- Lists keep their numbers and bullets, which TypeScript drops with the rest
  of the formatting.
- Characters of an uploaded file's name that are not ASCII become "_", since
  Meta does not support them.
- Link buttons go into the text when a template would otherwise drop reply
  buttons, which then become quick replies, or when it is not to a web page.
- A person's picture is read from `profile_pic`; Instagram refuses
  `profile_picture_url` for anyone but the account itself. `BotUserID` is the
  account ID that webhooks use, not the app-scoped ID.
- A deleted message reaches `OnMessageDeleted` instead of arriving as an
  empty message.
- Configuration is explicit: no `INSTAGRAM_*` environment variables.
  `Initialize` fails when it cannot learn the account's username, unless
  `UserName` is given.
- History is recorded by the Chat (`Traits.PersistThreadHistory`) instead of
  an in-memory cache, so echoes of messages a person sent from the Instagram
  app are not in it. `fetchMessage` and `parseMessage` are not ported.
- `sendHumanAgentMessage` is `PostHumanAgentMessage`. The closed window is
  `ErrWindowClosed`, wrapping Meta's error, instead of a `ValidationError`.
- `toPlainTextWithLinks`, `formatPlainTextLink` and the URL-safe truncation
  of `@chat-adapter/shared` are `markdown.PlainTextWithLinks`,
  `markdown.LinkText` and `internal/linktext`.

Gmail, not yet ported or different on purpose:

- Configuration is explicit: no `GMAIL_*` environment variables. `Token`
  (`StaticToken`, `TokenFunc` or any `TokenSource`) or `OAuth` supplies
  access tokens; `VerifyRequest(r, body) error` is the custom verifier.
- `postEphemeral` is `PostPrivate(ctx, threadID, address, m)`. The Chat's
  ephemeral fallback opens a recipient route, so it starts a new email
  instead of staying in the thread.
- Markdown is sent as written. TypeScript parses it and writes it again,
  which puts backslashes such as `5 \* 3` in a plain text email. A tree
  (`chat.FromAST`) is written without them too.
- The Chat runs handlers in the background, so a handler that fails is not
  recorded as a `handler` failure: its error goes to `Config.OnError`, and
  the email counts as delivered.
- `hasMixedThreadHistory` has no Go equivalent yet: it only matters to
  `ai.decide`, which is not ported.
- Headers, addresses and multiparts are read by a lenient parser of its own
  (`header.go`, `mime.go`), because net/mail rejects malformed mail that
  people do send; charsets use `golang.org/x/text`, and HTML-only email is
  read with `golang.org/x/net/html`'s tokenizer instead of html-to-text.
- Text in a charset that `golang.org/x/text` cannot decode (iso-2022-kr,
  hz-gb-2312) is kept as written, and an HTML part that declares no charset is
  read with the one its `<meta>` tag names.
- A reply to all on an email that only the mailbox itself sent and received
  goes back to the mailbox, instead of failing without a recipient.
- An email whose From names several addresses has no sender (author
  "unknown"), where TypeScript takes the first; answering it needs a
  Reply-To.
- A card's link buttons and images are written as "label (url)". TypeScript
  leaves them out, here and on Notion.
- Emails over about 400 KB use Gmail's upload address, as Google documents for
  attachments. TypeScript sends every email inside JSON, which Gmail has
  refused over 1 MiB.
- A stream that fails sends nothing: half an email cannot be taken back or
  completed.
- Blank streams send nothing, malformed reply-all and Reply-To addresses are
  skipped, and `Email.HTML` holds only the HTML parts.
- A sent message's `Raw` is its `*Reference`, not
  the composed email parsed back.
- Drafts, spam and trash are left out of a thread's history, and a post
  outside a handler never replies to spam or trash. A `Reply` to an email the
  mailbox sent goes to its recipients, not back to the mailbox.
- The older emails of a conversation are marked as delivered before the newest
  is handed off, and each mark gets three tries, so a run that stops halfway
  leaves none of them for the next run to answer.
- Emoji placeholders become emoji.

X, not yet ported or different on purpose:

- XChat (`adapter-x/src/chat`), the end-to-end encrypted chat: it needs
  X's chat-xdk and Juicebox key recovery, which have no Go SDKs.
- Configuration is explicit: no `X_*` environment variables. A token
  provider is `Config.Token`.
- Managed refresh shares the token between instances through the state
  store, under a state lock, and reads the saved token whenever the one in
  memory is about to expire. The TypeScript adapter reads it once, so two
  instances could each rotate the refresh token and break the other. A
  rotated token that could not be saved fails the call and is saved again
  on the next one, instead of being logged.
- Media files are checked (type, count, 5 MB images) before any is
  uploaded; a URL-only attachment returns `ErrNoMediaSource`.
- A post that X reports missing with HTTP 200 and a resource-not-found
  problem counts as not found, as does a 404.
- Direct messages are fetched oldest first when asked going forward; TypeScript
  starts at the newest page whatever the direction.
- The cache's size budget is estimated from Go's byte sizes.
- A post thread is read from the cache and the history the Chat recorded
  together, so it is whole after a restart and with several servers.
  TypeScript reads the record only when the cache has nothing, and the message
  being handled is always there. `FetchMessage` finds DMs in the record too.
- A repost of a post that mentions the bot is not a mention.
- Long posts are read whole, from `note_tweet`, and `&amp;`, `&lt;` and
  `&gt;` in posts are unescaped.
- An edited post replaces the one before it in history and in the reply
  chain. When the post to answer is gone, or not known after a restart, a reply
  answers the latest mention or post of the bot that is recorded and still on X;
  TypeScript answers the deleted post, or the one that started the
  conversation. A delete that X refuses returns `ErrNotDeleted`.
- One unreadable event does not hold up the others in its delivery.
- Files in an edit return `ErrNotSupported` instead of being dropped.
- A token refresh is shared by the calls that wait for it and outlives them:
  each stops waiting when its own context ends, and a cancelled call cannot
  lose the rotated refresh token. When X or Twitch refuses the saved
  refresh token, the configured one is tried. A rotated token that could not
  be saved is refreshed with its own refresh token, not the spent saved one.

Twitch, not yet ported or different on purpose:

- Configuration is explicit: no `TWITCH_*` environment variables. A user
  token provider is `Config.UserToken`.
- App and user tokens are refreshed under a state lock (`internal/tokenstore`,
  shared with X), and the saved user token is read again whenever the one
  in memory is about to expire.
- A whisper's sender is recorded in the state store before the whisper is
  handled; when that fails, the webhook answers 503 so Twitch sends it
  again, instead of logging and going on. Reading that record when sending
  returns its error too.
- Accepted notifications are answered with 204, not 200 "OK".

Web, not yet ported or different on purpose:

- A handler's error reaches the client as a generic message, not the
  error's own text, which can hold internal details; `Config.ErrorMessage`
  chooses the text. The error is logged.
- Cross-origin requests must be `application/json`, for messages as well as
  actions.
- A turn stopped by `AbortTurn` ends the response normally.
- Editing a card that is already in the response does not end the text being
  streamed, as for tasks.
- Requests are identified before their body is read, only POST is served,
  and bodies are capped by `Config.MaxBodyBytes` (10 MiB).
- Files and attachments in a posted message return an error wrapping
  `chat.ErrNotSupported` instead of being dropped.
- A stream cut short by the client leaving returns the context's error, and
  the text written until then stays in the history.
- Checkboxes and multi-selects in a card's actions are not controls an
  action request can name, as in TypeScript, which has none.
- Emoji placeholders become emoji in posts, streams and cards.

Notion, not yet ported or different on purpose:

- Configuration is explicit: no `NOTION_*` environment variables. The
  verification token Notion sends when a webhook is set up goes to
  `OnVerificationToken`, or is logged.
- More than three files is an error, not a list of "📎 name" links, and a
  file that fails to upload returns its error. URL attachments that Notion
  cannot import are still linked.
- A streamed reply without text leaves no "…" comment behind, and long lines
  are split between words.
- An inline discussion's history is read from its block, recorded under the
  state key `notion:discussion-block:{id}`, which TypeScript ignores. Until a
  webhook or the bot's own post records the block, that history is empty.
- `FetchMessages` going backward pages to a thread's first comment, where
  TypeScript returns the newest and no cursor.
- A streamed reply over 1,900 characters continues in further comments once
  complete. Attachments with only `Fetch` are uploaded and count towards the
  three files.
- A stream that fails before any text arrived deletes its "…" comment.
- A stream whose context ends once its comment is showing still completes that
  comment with the text that arrived.
- Code blocks keep their content when flattened, with the characters Notion
  would read as formatting escaped; thematic breaks are dropped. Dollar signs
  that do not enclose an equation are escaped in Markdown and cards. An
  equation keeps its LaTeX as written, and one between `$$`, also on lines of
  its own, goes between single dollar signs, which is all a comment takes.
- A mention picked from Notion's menu is recognized by the bot's user ID, not
  only by its name in the text.
- The stream edits as chunks arrive once the interval has passed, with no
  timer. Reactions return `ErrNotSupported`. `fetchSubject` and the
  single-page mode are not ported.
- Webhook events are deduplicated through the state store only.
  `RequestsPerSecond` sets the rate limiter (3 by default).

Telegram, not yet ported or different on purpose:

- `ThreadInfo.ChannelID` and `ChannelInfo.ID` are channel IDs,
  `telegram:-100123` or `telegram:biz:conn:42`, not the bare chat ID.
- A link to an address that a message can't link to, such as `mailto:` or
  `tel:`, is written as "label (address)" in MarkdownV2.
- A file that Telegram refuses to serve for its size returns `ErrFileTooLarge`.
- Polling is a blocking `RunPolling(ctx, cfg)` in place of start/stop and
  the automatic webhook-or-polling mode; there is no serverless detection.
  Telegram keeps the update offset, so there is no local checkpoint or
  retry state for handler failures (the Chat runs handlers on its own).
- The message cache holds 100 messages a thread and 20,000 in all, counted
  by message instead of the TypeScript weight budget. As on X, history is read
  from the cache and the Chat's record together.
- A webhook request before the Chat is initialized gets 503 (Telegram
  retries it) instead of 200.
- `FetchUser` returns errors instead of null; `Initialize` only warns when
  getMe fails, and the identity is fetched again before the first update.
- Splitting has no reference or footnote definitions to carry, as the Go
  Markdown tree has none.
- `chat.NativeMessage` is not supported.
- Service messages (joins, pins, title changes) are ignored.
- `RunPolling` confirms the updates it delivered as it returns, and skips an
  update it cannot read.
- A stream that fails keeps the text that arrived, and the last edit waits
  out a rate limit of up to two minutes, not five seconds.
- An edit that changes nothing succeeds.
- An edit of a message sent with a file edits its caption; files in an edit
  return `ErrNotSupported`.
- MarkdownV2 nests what Telegram can nest: bold in bold stays bold, a quote in
  a quote or list item is written as text, code in a quote is inline code, and
  nested lists are indented.
- A press on a button whose message Telegram no longer sends goes to the
  message's topic when the adapter remembers it.
- Messages of a business account are kept apart from the bot's own chat with
  the same user, and replies there stream by editing, as drafts cannot be sent
  for a business account.
- A streamed reply that turns out blank deletes the placeholder and returns
  `ErrEmptyMessage`.
- `Formatted` is built from a message's entities, as Telegram formats only by
  them: marks that a person typed, such as `__init__` or `- a`, are text.
- `Text` holds the formatting so that Markdown reads it: line by
  line, with code blocks on lines of their own and without punctuation between
  the marks and a word. Nested formats in rich messages are written in one
  fixed order, and marks that would run into others are left out.
- `ReplyTo` is not set for a message that only answers the notice that its
  topic was created, as every message in a topic does.
- Checklists and paid media are delivered with a short text, and expandable
  quotes, documents and buttons in rich messages are read.
- Reactions are sent without a trailing variation selector, as Telegram writes
  them.
- With `LongMessagesSplit`, a stream whose first text needs several messages is
  sent when it ends, not edited into the last of them. One that outgrows its
  message, or its draft, continues in further messages when it ends.
- A disabled button is left out: Telegram has none, and TypeScript sends one
  that can be pressed.
- Tables in cards are code blocks, and a button without a label shows its ID or
  URL.

Go additions beyond the TypeScript SDK:

- `PostableMessage.Body` is one of five types where TypeScript has a union of
  objects, and a linter checks that adapters handle all of them.
- Editing, deleting, reactions and typing are optional interfaces
  (`MessageEditor`, `MessageDeleter`, `Reactor`, `TypingStarter`) instead of
  adapter methods that throw. A streamed reply is posted once, when it is
  complete, where messages cannot be edited.
- An edit that gives a message a new ID, as on X, is followed by the
  `PostedMessage` and `Plan`.
- `StateStore` is made of five smaller interfaces.
- `errors.As` reads every adapter's API and network errors as a
  `*PlatformError`, whatever type of its own the adapter has.
- `Host.Do` runs an adapter's own fetching as work that `Shutdown` waits for,
  so Gmail's `Sync` never marks an email as delivered that the Chat refused.
- Task lists keep their `[x]` and `[ ]` on every platform.
- A list item without content keeps its number or bullet, so that an answer such
  as "42.", which Markdown reads as an empty list, is not lost. The plain text
  of a numbered list keeps the numbers when they are all it has.
- URLs found in plain text (X, Twitch) leave out the punctuation that follows
  them and keep balanced parentheses.
- Cards take `Checkboxes` and `MultiSelect` in `Actions`, and Slack draws a
  card's `TextInput` as an input block (TypeScript shows only its label).
  A button pressed on the card gets every input's choice in `Values` and
  `MultiValues`, on Slack and Teams.
- `chat.NativeMessage` sends Block Kit blocks (Slack) or an Adaptive
  Card (Teams) as they are.
- Slack: files and their text go out as one message whose ts is returned;
  Markdown over 12,000 characters is split over several messages (an edit
  that long returns `ErrTooLong`); `Adapter.ForWorkspace` acts for a team
  ID outside an event, and cached user names are kept per workspace;
  `TeamFrom` and `EnterpriseFrom` give a handler the workspace of its event.
- Teams: inbound tokens must be signed by a key endorsed for the
  activity's channel, as Microsoft's connector authentication asks.
- Teams: `Adapter.OpenDMWith` opens a DM by tenant and service URL, for
  users who have not written to the bot; file attachments carry a MIME type.
- Teams: the Submit button added to a card with inputs is left out when a
  button follows them (TypeScript only looks for one in the same `Actions`
  row, and shows two).
- Twilio, Messenger and Instagram split text over their limit instead of
  cutting it, at spaces when there is no line break.
- On WhatsApp, Twilio, Messenger and Instagram a disabled button is not sent as
  one that can be pressed.
- On WhatsApp, Twilio, Messenger and Instagram, when one of several messages
  fails, the last one sent is returned with the error. When a stream fails,
  the text that had arrived is sent and returned with the stream's error.
  A send refused for a rate limit is repeated, and a button press or
  reaction whose webhook is delivered again reaches handlers once.
- `UserInfo.TimeZone`, filled by Slack.
- What adapters call (`ProcessMessage` and the rest of `Host`) is not part
  of `Chat`: an adapter gets its `Host` in `Initialize`, and a test gets it
  from `chattest.Adapter.Host`. `Host` is made of the smaller interfaces
  `MessageReceiver`, `InteractionReceiver`, `TaskRunner` and `Services`.
- `Host.HandleMessage` and `Host.HandleAction` run handlers in the
  caller's goroutine and return their error, for platforms whose reply is
  the response to the request (the web adapter). TypeScript's
  `processMessage` returns a promise the web adapter awaits.
- A panic in a handler is recovered and reported as a `*PanicError`; it ends
  that turn only. The TypeScript SDK gets this from promises.
- `Host.ProcessMessage`, `ProcessReaction`, `ProcessAction` and
  `ProcessSlashCommand` record the event in the state store before they return,
  and return an error when that fails or the Chat was shut down. The adapter
  answers 503, or fetches the event again, so a message that arrives while the
  store is down is delivered later. TypeScript's adapters acknowledge it, and
  it is lost.
  On Slack the lookups that come first, such as the author's name, are part of
  that: an event whose lookups take longer than 2.5 seconds is answered 500, so
  that Slack sends it again. On Telegram an album item is in the state store
  before its update is confirmed, and the album is delivered once it settled.
  Reactions on Linear and Google Chat are the exception: which thread they
  belong to is looked up after the answer. The state store gets three tries
  within 1.2 seconds first, since not everyone sends an event again: Discord's
  Gateway, GitHub and GitLab do not, so what they send while the store is down
  for longer is lost. What an event needs from the store after the answer, such
  as the callback of a pressed button or the context of a modal, gets three
  tries too.
- `Shutdown` refuses new webhooks with a 503, and new events with
  `ErrShutdown`, while it waits for the work already accepted.
- `Thread.Post`, `Reply` and `Stream` return the message together with the
  error when only part of it was sent. What goes wrong after a message is
  out, such as recording its history, goes to `Config.OnError` instead.
- `MessageFrom` returns the message being handled, for adapters that keep
  request values in the context: a queued message is handled under the
  context of the one before it.
- An adapter can set `DeliveryID` on reactions, actions and slash commands
  to have redelivered ones dropped, as messages are.
- A button's callback and its receipt have the choices of multi-value inputs
  (`multiValues`), and no message ID for an ephemeral message, whose ID on
  Slack holds the URL that changes it. `ActionEvent.Ephemeral` marks those.
- A modal that a submission is answered with can have its own
  `CallbackURL`.
- `MergeState` takes a short lock, so that concurrent calls keep each
  other's fields.
- `Concurrency.MaxLockLifetime` limits each handler and not the whole time
  that a busy thread's queue is being drained.
- A stream that fails before any text arrived removes its placeholder.
- A platform that shows a stream only once complete (GitHub, GitLab,
  WhatsApp, Twilio, Messenger, Instagram) gets the text that arrived when the
  stream fails or the turn is stopped, and nothing for a blank reply.
- Paging goes on past an empty page that has a next cursor.
- Discord, Telegram, X and Twitch calls refused because of a rate limit are
  made again after the wait the platform asks for, up to two minutes
  (`internal/retry`). Typing indicators and drafts are not.

Markdown trees are the TypeScript SDK's, except as listed below.
`markdown/testdata/mdast.json` holds trees it made, for the tests to compare
with, and `internal/tscompare` compares the trees of the CommonMark examples
and some 450 other texts, stored messages, cards and emoji with the published
`chat` package, on every pull request that touches them and every week with
the newest version. The differences:

- Reference links and images are resolved to plain ones, when parsing and
  when decoding JSON, and their definitions are dropped.
- Footnotes stay text, such as `[^1]`, and are written back unescaped, as are
  GitHub's `[!NOTE]` alerts.
- A line break inside inline code or a heading becomes a space, line endings
  become `\n`. Short table rows get their missing cells; the cells a row has
  beyond the header's are kept, as in TypeScript.
- A table that follows a list item or a quote without a blank line is a table.
  In TypeScript it stays text of the item or quote.
- `_it_😀` is emphasis, as CommonMark asks.
- Bare addresses that contain odd punctuation, such as `www.x.co<b`, may end
  at a different character.
- `markdown.String` joins neighbours that are formatted alike, as in
  `**ab**`. TypeScript writes `**a****b**`, which shows the asterisks. It also
  leaves out bold inside bold, italic inside italic and blank lines inside
  formatting, which would break the markup. An address is written as `<url>` if
  it needs escaping or if what follows, such as the `\` of a line break, would
  become a part of it.
- `markdown.GridASCII` and `TableASCII` put a cell with line breaks on one line.
  In TypeScript the breaks tear the table apart.
- `Parse` has no separate mode for incoming text. It always keeps to limits
  that make hostile text safe: at most 128 levels of nesting, and beyond
  2,048 emphasis markers or 1,024 link brackets in one block they are text.

`markdown.Heal` does the work of `remend` with a CommonMark delimiter scan
instead of its regular expressions. Unlike `remend` it closes code fences,
shows an unfinished link as its label, leaves an unfinished HTML tag alone
(`remend` cuts it, and with it text such as "a <b"), and looks only at the
last block. It leaves out a marker with nothing after it yet, and brackets that
may still become a link, and a last line such as `***` or `* **`, which more
often starts bold text or a list item with it than makes a rule. After a paragraph it also
leaves out a last line that does not tell yet whether the paragraph goes on,
such as a lone `*` or `#`. `StreamRenderer.Finish` keeps all of them as written.

The state stores:

- A list appended to without a TTL no longer expires, and a negative TTL
  expires at once, in every store. TTLs under a millisecond count as one.
- `state/pg` serialises appends, enqueues and `CreateSchema` with advisory
  locks, so concurrent writers keep to the length limits.
- `SetMax` refuses NaN and infinity in the memory store too.
