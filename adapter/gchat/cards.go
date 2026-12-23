package gchat

import (
	"cmp"
	"regexp"
	"slices"
	"strconv"
	"strings"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/card"
	"github.com/autonomousminds/chat-go/internal/plaintext"
	"github.com/autonomousminds/chat-go/markdown"
)

// CardV2 is a Google Chat card with its ID, an element of a message's
// cardsV2.
//
// See https://developers.google.com/workspace/chat/api/reference/rest/v1/cards
type CardV2 struct {
	CardID string `json:"cardId,omitempty"`
	Card   Card   `json:"card"`
}

// Card is a Google Chat card: an optional header and one or more sections.
type Card struct {
	Header   *CardHeader `json:"header,omitempty"`
	Sections []Section   `json:"sections"`
}

// CardHeader is a card's title, subtitle and image.
type CardHeader struct {
	Title     string `json:"title"`
	Subtitle  string `json:"subtitle,omitempty"`
	ImageURL  string `json:"imageUrl,omitempty"`
	ImageType string `json:"imageType,omitempty"` // "CIRCLE" or "SQUARE"
}

// Section is a group of widgets.
type Section struct {
	Header      string   `json:"header,omitempty"`
	Collapsible bool     `json:"collapsible,omitempty"`
	Widgets     []Widget `json:"widgets"`
}

// Widget is one card widget; exactly one field is set.
type Widget struct {
	TextParagraph  *TextParagraph  `json:"textParagraph,omitempty"`
	DecoratedText  *DecoratedText  `json:"decoratedText,omitempty"`
	Image          *Image          `json:"image,omitempty"`
	Divider        *struct{}       `json:"divider,omitempty"`
	ButtonList     *ButtonList     `json:"buttonList,omitempty"`
	SelectionInput *SelectionInput `json:"selectionInput,omitempty"`
	TextInput      *TextInput      `json:"textInput,omitempty"`
}

// TextInput is a box for free text. Its text arrives in the event's form
// inputs under Name.
type TextInput struct {
	Name     string `json:"name"`
	Label    string `json:"label"`
	Type     string `json:"type"` // "SINGLE_LINE" or "MULTIPLE_LINE"
	Value    string `json:"value,omitempty"`
	HintText string `json:"hintText,omitempty"`
}

// TextParagraph is a paragraph of formatted text.
type TextParagraph struct {
	Text string `json:"text"`
}

// DecoratedText is text with a label above it.
type DecoratedText struct {
	TopLabel    string `json:"topLabel,omitempty"`
	Text        string `json:"text"`
	BottomLabel string `json:"bottomLabel,omitempty"`
}

// Image is an image widget.
type Image struct {
	ImageURL string `json:"imageUrl"`
	AltText  string `json:"altText,omitempty"`
}

// ButtonList is a row of buttons.
type ButtonList struct {
	Buttons []Button `json:"buttons"`
}

// Button is a button that calls the app back with an action, or opens a
// link.
type Button struct {
	Text     string  `json:"text"`
	Color    *Color  `json:"color,omitempty"`
	Disabled bool    `json:"disabled,omitempty"`
	OnClick  OnClick `json:"onClick"`
}

// Color is an RGB color with components from 0 to 1.
type Color struct {
	Red   float64 `json:"red"`
	Green float64 `json:"green"`
	Blue  float64 `json:"blue"`
}

// OnClick is what a button does: exactly one field is set.
type OnClick struct {
	Action   *Action   `json:"action,omitempty"`
	OpenLink *OpenLink `json:"openLink,omitempty"`
}

// Action calls the app. For an HTTP endpoint app, Function is the
// endpoint's URL and the action's ID travels in Parameters.
type Action struct {
	Function   string            `json:"function"`
	Parameters []ActionParameter `json:"parameters"`
}

// ActionParameter is a key and value sent back with an action.
type ActionParameter struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

