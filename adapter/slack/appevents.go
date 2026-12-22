package slack

import chat "github.com/autonomousminds/chat-go"

// AssistantThreadStartedEvent is a user opening a Slack assistant thread.
type AssistantThreadStartedEvent struct {
	Adapter   chat.Adapter
	ThreadID  string
	ChannelID string
	ThreadTS  string
	UserID    string
	Context   AssistantContext
}

// EventAdapter implements chat.Event.
func (e *AssistantThreadStartedEvent) EventAdapter() chat.Adapter { return e.Adapter }

// AssistantContextChangedEvent is a user moving to another channel with a
// Slack assistant thread open.
type AssistantContextChangedEvent struct {
	Adapter   chat.Adapter
	ThreadID  string
	ChannelID string
	ThreadTS  string
	UserID    string
	Context   AssistantContext
}

// EventAdapter implements chat.Event.
func (e *AssistantContextChangedEvent) EventAdapter() chat.Adapter { return e.Adapter }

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
	Adapter   chat.Adapter
	ThreadID  string
	ChannelID string
	ThreadTS  string
	UserID    string
	// StreamingMessageTS lists the messages that were streaming.
	StreamingMessageTS []string
}

// EventAdapter implements chat.Event.
func (e *AgentSessionStoppedEvent) EventAdapter() chat.Adapter { return e.Adapter }

// AgentSessionTitleChangedEvent is a user renaming an agent session.
type AgentSessionTitleChangedEvent struct {
	Adapter       chat.Adapter
	ThreadID      string
	ChannelID     string
	ThreadTS      string
	UserID        string
	Title         string
	PreviousTitle string
}

// EventAdapter implements chat.Event.
func (e *AgentSessionTitleChangedEvent) EventAdapter() chat.Adapter { return e.Adapter }

// AppHomeOpenedEvent is a user opening the app's home or messages tab.
type AppHomeOpenedEvent struct {
	Adapter   chat.Adapter
	ChannelID string
	UserID    string
	// Tab is "home" or "messages" on Slack.
	Tab      string
	Entities []AppContextEntity
}

// EventAdapter implements chat.Event.
func (e *AppHomeOpenedEvent) EventAdapter() chat.Adapter { return e.Adapter }

// AppContextChangedEvent is a change of what the user is looking at while
// the app is open beside it.
type AppContextChangedEvent struct {
	Adapter   chat.Adapter
	ChannelID string
	UserID    string
	Entities  []AppContextEntity
	Raw       any
}

// EventAdapter implements chat.Event.
func (e *AppContextChangedEvent) EventAdapter() chat.Adapter { return e.Adapter }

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
