package messenger

import (
	"cmp"
	"slices"
	"strings"

	"github.com/autonomousminds/chat-go/card"
	"github.com/autonomousminds/chat-go/internal/callback"
	"github.com/autonomousminds/chat-go/internal/meta"
	"github.com/autonomousminds/chat-go/internal/utf16"
)

// Messenger's template limits.
const (
	maxTemplateButtons    = 3
	maxButtonTitle        = 20
	maxElementTitle       = 80
	maxElementSubtitle    = 80
	maxButtonTemplateText = 640
)

// Template is the payload of a Messenger template message: a generic
// template (an element with a title, subtitle, image and buttons) or a
// button template (text with buttons).
//
// See https://developers.facebook.com/docs/messenger-platform/send-messages/templates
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

// CardToTemplate renders c as a Messenger template, or reports false when
// a template cannot show it: a card with a table, chart, select or text
// input, or without a button. A card with buttons and a title or image
// becomes a generic template; any other with buttons becomes a button
// template. Only the first three buttons are kept, and titles and texts are
// cut to Messenger's limits; PostMessage sends the card's text first when that
// would lose some. A link button that is not to a web page is not a button but
// text, since Messenger refuses it.
func CardToTemplate(c *card.Card) (*Template, bool) {
	if unsupported(c.Children) {
		return nil, false
	}
	buttons := templateButtons(allActions(c.Children))
	if len(buttons) == 0 {
		return nil, false
	}
	body := bodyText(c.Children)
	if c.Title != "" || c.ImageURL != "" {
		title := c.Title
		if title == "" {
			title = body
		}
		if title == "" {
			title = "Menu"
		}
		subtitle := c.Subtitle
		if subtitle == "" && c.Title != "" {
			subtitle = body
		}
		return &Template{TemplateType: "generic", Elements: []TemplateElement{{
			Title:    utf16.Truncate(title, maxElementTitle),
			Subtitle: utf16.Truncate(subtitle, maxElementSubtitle),
			ImageURL: c.ImageURL,
			Buttons:  buttons,
		}}}, true
	}
	text := cmp.Or(joinNonEmpty(c.Subtitle, body), emptyCardText)
	return &Template{TemplateType: "button", Text: utf16.Truncate(text, maxButtonTemplateText), Buttons: buttons}, true
}

// emptyCardText is the text of a card with buttons and no text: a button
// template requires one.
const emptyCardText = "Choose an option"