// OpenLink opens URL.
type OpenLink struct {
	URL string `json:"url"`
}

// SelectionInput is a dropdown, radio buttons, checkboxes or a
// multi-select menu. Its choices arrive in the event's form inputs under
// Name.
type SelectionInput struct {
	Name  string          `json:"name"`
	Label string          `json:"label"`
	Type  string          `json:"type"` // "DROPDOWN", "RADIO_BUTTON", "CHECK_BOX" or "MULTI_SELECT"
	Items []SelectionItem `json:"items"`
	// MultiSelectMaxSelectedItems is the most choices a "MULTI_SELECT"
	// allows. Google Chat allows three when it is zero.
	MultiSelectMaxSelectedItems int    `json:"multiSelectMaxSelectedItems,omitempty"`
	OnChangeAction              Action `json:"onChangeAction"`
}

// SelectionItem is one choice of a SelectionInput.
type SelectionItem struct {
	Text     string `json:"text"`
	Value    string `json:"value"`
	Selected bool   `json:"selected,omitempty"`
}

// CardOptions configures RenderCard.
type CardOptions struct {
	// CardID identifies the card in its message, which interactive cards
	// need.
	CardID string
	// EndpointURL is the app's HTTP endpoint. Button and select actions call
	// it, with the element's ID in an "actionId" parameter; without it the
	// element's ID is the action's function, for Apps Script apps.
	EndpointURL string
	// Emoji translates emoji placeholders. Nil means the well-known emoji.
	Emoji *chat.EmojiResolver
}

// Button colors for the primary and danger styles.
var (
	primaryColor = Color{Red: 0.2, Green: 0.5, Blue: 0.9}
	dangerColor  = Color{Red: 0.9, Green: 0.2, Blue: 0.2}
)

// RenderCard converts a card to Google Chat's card format. Elements outside
// a card.Section are gathered into sections between the sections the card
// has, and a card with no content gets one empty paragraph, since Google
// Chat requires a widget.
func RenderCard(c *card.Card, opts CardOptions) CardV2 {
	r := cardRenderer{endpointURL: opts.EndpointURL, emoji: opts.Emoji}
	if r.emoji == nil {
		r.emoji = chat.NewEmojiResolver(nil)
	}
	out := CardV2{CardID: opts.CardID}
	var pending []Widget
	// Google Chat requires a header to have a title.
	switch title, subtitle := r.text(c.Title), r.text(c.Subtitle); {
	case title != "" || subtitle != "":
		if title == "" {
			title, subtitle = subtitle, ""
		}
		out.Card.Header = &CardHeader{Title: title, Subtitle: subtitle}
		if c.ImageURL != "" {
			out.Card.Header.ImageURL, out.Card.Header.ImageType = c.ImageURL, "SQUARE"
		}
	case c.ImageURL != "":
		pending = r.widgets(card.Image{URL: c.ImageURL})
	}
	for _, child := range c.Children {
		section, ok := child.(card.Section)
		if !ok {
			pending = append(pending, r.widgets(child)...)
			continue
		}
		if len(pending) > 0 {
			out.Card.Sections = append(out.Card.Sections, Section{Widgets: pending})
			pending = nil
		}
		if widgets := r.widgets(section); len(widgets) > 0 {
			out.Card.Sections = append(out.Card.Sections, Section{Widgets: widgets})
		}
	}
	if len(pending) > 0 {
		out.Card.Sections = append(out.Card.Sections, Section{Widgets: pending})
	}
	if len(out.Card.Sections) == 0 {
		out.Card.Sections = []Section{{Widgets: []Widget{{TextParagraph: &TextParagraph{}}}}}
	}
	return out
}

