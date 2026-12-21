package slack

import (
	"encoding/json"
	"fmt"
	"strconv"
	"time"
	"unicode"
	"unicode/utf16"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/card"
)

// ModalToView renders a modal as a Slack view. privateMetadata becomes the
// view's private_metadata, which Slack returns with the submission.
func ModalToView(m *card.Modal, privateMetadata string, emoji *chat.EmojiResolver) (Block, error) {
	r := &blockRenderer{emoji: emoji}
	blocks := make([]Block, 0, len(m.Children))
	for _, child := range m.Children {
		b, err := r.modalChild(child)
		if err != nil {
			return nil, fmt.Errorf("slack: modal %q: %w", m.CallbackID, err)
		}
		blocks = append(blocks, b)
	}
	submit, closeLabel := m.SubmitLabel, m.CloseLabel
	if submit == "" {
		submit = "Submit"
	}
	if closeLabel == "" {
		closeLabel = "Cancel"
	}
	view := Block{
		"type":        "modal",
		"callback_id": m.CallbackID,
		"title":       plainText(modalLabel(m.Title), false),
		"submit":      plainText(modalLabel(submit), false),
		"close":       plainText(modalLabel(closeLabel), false),
		"blocks":      blocks,
	}
	if m.NotifyOnClose {
		view["notify_on_close"] = true
	}
	if privateMetadata != "" {
		view["private_metadata"] = privateMetadata
	}
	return view, nil
}

// modalMetadata is what the adapter keeps in a view's private_metadata: the
// Chat's modal context ID and the modal's own metadata.
type modalMetadata struct {
	ContextID       string `json:"c,omitempty"`
	PrivateMetadata string `json:"m,omitempty"`
}

// encode returns the metadata as the TypeScript SDK writes it, or "" when
// there is none.
func (m modalMetadata) encode() string {
	if m.ContextID == "" && m.PrivateMetadata == "" {
		return ""
	}
	b, _ := json.Marshal(m) // two strings always encode
	return string(b)
}

