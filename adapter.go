package chat

import (
	"context"
	"iter"
	"log/slog"
	"net/http"
	"time"

	"github.com/autonomousminds/chat-go/card"
	"github.com/autonomousminds/chat-go/markdown"
)

// An Adapter connects a Chat to one platform, such as Slack or Teams.
//
// Adapter is the set of methods every platform supports. Features that only
// some platforms have, such as streaming, modals or scheduled messages, are
// separate interfaces in this file (Streamer, ModalOpener, Scheduler, …) that
// an adapter implements when its platform can. The Chat checks for them with
// a type assertion and returns ErrNotSupported when a feature is missing.
//
// Thread IDs are strings of the form "<adapter name>:<platform IDs>", such as
// "slack:C123:1700000000.000100". Only the adapter that made an ID
// interprets the part after the first colon.
//
// Adapter methods must be safe for concurrent use.
type Adapter interface {
	// Name is the adapter's name and thread ID prefix, such as "slack".
	Name() string
	// UserName is the bot's user name on the platform.
	UserName() string
	// BotUserID is the bot's user ID on the platform, or "" before Initialize
	// has learnt it.
	BotUserID() string

	// Initialize is called once by New before any other method. The
	// adapter keeps host to deliver the events it receives.
	Initialize(ctx context.Context, host Host) error
	// ServeHTTP handles the platform's webhook requests. Mount it with
	// Chat.Webhook or directly on a mux.
	http.Handler

	// ChannelID returns the ID of the channel that holds threadID.
	ChannelID(threadID string) (string, error)

	// PostMessage posts m to the thread and returns the sent message. When m
	// is sent as several messages and a later one fails, it returns the last
	// one sent together with the error.
	PostMessage(ctx context.Context, threadID string, m PostableMessage) (*SentMessage, error)
	// EditMessage replaces the content of a message the bot sent.
	EditMessage(ctx context.Context, threadID, messageID string, m PostableMessage) (*SentMessage, error)
	// DeleteMessage deletes a message.
	DeleteMessage(ctx context.Context, threadID, messageID string) error

	// AddReaction adds the bot's reaction to a message.
	AddReaction(ctx context.Context, threadID, messageID string, e Emoji) error
	// RemoveReaction removes the bot's reaction from a message.
	RemoveReaction(ctx context.Context, threadID, messageID string, e Emoji) error

	// FetchMessages returns one page of a thread's messages.
	FetchMessages(ctx context.Context, threadID string, opts FetchOptions) (*MessagePage, error)
	// FetchThread returns details of a thread.
	FetchThread(ctx context.Context, threadID string) (*ThreadInfo, error)

	// StartTyping shows a typing indicator in the thread.
	StartTyping(ctx context.Context, threadID string, opts TypingOptions) error

	// RenderMarkdown renders a Markdown tree in the platform's own markup.
	RenderMarkdown(root *markdown.Root) string
}

