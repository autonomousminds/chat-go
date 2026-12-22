package telegram

import (
	"cmp"
	"encoding/json"
	"fmt"
)

// The Bot API types below hold the fields the adapter reads. They follow
// https://core.telegram.org/bots/api#available-types; Message.Raw of every
// message the adapter delivers is a *Message.

// Update is one incoming update.
//
// See https://core.telegram.org/bots/api#update
type Update struct {
	UpdateID              int64                   `json:"update_id"`
	Message               *Message                `json:"message,omitempty"`
	EditedMessage         *Message                `json:"edited_message,omitempty"`
	ChannelPost           *Message                `json:"channel_post,omitempty"`
	EditedChannelPost     *Message                `json:"edited_channel_post,omitempty"`
	BusinessConnection    *BusinessConnection     `json:"business_connection,omitempty"`
	BusinessMessage       *Message                `json:"business_message,omitempty"`
	EditedBusinessMessage *Message                `json:"edited_business_message,omitempty"`
	CallbackQuery         *CallbackQuery          `json:"callback_query,omitempty"`
	MessageReaction       *MessageReactionUpdated `json:"message_reaction,omitempty"`
}

// User is a Telegram user or bot.
type User struct {
	ID           int64  `json:"id"`
	IsBot        bool   `json:"is_bot"`
	FirstName    string `json:"first_name"`
	LastName     string `json:"last_name,omitempty"`
	Username     string `json:"username,omitempty"`
	LanguageCode string `json:"language_code,omitempty"`
}

// Chat types.
const (
	ChatPrivate    = "private"
	ChatGroup      = "group"
	ChatSupergroup = "supergroup"
	ChatChannel    = "channel"
)

// Chat is a private chat, group, supergroup or channel.
type Chat struct {
	ID        int64  `json:"id"`
	Type      string `json:"type"`
	Title     string `json:"title,omitempty"`
	Username  string `json:"username,omitempty"`
	FirstName string `json:"first_name,omitempty"`
	LastName  string `json:"last_name,omitempty"`
}

// MessageEntity marks a span of a message's text, such as bold text or a
// mention. Offset and Length count UTF-16 code units.
type MessageEntity struct {
	Type     string `json:"type"`
	Offset   int    `json:"offset"`
	Length   int    `json:"length"`
	URL      string `json:"url,omitempty"`
	User     *User  `json:"user,omitempty"`
	Language string `json:"language,omitempty"`
}

// File is a file on Telegram's servers. The media types below embed it.
type File struct {
	FileID       string `json:"file_id"`
	FileUniqueID string `json:"file_unique_id,omitempty"`
	FileSize     int64  `json:"file_size,omitempty"`
	FilePath     string `json:"file_path,omitempty"`
}

// PhotoSize is one size of a photo.
type PhotoSize struct {
	File
	Width  int `json:"width"`
	Height int `json:"height"`
}

// Media is an animation, audio file, document, video, voice note, video
// note or sticker. Each sets the fields that apply to it.
type Media struct {
	File
	Width     int    `json:"width,omitempty"`
	Height    int    `json:"height,omitempty"`
	Duration  int    `json:"duration,omitempty"`
	FileName  string `json:"file_name,omitempty"`
	MIMEType  string `json:"mime_type,omitempty"`
	Performer string `json:"performer,omitempty"`
	Title     string `json:"title,omitempty"`
	// Length is the diameter of a video note.
	Length int `json:"length,omitempty"`
	// Qualities are the other encodings of a video.
	Qualities []VideoQuality `json:"qualities,omitempty"`
}

// VideoQuality is one encoding of a video.
type VideoQuality struct {
	File
	Codec  string `json:"codec"`
	Width  int    `json:"width"`
	Height int    `json:"height"`
}

// Sticker is a sticker.
type Sticker struct {
	File
	Width      int    `json:"width,omitempty"`
	Height     int    `json:"height,omitempty"`
	Emoji      string `json:"emoji,omitempty"`
	SetName    string `json:"set_name,omitempty"`
	IsAnimated bool   `json:"is_animated,omitempty"`
	IsVideo    bool   `json:"is_video,omitempty"`
}

// Location is a point on the map.
type Location struct {
	Latitude  float64 `json:"latitude"`
	Longitude float64 `json:"longitude"`
}