// decodeModalMetadata reads private_metadata. Metadata that is not the
// adapter's JSON is taken as a bare context ID, as older versions wrote it.
func decodeModalMetadata(raw string) modalMetadata {
	if raw == "" {
		return modalMetadata{}
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal([]byte(raw), &fields) == nil {
		_, hasC := fields["c"]
		_, hasM := fields["m"]
		if hasC || hasM {
			var m modalMetadata
			if json.Unmarshal([]byte(raw), &m) == nil {
				return m
			}
		}
	}
	return modalMetadata{ContextID: raw}
}

func (r *blockRenderer) modalChild(child card.ModalChild) (Block, error) {
	switch c := child.(type) {
	case card.TextInput:
		el := Block{"type": "plain_text_input", "action_id": c.ID, "multiline": c.Multiline}
		setPlaceholder(el, c.Placeholder)
		if c.InitialValue != "" {
			el["initial_value"] = c.InitialValue
		}
		if c.MaxLength > 0 {
			el["max_length"] = c.MaxLength
		}
		return input(c.ID, c.Label, c.Optional, false, el), nil
	case card.DateInput:
		el := Block{"type": "datepicker", "action_id": c.ID}
		setPlaceholder(el, c.Placeholder)
		if isDate(c.InitialValue) {
			el["initial_date"] = c.InitialValue
		}
		return input(c.ID, c.Label, c.Optional, false, el), nil
	case card.NumberInput:
		el := Block{"type": "number_input", "action_id": c.ID, "is_decimal_allowed": c.Decimal}
		setPlaceholder(el, c.Placeholder)
		for key, v := range map[string]*float64{"initial_value": c.InitialValue, "min_value": c.Min, "max_value": c.Max} {
			if v != nil {
				el[key] = strconv.FormatFloat(*v, 'f', -1, 64)
			}
		}
		return input(c.ID, c.Label, c.Optional, false, el), nil
	case card.Select:
		options := make([]Block, len(c.Options))
		for i, o := range c.Options {
			options[i] = modalOption(o, "plain_text")
		}
		el := Block{"type": "static_select", "action_id": c.ID}
		setStaticOptions(el, options)
		setPlaceholder(el, c.Placeholder)
		if o := findOption(options, c.InitialOption); o != nil {
			el["initial_option"] = o
		}
		return input(c.ID, c.Label, c.Optional, c.DispatchAction, el), nil
	case card.Checkboxes:
		el, err := multiChoice("checkboxes", c.ID, c.Options, c.InitialOptions, checkboxOptionsMax, "mrkdwn")
		if err != nil {
			return nil, err
		}
		return input(c.ID, c.Label, c.Optional, c.DispatchAction, el), nil
	case card.MultiSelect:
		el, err := multiChoice("multi_static_select", c.ID, c.Options, c.InitialOptions, menuOptionsMax, "plain_text")
		if err != nil {
			return nil, err
		}
		setPlaceholder(el, c.Placeholder)
		if c.MaxSelectedItems > 0 {
			el["max_selected_items"] = c.MaxSelectedItems
		}
		return input(c.ID, c.Label, c.Optional, c.DispatchAction, el), nil
	case card.ExternalSelect:
		el := Block{"type": "external_select", "action_id": c.ID}
		setPlaceholder(el, c.Placeholder)
		if c.MinQueryLength > 0 {
			el["min_query_length"] = c.MinQueryLength
		}
		if c.InitialOption != nil {
			el["initial_option"] = modalOption(*c.InitialOption, "plain_text")
		}
		return input(c.ID, c.Label, c.Optional, false, el), nil
	case card.RadioSelect:
		opts := c.Options[:min(len(c.Options), radioOptionsMax)]
		options := make([]Block, len(opts))
		for i, o := range opts {
			options[i] = modalOption(o, "mrkdwn")
		}
		el := Block{"type": "radio_buttons", "action_id": c.ID, "options": options}
		if o := findOption(options, c.InitialOption); o != nil {
			el["initial_option"] = o
		}
		return input(c.ID, c.Label, c.Optional, c.DispatchAction, el), nil
	case card.Text:
		return r.text(c), nil
	case card.Fields:
		return r.fields(c), nil
	}
	return nil, fmt.Errorf("unsupported modal element %T", child)
}

func input(id, label string, optional, dispatch bool, element Block) Block {
	b := Block{
		"type":     "input",
		"block_id": id,
		"optional": optional,
		"label":    plainText(label, false),
		"element":  element,
	}
	if dispatch {
		b["dispatch_action"] = true
	}
	return b
}

func multiChoice(kind, id string, opts []card.Option, initial []string, limit int, textType string) (Block, error) {
	if len(opts) > limit {
		return nil, fmt.Errorf("slack supports at most %d options in %s %q, got %d", limit, kind, id, len(opts))
	}
	options := make([]Block, len(opts))
	var selected []Block
	for i, o := range opts {
		options[i] = modalOption(o, textType)
		for _, v := range initial {
			if v == o.Value {
				selected = append(selected, options[i])
				break
			}
		}
	}
	el := Block{"type": kind, "action_id": id, "options": options}
	if len(selected) > 0 {
		el["initial_options"] = selected
	}
	return el, nil
}

func modalOption(o card.Option, textType string) Block {
	opt := Block{"text": map[string]any{"type": textType, "text": o.Label}, "value": o.Value}
	if o.Description != "" {
		// Slack takes Markdown in a checkbox label but only plain text in
		// a description.
		opt["description"] = map[string]any{"type": "plain_text", "text": o.Description}
	}
	return opt
}

func setPlaceholder(el Block, placeholder string) {
	if placeholder != "" {
		el["placeholder"] = plainText(placeholder, false)
	}
}

// isDate reports whether s is a real YYYY-MM-DD date.
func isDate(s string) bool {
	if len(s) != len("2006-01-02") {
		return false
	}
	_, err := time.Parse("2006-01-02", s)
	return err == nil
}

// modalLabel cuts a modal title or button label to Slack's 24 characters,
// ending with an ellipsis. It does not split a character, and backs up out of
// a joined emoji, a skin tone, a flag or an accent rather than cut through
// it.
func modalLabel(s string) string {
	if textLen(s) <= modalLabelMax {
		return s
	}
	runes := []rune(s)
	n, cut := 0, 0
	for cut < len(runes) && n+utf16.RuneLen(runes[cut]) <= modalLabelMax-1 {
		n += utf16.RuneLen(runes[cut])
		cut++
	}
	for cut > 0 && cut < len(runes) && continuesCluster(runes, cut) {
		cut--
	}
	return string(runes[:cut]) + ellipsis
}

// continuesCluster reports whether the rune at i belongs to the same
// grapheme cluster as the rune before it.
func continuesCluster(runes []rune, i int) bool {
	r, prev := runes[i], runes[i-1]
	switch {
	case prev == '\u200d', r == '\u200d':
		return true
	case unicode.Is(unicode.Mn, r), unicode.Is(unicode.Me, r):
		return true
	case r >= 0xFE00 && r <= 0xFE0F, r >= 0x1F3FB && r <= 0x1F3FF, r >= 0xE0020 && r <= 0xE007F:
		return true
	case isRegionalIndicator(r) && isRegionalIndicator(prev):
		// Flags are pairs; count the indicators before r to find its pair.
		k := 0
		for j := i - 1; j >= 0 && isRegionalIndicator(runes[j]); j-- {
			k++
		}
		return k%2 == 1
	}
	return false
}

func isRegionalIndicator(r rune) bool { return r >= 0x1F1E6 && r <= 0x1F1FF }

const (
	modalLabelMax      = 24
	checkboxOptionsMax = 10
	menuOptionsMax     = 100
)