// CardText renders a card as Google Chat text, for notifications and
// clients without cards. Buttons and selects are left out.
func CardText(c *card.Card, emoji *chat.EmojiResolver) string {
	if emoji == nil {
		emoji = chat.NewEmojiResolver(nil)
	}
	convert := func(s string) string { return chat.ReplaceEmojiPlaceholders(s, emoji.Unicode) }
	var parts []string
	if c.Title != "" {
		parts = append(parts, "*"+convert(c.Title)+"*")
	}
	if c.Subtitle != "" {
		parts = append(parts, convert(c.Subtitle))
	}
	for _, child := range c.Children {
		if t := childText(child, convert); t != "" {
			parts = append(parts, t)
		}
	}
	return strings.Join(parts, "\n")
}

func childText(child card.Child, convert func(string) string) string {
	switch c := child.(type) {
	case card.Text:
		return convert(c.Content)
	case card.Link:
		return convert(c.Label) + " (" + c.URL + ")"
	case card.Fields:
		lines := make([]string, len(c))
		for i, f := range c {
			lines[i] = convert(f.Label) + ": " + convert(f.Value)
		}
		return strings.Join(lines, "\n")
	case card.Section:
		var lines []string
		for _, sc := range c {
			if t := childText(sc, convert); t != "" {
				lines = append(lines, t)
			}
		}
		return strings.Join(lines, "\n")
	case card.Divider:
		return "---"
	}
	return convert(card.ChildFallbackText(child))
}

type cardRenderer struct {
	endpointURL string
	emoji       *chat.EmojiResolver
}

// text converts emoji placeholders.
func (r cardRenderer) text(s string) string {
	return chat.ReplaceEmojiPlaceholders(s, r.emoji.Unicode)
}

// formatted renders Markdown as the HTML of card text.
func (r cardRenderer) formatted(s string) string { return cardHTML(markdown.Parse(r.text(s))) }

// label converts emoji placeholders and drops the markers of Markdown
// **bold**, for text Google Chat does not format.
func (r cardRenderer) label(s string) string {
	return markdownBold.ReplaceAllString(r.text(s), "$1")
}

var markdownBold = regexp.MustCompile(`\*\*(.+?)\*\*`)

func (r cardRenderer) widgets(child card.Child) []Widget {
	switch c := child.(type) {
	case card.Text:
		return []Widget{{TextParagraph: &TextParagraph{Text: r.paragraph(c)}}}
	case card.Image:
		alt := c.Alt
		if alt == "" {
			alt = "Image"
		}
		return []Widget{{Image: &Image{ImageURL: c.URL, AltText: r.text(alt)}}}
	case card.Divider:
		return []Widget{{Divider: &struct{}{}}}
	case card.Actions:
		return r.actions(c)
	case card.Section:
		var out []Widget
		for _, sc := range c {
			out = append(out, r.widgets(sc)...)
		}
		return out
	case card.Fields:
		out := make([]Widget, len(c))
		for i, f := range c {
			out[i] = Widget{DecoratedText: &DecoratedText{TopLabel: r.label(f.Label), Text: r.formatted(f.Value)}}
		}
		return out
	case card.Link:
		return []Widget{{TextParagraph: &TextParagraph{Text: htmlLink(c.URL, escapeHTML(r.text(c.Label)))}}}
	case card.Table:
		return []Widget{{TextParagraph: &TextParagraph{Text: htmlCode(r.grid(c))}}}
	case card.TextInput:
		kind := "SINGLE_LINE"
		if c.Multiline {
			kind = "MULTIPLE_LINE"
		}
		return []Widget{{TextInput: &TextInput{Name: c.ID, Label: r.text(c.Label), Type: kind, Value: c.InitialValue, HintText: r.text(c.Placeholder)}}}
	}
	if text := card.ChildFallbackText(child); text != "" {
		return []Widget{{TextParagraph: &TextParagraph{Text: htmlCode(r.text(text))}}}
	}
	return nil
}

// grid draws a table with its columns aligned, emoji included.
func (r cardRenderer) grid(t card.Table) string {
	row := func(cells []string) []string {
		out := make([]string, len(cells))
		for i, cell := range cells {
			out[i] = r.text(cell)
		}
		return out
	}
	rows := make([][]string, len(t.Rows))
	for i, cells := range t.Rows {
		rows[i] = row(cells)
	}
	return markdown.GridASCII(row(t.Headers), rows)
}