// Message is a message.
//
// See https://core.telegram.org/bots/api#message
type Message struct {
	MessageID int64 `json:"message_id"`
	// MessageThreadID is the forum topic of a topic message, or the root of
	// a reply thread in a regular supergroup.
	MessageThreadID int64 `json:"message_thread_id,omitempty"`
	// IsTopicMessage is set on messages in a forum topic.
	IsTopicMessage bool `json:"is_topic_message,omitempty"`
	// BusinessConnectionID is set on messages received through a connected
	// business account.
	BusinessConnectionID string `json:"business_connection_id,omitempty"`
	From                 *User  `json:"from,omitempty"`
	SenderChat           *Chat  `json:"sender_chat,omitempty"`
	// SenderBusinessBot is the bot that sent an outgoing business message.
	SenderBusinessBot *User    `json:"sender_business_bot,omitempty"`
	Chat              Chat     `json:"chat"`
	Date              int64    `json:"date"`
	EditDate          int64    `json:"edit_date,omitempty"`
	ReplyToMessage    *Message `json:"reply_to_message,omitempty"`
	MediaGroupID      string   `json:"media_group_id,omitempty"`

	Text            string          `json:"text,omitempty"`
	Entities        []MessageEntity `json:"entities,omitempty"`
	Caption         string          `json:"caption,omitempty"`
	CaptionEntities []MessageEntity `json:"caption_entities,omitempty"`
	RichMessage     *RichMessage    `json:"rich_message,omitempty"`

	Photo     []PhotoSize `json:"photo,omitempty"`
	Animation *Media      `json:"animation,omitempty"`
	Audio     *Media      `json:"audio,omitempty"`
	Document  *Media      `json:"document,omitempty"`
	Video     *Media      `json:"video,omitempty"`
	VideoNote *Media      `json:"video_note,omitempty"`
	Voice     *Media      `json:"voice,omitempty"`
	Sticker   *Sticker    `json:"sticker,omitempty"`

	Location *Location `json:"location,omitempty"`
	Venue    *struct {
		Location Location `json:"location"`
		Title    string   `json:"title"`
		Address  string   `json:"address"`
	} `json:"venue,omitempty"`
	Contact *struct {
		PhoneNumber string `json:"phone_number"`
		FirstName   string `json:"first_name"`
		LastName    string `json:"last_name,omitempty"`
		UserID      int64  `json:"user_id,omitempty"`
	} `json:"contact,omitempty"`
	Poll *struct {
		ID       string `json:"id"`
		Question string `json:"question"`
	} `json:"poll,omitempty"`
	Checklist *Checklist `json:"checklist,omitempty"`
	PaidMedia *PaidMedia `json:"paid_media,omitempty"`
	Dice      *struct {
		Emoji string `json:"emoji"`
		Value int    `json:"value"`
	} `json:"dice,omitempty"`
	Game *struct {
		Title string `json:"title"`
	} `json:"game,omitempty"`
	Invoice *struct {
		Title       string `json:"title"`
		Currency    string `json:"currency"`
		TotalAmount int64  `json:"total_amount"`
	} `json:"invoice,omitempty"`
	Story *struct {
		ID int64 `json:"id,omitempty"`
	} `json:"story,omitempty"`
}

// Checklist is a list of tasks to tick off.
type Checklist struct {
	Title         string          `json:"title"`
	TitleEntities []MessageEntity `json:"title_entities,omitempty"`
	Tasks         []struct {
		ID           int64           `json:"id"`
		Text         string          `json:"text"`
		TextEntities []MessageEntity `json:"text_entities,omitempty"`
		// CompletionDate is when the task was done, or zero.
		CompletionDate int64 `json:"completion_date,omitempty"`
	} `json:"tasks"`
}

// PaidMedia are photos and videos to pay for. Those not paid for have
// none of the fields set.
type PaidMedia struct {
	Media []struct {
		Type  string      `json:"type"`
		Photo []PhotoSize `json:"photo,omitempty"`
		Video *Media      `json:"video,omitempty"`
		// LivePhoto is a photo with a short video.
		LivePhoto *struct {
			Media
			Photo []PhotoSize `json:"photo,omitempty"`
		} `json:"live_photo,omitempty"`
	} `json:"paid_media"`
}

// CallbackQuery is a press of an inline keyboard button.
type CallbackQuery struct {
	ID           string   `json:"id"`
	From         User     `json:"from"`
	Message      *Message `json:"message,omitempty"`
	ChatInstance string   `json:"chat_instance"`
	Data         string   `json:"data,omitempty"`
}

// ReactionType is an emoji reaction: Emoji for a standard emoji, or
// CustomEmojiID for a custom one.
type ReactionType struct {
	Type          string `json:"type"`
	Emoji         string `json:"emoji,omitempty"`
	CustomEmojiID string `json:"custom_emoji_id,omitempty"`
}

// MessageReactionUpdated reports the reactions a user changed on a
// message. Telegram sends it only to bots that are administrators and ask
// for "message_reaction" updates.
type MessageReactionUpdated struct {
	Chat        Chat           `json:"chat"`
	MessageID   int64          `json:"message_id"`
	User        *User          `json:"user,omitempty"`
	ActorChat   *Chat          `json:"actor_chat,omitempty"`
	Date        int64          `json:"date"`
	OldReaction []ReactionType `json:"old_reaction"`
	NewReaction []ReactionType `json:"new_reaction"`
}

