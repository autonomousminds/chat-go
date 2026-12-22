package teams

import (
	"cmp"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/card"
	"github.com/autonomousminds/chat-go/markdown"
)

// Object is a JSON object of an Adaptive Card.
type Object = map[string]any

// Adaptive Card constants.
const (
	adaptiveCardSchema  = "http://adaptivecards.io/schemas/adaptive-card.json"
	adaptiveCardVersion = "1.5"
	adaptiveCardType    = "application/vnd.microsoft.card.adaptive"
)

// AutoSubmitActionID is the action ID of the Submit button the adapter adds
// to a card that has selects but no button with or below them: Teams inputs
// don't submit on their own as Slack's do.
const AutoSubmitActionID = "__auto_submit"

// buttonSubmitKeys are the keys a button puts on its Action.Submit data.
// Teams merges the card's inputs into the same object, so they are skipped
// when reading the inputs of a button click.
var buttonSubmitKeys = []string{"actionId", "msteams", "value", multiInputsKey}

// autoSubmitKeys are the keys on the added Submit's data. It carries no
// value, so an input with that ID is a real input there.
var autoSubmitKeys = []string{"actionId", "msteams", multiInputsKey}

// multiInputsKey names, on every Action.Submit of a card with checkboxes or
// a multi-select, those inputs, whose choices Teams submits joined by
// commas.
const multiInputsKey = "chatMultiInputs"

// CardToAdaptiveCard converts a card to an Adaptive Card, with emoji
// placeholders as Unicode. A nil emoji resolver means the well-known emoji.
//
// Buttons go to the card's action bar unless content follows them, in which
// case every group of buttons is drawn in place, so a button stays next to
// what it acts on.
func CardToAdaptiveCard(c *card.Card, emoji *chat.EmojiResolver) (Object, error) {
	if emoji == nil {
		emoji = chat.NewEmojiResolver(nil)
	}
	r := &cardRenderer{emoji: emoji, inline: hasContentAfterButtons(c.Children), submits: submitsInputs(c.Children), hasValue: submitsValue(c.Children)}
	var body []Object
	if c.Title != "" {
		body = append(body, Object{"type": "TextBlock", "text": r.block(c.Title), "weight": "Bolder", "size": "Large", "wrap": true})
	}
	if c.Subtitle != "" {
		body = append(body, Object{"type": "TextBlock", "text": r.block(c.Subtitle), "isSubtle": true, "wrap": true})
	}
	if c.ImageURL != "" {
		body = append(body, Object{"type": "Image", "url": c.ImageURL, "size": "Stretch"})
	}
	for _, child := range c.Children {
		elems, err := r.child(child)
		if err != nil {
			return nil, err
		}
		body = append(body, elems...)
	}
	ac := Object{
		"type":    "AdaptiveCard",
		"$schema": adaptiveCardSchema,
		"version": adaptiveCardVersion,
		"body":    nonNil(body),
	}
	if c.Width == card.WidthFull {
		ac["msteams"] = Object{"width": "full"}
	}
	if len(r.actions) > 0 {
		ac["actions"] = r.actions
	}
	if len(r.multiInputs) > 0 {
		markMultiInputs(ac, r.multiInputs)
	}
	return ac, nil
}

// markMultiInputs adds the IDs of the multi-choice inputs to the data of
// every Action.Submit in o, so that their choices can be split again.
func markMultiInputs(o any, ids []string) {
	switch v := o.(type) {
	case Object:
		if v["type"] == "Action.Submit" {
			if data, ok := v["data"].(Object); ok {
				data[multiInputsKey] = ids
			}
		}
		for _, child := range v {
			markMultiInputs(child, ids)
		}
	case []Object:
		for _, child := range v {
			markMultiInputs(child, ids)
		}
	case []any:
		for _, child := range v {
			markMultiInputs(child, ids)
		}
	}
}

