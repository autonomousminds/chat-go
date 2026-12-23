package slack

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"time"
	"unicode"
	"unicode/utf16"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/card"
	"github.com/autonomousminds/chat-go/internal/insist"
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
		blocks = append(blocks, b...)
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
		"title":       plainText(modalLabel(r.convertEmoji(m.Title)), false),
		"submit":      plainText(modalLabel(r.convertEmoji(submit)), false),
		"close":       plainText(modalLabel(r.convertEmoji(closeLabel)), false),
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

// modalContextTTL is how long an open modal can be updated without losing its
// context, which the Chat keeps for as long.
const modalContextTTL = 24 * time.Hour

func modalContextKey(viewID string) string { return "slack:modal-context:" + viewID }

// saveModalContext remembers the context ID of an open modal. An update
// replaces all of a view, and Slack has no method that reads one.
func (a *Adapter) saveModalContext(ctx context.Context, viewID, contextID string) error {
	host, err := a.hostOf()
	if err != nil {
		return err
	}
	raw, err := json.Marshal(contextID)
	if err != nil {
		return err
	}
	// The modal is open by now, so its opening can't be tried again.
	retrying := func(err error) {
		host.Logger().WarnContext(ctx, "slack: trying to save a modal's context again", "error", err)
	}
	_, err = insist.On(ctx, retrying, func() (struct{}, error) {
		return struct{}{}, host.State().Set(ctx, modalContextKey(viewID), raw, modalContextTTL)
	})
	if err != nil {
		return fmt.Errorf("slack: saving the context of modal %s: %w", viewID, err)
	}
	return nil
}

// modalContext returns the context ID of an open modal, or "" when there is
// none.
func (a *Adapter) modalContext(ctx context.Context, viewID string) (string, error) {
	host, err := a.hostOf()
	if err != nil {
		return "", err
	}
	raw, err := host.State().Get(ctx, modalContextKey(viewID))
	if err != nil || raw == nil {
		return "", err
	}
	var contextID string
	if err := json.Unmarshal(raw, &contextID); err != nil {
		return "", fmt.Errorf("slack: decoding the context of modal %s: %w", viewID, err)
	}
	return contextID, nil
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

func (r *blockRenderer) modalChild(child card.ModalChild) ([]Block, error) {
	switch c := child.(type) {
	case card.TextInput:
		el := Block{"type": "plain_text_input", "action_id": c.ID, "multiline": c.Multiline}
		r.setPlaceholder(el, c.Placeholder)
		if c.InitialValue != "" {
			el["initial_value"] = c.InitialValue
		}
		if c.MaxLength > 0 {
			el["max_length"] = c.MaxLength
		}
		return r.input(c.ID, c.Label, c.Optional, false, el), nil
	case card.DateInput:
		el := Block{"type": "datepicker", "action_id": c.ID}
		r.setPlaceholder(el, c.Placeholder)
		if isDate(c.InitialValue) {
			el["initial_date"] = c.InitialValue
		}
		return r.input(c.ID, c.Label, c.Optional, false, el), nil
	case card.NumberInput:
		el := Block{"type": "number_input", "action_id": c.ID, "is_decimal_allowed": c.Decimal}
		r.setPlaceholder(el, c.Placeholder)
		for key, v := range map[string]*float64{"initial_value": c.InitialValue, "min_value": c.Min, "max_value": c.Max} {
			if v != nil {
				el[key] = strconv.FormatFloat(*v, 'f', -1, 64)
			}
		}
		return r.input(c.ID, c.Label, c.Optional, false, el), nil
	case card.Select:
		el, err := r.staticSelect(c)
		if err != nil {
			return nil, err
		}
		return r.input(c.ID, c.Label, c.Optional, c.DispatchAction, el), nil
	case card.Checkboxes:
		el, err := r.checkboxes(c)
		if err != nil {
			return nil, err
		}
		return r.input(c.ID, c.Label, c.Optional, c.DispatchAction, el), nil
	case card.MultiSelect:
		el, err := r.multiSelect(c)
		if err != nil {
			return nil, err
		}
		return r.input(c.ID, c.Label, c.Optional, c.DispatchAction, el), nil
	case card.ExternalSelect:
		el := Block{"type": "external_select", "action_id": c.ID}
		r.setPlaceholder(el, c.Placeholder)
		if c.MinQueryLength > 0 {
			el["min_query_length"] = c.MinQueryLength
		}
		if c.InitialOption != nil {
			el["initial_option"] = r.option(*c.InitialOption, "plain_text", "plain_text")
		}
		return r.input(c.ID, c.Label, c.Optional, false, el), nil
	case card.RadioSelect:
		return r.input(c.ID, c.Label, c.Optional, c.DispatchAction, r.radioButtons(c, "plain_text")), nil
	case card.Text:
		return r.text(c), nil
	case card.Fields:
		return r.fields(c), nil
	}
	return nil, fmt.Errorf("unsupported modal element %T", child)
}

func (r *blockRenderer) input(id, label string, optional, dispatch bool, element Block) []Block {
	b := Block{
		"type":     "input",
		"block_id": id,
		"optional": optional,
		"label":    plainText(truncate(r.convertEmoji(label), inputLabelMax), false),
		"element":  element,
	}
	if dispatch {
		b["dispatch_action"] = true
	}
	return []Block{b}
}

func (r *blockRenderer) setPlaceholder(el Block, placeholder string) {
	if placeholder != "" {
		el["placeholder"] = plainText(truncate(r.convertEmoji(placeholder), placeholderMax), false)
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

const modalLabelMax = 24