// BusinessConnection is the bot's connection to a Telegram Business
// account.
type BusinessConnection struct {
	ID         string `json:"id"`
	User       User   `json:"user"`
	UserChatID int64  `json:"user_chat_id"`
	Date       int64  `json:"date"`
	IsEnabled  bool   `json:"is_enabled"`
	Rights     *struct {
		CanReply              bool `json:"can_reply,omitempty"`
		CanReadMessages       bool `json:"can_read_messages,omitempty"`
		CanDeleteSentMessages bool `json:"can_delete_sent_messages,omitempty"`
		CanDeleteAllMessages  bool `json:"can_delete_all_messages,omitempty"`
	} `json:"rights,omitempty"`
}

// canReply reports whether the bot may answer through the connection.
func (c *BusinessConnection) canReply() bool {
	return c.IsEnabled && c.Rights != nil && c.Rights.CanReply
}

// WebhookInfo is the bot's webhook registration.
type WebhookInfo struct {
	URL                string `json:"url"`
	PendingUpdateCount int    `json:"pending_update_count"`
	LastErrorMessage   string `json:"last_error_message,omitempty"`
}

// InlineKeyboard is the reply_markup of a message with buttons.
type InlineKeyboard struct {
	Rows [][]InlineButton `json:"inline_keyboard"`
}

// InlineButton is one button of an InlineKeyboard: a callback button when
// CallbackData is set, a link when URL is.
type InlineButton struct {
	Text         string `json:"text"`
	CallbackData string `json:"callback_data,omitempty"`
	URL          string `json:"url,omitempty"`
	// Style is "primary", "danger" or "success".
	Style string `json:"style,omitempty"`
}

// RichMessage is a message in Telegram's structured rich format.
//
// See https://core.telegram.org/bots/api#richmessage
type RichMessage struct {
	Blocks []RichBlock `json:"blocks"`
	IsRTL  bool        `json:"is_rtl,omitempty"`
}

// RichBlock is one block of a RichMessage. Type says which of the fields
// are set.
type RichBlock struct {
	Type string `json:"type"`
	// Text is the text of a paragraph, footer, thinking, heading, pre or
	// pullquote block, and from older servers of an expandable_blockquote.
	Text *RichText `json:"text,omitempty"`
	// Size is a heading's level.
	Size int `json:"size,omitempty"`
	// Language is a pre block's language.
	Language string `json:"language,omitempty"`
	// Expression is a mathematical_expression block's formula.
	Expression string `json:"expression,omitempty"`
	// Items are a list's items.
	Items []RichItem `json:"items,omitempty"`
	// Buttons are the buttons of a buttons block.
	Buttons []RichButton `json:"buttons,omitempty"`
	// Blocks are the content of a blockquote, expandable_blockquote, collage,
	// slideshow or details block.
	Blocks []RichBlock `json:"blocks,omitempty"`
	// Credit is the attribution of a blockquote or pullquote.
	Credit *RichText `json:"credit,omitempty"`
	// Summary is a details block's summary.
	Summary *RichText `json:"summary,omitempty"`
	// Cells are a table's rows.
	Cells [][]RichCell `json:"cells,omitempty"`
	// TableCaption is a table's caption.
	TableCaption *RichText `json:"-"`
	// Caption is the caption of a collage, slideshow, map or media block.
	Caption *RichCaption `json:"-"`
	// Location is the center of a map.
	Location *Location `json:"location,omitempty"`

	Photo     []PhotoSize `json:"photo,omitempty"`
	Animation *Media      `json:"animation,omitempty"`
	Audio     *Media      `json:"audio,omitempty"`
	Document  *Media      `json:"document,omitempty"`
	Video     *Media      `json:"video,omitempty"`
	VoiceNote *Media      `json:"voice_note,omitempty"`
}

// UnmarshalJSON decodes a block, whose caption is rich text in a table and
// a RichCaption elsewhere.
func (b *RichBlock) UnmarshalJSON(data []byte) error {
	type plain RichBlock
	var v struct {
		plain
		Caption json.RawMessage `json:"caption"`
	}
	if err := json.Unmarshal(data, &v); err != nil {
		return err
	}
	*b = RichBlock(v.plain)
	if len(v.Caption) == 0 || string(v.Caption) == "null" {
		return nil
	}
	if b.Type == "table" {
		b.TableCaption = new(RichText)
		return json.Unmarshal(v.Caption, b.TableCaption)
	}
	b.Caption = new(RichCaption)
	return json.Unmarshal(v.Caption, b.Caption)
}

