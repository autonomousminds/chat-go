package chat

import (
	"time"

	"github.com/autonomousminds/chat-go/card"
)

// ReactionEvent is a reaction added to or removed from a message.
type ReactionEvent struct {
	Adapter  Adapter
	ThreadID string
	// Thread is set by the Chat before handlers run.
	Thread    *Thread
	MessageID string
	// Message is the reacted-to message, when the platform sent it.
	Message *Message
	Emoji   Emoji
	// RawEmoji is the platform's form of the emoji, such as "+1".
	RawEmoji string
	Added    bool
	User     Author
	Raw      any
	// DeliveryID identifies this delivery of the event. When an adapter sets
	// it, an event with an ID seen before is dropped, so a webhook that the
	// platform sends again does not run handlers twice.
	DeliveryID string
}

// MessageDeletedEvent is a message deletion. Platforms rarely send the
// deleted message; PreviousMessage is set when they do.
type MessageDeletedEvent struct {
	Adapter         Adapter
	ThreadID        string
	ChannelID       string
	MessageID       string
	DeletedAt       time.Time
	PreviousMessage *Message
	Raw             any
}

// ActionEvent is a button press or a select change in a card.
type ActionEvent struct {
	Adapter  Adapter
	ThreadID string
	// Thread is set by the Chat before handlers run. It is nil when the
	// action did not come from a thread, such as from a Slack App Home.
	Thread    *Thread
	MessageID string
	// Ephemeral reports that only User can see the message.
	Ephemeral bool
	// ActionID is the ID of the button or select.
	ActionID string
	// Value is the button's value or the selected option.
	Value string
	// Values holds the card's single-value inputs at the moment the action
	// fired, keyed by input ID.
	Values map[string]string
	// MultiValues holds the card's multi-value inputs, keyed by input ID.
	MultiValues map[string][]string
	// TriggerID lets a handler open a modal with OpenModal, on platforms
	// that need one.
	TriggerID string
	User      Author
	Raw       any
	// DeliveryID is as in ReactionEvent.
	DeliveryID string

	openModal func(m *card.Modal) (string, error)
}

// OptionsLoadEvent asks for the options of an external select as the user
// types.
type OptionsLoadEvent struct {
	Adapter  Adapter
	ActionID string
	Query    string
	User     Author
	Raw      any
}

// OptionGroup is a labelled group of select options. Handlers that don't
// group return one OptionGroup with an empty Label.
type OptionGroup struct {
	Label   string
	Options []card.Option
}

// ModalSubmitEvent is a submitted modal.
type ModalSubmitEvent struct {
	Adapter    Adapter
	CallbackID string
	ViewID     string
	// ContextID identifies the thread, message or channel the modal was
	// opened from; the Chat resolves it into the Related fields.
	ContextID       string
	PrivateMetadata string
	Values          map[string]string
	MultiValues     map[string][]string
	User            Author
	Raw             any

	// RelatedThread is the thread the modal was opened from, if any.
	RelatedThread *Thread
	// RelatedMessage is the message whose button opened the modal, if any.
	RelatedMessage *PostedMessage
	// RelatedChannel is the channel a slash command opened the modal in, if
	// any.
	RelatedChannel *Channel
}

// ModalCloseEvent is a modal the user dismissed. It is only sent for modals
// with NotifyOnClose set.
type ModalCloseEvent struct {
	Adapter         Adapter
	CallbackID      string
	ViewID          string
	ContextID       string
	PrivateMetadata string
	User            Author
	Raw             any

	RelatedThread  *Thread
	RelatedMessage *PostedMessage
	RelatedChannel *Channel
}

// ModalResponse is what a modal submit handler tells the platform to do
// next. The zero value closes the modal.
type ModalResponse struct {
	Action ModalAction
	// Errors maps input IDs to messages, for ModalErrors.
	Errors map[string]string
	// Modal is the new view, for ModalUpdate and ModalPush.
	Modal *card.Modal
}

// ModalAction is the kind of a ModalResponse.
type ModalAction string

// Modal actions.
const (
	// ModalClose closes the modal.
	ModalClose ModalAction = "close"
	// ModalClear closes the modal and every modal under it.
	ModalClear ModalAction = "clear"
	// ModalErrors keeps the modal open and shows errors next to inputs.
	ModalErrors ModalAction = "errors"
	// ModalUpdate replaces the modal.
	ModalUpdate ModalAction = "update"
	// ModalPush shows a new modal over this one.
	ModalPush ModalAction = "push"
)

// SlashCommandEvent is a slash command such as "/deploy staging".
type SlashCommandEvent struct {
	Adapter   Adapter
	ChannelID string
	// Channel is set by the Chat before handlers run.
	Channel *Channel
	// Command includes the slash, such as "/deploy".
	Command string
	// Text is everything after the command.
	Text      string
	TriggerID string
	User      Author
	Raw       any
	// DeliveryID is as in ReactionEvent.
	DeliveryID string

	openModal func(m *card.Modal) (string, error)
}

