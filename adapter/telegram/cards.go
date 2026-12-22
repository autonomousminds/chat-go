package telegram

import (
	"fmt"
	"strings"

	"github.com/autonomousminds/chat-go/card"
	"github.com/autonomousminds/chat-go/internal/callback"
)

const (
	// callbackDataLimit is the most bytes of a button's callback data.
	callbackDataLimit = 64
	// maxButtonsPerRow is how many buttons Telegram shows in one keyboard
	// row; it drops the rest, so longer rows are wrapped.
	maxButtonsPerRow = 8
)

// RenderKeyboard returns the inline keyboard of a card's buttons and link
// buttons, one row (or more, when wrapped) per Actions element, or nil when
// the card has none. The rest of the card is sent as the message text.
func RenderKeyboard(c *card.Card, unicode func(string) string) (*InlineKeyboard, error) {
	var rows [][]InlineButton
	if err := keyboardRows(c.Children, unicode, &rows); err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}
	return &InlineKeyboard{Rows: rows}, nil
}

// cardMarkdown renders the text of a card as Markdown. Tables become code
// blocks: read as Markdown, the rule under the header of one with a single
// column would make a heading of the text above it.
func cardMarkdown(c *card.Card) string {
	shown := *c
	shown.Children = fenceTables(c.Children)
	return card.FallbackText(&shown)
}

func fenceTables(children []card.Child) []card.Child {
	out := make([]card.Child, len(children))
	for i, child := range children {
		switch c := child.(type) {
		case card.Table:
			child = card.Text{Content: codeBlock(card.ChildFallbackText(c), "")}
		case card.Chart:
			title := c.Title
			c.Title = ""
			table := strings.TrimPrefix(card.ChartFallbackText(c), "\n")
			child = card.Text{Content: strings.TrimPrefix(title+"\n", "\n") + codeBlock(table, "")}
		case card.Section:
			child = card.Section(fenceTables(c))
		}
		out[i] = child
	}
	return out
}

func keyboardRows(children []card.Child, unicode func(string) string, rows *[][]InlineButton) error {
	for _, child := range children {
		switch c := child.(type) {
		case card.Actions:
			var row []InlineButton
			for _, action := range c {
				switch a := action.(type) {
				case card.Button:
					if a.Disabled {
						continue // Telegram would let it be pressed
					}
					data, err := EncodeCallbackData(a.ID, a.Value)
					if err != nil {
						return err
					}
					row = append(row, InlineButton{Text: buttonText(unicode(a.Label), a.ID), CallbackData: data, Style: buttonStyle(a.Style)})
				case card.LinkButton:
					row = append(row, InlineButton{Text: buttonText(unicode(a.Label), a.URL), URL: a.URL, Style: buttonStyle(a.Style)})
				}
			}
			*rows = append(*rows, wrapRow(row)...)
		case card.Section:
			if err := keyboardRows(c, unicode, rows); err != nil {
				return err
			}
		}
	}
	return nil
}

// buttonText returns a button's label, or other when it is blank, which
// Telegram refuses.
func buttonText(label, other string) string {
	if strings.TrimSpace(label) == "" {
		return other
	}
	return label
}

func buttonStyle(s card.ButtonStyle) string {
	if s == card.Primary || s == card.Danger {
		return string(s)
	}
	return ""
}

// wrapRow splits buttons into the fewest rows within Telegram's limit,
// keeping their widths within one of each other (11 buttons make 6 + 5).
func wrapRow(buttons []InlineButton) [][]InlineButton {
	var rows [][]InlineButton
	count := (len(buttons) + maxButtonsPerRow - 1) / maxButtonsPerRow
	for remaining := count; remaining > 0; remaining-- {
		size := (len(buttons) + remaining - 1) / remaining
		rows = append(rows, buttons[:size])
		buttons = buttons[size:]
	}
	return rows
}

// EncodeCallbackData encodes a button's action ID and value as callback
// data. It returns ErrCallbackDataTooLong when the result is over
// Telegram's 64-byte limit.
func EncodeCallbackData(actionID, value string) (string, error) {
	data := callback.Encode(actionID, value)
	if len(data) > callbackDataLimit {
		return "", fmt.Errorf("%w: action %q encodes to %d bytes", ErrCallbackDataTooLong, actionID, len(data))
	}
	return data, nil
}

// DecodeCallbackData returns the action ID and value of a button's
// callback data. Data the adapter did not encode is returned as both;
// empty data has the action ID "telegram_callback".
func DecodeCallbackData(data string) (actionID, value string) {
	actionID, value, _ = callback.Decode(data, "telegram_callback")
	return actionID, value
}
