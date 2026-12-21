package instagram

import (
	"strings"

	"github.com/autonomousminds/chat-go/card"
	"github.com/autonomousminds/chat-go/internal/callback"
	"github.com/autonomousminds/chat-go/internal/linktext"
	"github.com/autonomousminds/chat-go/internal/utf16"
	"github.com/autonomousminds/chat-go/markdown"
)

// Instagram's limits on quick replies and templates.
const (
	maxQuickReplies       = 13
	maxQuickReplyTitle    = 20
	maxTemplateButtons    = 3
	maxButtonTitle        = 20
	maxElementTitle       = 80
	maxElementSubtitle    = 80
	maxButtonTemplateText = 640
)

// CardMessage is a card as Instagram can show it: exactly one of
// QuickReplies (with Text), Template, or Text alone.
type CardMessage struct {
	Text         string
	QuickReplies []QuickReply
	Template     *Template
}

// QuickReply is a quick reply button, shown under a text message until the
// person answers.
type QuickReply struct {
	ContentType string `json:"content_type"`
	Title       string `json:"title"`
	Payload     string `json:"payload"`
}

// Template is the payload of a template message: a generic template (an
// element with a title, subtitle, image and buttons) or a button template
// (text with buttons).
//
// See https://developers.facebook.com/docs/instagram-platform/instagram-api-with-instagram-login/messaging-api/generic-template
type Template struct {
	TemplateType string            `json:"template_type"`
	Text         string            `json:"text,omitempty"`
	Elements     []TemplateElement `json:"elements,omitempty"`
	Buttons      []TemplateButton  `json:"buttons,omitempty"`
}

// TemplateElement is one element of a generic template.
type TemplateElement struct {
	Title    string           `json:"title"`
	Subtitle string           `json:"subtitle,omitempty"`
	ImageURL string           `json:"image_url,omitempty"`
	Buttons  []TemplateButton `json:"buttons,omitempty"`
}

// TemplateButton is a postback or URL button of a template.
type TemplateButton struct {
	// Type is "postback" or "web_url".
	Type    string `json:"type"`
	Title   string `json:"title"`
	Payload string `json:"payload,omitempty"`
	URL     string `json:"url,omitempty"`
}

// CardToMessage renders c for Instagram. When every element of the card's
// first actions row is a button, and there are at most 13, they become
// quick replies under the card's text. Otherwise its first three buttons
// and link buttons go on a template: a generic template when the card has
// a title or image, a button template when it has only text. A card with
// no buttons, or with neither title, image nor text, becomes text.
func CardToMessage(c *card.Card) CardMessage {
	text := CardToText(c)
	actions := findActions(c.Children)
	if actions == nil {
		return CardMessage{Text: text}
	}
	if replies := quickReplies(actions); len(replies) > 0 && len(replies) == len(actions) && len(replies) <= maxQuickReplies {
		if text == "" {
			text = "Choose an option"
		}
		return CardMessage{Text: text, QuickReplies: replies}
	}
	buttons := templateButtons(actions)
	switch {
	case len(buttons) == 0:
	case c.Title != "" || c.ImageURL != "":
		title := plain(c.Title)
		if title == "" {
			title = text
		}
		if title == "" {
			title = "Message"
		}
		return CardMessage{Template: &Template{TemplateType: "generic", Elements: []TemplateElement{{
			Title:    linktext.TruncateUTF16(title, maxElementTitle),
			Subtitle: linktext.TruncateUTF16(plain(c.Subtitle), maxElementSubtitle),
			ImageURL: c.ImageURL,
			Buttons:  buttons,
		}}}}
	case text != "":
		return CardMessage{Template: &Template{
			TemplateType: "button",
			Text:         linktext.TruncateUTF16(text, maxButtonTemplateText),
			Buttons:      buttons,
		}}
	}
	return CardMessage{Text: text}
}

// CardToText renders c as plain text: its title, subtitle and elements, one
// to a line, with links written as "label (url)". Buttons are left out.
func CardToText(c *card.Card) string {
	parts := []string{plain(c.Title), plain(c.Subtitle)}
	for _, child := range c.Children {
		parts = append(parts, childText(child))
	}
	return joinNonEmpty(parts)
}

func childText(child card.Child) string {
	switch c := child.(type) {
	case card.Link:
		return markdown.LinkText(plain(c.Label), c.URL)
	case card.Section:
		parts := make([]string, len(c))
		for i, sc := range c {
			parts[i] = childText(sc)
		}
		return joinNonEmpty(parts)
	}
	return plain(card.ChildFallbackText(child))
}

// quickReplies returns the buttons of actions as quick replies, at most
// maxQuickReplies.
func quickReplies(actions card.Actions) []QuickReply {
	var replies []QuickReply
	for _, a := range actions {
		if b, ok := a.(card.Button); ok && b.ID != "" {
			replies = append(replies, QuickReply{
				ContentType: "text",
				Title:       utf16.Truncate(b.Label, maxQuickReplyTitle),
				Payload:     callback.Encode(b.ID, b.Value),
			})
		}
	}
	return replies[:min(len(replies), maxQuickReplies)]
}

// templateButtons returns the first three buttons and link buttons of
// actions as template buttons.
func templateButtons(actions card.Actions) []TemplateButton {
	var buttons []TemplateButton
	for _, a := range actions {
		switch b := a.(type) {
		case card.Button:
			if b.ID == "" {
				continue
			}
			buttons = append(buttons, TemplateButton{Type: "postback", Title: utf16.Truncate(b.Label, maxButtonTitle), Payload: callback.Encode(b.ID, b.Value)})
		case card.LinkButton:
			buttons = append(buttons, TemplateButton{Type: "web_url", Title: utf16.Truncate(b.Label, maxButtonTitle), URL: b.URL})
		}
		if len(buttons) == maxTemplateButtons {
			break
		}
	}
	return buttons
}

// findActions returns the first actions row, looking into sections.
func findActions(children []card.Child) card.Actions {
	for _, child := range children {
		switch c := child.(type) {
		case card.Actions:
			return c
		case card.Section:
			if a := findActions(c); a != nil {
				return a
			}
		}
	}
	return nil
}

// plain renders Markdown as plain text with links written out.
func plain(md string) string {
	if md == "" {
		return ""
	}
	return strings.TrimSpace(markdown.PlainTextWithLinks(markdown.Parse(md)))
}

func joinNonEmpty(parts []string) string {
	kept := parts[:0:0]
	for _, p := range parts {
		if p != "" {
			kept = append(kept, p)
		}
	}
	return strings.Join(kept, "\n")
}
