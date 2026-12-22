package twilio

import (
	"cmp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/autonomousminds/chat-go/card"
	"github.com/autonomousminds/chat-go/internal/callback"
	"github.com/autonomousminds/chat-go/internal/utf16"
)

// Limits of Twilio's rich content types.
//
// See https://www.twilio.com/docs/content/twiliocard and
// https://www.twilio.com/docs/content/twilio-quick-reply
const (
	maxQuickReplies  = 10
	maxCardButtons   = 11
	maxCTAButtons    = 2
	maxReplyTitle    = 20
	maxLinkTitle     = 25
	maxCardTitle     = 200
	maxCardBody      = 1600
	maxQuickBody     = 1024 // of quick replies and calls to action
	maxFallbackChars = MaxTextLength
)

// emptyCardText is the text of a card that has none, such as one with only
// buttons: an SMS cannot be empty.
const emptyCardText = "Message from bot"

// CardText renders a card as plain text, for SMS and senders without RCS:
// its title, subtitle and text, without formatting, and the URLs of its
// images and link buttons. Other buttons cannot be pressed in a text and are left out.
func CardText(c *card.Card) string {
	var parts []string
	if c.Title != "" {
		parts = append(parts, c.Title)
	}
	if c.Subtitle != "" {
		parts = append(parts, c.Subtitle)
	}
	if c.ImageURL != "" {
		parts = append(parts, c.ImageURL)
	}
	for _, child := range c.Children {
		if _, ok := child.(card.Divider); ok {
			parts = append(parts, "---")
		} else if t := childText(child); t != "" {
			parts = append(parts, t)
		}
	}
	text := stripStars(strings.Join(parts, "\n"))
	for _, l := range links(actions(c.Children)) {
		if text != "" {
			text += "\n"
		}
		text += linkLine(l)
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

// fits reports whether every text of c is within Twilio's limits, which
// refuses the template otherwise.
func (c *Content) fits() bool {
	for _, v := range c.Types {
		body, limit := "", 0
		switch v := v.(type) {
		case quickReplyContent:
			body, limit = v.Body, maxQuickBody
		case callToActionContent:
			body, limit = v.Body, maxQuickBody
		case cardContent:
			body, limit = v.Body, maxCardBody
		case textContent:
			body, limit = v.Body, maxFallbackChars
		}
		if utf16.Len(body) > limit {
			return false
		}
	}
	return true
}

// richCard renders a card as RenderRichCard does. When its text is too long
// for a template, the text and the links without a button are returned as
// intro, to send first, and the template holds the rest. A card whose title or
// buttons alone are too long has no template either.
func richCard(c *card.Card) (content *Content, intro string) {
	content = RenderRichCard(c)
	if content == nil || content.fits() {
		return content, ""
	}
	buttons, links := splitActions(c)
	shown := min(len(links), maxLinks(len(buttons)))
	var row card.Actions
	for _, b := range buttons {
		row = append(row, b)
	}
	for _, l := range links[:shown] {
		row = append(row, l)
	}
	rest := *c
	rest.Subtitle, rest.Children = "", []card.Child{row}
	if content = RenderRichCard(&rest); !content.fits() {
		return nil, ""
	}
	return content, joinNonEmpty(bodyText(c), linkLines(links[shown:]))
}

// RenderRichCard converts a card to an RCS content template, or returns nil
// when the card has no buttons and is better sent as text.
//
// Buttons become quick replies ("twilio/quick-reply"), or a rich card
// ("twilio/card") when the card has a title or image, mixes in link buttons
// or has more than ten buttons; link buttons alone become a call-to-action
// ("twilio/call-to-action") with at most two links. Links there is no room for
// are listed in the body.
func RenderRichCard(c *card.Card) *Content {
	buttons, links := splitActions(c)
	fallback := textContent{Body: smsText(c)}
	content := func(kind string, v any) *Content {
		return &Content{Language: "en", Types: map[string]any{kind: v, "twilio/text": fallback}}
	}

	switch {
	case len(buttons) > 0 && (c.ImageURL != "" || c.Title != "" || len(links) > 0 || len(buttons) > maxQuickReplies):
		buttons = buttons[:min(len(buttons), maxCardButtons)]
		shown := links[:min(len(links), maxLinks(len(buttons)))]
		var acts []contentAction
		for _, b := range buttons {
			acts = append(acts, quickReply(b))
		}
		for _, l := range shown {
			acts = append(acts, urlAction(l))
		}
		body := joinNonEmpty(bodyText(c), linkLines(links[len(shown):]))
		if utf16.Len(c.Title) > maxCardTitle {
			body = joinNonEmpty(c.Title, body) // the title is cut
		}
		rc := cardContent{
			Title:   utf16.Truncate(cmp.Or(c.Title, "Menu"), maxCardTitle),
			Body:    cmp.Or(body, " "),
			Actions: acts,
		}
		if c.ImageURL != "" {
			rc.Media = []string{c.ImageURL}
		}
		return content("twilio/card", rc)
	case len(buttons) > 0:
		buttons = buttons[:min(len(buttons), maxQuickReplies)]
		acts := make([]contentAction, len(buttons))
		for i, b := range buttons {
			acts[i] = quickReply(b)
		}
		return content("twilio/quick-reply", quickReplyContent{
			Body:    cmp.Or(bodyText(c), "Choose an option"),
			Actions: acts,
		})
	case len(links) > 0:
		shown := links[:min(len(links), maxLinks(0))]
		text := cmp.Or(joinNonEmpty(c.Title, c.ImageURL, bodyText(c)), "See link")
		acts := make([]contentAction, len(shown))
		for i, l := range shown {
			acts[i] = urlAction(l)
		}
		return content("twilio/call-to-action", callToActionContent{Body: joinNonEmpty(text, linkLines(links[len(shown):])), Actions: acts})
	}
	return nil
}

// splitActions returns the buttons that can be pressed and the link buttons
// of a card. A disabled button would be pressable, so it is left out.
func splitActions(c *card.Card) (buttons []card.Button, links []card.LinkButton) {
	for _, a := range actions(c.Children) {
		switch a := a.(type) {
		case card.Button:
			if a.ID != "" && !a.Disabled {
				buttons = append(buttons, a)
			}
		case card.LinkButton:
			links = append(links, a)
		}
	}
	return buttons, links
}

// maxLinks returns how many link buttons a template with n buttons can show.
func maxLinks(n int) int {
	if n == 0 {
		return maxCTAButtons
	}
	return max(0, maxCardButtons-n)
}

func quickReply(b card.Button) contentAction {
	return contentAction{ID: callback.Encode(b.ID, b.Value), Title: utf16.Truncate(b.Label, maxReplyTitle), Type: "quick_reply"}
}

func urlAction(l card.LinkButton) contentAction {
	return contentAction{Title: utf16.Truncate(l.Label, maxLinkTitle), Type: "URL", URL: l.URL}
}

// smsText is a card's text, never empty.
func smsText(c *card.Card) string { return cmp.Or(CardText(c), emptyCardText) }

// bodyText is the subtitle and the text of every element but the buttons,
// without the markers of bold and italic text, which RCS would show.
func bodyText(c *card.Card) string {
	var parts []string
	if c.Subtitle != "" {
		parts = append(parts, c.Subtitle)
	}
	for _, child := range c.Children {
		if t := childText(child); t != "" {
			parts = append(parts, t)
		}
	}
	return stripStars(strings.Join(parts, "\n"))
}

// childText is the text of an element, with images as their URLs.
func childText(child card.Child) string {
	switch c := child.(type) {
	case card.Image:
		if c.Alt != "" {
			return c.Alt + ": " + c.URL
		}
		return c.URL
	case card.Section:
		parts := make([]string, len(c))
		for i, sc := range c {
			parts[i] = childText(sc)
		}
		return joinNonEmpty(parts...)
	}
	return card.ChildFallbackText(child)
}

// linkLines lists links, one to a line.
func linkLines(links []card.LinkButton) string {
	lines := make([]string, len(links))
	for i, l := range links {
		lines[i] = linkLine(l)
	}
	return strings.Join(lines, "\n")
}

func linkLine(l card.LinkButton) string { return l.Label + ": " + l.URL }

// joinNonEmpty puts each part that is not empty on a line of its own.
func joinNonEmpty(parts ...string) string {
	return strings.Join(slices.DeleteFunc(parts, func(s string) bool { return s == "" }), "\n")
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
// stand for themselves, as in "2*3*4", "5 * 3", a list or a web address, are kept.
func stripStars(s string) string {
	var b strings.Builder
	open, openLen := -1, 0 // the last unmatched opening run, as an offset in b
	for i := 0; i < len(s); {
		if n := addressLen(s[i:]); n > 0 {
			b.WriteString(s[i : i+n])
			i += n
			continue
		}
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

// addressLen returns the length of the web address that s starts with, or 0
// when it starts with none. Stars and punctuation that end it are not part of
// it.
func addressLen(s string) int {
	if !strings.HasPrefix(s, "https://") && !strings.HasPrefix(s, "http://") {
		return 0
	}
	if end := strings.IndexFunc(s, unicode.IsSpace); end >= 0 {
		s = s[:end]
	}
	return len(strings.TrimRight(s, "*.,;:!?)"))
}

// isBlank reports whether r is white space or, as RuneError, a missing
// neighbour at an end of the text.
func isBlank(r rune) bool { return r == utf8.RuneError || unicode.IsSpace(r) }

func isWord(r rune) bool { return unicode.IsLetter(r) || unicode.IsNumber(r) }
