package gchat

import (
	"encoding/json"
	"time"
)

// Event is a Google Chat interaction event in the Workspace add-on format,
// as Google Chat posts it to an HTTP endpoint app. The handler turns a
// legacy event, which a Chat app that is not an add-on receives, into this
// format first.
//
// See https://developers.google.com/workspace/add-ons/concepts/event-objects
type Event struct {
	Chat              *ChatEvent         `json:"chat,omitempty"`
	CommonEventObject *CommonEventObject `json:"commonEventObject,omitempty"`
}

// ChatEvent is the Google Chat part of an add-on event. One payload is set.
type ChatEvent struct {
	User      *User  `json:"user,omitempty"`
	EventTime string `json:"eventTime,omitempty"`
	// MessagePayload is set for a message to the app.
	MessagePayload *MessagePayload `json:"messagePayload,omitempty"`
	// AddedToSpacePayload is set when the app is added to a space.
	AddedToSpacePayload *SpacePayload `json:"addedToSpacePayload,omitempty"`
	// RemovedFromSpacePayload is set when the app is removed.
	RemovedFromSpacePayload *SpacePayload `json:"removedFromSpacePayload,omitempty"`
	// ButtonClickedPayload is set when a card button is pressed.
	ButtonClickedPayload *ButtonClickedPayload `json:"buttonClickedPayload,omitempty"`
}

// MessagePayload is a message to the app and its space.
type MessagePayload struct {
	Space   Space   `json:"space"`
	Message Message `json:"message"`
}

// SpacePayload names the space an event is about.
type SpacePayload struct {
	Space Space `json:"space"`
}

// ButtonClickedPayload is a card button press, with the card's message.
type ButtonClickedPayload struct {
	Space   Space   `json:"space"`
	Message Message `json:"message"`
	User    *User   `json:"user,omitempty"`
}

// CommonEventObject is the part of an add-on event common to all host
// apps: card form inputs and the invoked action.
type CommonEventObject struct {
	FormInputs map[string]FormInput `json:"formInputs,omitempty"`
	UserLocale string               `json:"userLocale,omitempty"`
	HostApp    string               `json:"hostApp,omitempty"`
	Platform   string               `json:"platform,omitempty"`
	// InvokedFunction is the function a card action names.
	InvokedFunction string `json:"invokedFunction,omitempty"`
	// Parameters are the card action's parameters.
	Parameters map[string]string `json:"parameters,omitempty"`
}

// FormInput is the value of one card input.
type FormInput struct {
	StringInputs *struct {
		Value []string `json:"value"`
	} `json:"stringInputs,omitempty"`
}

// legacyEvent is an interaction event in the format a Chat app that is not
// an add-on receives, with its fields at the top level.
//
// See https://developers.google.com/workspace/chat/api/reference/rest/v1/Event
type legacyEvent struct {
	Type      string             `json:"type"`
	EventTime string             `json:"eventTime,omitempty"`
	Space     *Space             `json:"space,omitempty"`
	Message   *Message           `json:"message,omitempty"`
	User      *User              `json:"user,omitempty"`
	Common    *CommonEventObject `json:"common,omitempty"`
	Action    *struct {
		ActionMethodName string `json:"actionMethodName"`
		Parameters       []struct {
			Key   string `json:"key"`
			Value string `json:"value"`
		} `json:"parameters"`
	} `json:"action,omitempty"`
}