// An Event is a platform event other than messages, reactions, actions,
// modals and slash commands. Handle one with On:
//
//	chat.On(bot, func(ctx context.Context, e *chat.AssistantThreadStartedEvent) error { … })
type Event interface {
	// EventAdapter returns the adapter that received the event.
	EventAdapter() Adapter
}

// AssistantThreadStartedEvent is a user opening a Slack assistant thread.
type AssistantThreadStartedEvent struct {
	Adapter   Adapter
	ThreadID  string
	ChannelID string
	ThreadTS  string
	UserID    string
	Context   AssistantContext
}

// AssistantContextChangedEvent is a user moving to another channel with a
// Slack assistant thread open.
type AssistantContextChangedEvent struct {
	Adapter   Adapter
	ThreadID  string
	ChannelID string
	ThreadTS  string
	UserID    string
	Context   AssistantContext
}

// AssistantContext is where a Slack assistant thread was opened from.
type AssistantContext struct {
	ChannelID        string
	TeamID           string
	EnterpriseID     string
	ThreadEntryPoint string
	ForceSearch      bool
}

// AgentSessionStoppedEvent is a user pressing Stop on an agent's streaming
// reply.
type AgentSessionStoppedEvent struct {
	Adapter   Adapter
	ThreadID  string
	ChannelID string
	ThreadTS  string
	UserID    string
	// StreamingMessageTS lists the messages that were streaming.
	StreamingMessageTS []string
}

// AgentSessionTitleChangedEvent is a user renaming an agent session.
type AgentSessionTitleChangedEvent struct {
	Adapter       Adapter
	ThreadID      string
	ChannelID     string
	ThreadTS      string
	UserID        string
	Title         string
	PreviousTitle string
}

// AppHomeOpenedEvent is a user opening the app's home or messages tab.
type AppHomeOpenedEvent struct {
	Adapter   Adapter
	ChannelID string
	UserID    string
	// Tab is "home" or "messages" on Slack.
	Tab      string
	Entities []AppContextEntity
}

// AppContextChangedEvent is a change of what the user is looking at while
// the app is open beside it.
type AppContextChangedEvent struct {
	Adapter   Adapter
	ChannelID string
	UserID    string
	Entities  []AppContextEntity
	Raw       any
}

// AppContextEntity is something the user has open: a channel, canvas, list
// or message. Kind says which ID is set.
type AppContextEntity struct {
	Kind         string
	ChannelID    string
	CanvasID     string
	ListID       string
	MessageTS    string
	TeamID       string
	EnterpriseID string
	// Type and Value hold an entity of a kind this package does not know.
	Type  string
	Value any
}

// InstallationAction is what happened to an app installation.
type InstallationAction string

// Installation actions.
const (
	Installed            InstallationAction = "add"
	InstalledByUpgrade   InstallationAction = "add-upgrade"
	Uninstalled          InstallationAction = "remove"
	UninstalledByUpgrade InstallationAction = "remove-upgrade"
)

// InstallationEvent is the app being added to or removed from a workspace,
// team or conversation.
type InstallationEvent struct {
	Adapter Adapter
	Action  InstallationAction
	ID      string
	// ChannelID is where the bot can post about the installation, if
	// anywhere.
	ChannelID string
	// ConversationID is the platform's ID for where it was installed.
	ConversationID string
	// TenantID is the organisation: the Entra tenant on Teams, the
	// enterprise on Slack.
	TenantID string
	UserID   string
	Locale   string
	Raw      any
}

// MemberJoinedChannelEvent is a user joining a channel the bot is in.
type MemberJoinedChannelEvent struct {
	Adapter   Adapter
	ChannelID string
	UserID    string
	InviterID string
}

// EventAdapter implements Event.
func (e *AssistantThreadStartedEvent) EventAdapter() Adapter { return e.Adapter }

// EventAdapter implements Event.
func (e *AssistantContextChangedEvent) EventAdapter() Adapter { return e.Adapter }

// EventAdapter implements Event.
func (e *AgentSessionStoppedEvent) EventAdapter() Adapter { return e.Adapter }

// EventAdapter implements Event.
func (e *AgentSessionTitleChangedEvent) EventAdapter() Adapter { return e.Adapter }

// EventAdapter implements Event.
func (e *AppHomeOpenedEvent) EventAdapter() Adapter { return e.Adapter }

// EventAdapter implements Event.
func (e *AppContextChangedEvent) EventAdapter() Adapter { return e.Adapter }

// EventAdapter implements Event.
func (e *InstallationEvent) EventAdapter() Adapter { return e.Adapter }

// EventAdapter implements Event.
func (e *MemberJoinedChannelEvent) EventAdapter() Adapter { return e.Adapter }