// cardSummary returns a card's text, for notifications and clients that
// can't draw the card.
func cardSummary(c *card.Card, emoji *chat.EmojiResolver) string {
	var parts []string
	if c.Title != "" {
		parts = append(parts, c.Title)
	}
	if c.Subtitle != "" {
		parts = append(parts, c.Subtitle)
	}
	for _, child := range c.Children {
		if t := card.ChildFallbackText(child); t != "" {
			parts = append(parts, t)
		}
	}
	return unicodeEmoji(strings.Join(parts, "\n\n"), emoji)
}

// cardRenderer converts one card. actions collects the card's action bar.
type cardRenderer struct {
	emoji           *chat.EmojiResolver
	inline          bool // draw buttons in place; see hasContentAfterButtons
	submits         bool // the card has a button for its selects; see submitsInputs
	hasValue        bool // a button submits a value; see submitsValue
	actions         []Object
	autoSubmitAdded bool
	multiInputs     []string // IDs of inputs that take several choices
}

func (r *cardRenderer) child(child card.Child) ([]Object, error) {
	switch c := child.(type) {
	case card.Text:
		return []Object{textBlock(c, r.emoji)}, nil
	case card.Image:
		return []Object{{"type": "Image", "url": c.URL, "altText": cmp.Or(r.text(c.Alt), "Image"), "size": "Auto"}}, nil
	case card.Divider:
		return []Object{{"type": "Container", "separator": true, "items": []Object{}}}, nil
	case card.Actions:
		for _, a := range c {
			// Only a button with a value of its own puts one in the data.
			if id := inputID(a); slices.Contains(buttonSubmitKeys, id) && (id != "value" || r.hasValue) {
				return nil, fmt.Errorf("teams: a card select can't use the ID %q, which buttons use for their own submit data", id)
			}
		}
		return r.actionsBlock(c), nil
	case card.Section:
		var items []Object
		for _, sc := range c {
			elems, err := r.child(sc)
			if err != nil {
				return nil, err
			}
			items = append(items, elems...)
		}
		if len(items) == 0 {
			return nil, nil
		}
		return []Object{{"type": "Container", "items": items}}, nil
	case card.Fields:
		facts := make([]Object, len(c))
		for i, f := range c {
			facts[i] = Object{"title": r.block(f.Label), "value": r.block(f.Value)}
		}
		return []Object{{"type": "FactSet", "facts": facts}}, nil
	case card.Link:
		return []Object{{"type": "TextBlock", "text": "[" + r.text(c.Label) + "](" + linkURL.Replace(c.URL) + ")", "wrap": true}}, nil
	case card.Table:
		return r.table(c), nil
	case card.TextInput:
		if slices.Contains(buttonSubmitKeys, c.ID) {
			return nil, fmt.Errorf("teams: a card TextInput can't use the ID %q, which buttons use for their own submit data", c.ID)
		}
		return []Object{textInput(c, r.emoji)}, nil
	}
	if text := card.ChildFallbackText(child); text != "" {
		return []Object{{"type": "TextBlock", "text": r.block(text), "wrap": true}}, nil
	}
	return nil, nil
}

// actionsBlock converts a group of buttons and selects. Selects are drawn in
// the body; buttons go to the action bar, or in place when r.inline.
func (r *cardRenderer) actionsBlock(a card.Actions) []Object {
	var buttons, elems []Object
	hasInputs := false
	for _, action := range a {
		switch b := action.(type) {
		case card.Button:
			if b.Disabled {
				elems = append(elems, r.disabledButton(b))
				continue
			}
			buttons = append(buttons, r.button(b))
		case card.LinkButton:
			buttons = append(buttons, r.linkButton(b))
		case card.Select:
			hasInputs = true
			elems = append(elems, r.choiceSet(b.ID, b.Label, b.Placeholder, b.Options, b.InitialOption, b.Optional, "compact"))
		case card.RadioSelect:
			hasInputs = true
			elems = append(elems, r.choiceSet(b.ID, b.Label, "", b.Options, b.InitialOption, b.Optional, "expanded"))
		case card.Checkboxes:
			hasInputs = true
			elems = append(elems, r.multiChoiceSet(b.ID, b.Label, "", b.Options, b.InitialOptions, b.Optional, "expanded"))
		case card.MultiSelect:
			hasInputs = true
			elems = append(elems, r.multiChoiceSet(b.ID, b.Label, b.Placeholder, b.Options, b.InitialOptions, b.Optional, "compact"))
		}
	}
	switch {
	case !r.inline:
		r.actions = append(r.actions, buttons...)
	case len(buttons) > 0:
		elems = append(elems, Object{"type": "ActionSet", "actions": buttons})
	}
	// Every submit sends every input on the card, so one added Submit, in
	// the action bar below all the inputs, serves them all.
	if hasInputs && !r.submits && !r.autoSubmitAdded {
		r.autoSubmitAdded = true
		r.actions = append(r.actions, Object{"type": "Action.Submit", "title": "Submit", "data": Object{"actionId": AutoSubmitActionID}})
	}
	return elems
}

