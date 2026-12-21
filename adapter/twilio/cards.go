package twilio

import (
	"strings"

	"github.com/autonomousminds/chat-go/card"
	"github.com/autonomousminds/chat-go/internal/callback"
	"github.com/autonomousminds/chat-go/internal/utf16"
)

// Limits of Twilio's rich content types.
const (
	maxQuickReplies = 11
	maxButtonTitle  = 25
	maxCardTitle    = 200
	maxCTAButtons   = 2
)

// emptyCardText is the text of a card that has none, such as one with only
// buttons: an SMS cannot be empty.
const emptyCardText = "Message from bot"

// CardText renders a card as plain text, for SMS and senders without RCS:
// its title, subtitle and text, without formatting or buttons.
func CardText(c *card.Card) string {
	var parts []string
	if c.Title != "" {
		parts = append(parts, c.Title)
	}
	if c.Subtitle != "" {
		parts = append(parts, c.Subtitle)
	}
	for _, child := range c.Children {
		if _, ok := child.(card.Divider); ok {
			parts = append(parts, "---")
		} else if t := card.ChildFallbackText(child); t != "" {
			parts = append(parts, t)
		}
	}
	return strings.ReplaceAll(strings.Join(parts, "\n"), "*", "")
}

// Content is a Twilio Content API template body, with the rich type and a
// "twilio/text" fallback for devices without RCS. Its JSON matches the
// TypeScript SDK's, so both find the same template by name.
//
// See https://www.twilio.com/docs/content/content-types-overview
type Content struct {
	FriendlyName string            `json:"friendly_name,omitempty"`
	Language     string            `json:"language"`
	Types        map[string]any    `json:"types"`
	Variables    map[string]string `json:"variables,omitempty"`
}

// The content types. Field order matters: it is part of the template's
// name hash.
type (
	quickReplyContent struct {
		Body    string          `json:"body"`
		Actions []contentAction `json:"actions"`
	}
	cardContent struct {
		Title   string          `json:"title"`
		Body    string          `json:"body"`
		Actions []contentAction `json:"actions"`
		Media   []string        `json:"media,omitempty"`
	}
	callToActionContent struct {
		Body    string          `json:"body"`
		Actions []contentAction `json:"actions"`
	}
	textContent struct {
		Body string `json:"body"`
	}
	contentAction struct {
		ID    string `json:"id,omitempty"`
		Title string `json:"title"`
		Type  string `json:"type"` // "quick_reply" or "URL"
		URL   string `json:"url,omitempty"`
	}
)

// RenderRichCard converts a card to an RCS content template, or returns nil
// when the card has no buttons and is better sent as text.
//
// Buttons become quick replies ("twilio/quick-reply"), or a rich card
// ("twilio/card") when the card has a title or image or mixes in link
// buttons; link buttons alone become a call-to-action ("twilio/call-to-
// action") with at most two links, the rest listed in the body.
func RenderRichCard(c *card.Card) *Content {
	actions, ok := firstActions(c.Children)
	if !ok {
		return nil
	}
	var buttons []card.Button
	var links []card.LinkButton
	for _, a := range actions {
		switch a := a.(type) {
		case card.Button:
			if a.ID != "" {
				buttons = append(buttons, a)
			}
		case card.LinkButton:
			links = append(links, a)
		}
	}
	buttons = buttons[:min(len(buttons), maxQuickReplies)]
	fallback := textContent{Body: smsText(c)}
	content := func(kind string, v any) *Content {
		return &Content{Language: "en", Types: map[string]any{kind: v, "twilio/text": fallback}}
	}

	switch {
	case len(buttons) > 0 && (c.ImageURL != "" || c.Title != "" || len(links) > 0):
		var acts []contentAction
		for _, b := range buttons {
			acts = append(acts, quickReply(b))
		}
		for _, l := range links {
			acts = append(acts, contentAction{Title: utf16.Truncate(l.Label, maxButtonTitle), Type: "URL", URL: l.URL})
		}
		rc := cardContent{
			Title:   utf16.Truncate(firstNonEmpty(c.Title, "Menu"), maxCardTitle),
			Body:    firstNonEmpty(bodyText(c), c.Subtitle, " "),
			Actions: acts[:min(len(acts), maxQuickReplies)],
		}
		if c.ImageURL != "" {
			rc.Media = []string{c.ImageURL}
		}
		return content("twilio/card", rc)
	case len(buttons) > 0:
		acts := make([]contentAction, len(buttons))
		for i, b := range buttons {
			acts[i] = quickReply(b)
		}
		return content("twilio/quick-reply", quickReplyContent{
			Body:    firstNonEmpty(bodyText(c), c.Title, "Choose an option"),
			Actions: acts,
		})
	case len(links) > 0:
		shown := links[:min(len(links), maxCTAButtons)]
		lines := []string{firstNonEmpty(bodyText(c), c.Title, "See link")}
		for _, l := range links[len(shown):] {
			lines = append(lines, l.Label+": "+l.URL)
		}
		acts := make([]contentAction, len(shown))
		for i, l := range shown {
			acts[i] = contentAction{Title: utf16.Truncate(l.Label, maxButtonTitle), Type: "URL", URL: l.URL}
		}
		return content("twilio/call-to-action", callToActionContent{Body: strings.Join(lines, "\n"), Actions: acts})
	}
	return nil
}

func quickReply(b card.Button) contentAction {
	return contentAction{ID: callback.Encode(b.ID, b.Value), Title: utf16.Truncate(b.Label, maxButtonTitle), Type: "quick_reply"}
}

// smsText is a card's text, never empty.
func smsText(c *card.Card) string { return firstNonEmpty(CardText(c), emptyCardText) }

// bodyText is the subtitle and the text of every element but the buttons.
func bodyText(c *card.Card) string {
	var parts []string
	if c.Subtitle != "" {
		parts = append(parts, c.Subtitle)
	}
	for _, child := range c.Children {
		if t := plainText(child); t != "" {
			parts = append(parts, t)
		}
	}
	return strings.Join(parts, "\n")
}

func plainText(child card.Child) string {
	switch c := child.(type) {
	case card.Text:
		return c.Content
	case card.Fields:
		lines := make([]string, len(c))
		for i, f := range c {
			lines[i] = f.Label + ": " + f.Value
		}
		return strings.Join(lines, "\n")
	case card.Section:
		var lines []string
		for _, sc := range c {
			if t := plainText(sc); t != "" {
				lines = append(lines, t)
			}
		}
		return strings.Join(lines, "\n")
	}
	return ""
}

func firstActions(children []card.Child) (card.Actions, bool) {
	for _, child := range children {
		switch c := child.(type) {
		case card.Actions:
			return c, true
		case card.Section:
			if a, ok := firstActions(c); ok {
				return a, true
			}
		}
	}
	return nil, false
}
