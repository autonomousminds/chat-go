package discord

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strings"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/card"
	"github.com/autonomousminds/chat-go/internal/linktext"
	"github.com/autonomousminds/chat-go/internal/utf16"
)

// MessagePayload is the JSON body of a message the adapter sends.
//
// See https://discord.com/developers/docs/resources/message#create-message
type MessagePayload struct {
	Content    string      `json:"content,omitempty"`
	Embeds     []Embed     `json:"embeds,omitempty"`
	Components []Component `json:"components,omitempty"`
	Flags      int         `json:"flags,omitempty"`
}

// clone copies the payload, so that adding components leaves the original
// as it was.
func (p MessagePayload) clone() *MessagePayload {
	p.Components = slices.Clone(p.Components)
	return &p
}

// Embed is a rich embed: a card in the ContentEmbeds format.
type Embed struct {
	Title       string       `json:"title,omitempty"`
	Description string       `json:"description,omitempty"`
	Color       int          `json:"color,omitempty"`
	Image       *Media       `json:"image,omitempty"`
	Fields      []EmbedField `json:"fields,omitempty"`
}

// EmbedField is a name and value shown in an embed.
type EmbedField struct {
	Name   string `json:"name"`
	Value  string `json:"value"`
	Inline bool   `json:"inline,omitempty"`
}

// Media is an image or file by URL.
type Media struct {
	URL string `json:"url"`
}

// Component is a message component. One type holds every kind, as
// Discord's JSON does: Type says which fields apply.
//
// See https://discord.com/developers/docs/components/reference
type Component struct {
	Type int `json:"type"`
	// Components are an action row's, a container's or a section's.
	Components []Component `json:"components,omitempty"`

	// Buttons and selects.
	Style       int            `json:"style,omitempty"`
	Label       string         `json:"label,omitempty"`
	CustomID    string         `json:"custom_id,omitempty"`
	URL         string         `json:"url,omitempty"`
	Disabled    bool           `json:"disabled,omitempty"`
	Options     []SelectOption `json:"options,omitempty"`
	Placeholder string         `json:"placeholder,omitempty"`
	MinValues   *int           `json:"min_values,omitempty"`
	MaxValues   *int           `json:"max_values,omitempty"`

	// Content is a text display's Markdown.
	Content string `json:"content,omitempty"`
	// AccentColor is a container's colour.
	AccentColor int `json:"accent_color,omitempty"`
	// Divider and Spacing are a separator's.
	Divider *bool `json:"divider,omitempty"`
	Spacing int   `json:"spacing,omitempty"`
	// Items are a media gallery's.
	Items []MediaItem `json:"items,omitempty"`
	// Media and Description are a thumbnail's.
	Media       *Media `json:"media,omitempty"`
	Description string `json:"description,omitempty"`
	// File is a file component's.
	File *Media `json:"file,omitempty"`
	// Accessory is a section's thumbnail or button.
	Accessory *Component `json:"accessory,omitempty"`
}

// SelectOption is an option of a string select.
type SelectOption struct {
	Label       string `json:"label"`
	Value       string `json:"value"`
	Description string `json:"description,omitempty"`
	Default     bool   `json:"default,omitempty"`
}

// MediaItem is an item of a media gallery.
type MediaItem struct {
	Media       Media  `json:"media"`
	Description string `json:"description,omitempty"`
}

// Component types.
const (
	ComponentActionRow     = 1
	ComponentButton        = 2
	ComponentStringSelect  = 3
	componentUserSelect    = 5 // followed by those for roles, both, and channels
	componentChannelSelect = 8
	ComponentSection       = 9
	ComponentTextDisplay   = 10
	ComponentThumbnail     = 11
	ComponentMediaGallery  = 12
	ComponentFile          = 13
	ComponentSeparator     = 14
	ComponentContainer     = 17
)

// Button styles.
const (
	buttonPrimary   = 1
	buttonSecondary = 2
	buttonDanger    = 4
	buttonLink      = 5
)

const (
	blurple             = 0x5865f2
	maxButtonsPerRow    = 5
	maxSelectOptions    = 25
	maxSectionTexts     = 3
	maxComponentsV2     = 40
	maxTextV2           = 4000
	maxCustomIDLength   = 100
	maxEmbedTitle       = 256
	maxEmbedDescription = 4096
	maxEmbedFields      = 25
	maxEmbedFieldName   = 256
	maxEmbedFieldValue  = 1024
	maxEmbedText        = 6000
	maxEmbedRows        = 5
	maxButtonLabel      = 80
	maxOptionLength     = 100
	maxPlaceholder      = 150
	maxAltLength        = 1024
	emptyText           = "\u200b" // where Discord refuses an empty string
	customIDDelimiter   = "\n"
	separatorSmall      = 1
	embedDividerText    = "───────────"
	componentsV2Heading = "# "
)