func (r *cardRenderer) button(b card.Button) Object {
	data := Object{"actionId": b.ID}
	if b.Value != "" {
		data["value"] = b.Value
	}
	o := r.actionOptions(b.Label, b.Style, b.Tooltip)
	o["type"], o["data"] = "Action.Submit", data
	if b.OpensModal {
		data["msteams"] = Object{"type": "task/fetch"}
		// The dialog collects its own input, and Teams would otherwise
		// refuse to open it while a required input on the card is empty.
		o["associatedInputs"] = "none"
	}
	return o
}

// disabledButton draws a button that can't be pressed as subtle text. Teams
// ignores isEnabled on an Action.Submit, and would send the action.
func (r *cardRenderer) disabledButton(b card.Button) Object {
	return Object{"type": "TextBlock", "text": r.text(b.Label), "isSubtle": true, "wrap": true}
}

func (r *cardRenderer) linkButton(b card.LinkButton) Object {
	o := r.actionOptions(b.Label, b.Style, b.Tooltip)
	o["type"], o["url"] = "Action.OpenUrl", b.URL
	return o
}

func (r *cardRenderer) actionOptions(label string, style card.ButtonStyle, tooltip string) Object {
	o := Object{"title": r.text(label)}
	switch style {
	case card.Primary:
		o["style"] = "positive"
	case card.Danger:
		o["style"] = "destructive"
	}
	if tooltip != "" {
		o["tooltip"] = r.text(tooltip)
	}
	return o
}

func (r *cardRenderer) choiceSet(id, label, placeholder string, options []card.Option, initial string, optional bool, style string) Object {
	choices := make([]Object, len(options))
	for i, opt := range options {
		choices[i] = Object{"title": r.text(opt.Label), "value": opt.Value}
	}
	o := Object{
		"type":       "Input.ChoiceSet",
		"id":         id,
		"label":      r.text(label),
		"style":      style,
		"isRequired": !optional,
		"choices":    choices,
	}
	setIf(o, "placeholder", r.text(placeholder))
	setIf(o, "value", initial)
	return o
}

// multiChoiceSet is choiceSet for an input that takes several choices. It
// records the input in r.multiInputs.
func (r *cardRenderer) multiChoiceSet(id, label, placeholder string, options []card.Option, initial []string, optional bool, style string) Object {
	r.multiInputs = append(r.multiInputs, id)
	o := r.choiceSet(id, label, placeholder, encodeChoices(options), joinChoices(initial), optional, style)
	o["isMultiSelect"] = true
	return o
}

