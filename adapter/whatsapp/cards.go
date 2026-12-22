package whatsapp

import (
	"cmp"
	"slices"
	"strconv"
	"strings"

	"github.com/autonomousminds/chat-go/card"
	"github.com/autonomousminds/chat-go/internal/callback"
	"github.com/autonomousminds/chat-go/internal/cardmap"
	"github.com/autonomousminds/chat-go/internal/meta"
	"github.com/autonomousminds/chat-go/internal/utf16"
	"github.com/autonomousminds/chat-go/internal/wamarkup"
	"github.com/autonomousminds/chat-go/markdown"
)

// WhatsApp's limits on interactive messages.
const (
	maxReplyButtons    = 3
	maxButtonTitle     = 20
	maxInteractiveBody = 1024
	maxHeaderText      = 60
)

// Interactive is the interactive part of a WhatsApp message: reply
// buttons, a list or a call-to-action URL button.
//
// See https://developers.facebook.com/docs/whatsapp/cloud-api/messages/interactive-messages
type Interactive struct {
	// Type is "button", "list" or "cta_url".
	Type   string             `json:"type"`
	Header *InteractiveHeader `json:"header,omitempty"`
	Body   InteractiveText    `json:"body"`
	Footer *InteractiveText   `json:"footer,omitempty"`
	Action InteractiveAction  `json:"action"`
}

// InteractiveHeader is the text header of an interactive message.
type InteractiveHeader struct {
	Type string `json:"type"` // "text"
	Text string `json:"text"`
}

// InteractiveText is the body or footer of an interactive message.
type InteractiveText struct {
	Text string `json:"text"`
}

// InteractiveAction holds the buttons of an interactive message: Buttons
// for "button", Button and Sections for "list", Name and Parameters for
// "cta_url".
type InteractiveAction struct {
	Buttons    []ReplyButton `json:"buttons,omitempty"`
	Button     string        `json:"button,omitempty"`
	Sections   []ListSection `json:"sections,omitempty"`
	Name       string        `json:"name,omitempty"`
	Parameters *CTAURL       `json:"parameters,omitempty"`
}

// ReplyButton is a reply button. Its ID comes back when it is pressed.
type ReplyButton struct {
	Type  string `json:"type"` // "reply"
	Reply struct {
		ID    string `json:"id"`
		Title string `json:"title"`
	} `json:"reply"`
}

// ListSection is a titled group of list rows.
type ListSection struct {
	Title string    `json:"title"`
	Rows  []ListRow `json:"rows"`
}

// ListRow is a row of a list message. Its ID comes back when it is chosen.
type ListRow struct {
	ID          string `json:"id"`
	Title       string `json:"title"`
	Description string `json:"description,omitempty"`
}

// CTAURL is the button of a call-to-action URL message.
type CTAURL struct {
	DisplayText string `json:"display_text"`
	URL         string `json:"url"`
}

// CardOptions changes how RenderCard converts a card.
type CardOptions struct {
	// NoCTAURL keeps a card with one link button as text instead of a
	// call-to-action URL message, as when the card captions a file.
	NoCTAURL bool
	// Emoji converts emoji placeholders in the card's text before it is
	// fitted to WhatsApp's limits. Nil leaves them as they are.
	Emoji func(string) string
}

// RenderCard converts a card to a WhatsApp interactive message, or to text
// when no interactive message can show it; exactly one of the results is
// set.
//
// A card with buttons becomes a reply-button message with its first three
// buttons, titles cut to 20 characters; its link buttons are listed in the
// body. A card whose only button is one link button, and whose content the
// body can carry, becomes a call-to-action URL message. Anything else
// becomes WhatsApp-formatted text.
//
// The body is cut to WhatsApp's limit of 1024 characters; PostMessage sends
// a longer one as a text message of its own instead.
func RenderCard(c *card.Card, opts CardOptions) (*Interactive, string) {
	in, text := renderCard(c, opts)
	if in != nil {
		in.Body.Text = utf16.Truncate(in.Body.Text, maxInteractiveBody)
	}
	return in, text
}

// emptyBodies are the bodies of interactive messages, by type, whose card
// has no text: WhatsApp requires one.
var emptyBodies = map[string]string{
	"button":  "Please choose an option",
	"cta_url": "Open link",
}

