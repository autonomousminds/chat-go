# Changelog

The versions follow [semantic versioning](https://semver.org). Before v1, a
minor version may change the API, and this file says how.

## v0.2.0 (2026-12-30)

- New adapter `adapter/outlook` for Outlook mailboxes of Microsoft 365, through
  Microsoft Graph: people write to the bot by email or put it on copy, and it
  answers in the conversation, to the sender, to everyone or to people of your
  choice (`ReplyTo`), with files, pictures in the text and, with `Config.HTML`,
  formatting in HTML.

## v0.1.1 (2026-12-23)

Bug fixes. Code that saves cursors of `FetchMessages` on Notion or X, or reads
`ThreadInfo.ChannelID` or `ChannelInfo.ID` on Telegram, should look at those
entries below.

- A reply that was being posted when its stream was cancelled is returned and
  kept in the history, on every platform.
- A short outage of the platform no longer cuts the end off a streamed reply,
  leaves its placeholder behind, or hides what arrived before the stream failed
  on Notion.
- A call to the state store that hangs fails after five seconds. It could lose
  the messages that waited behind it, mostly with PostgreSQL.
- Slack and Linear try again when the token of a new installation could not be
  stored: the platform gives it only once.
- One failed request for an access token no longer loses a message on Teams,
  Google Chat, GitHub, Linear, Gmail, Twitch and X.
- A line of thousands of backticks or tildes no longer keeps Slack from
  finishing a message.
- A rate limit that outlasts the deadline of a stream's context fails at once.
- Google Chat events whose mention offsets are written as 14.0 are handled. They
  were refused, so the mention got no answer.
- A message that has only Attachments, such as a picture without text on Twilio,
  can be posted.
- A picture sent to Teams by its URL, without a MIME type, is sent as an image.
  Teams does not show one of another type.
- Emails over about 400 KB, such as one with a PDF, are uploaded to Gmail. They
  were sent inside a JSON request, which Gmail refuses over 1 MiB.
- Files whose names have letters such as "ü" can be sent on Instagram, which
  takes only ASCII names: the others become "_".
- `Thread.Messages` and `Thread.AllMessages` read a long conversation to its end
  on Twilio and Notion, where they stopped after a page, and `AllMessages` gives
  direct messages on X oldest first beyond the first 100. A cursor saved from
  `FetchMessages` on Notion going backward, or on X going forward, no longer
  works.
- After a restart, or with several servers, a thread's messages on Telegram, and
  those of a post on X, are all there. Only what the running process had seen
  was, though the state store had the rest.
- On the platforms whose history is kept in the state store, a message the bot
  deletes is left out of it, one that it edits on X takes the place of the old
  one, a channel's history has the bot's replies in Telegram topics, and the
  thread that a post to a channel starts has that post. On Telegram and X this
  also holds when another server deletes or edits it.
- The history kept in the state store has the commands that people send on
  Telegram, and direct messages sent in place of ephemeral ones. Handlers get
  such a command's message in the new `SlashCommandEvent.Message`.
- On X, a loop over `Thread.Messages` that deletes messages no longer ends when
  it deletes the last one of a page.
- A reply to a post on X answers the latest mention, or the bot's post after it,
  that still exists. It could answer a post that another server had deleted or
  edited, and after the bot deleted its reply, or restarted, it answered the
  post that started the conversation.
- `MentionUser` mentions the user on Google Chat. The message showed the text
  "<@users/123>".
- `AddReaction` and `RemoveReaction` take the character and the Slack shortcode
  of a well-known emoji on every platform, such as "✅" and "white_check_mark",
  as AI agents write them with the tools of package `ai`. Slack took only the
  shortcode, most others only the character, and Teams neither.
- The General topic of a Telegram forum no longer shows the messages of the
  other topics when it has none of its own.
- A plan has a line for each task on Teams and GitLab too, which showed it on
  one line, and the text of its titles is no longer read as markup.
- A modal changed with Slack's `UpdateModal` still has the thread, message or
  channel that it was opened from, and its `CallbackURL`, when it is submitted
  or closed.
- `ThreadInfo.ChannelID` and `ChannelInfo.ID` on Telegram are channel IDs, such
  as `telegram:-100123`, which `Chat.Channel` and the tools of package `ai`
  take. They were the bare chat ID.
- Gmail sends a message built with `chat.FromAST` without the backslashes that
  only a Markdown reader hides, as it does `chat.Markdown`.
- The links and images in a table keep their addresses where the table is drawn
  in monospace: on WhatsApp, Telegram, Discord, Google Chat, Messenger, X and
  Twilio, and in edits of Slack's ephemeral messages. Each has a number in its
  cell, and the addresses are listed below the table.
- A card sent by Gmail or as a Notion comment has the addresses of its link
  buttons and images. They were left out.

## v0.1.0 (2026-12-23)

The first release: a Go port of Vercel's [Chat SDK](https://github.com/vercel/chat)
with

- 17 adapters: Discord, GitHub, GitLab, Gmail, Google Chat, Instagram, Linear,
  Messenger, Notion, Slack, Teams, Telegram, Twilio, Twitch, the web, WhatsApp
  and X;
- state stores in memory, Redis and PostgreSQL that a TypeScript bot can share;
- streaming, cards, modals, scheduled messages, per-user history, tools for AI
  agents and OpenTelemetry.

[PORTING.md](PORTING.md) lists what differs from the TypeScript SDK.