// ErrCardTooLarge means a card has more than a message holds: 40 components
// and 4,000 characters in Components v2; 25 fields, 5 rows of buttons and
// 6,000 characters as an embed.
var ErrCardTooLarge = errors.New("discord: card too large for a message")

// ErrCustomIDTooLong means a button's ID and value, a select's ID or an
// option's value are longer than the 100 characters Discord allows.
var ErrCustomIDTooLong = errors.New("discord: button ID and value, or option value, over 100 characters")

// RenderCard draws a card in format: an embed with button rows under it,
// or a Components v2 container. Titles, labels and field values longer than
// Discord allows are cut. Emoji placeholders are converted with
// emoji, or the well-known emoji when it is nil.
func RenderCard(c *card.Card, format ContentFormat, emoji *chat.EmojiResolver) (*MessagePayload, error) {
	if emoji == nil {
		emoji = chat.NewEmojiResolver(nil)
	}
	r := &cardRenderer{emoji: emoji}
	if format == ContentComponentsV2 {
		return r.componentsV2(c)
	}
	return r.embed(c)
}

// EncodeCustomID joins an action ID and a value into a component's
// custom_id, as the TypeScript SDK does.
func EncodeCustomID(actionID, value string) (string, error) {
	id := actionID
	if value != "" {
		id += customIDDelimiter + value
	}
	if id == "" {
		return "", errors.New("discord: a button or select needs an ID")
	}
	if utf16.Len(id) > maxCustomIDLength {
		return "", fmt.Errorf("%w: %q", ErrCustomIDTooLong, id)
	}
	return id, nil
}

// DecodeCustomID splits a custom_id made by EncodeCustomID.
func DecodeCustomID(customID string) (actionID, value string) {
	actionID, value, _ = strings.Cut(customID, customIDDelimiter)
	return actionID, value
}

// cardRenderer draws one card, collecting the first error.
type cardRenderer struct {
	emoji *chat.EmojiResolver
	err   error
}

func (r *cardRenderer) text(s string) string {
	return chat.ReplaceEmojiPlaceholders(s, r.emoji.Unicode)
}

// embed draws the card as an embed. Text, links, tables and dividers join
// the description, fields become embed fields, and buttons go in rows
// under the embed. Selects and images in the body have no place in an
// embed and are left out.
func (r *cardRenderer) embed(c *card.Card) (*MessagePayload, error) {
	e := Embed{Title: utf16.Truncate(r.text(c.Title), maxEmbedTitle), Description: r.text(c.Subtitle), Color: blurple}
	if c.ImageURL != "" {
		e.Image = &Media{URL: c.ImageURL}
	}
	var parts []string
	var rows []Component
	var add func(children []card.Child)
	add = func(children []card.Child) {
		for _, child := range children {
			switch ch := child.(type) {
			case card.Text:
				if s := r.textElement(ch); s != "" {
					parts = append(parts, s)
				}
			case card.Image:
			case card.Divider:
				parts = append(parts, embedDividerText)
			case card.Actions:
				rows = append(rows, buttonRows(r.buttons(ch))...)
			case card.Section:
				add(ch)
			case card.Fields:
				for _, f := range ch {
					e.Fields = append(e.Fields, EmbedField{Name: r.fieldText(f.Label, maxEmbedFieldName), Value: r.fieldText(f.Value, maxEmbedFieldValue), Inline: true})
				}
			case card.Link:
				parts = append(parts, r.link(ch))
			case card.Table:
				parts = append(parts, r.table(ch))
			default:
				if s := card.ChildFallbackText(child); s != "" {
					parts = append(parts, r.text(s))
				}
			}
		}
	}
	add(c.Children)
	if len(parts) > 0 {
		body := strings.Join(parts, "\n\n")
		if e.Description != "" {
			body = e.Description + "\n\n" + body
		}
		e.Description = body
	}
	e.Description = utf16.Truncate(e.Description, maxEmbedDescription)
	if r.err != nil {
		return nil, r.err
	}
	if strings.TrimSpace(e.Title+e.Description) == "" && e.Image == nil && len(e.Fields) == 0 {
		e.Description = emptyText // such as a card with only buttons
	}
	if err := checkEmbed(&e, rows); err != nil {
		return nil, err
	}
	return &MessagePayload{Embeds: []Embed{e}, Components: rows}, nil
}

