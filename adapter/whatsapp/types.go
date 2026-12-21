package whatsapp

// RawMessage is what the Raw field of a delivered message points to: the
// inbound message, the sender's contact card and the business number it was
// sent to. The Raw of a message the bot sent is a *RawMessage with only
// Message and PhoneNumberID set. Raw of reactions and actions is the
// *InboundMessage.
type RawMessage struct {
	Message       InboundMessage `json:"message"`
	Contact       *Contact       `json:"contact,omitempty"`
	PhoneNumberID string         `json:"phoneNumberId"`
	// UserID is the canonical ID of the sender, which the thread ID holds.
	UserID string `json:"userId,omitempty"`
}

// InboundMessage is a message from a webhook.
//
// See https://developers.facebook.com/docs/whatsapp/cloud-api/webhooks/payload-examples
type InboundMessage struct {
	ID        string `json:"id"`
	From      string `json:"from,omitempty"`
	Timestamp string `json:"timestamp"`
	// Type is "text", "image", "document", "audio", "video", "voice",
	// "sticker", "location", "contacts", "interactive", "button",
	// "reaction", "order", "system" or "template".
	Type string `json:"type"`

	// FromUserID and FromParentUserID are the business-scoped user IDs that
	// replace From for users who hide their phone number.
	FromUserID       string `json:"from_user_id,omitempty"`
	FromParentUserID string `json:"from_parent_user_id,omitempty"`

	Text        *TextBody         `json:"text,omitempty"`
	Image       *Media            `json:"image,omitempty"`
	Document    *Media            `json:"document,omitempty"`
	Audio       *Media            `json:"audio,omitempty"`
	Video       *Media            `json:"video,omitempty"`
	Voice       *Media            `json:"voice,omitempty"`
	Sticker     *Media            `json:"sticker,omitempty"`
	Location    *Location         `json:"location,omitempty"`
	Interactive *InteractiveReply `json:"interactive,omitempty"`
	Button      *ButtonReply      `json:"button,omitempty"`
	Reaction    *Reaction         `json:"reaction,omitempty"`
	System      *SystemMessage    `json:"system,omitempty"`
	Context     *MessageContext   `json:"context,omitempty"`
}

// TextBody is the content of a text message.
type TextBody struct {
	Body string `json:"body"`
}

// Media is an image, document, audio, video, voice note or sticker.
type Media struct {
	ID       string `json:"id"`
	MIMEType string `json:"mime_type"`
	SHA256   string `json:"sha256,omitempty"`
	Caption  string `json:"caption,omitempty"`
	Filename string `json:"filename,omitempty"`
	Voice    bool   `json:"voice,omitempty"`
	Animated bool   `json:"animated,omitempty"`
}

// Location is a shared location.
type Location struct {
	Latitude  float64 `json:"latitude"`
	Longitude float64 `json:"longitude"`
	Name      string  `json:"name,omitempty"`
	Address   string  `json:"address,omitempty"`
	URL       string  `json:"url,omitempty"`
}

// InteractiveReply is the user's choice of a reply button or list row.
type InteractiveReply struct {
	// Type is "button_reply" or "list_reply".
	Type        string `json:"type"`
	ButtonReply *struct {
		ID    string `json:"id"`
		Title string `json:"title"`
	} `json:"button_reply,omitempty"`
	ListReply *struct {
		ID          string `json:"id"`
		Title       string `json:"title"`
		Description string `json:"description,omitempty"`
	} `json:"list_reply,omitempty"`
}

// ButtonReply is a press of a template's quick-reply button.
type ButtonReply struct {
	Payload string `json:"payload"`
	Text    string `json:"text"`
}

// Reaction is a reaction to a message; an empty Emoji removes it.
type Reaction struct {
	MessageID string `json:"message_id"`
	Emoji     string `json:"emoji"`
}

// SystemMessage reports that a user changed their number or user ID.
type SystemMessage struct {
	Body         string `json:"body"`
	Type         string `json:"type"`
	UserID       string `json:"user_id,omitempty"`
	ParentUserID string `json:"parent_user_id,omitempty"`
	WaID         string `json:"wa_id,omitempty"`
}

// MessageContext links a message to the message it replies to or was
// forwarded from.
type MessageContext struct {
	From                string `json:"from,omitempty"`
	ID                  string `json:"id,omitempty"`
	Forwarded           bool   `json:"forwarded,omitempty"`
	FrequentlyForwarded bool   `json:"frequently_forwarded,omitempty"`
}