// renderCard is RenderCard without a limit on the body.
func renderCard(c *card.Card, opts CardOptions) (*Interactive, string) {
	if opts.Emoji != nil {
		c = cardmap.Text(c, opts.Emoji)
	}
	if buttons := replyButtons(c); len(buttons) > 0 {
		body := joinNonEmpty("\n", append([]string{bodyText(c)}, linkButtonLines(c)...)...)
		in := envelope(c, "button", body)
		for _, b := range buttons {
			var rb ReplyButton
			rb.Type = "reply"
			rb.Reply.ID = callback.Encode(b.ID, b.Value)
			rb.Reply.Title = buttonTitle(b.Label, in.Action.Buttons)
			in.Action.Buttons = append(in.Action.Buttons, rb)
		}
		return in, ""
	}
	if !opts.NoCTAURL {
		if link, ok := promotableLink(c); ok {
			in := envelope(c, "cta_url", bodyText(c))
			in.Action.Name = "cta_url"
			in.Action.Parameters = &CTAURL{DisplayText: utf16.Truncate(link.Label, maxButtonTitle), URL: link.URL}
			return in, ""
		}
	}
	return nil, CardText(c)
}

// CardText renders a card as WhatsApp-formatted text: a bold title, then
// its elements separated by blank lines, with buttons as "[label]" and link
// buttons as "label: url".
func CardText(c *card.Card) string {
	var lines []string
	if c.Title != "" {
		lines = append(lines, bold(c.Title))
	}
	if c.Subtitle != "" {
		lines = append(lines, escape(c.Subtitle))
	}
	if (c.Title != "" || c.Subtitle != "") && len(c.Children) > 0 {
		lines = append(lines, "")
	}
	if c.ImageURL != "" {
		lines = append(lines, c.ImageURL, "")
	}
	for i, child := range c.Children {
		childLines := childText(child)
		if len(childLines) == 0 {
			continue
		}
		lines = append(lines, childLines...)
		if i < len(c.Children)-1 {
			lines = append(lines, "")
		}
	}
	return strings.Join(lines, "\n")
}

func childText(child card.Child) []string {
	switch c := child.(type) {
	case card.Text:
		if text := styledText(c); text != "" {
			return []string{text}
		}
		return nil
	case card.Fields:
		lines := make([]string, len(c))
		for i, f := range c {
			lines[i] = bold(f.Label+":") + " " + escape(f.Value)
		}
		return lines
	case card.Actions:
		labels := make([]string, 0, len(c))
		for _, a := range c {
			switch a := a.(type) {
			case card.LinkButton:
				labels = append(labels, escape(a.Label)+": "+a.URL)
			case card.Button:
				labels = append(labels, "["+escape(a.Label)+"]")
			}
		}
		if len(labels) == 0 {
			return nil // a select has no text form
		}
		return []string{strings.Join(labels, " | ")}
	case card.Section:
		var lines []string
		for _, sc := range c {
			lines = append(lines, childText(sc)...)
		}
		return lines
	case card.Image:
		if c.Alt != "" {
			return []string{escape(c.Alt) + ": " + c.URL}
		}
		return []string{c.URL}
	case card.Divider:
		return []string{"---"}
	case card.Link:
		return []string{escape(c.Label) + ": " + c.URL}
	case card.Table, card.Chart:
		return []string{monospace(c)}
	case card.TextInput:
		return []string{escape(c.Label)}
	}
	return nil
}

// styledText renders the Markdown of a text element, its paragraphs in bold or
// italics when it has a style.
func styledText(t card.Text) string {
	root := markdown.Parse(t.Content)
	for i, n := range root.Children {
		p, ok := n.(*markdown.Paragraph)
		switch {
		case ok && t.Style == card.Bold:
			root.Children[i] = markdown.P(markdown.B(p.Children...))
		case ok && t.Style == card.Muted:
			root.Children[i] = markdown.P(markdown.I(p.Children...))
		}
	}
	return RenderMarkdown(root)
}

// monospace renders a table or chart as a block of code, whose columns line
// up.
func monospace(c card.Child) string { return "```\n" + card.ChildFallbackText(c) + "\n```" }

