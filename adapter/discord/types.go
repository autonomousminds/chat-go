package discord

import (
	"cmp"
	"encoding/json"
	"time"
)

// The Discord API objects the adapter reads, with the fields it uses.
//
// See https://discord.com/developers/docs/resources/message

// Message is a Discord message, from the REST API or a Gateway
// MESSAGE_CREATE event.
type Message struct {
	ID              string       `json:"id"`
	ChannelID       string       `json:"channel_id"`
	GuildID         string       `json:"guild_id,omitempty"`
	Author          User         `json:"author"`
	Content         string       `json:"content"`
	Timestamp       string       `json:"timestamp"`
	EditedTimestamp *string      `json:"edited_timestamp,omitempty"`
	Type            int          `json:"type"`
	Mentions        []User       `json:"mentions,omitempty"`
	MentionRoles    []string     `json:"mention_roles,omitempty"`
	MentionEveryone bool         `json:"mention_everyone,omitempty"`
	Attachments     []Attachment `json:"attachments,omitempty"`
	StickerItems    []Sticker    `json:"sticker_items,omitempty"`
	Poll            *Poll        `json:"poll,omitempty"`
	// ReferencedMessage is the message a reply or thread starter points to.
	ReferencedMessage *Message `json:"referenced_message,omitempty"`
	// MessageSnapshots hold the content of forwarded messages.
	MessageSnapshots []struct {
		Message struct {
			Content      string       `json:"content"`
			Attachments  []Attachment `json:"attachments,omitempty"`
			StickerItems []Sticker    `json:"sticker_items,omitempty"`
		} `json:"message"`
	} `json:"message_snapshots,omitempty"`

	// Thread and ChannelType are added by a Gateway forwarder when it knows
	// them; Discord itself does not send them.
	Thread      *ForwardedThread `json:"thread,omitempty"`
	ChannelType *int             `json:"channel_type,omitempty"`
}

// sent returns when the message was sent, or the zero time.
func (m *Message) sent() time.Time {
	t, _ := time.Parse(time.RFC3339Nano, m.Timestamp)
	return t
}

// isWritten reports whether a person or app wrote the message, rather than
// Discord to say that someone joined, pinned a message or renamed a thread.
func (m *Message) isWritten() bool {
	switch m.Type {
	case messageTypeDefault, messageTypeReply, messageTypeSlashCommand, messageTypeContextMenuCommand:
		return true
	}
	return false
}

// User is a Discord user or bot.
type User struct {
	ID         string `json:"id"`
	Username   string `json:"username"`
	GlobalName string `json:"global_name,omitempty"`
	Avatar     string `json:"avatar,omitempty"`
	Bot        bool   `json:"bot,omitempty"`
}

// displayName is the user's global display name, else their user name.
func (u *User) displayName() string { return cmp.Or(u.GlobalName, u.Username) }

// Member is a user's membership of a guild.
type Member struct {
	User *User  `json:"user,omitempty"`
	Nick string `json:"nick,omitempty"`
}

// Attachment is a file attached to a message.
type Attachment struct {
	ID          string `json:"id"`
	Filename    string `json:"filename"`
	ContentType string `json:"content_type,omitempty"`
	URL         string `json:"url"`
	Size        int64  `json:"size"`
	Width       int    `json:"width,omitempty"`
	Height      int    `json:"height,omitempty"`
}

// Sticker is a sticker sent in a message.
//
// See https://discord.com/developers/docs/resources/sticker#sticker-item-object
type Sticker struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// FormatType is 1 for a PNG, 2 for an animated PNG, 3 for a Lottie
	// animation and 4 for a GIF.
	FormatType int `json:"format_type"`
}

// Sticker formats that are no PNG.
const (
	stickerLottie = 3
	stickerGIF    = 4
)

// Poll is a poll sent as a message.
//
// See https://discord.com/developers/docs/resources/poll#poll-object
type Poll struct {
	Question PollMedia `json:"question"`
	Answers  []struct {
		PollMedia PollMedia `json:"poll_media"`
	} `json:"answers"`
}

// PollMedia is what a poll's question or an answer shows. An answer may be
// an emoji alone, which has an ID when it is a custom one.
type PollMedia struct {
	Text  string `json:"text,omitempty"`
	Emoji *struct {
		ID   string `json:"id,omitempty"`
		Name string `json:"name,omitempty"`
	} `json:"emoji,omitempty"`
}

// Channel is a Discord channel: a guild text channel, a thread or a DM.
type Channel struct {
	ID               string `json:"id"`
	Type             int    `json:"type"`
	GuildID          string `json:"guild_id,omitempty"`
	Name             string `json:"name,omitempty"`
	ParentID         string `json:"parent_id,omitempty"`
	MemberCount      int    `json:"member_count,omitempty"`
	MessageCount     int    `json:"message_count,omitempty"`
	TotalMessageSent int    `json:"total_message_sent,omitempty"`
	LastMessageID    string `json:"last_message_id,omitempty"`
	ThreadMetadata   *struct {
		ArchiveTimestamp string `json:"archive_timestamp,omitempty"`
	} `json:"thread_metadata,omitempty"`
}