// paragraph renders a text element. Google Chat has no muted text, so a
// muted element is plain text.
func (r cardRenderer) paragraph(t card.Text) string {
	text := r.formatted(t.Content)
	if t.Style == card.Bold {
		return "<b>" + text + "</b>"
	}
	return text
}

// actions renders buttons as button rows, split by selects, which are
// widgets of their own.
func (r cardRenderer) actions(actions card.Actions) []Widget {
	var out []Widget
	var buttons []Button
	flush := func() {
		if len(buttons) > 0 {
			out = append(out, Widget{ButtonList: &ButtonList{Buttons: buttons}})
			buttons = nil
		}
	}
	for _, action := range actions {
		switch a := action.(type) {
		case card.Button:
			buttons = append(buttons, r.button(a))
		case card.LinkButton:
			buttons = append(buttons, Button{
				Text:    r.text(a.Label),
				Color:   styleColor(a.Style),
				OnClick: OnClick{OpenLink: &OpenLink{URL: a.URL}},
			})
		case card.Select:
			flush()
			out = append(out, r.selection(a.ID, a.Label, "DROPDOWN", a.Options, a.InitialOption))
		case card.RadioSelect:
			flush()
			out = append(out, r.selection(a.ID, a.Label, "RADIO_BUTTON", a.Options, a.InitialOption))
		case card.Checkboxes:
			flush()
			out = append(out, r.selection(a.ID, a.Label, "CHECK_BOX", a.Options, a.InitialOptions...))
		case card.MultiSelect:
			flush()
			menu := r.selection(a.ID, a.Label, "MULTI_SELECT", a.Options, a.InitialOptions...)
			menu.SelectionInput.MultiSelectMaxSelectedItems = a.MaxSelectedItems
			if a.MaxSelectedItems <= 0 {
				menu.SelectionInput.MultiSelectMaxSelectedItems = len(a.Options)
			}
			out = append(out, menu)
		}
	}
	flush()
	return out
}

func (r cardRenderer) button(b card.Button) Button {
	params := []ActionParameter{{Key: "actionId", Value: b.ID}}
	if b.Value != "" {
		params = append(params, ActionParameter{Key: "value", Value: b.Value})
	}
	return Button{
		Text:     r.text(b.Label),
		Color:    styleColor(b.Style),
		Disabled: b.Disabled,
		OnClick:  OnClick{Action: &Action{Function: r.function(b.ID), Parameters: params}},
	}
}

func (r cardRenderer) selection(id, label, kind string, options []card.Option, initial ...string) Widget {
	items := make([]SelectionItem, len(options))
	for i, o := range options {
		items[i] = SelectionItem{Text: r.text(o.Label), Value: o.Value, Selected: o.Value != "" && slices.Contains(initial, o.Value)}
	}
	return Widget{SelectionInput: &SelectionInput{
		Name:  id,
		Label: r.text(label),
		Type:  kind,
		Items: items,
		OnChangeAction: Action{
			Function:   r.function(id),
			Parameters: []ActionParameter{{Key: "actionId", Value: id}},
		},
	}}
}

// function is an action's function: the endpoint URL for HTTP endpoint
// apps, and the element's ID otherwise.
func (r cardRenderer) function(id string) string {
	if r.endpointURL != "" {
		return r.endpointURL
	}
	return id
}

func styleColor(s card.ButtonStyle) *Color {
	switch s {
	case card.Primary:
		c := primaryColor
		return &c
	case card.Danger:
		c := dangerColor
		return &c
	}
	return nil
}

// cardHTML renders a Markdown tree in the subset of HTML that card text is
// written in.
//
// See https://developers.google.com/workspace/chat/format-messages#card-formatting
func cardHTML(root *markdown.Root) string {
	return blocksToHTML(plaintext.DrawTables(root, nil).Children)
}