// Contact is the sender's profile from a webhook.
type Contact struct {
	Profile struct {
		Name     string `json:"name"`
		Username string `json:"username,omitempty"`
	} `json:"profile"`
	WaID         string `json:"wa_id,omitempty"`
	UserID       string `json:"user_id,omitempty"`
	ParentUserID string `json:"parent_user_id,omitempty"`
}

// Status is a delivery status of a message the bot sent: "sent",
// "delivered", "read", "played" or "failed".
//
// See https://developers.facebook.com/docs/whatsapp/cloud-api/webhooks/components#statuses-object
type Status struct {
	ID          string        `json:"id"`
	Status      string        `json:"status"`
	Timestamp   string        `json:"timestamp"`
	RecipientID string        `json:"recipient_id,omitempty"`
	Errors      []StatusError `json:"errors,omitempty"`
	// CallbackData is the biz_opaque_callback_data sent with the message.
	CallbackData string `json:"biz_opaque_callback_data,omitempty"`
	Conversation *struct {
		ID                  string `json:"id"`
		ExpirationTimestamp string `json:"expiration_timestamp,omitempty"`
		Origin              struct {
			Type string `json:"type"`
		} `json:"origin"`
	} `json:"conversation,omitempty"`
	Pricing *struct {
		Billable     bool   `json:"billable"`
		Category     string `json:"category"`
		PricingModel string `json:"pricing_model"`
		Type         string `json:"type,omitempty"`
	} `json:"pricing,omitempty"`
}

// StatusError is why a message failed.
type StatusError struct {
	Code      int    `json:"code,omitempty"`
	Title     string `json:"title,omitempty"`
	Message   string `json:"message,omitempty"`
	Href      string `json:"href,omitempty"`
	ErrorData *struct {
		Details string `json:"details,omitempty"`
	} `json:"error_data,omitempty"`
}

// Template is a pre-approved template message, the only kind WhatsApp
// delivers outside the 24-hour window after the user's last message.
//
// See https://developers.facebook.com/docs/whatsapp/cloud-api/guides/send-message-templates
type Template struct {
	Name string
	// Language is the template's language code, such as "en_US".
	Language   string
	Components []TemplateComponent
}

// TemplateComponent fills the parameters of a template's header, body or
// one of its buttons.
type TemplateComponent struct {
	// Type is "header", "body" or "button".
	Type string `json:"type"`
	// SubType is the button's kind, "url" or "quick_reply".
	SubType string `json:"sub_type,omitempty"`
	// Index is the button's position.
	Index      *int                `json:"index,omitempty"`
	Parameters []TemplateParameter `json:"parameters"`
}

// TemplateParameter is one parameter of a template component. Type names
// the field that is set: "text", "payload", "currency", "date_time",
// "image", "document" or "video".
type TemplateParameter struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	Payload  string `json:"payload,omitempty"`
	Currency *struct {
		FallbackValue string `json:"fallback_value"`
		Code          string `json:"code"`
		Amount1000    int64  `json:"amount_1000"`
	} `json:"currency,omitempty"`
	DateTime *struct {
		FallbackValue string `json:"fallback_value"`
	} `json:"date_time,omitempty"`
	Image    *TemplateMedia `json:"image,omitempty"`
	Document *TemplateMedia `json:"document,omitempty"`
	Video    *TemplateMedia `json:"video,omitempty"`
}

// TemplateMedia is a media parameter, by uploaded ID or by link.
type TemplateMedia struct {
	ID       string `json:"id,omitempty"`
	Link     string `json:"link,omitempty"`
	Filename string `json:"filename,omitempty"`
}

// The webhook payload. Only the adapter reads it.
type (
	webhookPayload struct {
		Object string `json:"object"`
		Entry  []struct {
			ID      string `json:"id"`
			Changes []struct {
				Field string       `json:"field"`
				Value webhookValue `json:"value"`
			} `json:"changes"`
		} `json:"entry"`
	}
	webhookValue struct {
		Metadata struct {
			DisplayPhoneNumber string `json:"display_phone_number"`
			PhoneNumberID      string `json:"phone_number_id"`
		} `json:"metadata"`
		Contacts     []Contact        `json:"contacts"`
		Messages     []InboundMessage `json:"messages"`
		Statuses     []Status         `json:"statuses"`
		UserIDUpdate []userIDUpdate   `json:"user_id_update"`
	}
	userIDUpdate struct {
		WaID         string     `json:"wa_id,omitempty"`
		UserID       idRotation `json:"user_id"`
		ParentUserID idRotation `json:"parent_user_id"`
	}
	idRotation struct {
		Previous string `json:"previous,omitempty"`
		Current  string `json:"current,omitempty"`
	}
)
