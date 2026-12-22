package twilio

import (
	"cmp"
	"strings"
	"unicode"
	"unicode/utf8"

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
// its title, subtitle and text, without formatting, and the URLs of its link
// buttons. Other buttons cannot be pressed in a text and are left out.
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
	text := stripStars(strings.Join(parts, "\n"))
	for _, l := range links(actions(c.Children)) {
		if text != "" {
			text += "\n"
		}
		text += l.Label + ": " + l.URL
	}
	return text
}

// Content is a Twilio Content API template body, with the rich type and a
// "twilio/text" fallback for devices without RCS. Its JSON has the form of
// the TypeScript SDK's, so both find the same template by name when they
// render a card alike.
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
	all := actions(c.Children)
	links := links(all)
	var buttons []card.Button
	for _, a := range all {
		if b, ok := a.(card.Button); ok && b.ID != "" {
			buttons = append(buttons, b)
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
		body := bodyText(c)
		if utf16.Len(c.Title) > maxCardTitle {
			body = strings.TrimSuffix(c.Title+"\n"+body, "\n") // the title is cut
		}
		rc := cardContent{
			Title:   utf16.Truncate(cmp.Or(c.Title, "Menu"), maxCardTitle),
			Body:    cmp.Or(body, " "),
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
			Body:    cmp.Or(bodyText(c), c.Title, "Choose an option"),
			Actions: acts,
		})
	case len(links) > 0:
		shown := links[:min(len(links), maxCTAButtons)]
		lines := []string{cmp.Or(bodyText(c), c.Title, "See link")}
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
func smsText(c *card.Card) string { return cmp.Or(CardText(c), emptyCardText) }

// bodyText is the subtitle and the text of every element but the buttons.
func bodyText(c *card.Card) string {
	var parts []string
	if c.Subtitle != "" {
		parts = append(parts, c.Subtitle)
	}
	for _, child := range c.Children {
		if t := card.ChildFallbackText(child); t != "" {
			parts = append(parts, t)
		}
	}
	return strings.Join(parts, "\n")
}

// actions returns the actions of all rows, in order.
func actions(children []card.Child) []card.Action {
	var all []card.Action
	for _, child := range children {
		switch c := child.(type) {
		case card.Actions:
			all = append(all, c...)
		case card.Section:
			all = append(all, actions(c)...)
		}
	}
	return all
}

func links(actions []card.Action) []card.LinkButton {
	var out []card.LinkButton
	for _, a := range actions {
		if l, ok := a.(card.LinkButton); ok {
			out = append(out, l)
		}
	}
	return out
}

// stripStars removes the "*" markers around bold and italic text. Stars that
// stand for themselves, as in "2*3*4", "5 * 3" or a list, are kept.
func stripStars(s string) string {
	var b strings.Builder
	open, openLen := -1, 0 // the last unmatched opening run, as an offset in b
	for i := 0; i < len(s); {
		if s[i] != '*' {
			if s[i] == '\n' {
				open = -1
			}
			b.WriteByte(s[i])
			i++
			continue
		}
		end := i
		for end < len(s) && s[end] == '*' {
			end++
		}
		before, _ := utf8.DecodeLastRuneInString(s[:i])
		after, _ := utf8.DecodeRuneInString(s[end:])
		switch {
		case open >= 0 && openLen == end-i && !isBlank(before) && !isWord(after):
			text := b.String()
			b.Reset()
			b.WriteString(text[:open] + text[open+openLen:])
			open = -1
		case !isWord(before) && !isBlank(after):
			open, openLen = b.Len(), end-i
			b.WriteString(s[i:end])
		default:
			b.WriteString(s[i:end])
		}
		i = end
	}
	return b.String()
}

// isBlank reports whether r is white space or, as RuneError, a missing
// neighbour at an end of the text.
func isBlank(r rune) bool { return r == utf8.RuneError || unicode.IsSpace(r) }

func isWord(r rune) bool { return unicode.IsLetter(r) || unicode.IsNumber(r) }