func blocksToHTML(nodes []markdown.Node) string {
	blocks := make([]string, len(nodes))
	for i, n := range nodes {
		blocks[i] = nodeToHTML(n)
	}
	return strings.Join(blocks, "<br><br>")
}

func nodeToHTML(n markdown.Node) string {
	children := func() string { return markdown.RenderChildren(n, nodeToHTML) }
	switch n := n.(type) {
	case *markdown.Text:
		return escapeHTML(n.Value)
	case *markdown.HTML:
		return escapeHTML(n.Value)
	case *markdown.Strong, *markdown.Heading:
		return "<b>" + children() + "</b>"
	case *markdown.Emphasis:
		return "<i>" + children() + "</i>"
	case *markdown.Delete:
		return "<s>" + children() + "</s>"
	case *markdown.InlineCode:
		return "<code>" + escapeHTML(n.Value) + "</code>"
	case *markdown.Code:
		return htmlCode(n.Value)
	case *markdown.Link:
		return htmlLink(n.URL, children())
	case *markdown.Image:
		return htmlLink(n.URL, escapeHTML(cmp.Or(n.Alt, n.URL)))
	case *markdown.Break:
		return "<br>"
	case *markdown.ThematicBreak:
		return "---"
	case *markdown.Blockquote:
		return blocksToHTML(n.Children)
	case *markdown.List:
		if isNumberedLines(n) {
			return numberedLines(n)
		}
		if n.Ordered {
			return "<ol>" + children() + "</ol>"
		}
		return "<ul>" + children() + "</ul>"
	case *markdown.ListItem:
		return "<li>" + itemToHTML(n) + "</li>"
	case *markdown.Table:
		return htmlCode(markdown.TableASCII(n))
	}
	return children()
}

// itemToHTML renders the blocks of a list item. Lists and code start on a
// line of their own, unless the list is written as numbered lines; any two
// other blocks need a line break between them.
func itemToHTML(item *markdown.ListItem) string {
	var b strings.Builder
	if item.Checked != nil {
		box := "☐ "
		if *item.Checked {
			box = "☑ "
		}
		b.WriteString(box)
	}
	afterText := false
	for _, child := range item.Children {
		isText := true
		switch c := child.(type) {
		case *markdown.List:
			isText = isNumberedLines(c)
		case *markdown.Code, *markdown.Table:
			isText = false
		}
		if isText && afterText {
			b.WriteString("<br>")
		}
		b.WriteString(nodeToHTML(child))
		afterText = isText
	}
	return b.String()
}

// isNumberedLines reports whether l is rendered by numberedLines, since <ol>
// always starts at 1.
func isNumberedLines(l *markdown.List) bool { return l.Ordered && l.Start != 1 }

// numberedLines renders an ordered list as a line of text for each item, with
// its number.
func numberedLines(l *markdown.List) string {
	lines := make([]string, len(l.Children))
	for i, child := range l.Children {
		var content string
		if item, ok := child.(*markdown.ListItem); ok {
			content = itemToHTML(item)
		} else {
			content = nodeToHTML(child)
		}
		lines[i] = strconv.Itoa(l.Start+i) + ". " + content
	}
	return strings.Join(lines, "<br>")
}

// htmlCode is a monospaced block, in which line breaks and runs of spaces
// are kept.
func htmlCode(text string) string {
	return "<pre><code>" + markupEscaper.Replace(text) + "</code></pre>"
}

func htmlLink(url, label string) string {
	return `<a href="` + strings.ReplaceAll(markupEscaper.Replace(url), `"`, "%22") + `">` + label + "</a>"
}

// escapeHTML writes plain text as HTML.
func escapeHTML(s string) string {
	return strings.ReplaceAll(markupEscaper.Replace(s), "\n", "<br>")
}

var markupEscaper = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")