// Channel types the adapter tells apart.
//
// See https://discord.com/developers/docs/resources/channel#channel-object-channel-types
const (
	ChannelGuildText     = 0
	ChannelDM            = 1
	ChannelGroupDM       = 3
	ChannelAnnouncement  = 5
	ChannelAnnouncementT = 10 // announcement thread
	ChannelPublicThread  = 11
	ChannelPrivateThread = 12
)

// isThread reports whether a channel type is a thread.
func isThread(channelType int) bool {
	return channelType == ChannelPublicThread || channelType == ChannelPrivateThread || channelType == ChannelAnnouncementT
}

// ForwardedThread names the thread a forwarded event happened in.
type ForwardedThread struct {
	ID       string `json:"id"`
	ParentID string `json:"parent_id"`
}

// Reaction is a Gateway MESSAGE_REACTION_ADD or MESSAGE_REACTION_REMOVE
// event.
type Reaction struct {
	UserID    string  `json:"user_id"`
	ChannelID string  `json:"channel_id"`
	MessageID string  `json:"message_id"`
	GuildID   string  `json:"guild_id,omitempty"`
	Member    *Member `json:"member,omitempty"`
	Emoji     struct {
		ID       string `json:"id,omitempty"`
		Name     string `json:"name,omitempty"`
		Animated bool   `json:"animated,omitempty"`
	} `json:"emoji"`

	// User, Thread and ChannelType are added by a Gateway forwarder.
	User        *User            `json:"user,omitempty"`
	Thread      *ForwardedThread `json:"thread,omitempty"`
	ChannelType *int             `json:"channel_type,omitempty"`
}

// Interaction is a slash command, a component press or a ping.
//
// See https://discord.com/developers/docs/interactions/receiving-and-responding
type Interaction struct {
	ID            string          `json:"id"`
	ApplicationID string          `json:"application_id"`
	Type          int             `json:"type"`
	Data          json.RawMessage `json:"data,omitempty"`
	GuildID       string          `json:"guild_id,omitempty"`
	ChannelID     string          `json:"channel_id,omitempty"`
	Channel       *Channel        `json:"channel,omitempty"`
	Member        *Member         `json:"member,omitempty"`
	User          *User           `json:"user,omitempty"`
	Token         string          `json:"token"`
	Message       *Message        `json:"message,omitempty"`
}

// user returns who triggered the interaction: the member's user in a
// guild, else the user.
func (i *Interaction) user() *User {
	if i.Member != nil && i.Member.User != nil {
		return i.Member.User
	}
	return i.User
}

// Interaction types.
const (
	InteractionPing               = 1
	InteractionApplicationCommand = 2
	InteractionMessageComponent   = 3
)

// Interaction response types.
const (
	responsePong                   = 1
	responseDeferredChannelMessage = 5
	responseDeferredUpdateMessage  = 6
)

// Application command option types that nest other options.
const (
	optionSubcommand      = 1
	optionSubcommandGroup = 2
)

// Message flags.
const (
	flagEphemeral      = 1 << 6
	flagIsComponentsV2 = 1 << 15
)

// API error codes the adapter recovers from.
const (
	errUnknownMessage       = 10008
	errUnknownWebhook       = 10015
	errInvalidWebhookToken  = 50027
	errThreadAlreadyCreated = 160004
)

// Message types.
//
// See https://discord.com/developers/docs/resources/message#message-object-message-types
const (
	messageTypeDefault      = 0
	messageTypeReply        = 19
	messageTypeSlashCommand = 20
	// messageTypeThreadStarter is the first message of a thread made from
	// a channel message: it refers to that message.
	messageTypeThreadStarter      = 21
	messageTypeContextMenuCommand = 23
)

// maxContentLength is the most characters a message's content holds.
const maxContentLength = 2000

// maxThreadName is the most characters a thread's name holds.
const maxThreadName = 100

// CommandData is the data of an application command interaction.
type CommandData struct {
	Name    string          `json:"name"`
	Options []CommandOption `json:"options,omitempty"`
}

// CommandOption is an option of a slash command, or a subcommand with its
// own options.
type CommandOption struct {
	Name    string          `json:"name"`
	Type    int             `json:"type"`
	Value   json.RawMessage `json:"value,omitempty"`
	Options []CommandOption `json:"options,omitempty"`
}

// ComponentData is the data of a message component interaction.
type ComponentData struct {
	CustomID      string   `json:"custom_id"`
	ComponentType int      `json:"component_type"`
	Values        []string `json:"values,omitempty"`
}

// isSelect reports whether the component is a select, whose user may have
// cleared it.
func (d *ComponentData) isSelect() bool {
	return d.ComponentType == ComponentStringSelect ||
		d.ComponentType >= componentUserSelect && d.ComponentType <= componentChannelSelect
}

// ForwardedEvent is a Gateway event a listener forwarded to the webhook, in
// the TypeScript SDK's format.
type ForwardedEvent struct {
	// Type is "GATEWAY_" followed by the Gateway event name, such as
	// "GATEWAY_MESSAGE_CREATE".
	Type      string          `json:"type"`
	Timestamp int64           `json:"timestamp"`
	Data      json.RawMessage `json:"data"`
}