// addOn returns the event in the add-on format, or nil for an event type
// the adapter does not handle.
func (l *legacyEvent) addOn() *Event {
	space := Space{}
	if l.Space != nil {
		space = *l.Space
	}
	c := &ChatEvent{User: l.User, EventTime: l.EventTime}
	e := &Event{Chat: c, CommonEventObject: l.Common}
	switch l.Type {
	case "MESSAGE":
		if l.Message == nil {
			return nil
		}
		c.MessagePayload = &MessagePayload{Space: space, Message: *l.Message}
	case "ADDED_TO_SPACE":
		c.AddedToSpacePayload = &SpacePayload{Space: space}
		if l.Message != nil {
			// An app added with a mention also gets the message.
			c.MessagePayload = &MessagePayload{Space: space, Message: *l.Message}
		}
	case "REMOVED_FROM_SPACE":
		c.RemovedFromSpacePayload = &SpacePayload{Space: space}
	case "CARD_CLICKED":
		var m Message
		if l.Message != nil {
			m = *l.Message
		}
		c.ButtonClickedPayload = &ButtonClickedPayload{Space: space, Message: m, User: l.User}
		if e.CommonEventObject == nil {
			e.CommonEventObject = &CommonEventObject{}
		}
		if l.Action != nil && e.CommonEventObject.InvokedFunction == "" {
			e.CommonEventObject.InvokedFunction = l.Action.ActionMethodName
			for _, p := range l.Action.Parameters {
				if e.CommonEventObject.Parameters == nil {
					e.CommonEventObject.Parameters = map[string]string{}
				}
				e.CommonEventObject.Parameters[p.Key] = p.Value
			}
		}
	default:
		return nil
	}
	return e
}

// Message is a Google Chat message, as events, Pub/Sub notifications and
// the REST API describe it.
//
// See https://developers.google.com/workspace/chat/api/reference/rest/v1/spaces.messages
type Message struct {
	Name          string       `json:"name,omitempty"`
	Sender        *User        `json:"sender,omitempty"`
	CreateTime    string       `json:"createTime,omitempty"`
	Text          string       `json:"text,omitempty"`
	FormattedText string       `json:"formattedText,omitempty"`
	ArgumentText  string       `json:"argumentText,omitempty"`
	Thread        *Thread      `json:"thread,omitempty"`
	Space         *Space       `json:"space,omitempty"`
	Annotations   []Annotation `json:"annotations,omitempty"`
	Attachment    []Attachment `json:"attachment,omitempty"`
	CardsV2       []CardV2     `json:"cardsV2,omitempty"`
	// FallbackText describes the cards in plain text, for notifications and
	// clients that can't show them.
	FallbackText string `json:"fallbackText,omitempty"`
	// PrivateMessageViewer, when set, is the only user who sees the message.
	PrivateMessageViewer *User `json:"privateMessageViewer,omitempty"`
}

// created returns when the message was created, or the zero time.
func (m *Message) created() time.Time {
	t, _ := time.Parse(time.RFC3339Nano, m.CreateTime)
	return t
}

// Thread is a message's thread.
type Thread struct {
	Name string `json:"name,omitempty"`
}

// Space is a Google Chat space: a room, a group chat or a direct message.
type Space struct {
	Name        string `json:"name,omitempty"`
	DisplayName string `json:"displayName,omitempty"`
	// Type is the older space type: "ROOM" or "DM".
	Type string `json:"type,omitempty"`
	// SpaceType is "SPACE", "GROUP_CHAT" or "DIRECT_MESSAGE".
	SpaceType           string `json:"spaceType,omitempty"`
	SingleUserBotDM     bool   `json:"singleUserBotDm,omitempty"`
	SpaceThreadingState string `json:"spaceThreadingState,omitempty"`
}

// isDM reports whether the space is a direct message. A space that does
// not say its type is a DM when fallback is.
func (s *Space) isDM(fallback bool) bool {
	if !s.saysType() {
		return fallback
	}
	return s.Type == "DM" || s.SpaceType == "DIRECT_MESSAGE" || s.SingleUserBotDM
}

// saysType reports whether s has the space's type and not only its name.
func (s *Space) saysType() bool {
	return s != nil && (s.Type != "" || s.SpaceType != "" || s.SingleUserBotDM)
}

// User is a Google Chat user or app.
type User struct {
	// Name is the user's resource name, "users/{id}".
	Name        string `json:"name,omitempty"`
	DisplayName string `json:"displayName,omitempty"`
	// Type is "HUMAN" or "BOT".
	Type      string `json:"type,omitempty"`
	Email     string `json:"email,omitempty"`
	AvatarURL string `json:"avatarUrl,omitempty"`
}