// A Host receives the events an adapter decodes from its webhooks. *Chat is
// the Host of every adapter it is configured with; tests can supply their
// own.
//
// The Process methods return quickly: handlers run in the background, so the
// adapter can acknowledge the webhook within the platform's deadline.
type Host interface {
	// ProcessMessage delivers a new message. The Chat owns m from then on:
	// the adapter must not read or change it.
	ProcessMessage(ctx context.Context, a Adapter, threadID string, m *Message)
	// ProcessMessageUpdated delivers an edited message. previous is nil when
	// the platform does not send the old version.
	ProcessMessageUpdated(ctx context.Context, a Adapter, threadID string, m, previous *Message)
	// ProcessMessageDeleted delivers a deletion.
	ProcessMessageDeleted(ctx context.Context, e MessageDeletedEvent)
	// ProcessReaction delivers a reaction added or removed.
	ProcessReaction(ctx context.Context, e ReactionEvent)
	// ProcessAction delivers a button press or select change.
	ProcessAction(ctx context.Context, e ActionEvent)
	// AbortTurn cancels the handler running in a thread, as Chat.AbortTurn
	// does, for platforms where the user can stop a reply.
	AbortTurn(ctx context.Context, threadID string) error
	// HandleMessage and HandleAction are ProcessMessage and ProcessAction
	// for platforms whose reply is the response to the request that
	// delivered the message, such as a browser chat. They run the handlers
	// before returning, under ctx with its values and cancellation, and
	// return the handlers' error. HandleMessage does not deduplicate.
	HandleMessage(ctx context.Context, a Adapter, threadID string, m *Message) error
	HandleAction(ctx context.Context, e ActionEvent) error
	// ProcessSlashCommand delivers a slash command.
	ProcessSlashCommand(ctx context.Context, e SlashCommandEvent)
	// ProcessModalSubmit delivers a modal submission and waits for the
	// handlers' response, which the adapter returns to the platform.
	ProcessModalSubmit(ctx context.Context, e ModalSubmitEvent) (ModalResponse, error)
	// ProcessModalClose delivers a dismissed modal.
	ProcessModalClose(ctx context.Context, e ModalCloseEvent)
	// ProcessOptionsLoad asks the handlers for the options of an external
	// select and waits for them.
	ProcessOptionsLoad(ctx context.Context, e OptionsLoadEvent) ([]OptionGroup, error)
	// ProcessEvent delivers any other platform event, such as an assistant
	// thread starting or the app being installed.
	ProcessEvent(ctx context.Context, e Event)

	// Go runs task in the background, tied to the Chat's lifetime: Shutdown
	// waits for it, and its error goes to Config.OnError. ctx's values carry
	// over but its cancellation does not, so the task outlives the webhook
	// request that started it.
	Go(ctx context.Context, task func(ctx context.Context) error)

	// State is the Chat's state store, for adapters that keep their own
	// records such as installation tokens.
	State() StateStore
	// Logger is the Chat's logger.
	Logger() *slog.Logger
}

// PostableMessage is what a bot posts: exactly one of Text, Markdown, AST or
// Card, plus optional files and flags. Build one with Text, Markdown,
// FromAST or CardMessage.
type PostableMessage struct {
	// Text is sent as written, in the platform's own markup.
	Text string
	// Markdown is converted to the platform's markup.
	Markdown string
	// AST is a Markdown tree converted to the platform's markup.
	AST *markdown.Root
	// Card is rendered as the platform's rich message.
	Card *card.Card
	// Native is a message in a platform's own format, sent as it is: Block
	// Kit blocks ([]slack.Block) for Slack or an Adaptive Card
	// (teams.Object) for Teams. Adapters that do not take it return an error
	// wrapping ErrNotSupported. Set FallbackText with it for notifications.
	Native any
	// FallbackText is the plain text shown with a Card or Native message in
	// notifications and on platforms without cards. When empty, it is
	// generated from the card.
	FallbackText string

	// Files are uploaded with the message.
	Files []FileUpload
	// Attachments are existing files to attach, by URL.
	Attachments []Attachment
	// AIGenerated marks the message as written by AI, where the platform
	// shows such a label.
	AIGenerated bool
	// FeedbackButtons adds thumbs-up and thumbs-down buttons, where the
	// platform supports them.
	FeedbackButtons bool
}

// Text returns a message whose text is sent as written.
func Text(s string) PostableMessage { return PostableMessage{Text: s} }

// Markdown returns a message whose Markdown is converted to each platform's
// markup.
func Markdown(s string) PostableMessage { return PostableMessage{Markdown: s} }

// FromAST returns a message holding a Markdown tree.
func FromAST(root *markdown.Root) PostableMessage { return PostableMessage{AST: root} }

// CardMessage returns a message holding a card.
func CardMessage(c *card.Card) PostableMessage { return PostableMessage{Card: c} }

// TypingOptions describe a typing indicator.
type TypingOptions struct {
	// Status is a line such as "Searching…", where the platform shows one.
	Status string
	// MessageID is the ID of the message the bot is answering, when known.
	// Some platforms tie the indicator to it.
	MessageID string
	// InitiatorUserID is the ID of the user who sent that message, when
	// known.
	InitiatorUserID string
}

// FileUpload is a file to upload with a message.
type FileUpload struct {
	Filename string
	MIMEType string
	Data     []byte
}