// componentsV2 draws the card as one Components v2 container.
func (r *cardRenderer) componentsV2(c *card.Card) (*MessagePayload, error) {
	var children []Component
	if c.Title != "" {
		children = append(children, textDisplay(componentsV2Heading+r.text(c.Title)))
	}
	if c.Subtitle != "" {
		children = append(children, textDisplay(r.text(c.Subtitle)))
	}
	if c.ImageURL != "" {
		children = append(children, r.gallery(c.ImageURL, ""))
	}
	for _, child := range c.Children {
		children = append(children, r.v2Child(child)...)
	}
	if len(children) == 0 {
		children = []Component{textDisplay(" ")}
	}
	if r.err != nil {
		return nil, r.err
	}
	components := []Component{{Type: ComponentContainer, AccentColor: blurple, Components: children}}
	if err := checkComponentsV2(components); err != nil {
		return nil, err
	}
	return &MessagePayload{Components: components, Flags: flagIsComponentsV2}, nil
}

func (r *cardRenderer) v2Child(child card.Child) []Component {
	switch ch := child.(type) {
	case card.Text:
		if s := r.textElement(ch); s != "" {
			return []Component{textDisplay(s)}
		}
		return nil
	case card.Image:
		return []Component{r.gallery(ch.URL, ch.Alt)}
	case card.Divider:
		return []Component{separator()}
	case card.Actions:
		return r.v2Rows(ch)
	case card.Section:
		return r.v2Section(ch)
	case card.Fields:
		return r.v2Fields(ch)
	case card.Link:
		return []Component{textDisplay(r.link(ch))}
	case card.Table:
		return []Component{textDisplay(r.table(ch))}
	}
	if s := card.ChildFallbackText(child); s != "" {
		return []Component{textDisplay(r.text(s))}
	}
	return nil
}

// v2Rows draws actions as rows: consecutive buttons share rows of up to
// five, and each select gets a row of its own.
func (r *cardRenderer) v2Rows(actions card.Actions) []Component {
	var rows, buttons []Component
	flush := func() {
		rows = append(rows, buttonRows(buttons)...)
		buttons = nil
	}
	for _, action := range actions {
		if b, ok := r.button(action); ok {
			buttons = append(buttons, b)
			continue
		}
		if s, ok := r.selectMenu(action); ok {
			flush()
			rows = append(rows, Component{Type: ComponentActionRow, Components: []Component{s}})
		}
	}
	flush()
	return rows
}

// v2Section draws a section: up to three text displays beside an
// accessory, a thumbnail or a lone button, with the rest under it. A
// section needs both text and an accessory; without either its parts are
// drawn one under another.
func (r *cardRenderer) v2Section(section card.Section) []Component {
	var texts, extra []Component
	var accessory *Component
	for _, child := range section {
		switch ch := child.(type) {
		case card.Text:
			if s := r.textElement(ch); s != "" {
				texts = append(texts, textDisplay(s))
			}
		case card.Image:
			if accessory != nil {
				extra = append(extra, r.gallery(ch.URL, ch.Alt))
				break
			}
			accessory = &Component{Type: ComponentThumbnail, Media: &Media{URL: ch.URL}, Description: r.alt(ch.Alt)}
		case card.Fields:
			texts = append(texts, r.v2Fields(ch)...)
		case card.Link:
			texts = append(texts, textDisplay(r.link(ch)))
		case card.Table:
			texts = append(texts, textDisplay(r.table(ch)))
		case card.Actions:
			if b, ok := r.loneButton(ch); ok && accessory == nil {
				accessory = &b
				break
			}
			extra = append(extra, r.v2Rows(ch)...)
		case card.Divider:
			extra = append(extra, separator())
		case card.Section:
			extra = append(extra, r.v2Section(ch)...)
		default:
			if s := card.ChildFallbackText(child); s != "" {
				texts = append(texts, textDisplay(r.text(s)))
			}
		}
	}
	if accessory == nil || len(texts) == 0 {
		out := texts
		switch {
		case accessory == nil:
		case accessory.Type == ComponentThumbnail:
			out = append(out, Component{Type: ComponentMediaGallery, Items: []MediaItem{{Media: *accessory.Media, Description: accessory.Description}}})
		default:
			out = append(out, Component{Type: ComponentActionRow, Components: []Component{*accessory}})
		}
		return append(out, extra...)
	}
	n := min(len(texts), maxSectionTexts)
	out := []Component{{Type: ComponentSection, Components: texts[:n], Accessory: accessory}}
	out = append(out, texts[n:]...)
	return append(out, extra...)
}

