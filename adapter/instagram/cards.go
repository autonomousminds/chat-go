package instagram

import (
	"cmp"
	"slices"
	"strings"

	"github.com/autonomousminds/chat-go/card"
	"github.com/autonomousminds/chat-go/internal/callback"
	"github.com/autonomousminds/chat-go/internal/linktext"
	"github.com/autonomousminds/chat-go/internal/meta"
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

// CardToMessage renders c for Instagram. When every action of the card is a
// button, or it has more buttons than a template can hold, and there are at
// most 13, they become quick replies under the card's text and the URLs of
// its link buttons. Otherwise its first three buttons and link buttons go on a
// template: a generic template when the card has a title or image, else a
// button template. A card with no buttons becomes text. A link button that is
// not to a web page is not a button but text, since Instagram refuses it.
//
// Titles and texts of templates are cut to Instagram's limits; PostMessage
// sends the card's text first when that would lose some.
func CardToMessage(c *card.Card) CardMessage {
	text := CardToText(c)
	all := allActions(c.Children)
	actions := withoutDisabled(all)
	replies, buttons := quickReplies(actions), templateButtons(actions)
	fit := 0 // the buttons that a template would show
	for _, b := range buttons {
		if b.Type == "postback" {
			fit++
		}
	}
	if n := len(replies); n > 0 && n <= maxQuickReplies && (n == len(actions) || n > fit) {
		return CardMessage{Text: cmp.Or(withLinks(text, actions), emptyCardText), QuickReplies: replies}
	}
	switch {
	case len(buttons) == 0:
	case c.Title != "" || c.ImageURL != "":
		title, subtitle, body := plain(c.Title), plain(c.Subtitle), bodyText(c.Children)
		if title == "" {
			title, body = body, ""
		}
		if title == "" {
			title, subtitle = cmp.Or(subtitle, "Message"), ""
		}
		return CardMessage{Template: &Template{TemplateType: "generic", Elements: []TemplateElement{{
			Title:    linktext.TruncateUTF16(title, maxElementTitle),
			Subtitle: linktext.TruncateUTF16(cmp.Or(subtitle, body), maxElementSubtitle),
			ImageURL: c.ImageURL,
			Buttons:  buttons,
		}}}}
	default:
		return CardMessage{Template: &Template{
			TemplateType: "button",
			Text:         linktext.TruncateUTF16(cmp.Or(joinNonEmpty([]string{plain(c.Subtitle), bodyText(c.Children)}), emptyCardText), maxButtonTemplateText),
			Buttons:      buttons,
		}}
	}
	return CardMessage{Text: cmp.Or(withLinks(text, actions), disabledLabels(all))}
}

// withLinks adds the link buttons of actions to text, a line each.
func withLinks(text string, actions card.Actions) string {
	for _, a := range actions {
		if l, ok := a.(card.LinkButton); ok {
			text = joinNonEmpty([]string{text, markdown.LinkText(plain(l.Label), l.URL)})
		}
	}
	return text
}

// emptyCardText is the text of a card with buttons and no text: Instagram
// requires one.
const emptyCardText = "Choose an option"

// CardToText renders c as plain text: its title, subtitle, image and
// elements, one to a line, with links and images written as "label (url)".
// Buttons are left out.
func CardToText(c *card.Card) string {
	parts := []string{plain(c.Title), plain(c.Subtitle), c.ImageURL, bodyText(c.Children)}
	return strings.TrimSpace(joinNonEmpty(append(parts, imageLines(c.Children)...)))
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
	texts := []string{plain(c.Title)}
	if tmpl.Text != "" {
		texts = append(texts, joinNonEmpty([]string{plain(c.Subtitle), bodyText(c.Children)}))
	} else {
		texts = append(texts, plain(c.Subtitle), bodyText(c.Children))
	}
	texts = append(texts, imageLines(c.Children)...)
	for _, a := range allActions(c.Children) {
		if l, ok := a.(card.LinkButton); ok && !slices.Contains(shown, l.URL) {
			texts = append(texts, markdown.LinkText(l.Label, l.URL))
		}
	}
	return meta.Overflow(texts, shown)
}

// bodyText is the text of children other than images and buttons.
func bodyText(children []card.Child) string {
	parts := make([]string, len(children))
	for i, child := range children {
		switch c := child.(type) {
		case card.Link:
			parts[i] = markdown.LinkText(plain(c.Label), c.URL)
		case card.Section:
			parts[i] = bodyText(c)
		default:
			parts[i] = plain(card.ChildFallbackText(child))
		}
	}
	return joinNonEmpty(parts)
}

// imageLines returns the images among children as text.
func imageLines(children []card.Child) []string {
	var lines []string
	for _, child := range children {
		switch c := child.(type) {
		case card.Image:
			lines = append(lines, markdown.LinkText(plain(c.Alt), c.URL))
		case card.Section:
			lines = append(lines, imageLines(c)...)
		}
	}
	return lines
}

// quickReplies returns the buttons of actions as quick replies.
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
	return replies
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
			if !meta.IsWebURL(b.URL) {
				continue // Instagram refuses it; it goes into the text
			}
			buttons = append(buttons, TemplateButton{Type: "web_url", Title: utf16.Truncate(b.Label, maxButtonTitle), URL: b.URL})
		}
		if len(buttons) == maxTemplateButtons {
			break
		}
	}
	return buttons
}

// withoutDisabled returns actions without the disabled buttons, which
// Instagram would let the person press.
func withoutDisabled(actions card.Actions) card.Actions {
	return slices.DeleteFunc(slices.Clone(actions), isDisabled)
}

func isDisabled(a card.Action) bool {
	b, ok := a.(card.Button)
	return ok && b.Disabled
}

// disabledLabels are the labels of the disabled buttons among actions, the
// text of a card with nothing else.
func disabledLabels(actions card.Actions) string {
	var labels []string
	for _, a := range actions {
		if b, ok := a.(card.Button); ok && b.Disabled && b.Label != "" {
			labels = append(labels, "["+b.Label+"]")
		}
	}
	return strings.Join(labels, " | ")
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