// table converts a table to an Adaptive Card Table. The widest row sets
// the column count, and shorter rows are padded with empty cells.
func (r *cardRenderer) table(t card.Table) []Object {
	cols := len(t.Headers)
	for _, row := range t.Rows {
		cols = max(cols, len(row))
	}
	if cols == 0 {
		return nil
	}
	columns := make([]Object, cols)
	for i := range columns {
		// Teams reads a width as a weight only when it is a positive integer.
		width := 1
		if i < len(t.Widths) && t.Widths[i] > 0 {
			width = t.Widths[i]
		}
		columns[i] = Object{"width": width}
		if i < len(t.Align) {
			if a := horizontalAlignment[t.Align[i]]; a != "" {
				columns[i]["horizontalCellContentAlignment"] = a
			}
		}
	}
	row := func(cells []string, bold bool) Object {
		out := make([]Object, cols)
		for i := range out {
			text := ""
			if i < len(cells) {
				text = cells[i]
			}
			block := Object{"type": "TextBlock", "text": r.block(text), "wrap": true}
			if bold {
				block["weight"] = "Bolder"
			}
			out[i] = Object{"type": "TableCell", "items": []Object{block}}
		}
		return Object{"type": "TableRow", "cells": out}
	}
	var rows []Object
	if len(t.Headers) > 0 {
		rows = append(rows, row(t.Headers, true))
	}
	for _, cells := range t.Rows {
		rows = append(rows, row(cells, false))
	}
	table := Object{
		"type":    "Table",
		"columns": columns,
		// Adaptive Cards reads firstRowAsHeaders, plural, and defaults it to
		// true, so a table without headers must say false.
		"firstRowAsHeaders": len(t.Headers) > 0,
		"rows":              nonNil(rows),
		"showGridLines":     !t.HideGridLines,
	}
	setIf(table, "gridStyle", string(t.GridStyle))
	if a := verticalAlignment[t.VerticalAlign]; a != "" {
		table["verticalCellContentAlignment"] = a
	}
	return []Object{table}
}

func (r *cardRenderer) text(s string) string { return unicodeEmoji(s, r.emoji) }

func (r *cardRenderer) block(s string) string { return blockText(s, r.emoji) }

// textBlock converts card text to a TextBlock. Cards and dialogs share it,
// so text looks the same in both.
func textBlock(t card.Text, emoji *chat.EmojiResolver) Object {
	o := Object{"type": "TextBlock", "text": blockText(t.Content, emoji), "wrap": true}
	switch t.Style {
	case card.Bold:
		o["weight"] = "Bolder"
	case card.Muted:
		o["isSubtle"] = true
	}
	if c := textColor[t.Color]; c != "" {
		o["color"] = c
	}
	return o
}

// textInput converts a text input to Input.Text, the same on cards and in
// dialogs. An input is required unless it is optional; on a card, Teams
// then also holds back the buttons beside it until it is filled.
func textInput(t card.TextInput, emoji *chat.EmojiResolver) Object {
	o := Object{
		"type":        "Input.Text",
		"id":          t.ID,
		"label":       unicodeEmoji(t.Label, emoji),
		"isMultiline": t.Multiline,
		"isRequired":  !t.Optional,
	}
	setIf(o, "placeholder", unicodeEmoji(t.Placeholder, emoji))
	setIf(o, "value", t.InitialValue)
	if t.MaxLength > 0 {
		o["maxLength"] = t.MaxLength
	}
	return o
}

// hasContentAfterButtons reports whether anything is drawn after the first
// group of buttons, looking into sections. The action bar sits below the
// whole card, so then buttons are drawn in place instead, as Slack draws an
// actions block. A select after a button counts as content.
func hasContentAfterButtons(children []card.Child) bool {
	var leaves []card.Child
	var flatten func([]card.Child)
	flatten = func(cs []card.Child) {
		for _, c := range cs {
			if s, ok := c.(card.Section); ok {
				flatten(s)
			} else {
				leaves = append(leaves, c)
			}
		}
	}
	flatten(children)
	first := slices.IndexFunc(leaves, func(c card.Child) bool {
		a, ok := c.(card.Actions)
		return ok && slices.ContainsFunc(a, isButton)
	})
	if first < 0 {
		return false
	}
	probe := &cardRenderer{emoji: chat.NewEmojiResolver(nil)}
	for _, c := range leaves[first+1:] {
		if a, ok := c.(card.Actions); ok {
			if slices.ContainsFunc(a, func(a card.Action) bool { return !isButton(a) }) {
				return true
			}
			continue
		}
		if elems, err := probe.child(c); err != nil || len(elems) > 0 {
			return true
		}
	}
	return false
}