// plainText renders the text of an element for an interactive body, without
// the formatting of its style, or "" for buttons and dividers.
func plainText(child card.Child) string {
	switch c := child.(type) {
	case card.Text:
		return RenderMarkdown(markdown.Parse(c.Content))
	case card.Fields:
		lines := make([]string, len(c))
		for i, f := range c {
			lines[i] = escape(f.Label) + ": " + escape(f.Value)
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
	case card.Table, card.Chart:
		return monospace(c)
	case card.Image:
		return strings.Join(childText(c), "")
	case card.Link:
		return escape(c.Label) + " (" + c.URL + ")"
	case card.TextInput:
		return escape(c.Label)
	}
	return "" // buttons and dividers
}

// bodyText is the body of an interactive message: the image's URL, the
// subtitle and the text of every element but the buttons.
func bodyText(c *card.Card) string {
	var parts []string
	if c.ImageURL != "" {
		parts = append(parts, c.ImageURL)
	}
	if c.Subtitle != "" {
		parts = append(parts, escape(c.Subtitle))
	}
	for _, child := range c.Children {
		if t := plainText(child); t != "" {
			parts = append(parts, t)
		}
	}
	return strings.Join(parts, "\n")
}

// envelope starts an interactive message. A title over the header's limit is
// cut there and whole in the body.
func envelope(c *card.Card, kind, body string) *Interactive {
	if utf16.Len(c.Title) > maxHeaderText {
		body = joinNonEmpty("\n", escape(c.Title), body)
	}
	in := &Interactive{Type: kind, Body: InteractiveText{Text: cmp.Or(body, emptyBodies[kind])}}
	if c.Title != "" {
		in.Header = &InteractiveHeader{Type: "text", Text: utf16.Truncate(c.Title, maxHeaderText)}
	}
	return in
}

// replyButtons returns the card's first three buttons that can be pressed.
// Link buttons cannot be reply buttons.
func replyButtons(c *card.Card) []card.Button {
	var buttons []card.Button
	for _, actions := range allActions(c.Children) {
		for _, a := range actions {
			if b, ok := a.(card.Button); ok && b.ID != "" && !b.Disabled {
				buttons = append(buttons, b)
			}
		}
	}
	return buttons[:min(len(buttons), maxReplyButtons)]
}

// buttonTitle cuts label to the limit of a button title. WhatsApp refuses a
// message whose buttons share a title, so one that others already has gets a
// number.
func buttonTitle(label string, others []ReplyButton) string {
	title := utf16.Truncate(label, maxButtonTitle)
	for n := 2; slices.ContainsFunc(others, func(b ReplyButton) bool { return b.Reply.Title == title }); n++ {
		suffix := " " + strconv.Itoa(n)
		title = utf16.Truncate(label, maxButtonTitle-len(suffix)) + suffix
	}
	return title
}

// promotableLink returns the card's link button when it can become a
// call-to-action URL message: it is the card's only button, its URL is a
// web link, it has a label, the card has no image, and the body can carry
// every other element.
func promotableLink(c *card.Card) (card.LinkButton, bool) {
	if c.ImageURL != "" {
		return card.LinkButton{}, false
	}
	var all []card.Action
	for _, actions := range allActions(c.Children) {
		all = append(all, actions...)
	}
	if len(all) != 1 {
		return card.LinkButton{}, false
	}
	link, ok := all[0].(card.LinkButton)
	if !ok || strings.TrimSpace(link.Label) == "" || !meta.IsWebURL(link.URL) || !fitsBody(c.Children) {
		return card.LinkButton{}, false
	}
	return link, true
}

// fitsBody reports whether an interactive body can carry every element
// well; images, tables, charts and links read better as text.
func fitsBody(children []card.Child) bool {
	for _, child := range children {
		switch c := child.(type) {
		case card.Actions, card.Divider, card.Fields, card.Text:
		case card.Section:
			if !fitsBody(c) {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// linkButtonLines renders a "label: url" line for every link button of the
// card, so their URLs stay reachable where buttons are not shown.
func linkButtonLines(c *card.Card) []string {
	var lines []string
	for _, actions := range allActions(c.Children) {
		for _, a := range actions {
			if l, ok := a.(card.LinkButton); ok {
				lines = append(lines, escape(l.Label)+": "+l.URL)
			}
		}
	}
	return lines
}

func allActions(children []card.Child) []card.Actions {
	var found []card.Actions
	for _, child := range children {
		switch c := child.(type) {
		case card.Actions:
			found = append(found, c)
		case card.Section:
			found = append(found, allActions(c)...)
		}
	}
	return found
}

// bold writes s as bold text.
func bold(s string) string { return wamarkup.Wrap(wamarkup.Escape(s, "*", "*"), "*") }

// escape writes s as unformatted text.
func escape(s string) string { return wamarkup.Escape(s, "\n", "\n") }

func joinNonEmpty(sep string, parts ...string) string {
	kept := parts[:0:0]
	for _, p := range parts {
		if p != "" {
			kept = append(kept, p)
		}
	}
	return strings.Join(kept, sep)
}