// Annotation marks part of a message's text, such as a mention.
type Annotation struct {
	// Type is "USER_MENTION", "SLASH_COMMAND", "RICH_LINK" and so on.
	Type string `json:"type,omitempty"`
	// StartIndex and Length locate the annotated text, in UTF-16 code
	// units. Pub/Sub and list messages may omit them.
	StartIndex  *int `json:"startIndex,omitempty"`
	Length      *int `json:"length,omitempty"`
	UserMention *struct {
		User *User  `json:"user,omitempty"`
		Type string `json:"type,omitempty"`
	} `json:"userMention,omitempty"`
}

// UnmarshalJSON implements json.Unmarshaler. Google Chat writes the offsets
// as 14 or as 14.0, which encoding/json does not decode into an int.
func (a *Annotation) UnmarshalJSON(data []byte) error {
	type plain Annotation // without this method
	var v struct {
		plain
		StartIndex *float64 `json:"startIndex"`
		Length     *float64 `json:"length"`
	}
	if err := json.Unmarshal(data, &v); err != nil {
		return err
	}
	*a = Annotation(v.plain)
	if v.StartIndex != nil {
		a.StartIndex = new(int(*v.StartIndex))
	}
	if v.Length != nil {
		a.Length = new(int(*v.Length))
	}
	return nil
}

// Attachment is a file attached to a message.
type Attachment struct {
	Name              string `json:"name,omitempty"`
	ContentName       string `json:"contentName,omitempty"`
	ContentType       string `json:"contentType,omitempty"`
	DownloadURI       string `json:"downloadUri,omitempty"`
	ThumbnailURI      string `json:"thumbnailUri,omitempty"`
	AttachmentDataRef *struct {
		ResourceName string `json:"resourceName,omitempty"`
	} `json:"attachmentDataRef,omitempty"`
}

// Reaction is an emoji reaction to a message.
type Reaction struct {
	// Name is "spaces/{space}/messages/{message}/reactions/{reaction}".
	Name  string `json:"name,omitempty"`
	User  *User  `json:"user,omitempty"`
	Emoji struct {
		Unicode     string       `json:"unicode,omitempty"`
		CustomEmoji *CustomEmoji `json:"customEmoji,omitempty"`
	} `json:"emoji"`
}

// CustomEmoji is an emoji that a Google Workspace organization made.
//
// See https://developers.google.com/workspace/chat/api/reference/rest/v1/customEmojis
type CustomEmoji struct {
	// Name is "customEmojis/{customEmoji}".
	Name string `json:"name,omitempty"`
	// EmojiName is the name between colons, such as ":party-parrot:".
	EmojiName string `json:"emojiName,omitempty"`
}

// PubSubPush is the body of a Pub/Sub push request, which carries a
// Workspace Events notification.
//
// See https://cloud.google.com/pubsub/docs/push
type PubSubPush struct {
	Message struct {
		// Data is the notification, base64 encoded.
		Data        string            `json:"data"`
		MessageID   string            `json:"messageId"`
		PublishTime string            `json:"publishTime"`
		Attributes  map[string]string `json:"attributes,omitempty"`
	} `json:"message"`
	Subscription string `json:"subscription"`
}

// Notification is a decoded Workspace Events notification: a message
// created, or a reaction added or removed, in a subscribed space.
//
// See https://developers.google.com/workspace/events/guides/events-chat
type Notification struct {
	// Subscription is the Pub/Sub subscription that pushed it.
	Subscription string
	// TargetResource is the space, "//chat.googleapis.com/spaces/{space}".
	TargetResource string
	// EventID identifies the event, the same when it is pushed again.
	EventID string
	// EventType is such as "google.workspace.chat.message.v1.created".
	EventType string
	// EventTime is when the event happened.
	EventTime string
	Message   *Message
	Reaction  *Reaction
	Space     *Space
}

// spaceName returns the notification's space: from its target resource,
// else from its space or message.
func (n *Notification) spaceName() string {
	// A subscription to a user's events has the user as its target.
	if name := trimTargetResource(n.TargetResource); spaceNamePattern.MatchString(name) {
		return name
	}
	if n.Space != nil && n.Space.Name != "" {
		return n.Space.Name
	}
	if n.Message != nil && n.Message.Space != nil {
		return n.Message.Space.Name
	}
	return ""
}