// SentMessage is a message the bot posted. Thread.Post wraps it in a
// *PostedMessage that can edit and delete it.
type SentMessage struct {
	ID       string
	ThreadID string
	// Raw is the platform's response.
	Raw any
	// Delivered is the Markdown that reached the thread, when an adapter
	// returns the message together with an error because only part of it was
	// sent. It is "" when the adapter cannot tell.
	Delivered string
}

// FetchDirection orders a page of messages.
type FetchDirection int

// Fetch directions.
const (
	// Backward pages from the newest message toward older ones.
	Backward FetchDirection = iota
	// Forward pages from the oldest message toward newer ones.
	Forward
)

// FetchOptions selects a page of messages.
type FetchOptions struct {
	// Cursor is MessagePage.NextCursor from the previous page, or "" for the
	// first.
	Cursor string
	// Limit is the most messages to return; zero means the adapter's default.
	Limit     int
	Direction FetchDirection
}

// MessagePage is one page of messages, oldest first within the page.
type MessagePage struct {
	Messages []*Message
	// NextCursor fetches the next page in the same direction; "" when there is
	// none.
	NextCursor string
}

// ChannelVisibility is who can see a channel.
type ChannelVisibility string

// Channel visibilities.
const (
	VisibilityUnknown   ChannelVisibility = "unknown"
	VisibilityPrivate   ChannelVisibility = "private"
	VisibilityWorkspace ChannelVisibility = "workspace"
	VisibilityExternal  ChannelVisibility = "external"
)

// ThreadInfo describes a thread.
type ThreadInfo struct {
	ID          string
	ChannelID   string
	ChannelName string
	Visibility  ChannelVisibility
	IsDM        bool
	// Metadata holds platform details.
	Metadata map[string]any
}

// ChannelInfo describes a channel.
type ChannelInfo struct {
	ID          string
	Name        string
	Visibility  ChannelVisibility
	IsDM        bool
	MemberCount int
	Metadata    map[string]any
}

// ThreadSummary is a thread listed in a channel.
type ThreadSummary struct {
	ID          string
	RootMessage *Message
	ReplyCount  int
	LastReplyAt time.Time
}

// ThreadPage is one page of a channel's threads.
type ThreadPage struct {
	Threads    []ThreadSummary
	NextCursor string
}

// UserInfo describes a platform user.
type UserInfo struct {
	UserID    string
	UserName  string
	FullName  string
	Email     string
	AvatarURL string
	IsBot     bool
	// TimeZone is the user's IANA time zone, such as "Europe/Berlin", where
	// the platform shares it.
	TimeZone string
}

// LockScope is what a handler lock covers.
type LockScope string

// Lock scopes.
const (
	// LockThread lets threads of one channel run handlers in parallel.
	LockThread LockScope = "thread"
	// LockChannel runs one handler at a time per channel, for platforms where
	// a channel is one conversation (WhatsApp, Telegram).
	LockChannel LockScope = "channel"
)

// Traits describe how an adapter's platform behaves. An adapter reports
// them by implementing TraitsReporter; the zero value is right for most.
type Traits struct {
	// LockScope is the default lock scope; "" means LockThread.
	LockScope LockScope
	// PersistThreadHistory asks the Chat to record each thread's messages in
	// the state store, for platforms whose APIs cannot fetch history.
	PersistThreadHistory bool
	// NoQueuedMessages makes queueing concurrency strategies run handlers
	// concurrently instead, for platforms that cannot deliver a reply late.
	NoQueuedMessages bool
	// ReasoningChunks reports that Stream renders reasoning chunks.
	ReasoningChunks bool
	// TurnCancellation reports that the platform can stop a running turn.
	TurnCancellation bool
}

// The interfaces below are features some platforms have. Adapters implement
// those their platform supports.

// TraitsReporter is implemented by adapters whose Traits are not the zero
// value.
type TraitsReporter interface {
	Traits() Traits
}

// Streamer is implemented by adapters that stream text into a message as it
// is generated. Without it, the Chat posts a message and edits it as text
// arrives. Stream returns a nil message and a nil error, without reading
// chunks, to leave a stream it cannot handle to the Chat in the same way.
//
// When chunks yields an error, or a call to the platform fails, Stream
// leaves the text that arrived in the thread, finished as far as the
// platform is concerned, and returns that message together with the error.
type Streamer interface {
	Stream(ctx context.Context, threadID string, chunks iter.Seq2[StreamChunk, error], opts StreamOptions) (*SentMessage, error)
}