func (r *cardRenderer) v2Fields(fields card.Fields) []Component {
	if len(fields) == 0 {
		return nil
	}
	parts := make([]string, len(fields))
	for i, f := range fields {
		parts[i] = r.text(f.Value)
		if label := strings.TrimSpace(r.text(f.Label)); label != "" {
			parts[i] = "**" + label + "**\n" + parts[i]
		}
	}
	content := strings.Join(parts, "\n\n")
	if strings.TrimSpace(content) == "" {
		content = emptyText
	}
	return []Component{textDisplay(content)}
}

// loneButton returns the button of actions that hold exactly one.
func (r *cardRenderer) loneButton(actions card.Actions) (Component, bool) {
	if len(actions) != 1 {
		return Component{}, false
	}
	return r.button(actions[0])
}

// buttons returns the buttons of actions, leaving out selects.
func (r *cardRenderer) buttons(actions card.Actions) []Component {
	var out []Component
	for _, action := range actions {
		if b, ok := r.button(action); ok {
			out = append(out, b)
		}
	}
	return out
}

// button draws a button or link button; it reports false for other
// actions.
func (r *cardRenderer) button(action card.Action) (Component, bool) {
	switch b := action.(type) {
	case card.Button:
		style := buttonSecondary
		switch b.Style {
		case card.Primary:
			style = buttonPrimary
		case card.Danger:
			style = buttonDanger
		}
		return Component{Type: ComponentButton, Style: style, Label: utf16.Truncate(r.text(cmp.Or(b.Label, b.ID)), maxButtonLabel), CustomID: r.customID(b.ID, b.Value), Disabled: b.Disabled}, true
	case card.LinkButton:
		return Component{Type: ComponentButton, Style: buttonLink, Label: utf16.Truncate(r.text(cmp.Or(b.Label, b.URL)), maxButtonLabel), URL: b.URL}, true
	}
	return Component{}, false
}

// selectMenu draws a select, radio select, checkboxes or multi-select as
// a string select; it reports false for other actions. Checkboxes and
// multi-selects allow every option to be chosen.
func (r *cardRenderer) selectMenu(action card.Action) (Component, bool) {
	var id, label, placeholder string
	var options []card.Option
	var initial []string
	var optional, multi bool
	switch s := action.(type) {
	case card.Select:
		id, label, placeholder, options, optional = s.ID, s.Label, s.Placeholder, s.Options, s.Optional
		initial = []string{s.InitialOption}
	case card.RadioSelect:
		id, label, options, optional = s.ID, s.Label, s.Options, s.Optional
		initial = []string{s.InitialOption}
	case card.Checkboxes:
		id, label, options, optional, multi = s.ID, s.Label, s.Options, s.Optional, true
		initial = s.InitialOptions
	case card.MultiSelect:
		id, label, placeholder, options, optional, multi = s.ID, s.Label, s.Placeholder, s.Options, s.Optional, true
		initial = s.InitialOptions
	default:
		return Component{}, false
	}
	options = options[:min(len(options), maxSelectOptions)]
	c := Component{Type: ComponentStringSelect, CustomID: r.customID(id, ""), Placeholder: utf16.Truncate(r.text(cmp.Or(placeholder, label)), maxPlaceholder)}
	for _, o := range options {
		if utf16.Len(o.Value) > maxOptionLength && r.err == nil {
			r.err = fmt.Errorf("%w: %q", ErrCustomIDTooLong, o.Value)
		}
		c.Options = append(c.Options, SelectOption{
			Label:       utf16.Truncate(r.text(o.Label), maxOptionLength),
			Value:       o.Value,
			Description: utf16.Truncate(r.text(o.Description), maxOptionLength),
			Default:     o.Value != "" && slices.Contains(initial, o.Value),
		})
	}
	maxValues := 1
	if multi {
		maxValues = max(len(options), 1)
	}
	c.MaxValues = &maxValues
	if optional || multi {
		zero := 0
		c.MinValues = &zero
	}
	return c, true
}

func (r *cardRenderer) customID(actionID, value string) string {
	id, err := EncodeCustomID(actionID, value)
	if err != nil && r.err == nil {
		r.err = err
	}
	return id
}

func (r *cardRenderer) textElement(t card.Text) string {
	s := r.text(t.Content)
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return ""
	}
	switch t.Style {
	case card.Bold:
		return "**" + trimmed + "**"
	case card.Muted:
		return "*" + trimmed + "*" // "* a*" would be a list item
	}
	return s
}