// submitsInputs reports whether the last of the card's selects has a button
// that submits it, next to it or below it, looking into sections. Links and
// buttons that open a dialog don't.
func submitsInputs(children []card.Child) bool {
	submits := false
	var walk func([]card.Child)
	walk = func(cs []card.Child) {
		for _, c := range cs {
			switch c := c.(type) {
			case card.Section:
				walk(c)
			case card.Actions:
				button := slices.ContainsFunc(c, func(a card.Action) bool {
					b, ok := a.(card.Button)
					return ok && !b.Disabled && !b.OpensModal // a dialog collects its own input
				})
				submits = button || submits && !slices.ContainsFunc(c, isInput)
			}
		}
	}
	walk(children)
	return submits
}

// submitsValue reports whether a button that submits the card's inputs has a
// value, looking into sections.
func submitsValue(children []card.Child) bool {
	return slices.ContainsFunc(children, func(c card.Child) bool {
		switch c := c.(type) {
		case card.Section:
			return submitsValue(c)
		case card.Actions:
			return slices.ContainsFunc(c, func(a card.Action) bool {
				b, ok := a.(card.Button)
				return ok && !b.Disabled && !b.OpensModal && b.Value != ""
			})
		}
		return false
	})
}

// isButton reports whether a is drawn as a button, which a disabled one is
// not.
func isButton(a card.Action) bool {
	switch a := a.(type) {
	case card.Button:
		return !a.Disabled
	case card.LinkButton:
		return true
	}
	return false
}

func isInput(a card.Action) bool {
	switch a.(type) {
	case card.Select, card.RadioSelect, card.Checkboxes, card.MultiSelect:
		return true
	}
	return false
}

// inputID returns the ID of an action that is an input, or "".
func inputID(a card.Action) string {
	switch a := a.(type) {
	case card.Select:
		return a.ID
	case card.RadioSelect:
		return a.ID
	case card.Checkboxes:
		return a.ID
	case card.MultiSelect:
		return a.ID
	}
	return ""
}

// cardInputValues returns the input values of an Action.Submit payload,
// skipping the reserved keys. Numbers are given as strings, as in a dialog
// submission. It returns nil when there are none.
func cardInputValues(data map[string]any, reserved []string) map[string]string {
	values := map[string]string{}
	for k, v := range data {
		if slices.Contains(reserved, k) {
			continue
		}
		if s, ok := submitValue(v); ok {
			values[k] = s
		}
	}
	if len(values) == 0 {
		return nil
	}
	return values
}

// singleValues returns values without the multi-choice inputs, which
// ActionEvent.MultiValues holds.
func singleValues(values map[string]string, multi map[string][]string) map[string]string {
	for k := range multi {
		delete(values, k)
	}
	if len(values) == 0 {
		return nil
	}
	return values
}

// cardMultiValues returns the choices of the multi-choice inputs an
// Action.Submit payload names, split at commas, or nil.
func cardMultiValues(data map[string]any) map[string][]string {
	ids, _ := data[multiInputsKey].([]any)
	multi := map[string][]string{}
	for _, id := range ids {
		key, _ := id.(string)
		raw, ok := data[key].(string)
		if key == "" || !ok {
			continue
		}
		multi[key] = []string{}
		if raw != "" {
			for _, v := range strings.Split(raw, ",") {
				multi[key] = append(multi[key], choiceDecoder.Replace(v))
			}
		}
	}
	if len(multi) == 0 {
		return nil
	}
	return multi
}

// Teams joins the choices of a multi-select input with commas, so a value
// with a comma in it is sent with the comma, and the percent sign that
// escapes it, percent-encoded.
var (
	choiceEncoder = strings.NewReplacer("%", "%25", ",", "%2C")
	choiceDecoder = strings.NewReplacer("%2C", ",", "%25", "%")
)