// Replier is implemented by adapters whose platform has native replies to a
// specific message, such as quote replies.
type Replier interface {
	Reply(ctx context.Context, threadID, messageID string, m PostableMessage) (*SentMessage, error)
}

// MessageFetcher is implemented by adapters that can fetch a single message.
type MessageFetcher interface {
	FetchMessage(ctx context.Context, threadID, messageID string) (*Message, error)
}

// ChannelPoster is implemented by adapters that can post to a channel
// outside any thread.
type ChannelPoster interface {
	PostChannelMessage(ctx context.Context, channelID string, m PostableMessage) (*SentMessage, error)
}

// ChannelFetcher is implemented by adapters that can describe a channel and
// read its top-level messages.
type ChannelFetcher interface {
	FetchChannelInfo(ctx context.Context, channelID string) (*ChannelInfo, error)
	FetchChannelMessages(ctx context.Context, channelID string, opts FetchOptions) (*MessagePage, error)
}

// ThreadLister is implemented by adapters that can list a channel's threads.
type ThreadLister interface {
	ListThreads(ctx context.Context, channelID string, cursor string, limit int) (*ThreadPage, error)
}

// DMOpener is implemented by adapters that can open a direct conversation
// with a user. It returns the conversation's thread ID.
type DMOpener interface {
	OpenDM(ctx context.Context, userID string) (string, error)
}

// DMChecker is implemented by adapters that can tell a direct conversation
// from its thread ID alone.
type DMChecker interface {
	IsDM(threadID string) bool
}

// EphemeralPoster is implemented by adapters whose platform can show a
// message to one user only.
type EphemeralPoster interface {
	PostEphemeral(ctx context.Context, threadID, userID string, m PostableMessage) (*SentMessage, error)
}

// Scheduler is implemented by adapters whose platform can deliver a message
// later.
type Scheduler interface {
	ScheduleMessage(ctx context.Context, threadID string, m PostableMessage, at time.Time) (*ScheduledMessage, error)
	CancelScheduledMessage(ctx context.Context, s *ScheduledMessage) error
}

// ScheduledMessage is a message waiting to be delivered.
type ScheduledMessage struct {
	ID        string
	ChannelID string
	PostAt    time.Time
	Raw       any
}

// ModalOpener is implemented by adapters whose platform shows modal dialogs.
// triggerID comes from the event that opens the modal; contextID is stored
// by the Chat to find the related thread on submit.
type ModalOpener interface {
	OpenModal(ctx context.Context, triggerID string, m *card.Modal, contextID string) (viewID string, err error)
}

// UserFetcher is implemented by adapters that can look a user up.
type UserFetcher interface {
	FetchUser(ctx context.Context, userID string) (*UserInfo, error)
}

// ReadMarker is implemented by adapters that can send read receipts.
type ReadMarker interface {
	MarkAsRead(ctx context.Context, threadID, messageID string) error
}

// TypingStopper is implemented by adapters whose typing indicator must be
// cleared explicitly, such as an agent session whose state goes from
// processing back to status (SessionActive when empty) when a reply ends.
type TypingStopper interface {
	StopTyping(ctx context.Context, threadID string, status SessionStatus) error
}

// Mentioner is implemented by adapters with their own mention syntax. The
// default is "<@" + userID + ">".
type Mentioner interface {
	MentionUser(userID string) string
}

// SubscriptionObserver is implemented by adapters that must act when the bot
// subscribes to a thread, such as joining it.
type SubscriptionObserver interface {
	OnThreadSubscribe(ctx context.Context, threadID string) error
}

// AttachmentRehydrater is implemented by adapters that can rebuild
// Attachment.Fetch from Attachment.FetchMetadata after a message was
// serialised.
type AttachmentRehydrater interface {
	RehydrateAttachment(a Attachment) Attachment
}

// Closer is implemented by adapters that hold connections, such as a
// socket-mode client, to release when the Chat shuts down.
type Closer interface {
	Close(ctx context.Context) error
}