func (r *cardRenderer) link(l card.Link) string {
	// Discord shows [url](url) literally outside embeds.
	if label := strings.TrimSpace(l.Label); label == "" || label == l.URL {
		return l.URL
	}
	return "[" + r.text(l.Label) + "](" + linktext.Destination(l.URL) + ")"
}

// fieldText cuts the name or value of an embed field to limit. Neither may
// be empty.
func (r *cardRenderer) fieldText(s string, limit int) string {
	if s = strings.TrimSpace(r.text(s)); s == "" {
		return emptyText
	}
	return utf16.Truncate(s, limit)
}

// alt cuts an image's description to the length Discord allows.
func (r *cardRenderer) alt(s string) string { return utf16.Truncate(r.text(s), maxAltLength) }

func (r *cardRenderer) gallery(url, alt string) Component {
	return Component{Type: ComponentMediaGallery, Items: []MediaItem{{Media: Media{URL: url}, Description: r.alt(alt)}}}
}

// buttonRows puts buttons in action rows of up to five.
func buttonRows(buttons []Component) []Component {
	var rows []Component
	for i := 0; i < len(buttons); i += maxButtonsPerRow {
		rows = append(rows, Component{Type: ComponentActionRow, Components: buttons[i:min(i+maxButtonsPerRow, len(buttons))]})
	}
	return rows
}

func textDisplay(content string) Component {
	return Component{Type: ComponentTextDisplay, Content: content}
}

func separator() Component {
	divider := true
	return Component{Type: ComponentSeparator, Divider: &divider, Spacing: separatorSmall}
}

// table renders a card table as a GitHub-flavoured Markdown table.
func (r *cardRenderer) table(t card.Table) string {
	lines := []string{gfmRow(t.Headers), "|" + strings.Repeat(" --- |", len(t.Headers))}
	for _, row := range t.Rows {
		lines = append(lines, gfmRow(row))
	}
	return r.text(strings.Join(lines, "\n"))
}

func gfmRow(cells []string) string {
	escaped := make([]string, len(cells))
	for i, c := range cells {
		c = strings.ReplaceAll(c, `\`, `\\`)
		c = strings.ReplaceAll(c, "|", `\|`)
		escaped[i] = strings.Join(strings.Fields(strings.ReplaceAll(c, "\n", " ")), " ")
	}
	return "| " + strings.Join(escaped, " | ") + " |"
}

// checkEmbed checks the limits on an embed and the rows of buttons under it
// that cutting a text cannot meet.
func checkEmbed(e *Embed, rows []Component) error {
	if n := len(e.Fields); n > maxEmbedFields {
		return fmt.Errorf("%w: %d fields, at most %d", ErrCardTooLarge, n, maxEmbedFields)
	}
	if n := len(rows); n > maxEmbedRows {
		return fmt.Errorf("%w: %d rows of buttons, at most %d", ErrCardTooLarge, n, maxEmbedRows)
	}
	total := utf16.Len(e.Title) + utf16.Len(e.Description)
	for _, f := range e.Fields {
		total += utf16.Len(f.Name) + utf16.Len(f.Value)
	}
	if total > maxEmbedText {
		return fmt.Errorf("%w: %d characters of text, at most %d", ErrCardTooLarge, total, maxEmbedText)
	}
	return nil
}

// checkComponentsV2 checks Discord's limits on a Components v2 message:
// 40 components, counting nested ones, and 4,000 characters of text.
func checkComponentsV2(components []Component) error {
	if n := countComponents(components); n > maxComponentsV2 {
		return fmt.Errorf("%w: %d components, at most %d: use fewer sections, fields, actions, images or files", ErrCardTooLarge, n, maxComponentsV2)
	}
	if n := countText(components); n > maxTextV2 {
		return fmt.Errorf("%w: %d characters of text, at most %d", ErrCardTooLarge, n, maxTextV2)
	}
	return nil
}

func countComponents(components []Component) int {
	total := 0
	for _, c := range components {
		total++
		switch c.Type {
		case ComponentContainer:
			total += countComponents(c.Components)
		case ComponentActionRow:
			total += len(c.Components)
		case ComponentSection:
			total += len(c.Components) + 1
		}
	}
	return total
}

// countText counts characters the way JavaScript's length does, in UTF-16
// code units, to match Discord's limit.
func countText(components []Component) int {
	total := 0
	for _, c := range components {
		switch c.Type {
		case ComponentTextDisplay:
			total += utf16.Len(c.Content)
		case ComponentContainer, ComponentSection:
			total += countText(c.Components)
		}
	}
	return total
}