// encodeChoices returns options with their values encoded for a
// multi-select input.
func encodeChoices(options []card.Option) []card.Option {
	out := slices.Clone(options)
	for i := range out {
		out[i].Value = choiceEncoder.Replace(out[i].Value)
	}
	return out
}

// joinChoices joins the initial choices of a multi-select input.
func joinChoices(values []string) string {
	encoded := make([]string, len(values))
	for i, v := range values {
		encoded[i] = choiceEncoder.Replace(v)
	}
	return strings.Join(encoded, ",")
}

// submitValue returns a submitted string or number as a string.
func submitValue(v any) (string, bool) {
	switch v := v.(type) {
	case string:
		return v, true
	case float64:
		return formatNumber(v), true
	}
	return "", false
}

var (
	textColor = map[card.TextColor]string{
		card.ColorAccent:    "Accent",
		card.ColorGood:      "Good",
		card.ColorWarning:   "Warning",
		card.ColorAttention: "Attention",
	}
	horizontalAlignment = map[card.Alignment]string{
		card.AlignLeft:   "Left",
		card.AlignCenter: "Center",
		card.AlignRight:  "Right",
	}
	verticalAlignment = map[card.VerticalAlignment]string{
		card.AlignTop:    "Top",
		card.AlignMiddle: "Center",
		card.AlignBottom: "Bottom",
	}
)

func unicodeEmoji(s string, emoji *chat.EmojiResolver) string {
	return chat.ReplaceEmojiPlaceholders(s, emoji.Unicode)
}

// blockText converts the text of a TextBlock or a fact, which Teams reads as
// Markdown. Teams shows a line break as such only between the items of a
// list, so elsewhere it becomes an empty line, except inside a link or
// formatted text, which an empty line would break.
//
// See https://learn.microsoft.com/microsoftteams/platform/task-modules-and-cards/cards/cards-format
func blockText(s string, emoji *chat.EmojiResolver) string {
	lines := strings.Split(strings.ReplaceAll(unicodeEmoji(s, emoji), "\r\n", "\n"), "\n")
	var b strings.Builder
	inList := false
	start := 0 // of the paragraph the line is in
	for i, line := range lines {
		blank := strings.TrimSpace(line) == ""
		item := listItem.MatchString(line)
		// An indented line goes on with the item above it.
		continues := inList && (item || strings.HasPrefix(line, "  "))
		if i > 0 {
			b.WriteByte('\n')
			switch {
			case strings.TrimSpace(lines[i-1]) == "":
				start = i
			case !blank && !continues && (item || canSplit(lines[start:], i-start)):
				b.WriteByte('\n')
				start = i
			}
		}
		b.WriteString(line)
		if !blank {
			inList = item || continues
		}
	}
	return b.String()
}

// canSplit reports whether the paragraph that lines start with reads the same
// with an empty line before lines[at].
func canSplit(lines []string, at int) bool {
	end := slices.IndexFunc(lines, func(l string) bool { return strings.TrimSpace(l) == "" })
	if end < 0 {
		end = len(lines)
	}
	before, after := strings.Join(lines[:at], "\n"), strings.Join(lines[at:end], "\n")
	if !strings.ContainsAny(before, "*_~`[<") {
		return true // nothing that could go on after the line break
	}
	// The markers of formatting that is split show as text.
	shown := func(s string) string {
		return strings.Join(strings.Fields(markdown.PlainText(markdown.Parse(s))), "")
	}
	return shown(before)+shown(after) == shown(before+"\n"+after)
}

// listItem matches the start of a line that is an item of a Markdown list.
var listItem = regexp.MustCompile(`^\s*(?:[-+*]|[0-9]{1,9}[.)])\s`)

func setIf(o Object, key, value string) {
	if value != "" {
		o[key] = value
	}
}

// nonNil returns s, or an empty slice for nil, so it encodes as [].
func nonNil(s []Object) []Object {
	if s == nil {
		return []Object{}
	}
	return s
}

// formatNumber formats a number as JavaScript's String does for the values
// a form submits.
func formatNumber(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) }