// MarshalJSON encodes a block with its caption.
func (b RichBlock) MarshalJSON() ([]byte, error) {
	type plain RichBlock
	var caption any
	if b.TableCaption != nil {
		caption = b.TableCaption
	} else if b.Caption != nil {
		caption = b.Caption
	}
	return json.Marshal(struct {
		plain
		Caption any `json:"caption,omitempty"`
	}{plain(b), caption})
}

// RichCaption is the caption of a rich media block.
type RichCaption struct {
	Text   RichText  `json:"text"`
	Credit *RichText `json:"credit,omitempty"`
}

// RichCell is a table cell.
type RichCell struct {
	Text     *RichText `json:"text,omitempty"`
	IsHeader bool      `json:"is_header,omitempty"`
	Align    string    `json:"align,omitempty"`
	VAlign   string    `json:"valign,omitempty"`
	Colspan  int       `json:"colspan,omitempty"`
	Rowspan  int       `json:"rowspan,omitempty"`
}

// RichButton is a button in a rich message.
type RichButton struct {
	Text         RichText `json:"text"`
	Style        string   `json:"style,omitempty"`
	URL          string   `json:"url,omitempty"`
	CallbackData string   `json:"callback_data,omitempty"`
}

// RichItem is a list item.
type RichItem struct {
	// Label is the item's marker, such as "•" or "1.".
	Label       string      `json:"label"`
	Blocks      []RichBlock `json:"blocks"`
	HasCheckbox bool        `json:"has_checkbox,omitempty"`
	IsChecked   bool        `json:"is_checked,omitempty"`
}

// RichText is formatted text in a rich message. In JSON it is a string, an
// array of RichText, or an object whose Type says how its Text is
// formatted ("bold", "url", "mention", …).
type RichText struct {
	// Plain is the text of a plain string.
	Plain string
	// Parts are the pieces of an array.
	Parts []RichText
	// IsArray reports that the value was an array, even an empty one.
	IsArray bool

	// Type is the kind of a formatted object, or "" for a string or array.
	Type string
	// Text is a formatted object's content; for a "button", its label.
	Text *RichText
	// URL is the address of a "url" object.
	URL string
	// Value is the payload of the objects that carry one: the address of an
	// "email_address", the number of a "phone_number", the formula of a
	// "mathematical_expression", the text of a "custom_emoji".
	Value string
	// User is the user of a "text_mention".
	User *User
	// Button is the button of a "button".
	Button *RichButton
}

// UnmarshalJSON decodes the three shapes of rich text.
func (t *RichText) UnmarshalJSON(data []byte) error {
	*t = RichText{}
	switch {
	case len(data) == 0:
		return nil
	case data[0] == '"':
		return json.Unmarshal(data, &t.Plain)
	case data[0] == '[':
		t.IsArray = true
		return json.Unmarshal(data, &t.Parts)
	case data[0] == '{':
		var v struct {
			Type            string      `json:"type"`
			Text            *RichText   `json:"text"`
			URL             string      `json:"url"`
			EmailAddress    string      `json:"email_address"`
			PhoneNumber     string      `json:"phone_number"`
			Expression      string      `json:"expression"`
			AlternativeText string      `json:"alternative_text"`
			User            *User       `json:"user"`
			Button          *RichButton `json:"button"`
		}
		if err := json.Unmarshal(data, &v); err != nil {
			return err
		}
		t.Type, t.Text, t.URL, t.User = v.Type, v.Text, v.URL, v.User
		if v.Button != nil {
			t.Text, t.Button = &v.Button.Text, v.Button
		}
		t.Value = cmp.Or(v.EmailAddress, v.PhoneNumber, v.Expression, v.AlternativeText)
		return nil
	case string(data) == "null":
		return nil
	}
	return fmt.Errorf("telegram: rich text must be a string, array or object, got %.20s", data)
}

// MarshalJSON encodes rich text in its JSON shape.
func (t RichText) MarshalJSON() ([]byte, error) {
	switch {
	case t.Type != "":
		v := map[string]any{"type": t.Type}
		if t.Text != nil && t.Button == nil {
			v["text"] = t.Text
		}
		switch t.Type {
		case "url":
			v["url"] = t.URL
		case "email_address":
			v["email_address"] = t.Value
		case "phone_number":
			v["phone_number"] = t.Value
		case "mathematical_expression":
			v["expression"] = t.Value
		case "custom_emoji":
			v["alternative_text"] = t.Value
		case "button":
			v["button"] = t.Button
		case "text_mention":
			v["user"] = t.User
		}
		return json.Marshal(v)
	case t.IsArray || t.Parts != nil:
		if t.Parts == nil {
			return []byte("[]"), nil
		}
		return json.Marshal(t.Parts)
	}
	return json.Marshal(t.Plain)
}