// CardToText renders c as plain text, for a card no template can show:
// title, subtitle, image URL, then each element, separated by blank lines.
// Buttons become their labels in brackets.
func CardToText(c *card.Card) string {
	var lines []string
	if c.Title != "" {
		lines = append(lines, c.Title)
	}
	if c.Subtitle != "" {
		lines = append(lines, c.Subtitle)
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

// childText renders one element as lines of text.
func childText(child card.Child) []string {
	switch c := child.(type) {
	case card.Text:
		return []string{c.Content}
	case card.Fields:
		lines := make([]string, len(c))
		for i, f := range c {
			lines[i] = f.Label + ": " + f.Value
		}
		return lines
	case card.Actions:
		labels := make([]string, 0, len(c))
		for _, a := range c {
			switch b := a.(type) {
			case card.LinkButton:
				labels = append(labels, b.Label+": "+b.URL)
			case card.Button:
				labels = append(labels, "["+b.Label+"]")
			case card.Select:
				labels = append(labels, "["+b.Label+"]")
			case card.RadioSelect:
				labels = append(labels, "["+b.Label+"]")
			case card.Checkboxes:
				labels = append(labels, "["+b.Label+"]")
			case card.MultiSelect:
				labels = append(labels, "["+b.Label+"]")
			}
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
			return []string{c.Alt + ": " + c.URL}
		}
		return []string{c.URL}
	case card.Divider:
		return []string{"---"}
	case card.Link:
		return []string{c.Label + ": " + c.URL}
	case card.Table:
		var lines []string
		if len(c.Headers) > 0 {
			lines = append(lines, strings.Join(c.Headers, " | "))
			sep := make([]string, len(c.Headers))
			for i := range sep {
				sep[i] = "---"
			}
			lines = append(lines, strings.Join(sep, " | "))
		}
		for _, row := range c.Rows {
			lines = append(lines, strings.Join(row, " | "))
		}
		return lines
	case card.Chart:
		return strings.Split(card.ChartFallbackText(c), "\n")
	case card.TextInput:
		return []string{c.Label}
	}
	return nil
}

// unsupported reports whether children hold an element no template shows.
func unsupported(children []card.Child) bool {
	for _, child := range children {
		switch c := child.(type) {
		case card.Table, card.Chart, card.TextInput:
			return true
		case card.Section:
			if unsupported(c) {
				return true
			}
		case card.Actions:
			for _, a := range c {
				switch a.(type) {
				case card.Button, card.LinkButton:
				default:
					return true
				}
			}
		}
	}
	return false
}

// overflowText returns the text of c when tmpl leaves some of it out: text
// over a limit, a body beside a subtitle, images, or link buttons after the
// third button.
func overflowText(c *card.Card, tmpl *Template) string {
	shown := []string{tmpl.Text}
	buttons := tmpl.Buttons
	for _, e := range tmpl.Elements {
		shown = append(shown, e.Title, e.Subtitle)
		buttons = append(buttons, e.Buttons...)
	}
	for _, b := range buttons {
		shown = append(shown, b.URL)
	}
	texts := []string{c.Title, c.Subtitle, bodyText(c.Children)}
	if tmpl.Text != "" {
		texts = []string{joinNonEmpty(c.Subtitle, bodyText(c.Children))}
	}
	texts = append(texts, imageLines(c.Children)...)
	for _, a := range allActions(c.Children) {
		if l, ok := a.(card.LinkButton); ok && !slices.Contains(shown, l.URL) {
			texts = append(texts, l.Label+": "+l.URL)
		}
	}
	return meta.Overflow(texts, shown)
}

// imageLines returns the images among children as text.
func imageLines(children []card.Child) []string {
	var lines []string
	for _, child := range children {
		switch c := child.(type) {
		case card.Image:
			lines = append(lines, childText(c)...)
		case card.Section:
			lines = append(lines, imageLines(c)...)
		}
	}
	return lines
}

// allActions returns the actions of every row, looking into sections.
func allActions(children []card.Child) card.Actions {
	var all card.Actions
	for _, child := range children {
		switch c := child.(type) {
		case card.Actions:
			all = append(all, c...)
		case card.Section:
			all = append(all, allActions(c)...)
		}
	}
	return all
}

// templateButtons returns the first three buttons of actions as template
// buttons. When there are more, link buttons go last: a URL still works in
// the card's text.
func templateButtons(actions card.Actions) []TemplateButton {
	var buttons []TemplateButton
	for _, a := range actions {
		switch b := a.(type) {
		case card.Button:
			if b.ID == "" || b.Disabled { // a template has no disabled buttons
				continue
			}
			buttons = append(buttons, TemplateButton{Type: "postback", Title: utf16.Truncate(b.Label, maxButtonTitle), Payload: callback.Encode(b.ID, b.Value)})
		case card.LinkButton:
			if !meta.IsWebURL(b.URL) {
				continue
			}
			buttons = append(buttons, TemplateButton{Type: "web_url", Title: utf16.Truncate(b.Label, maxButtonTitle), URL: b.URL})
		}
	}
	if len(buttons) > maxTemplateButtons {
		slices.SortStableFunc(buttons, func(x, y TemplateButton) int {
			return cmp.Compare(x.Type, y.Type) // "postback" before "web_url"
		})
		buttons = buttons[:maxTemplateButtons]
	}
	return buttons
}

// bodyText joins the text of the card's elements other than actions.
func bodyText(children []card.Child) string {
	var parts []string
	for _, child := range children {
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
		return bodyText(c)
	case card.Link:
		return c.Label + ": " + c.URL
	}
	return ""
}

// joinNonEmpty puts each part that is not empty on a line of its own.
func joinNonEmpty(parts ...string) string {
	return strings.Join(slices.DeleteFunc(parts, func(s string) bool { return s == "" }), "\n")
}
