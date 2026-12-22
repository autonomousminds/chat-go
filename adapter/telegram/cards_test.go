package telegram

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/card"
)

func TestRenderKeyboardWrapsRows(t *testing.T) {
	tests := []struct {
		count  int
		widths []int
	}{
		{1, []int{1}}, {7, []int{7}}, {8, []int{8}}, {9, []int{5, 4}},
		{11, []int{6, 5}}, {15, []int{8, 7}}, {16, []int{8, 8}}, {17, []int{6, 6, 5}},
		{19, []int{7, 6, 6}}, {24, []int{8, 8, 8}}, {25, []int{7, 6, 6, 6}},
	}
	for _, tt := range tests {
		ids := buttonIDs(tt.count)
		k := mustKeyboard(t, &card.Card{Children: []card.Child{actionsOf(ids)}})
		var widths []int
		var texts []string
		for _, row := range k.Rows {
			widths = append(widths, len(row))
			for _, b := range row {
				texts = append(texts, b.Text)
			}
		}
		if !slices.Equal(widths, tt.widths) || !slices.Equal(texts, ids) {
			t.Errorf("%d buttons: rows %v of %q", tt.count, widths, texts)
		}
	}
}

func TestRenderKeyboard(t *testing.T) {
	tests := []struct {
		name string
		card *card.Card
		want *InlineKeyboard
	}{
		{"no actions", &card.Card{Title: "Hi", Children: []card.Child{card.Text{Content: "body"}}}, nil},
		{
			"value and styles",
			&card.Card{Children: []card.Child{card.Actions{
				card.Button{ID: "approve", Label: "Approve", Value: "request-123", Style: card.Primary},
				card.Button{ID: "reject", Label: "Reject", Style: card.Danger},
				card.Button{ID: "later", Label: "Later", Disabled: true},
				card.LinkButton{Label: "Docs", URL: "https://example.com"},
			}}},
			&InlineKeyboard{Rows: [][]InlineButton{{
				{Text: "Approve", CallbackData: `chat:{"a":"approve","v":"request-123"}`, Style: "primary"},
				{Text: "Reject", CallbackData: `chat:{"a":"reject"}`, Style: "danger"},
				{Text: "Docs", URL: "https://example.com"},
			}}},
		},
		{
			"only buttons count toward a row",
			&card.Card{Children: []card.Child{append(actionsOf(buttonIDs(8)),
				card.Select{ID: "priority", Label: "Priority", Options: []card.Option{{Label: "High", Value: "high"}}},
				card.RadioSelect{ID: "plan", Label: "Plan", Options: []card.Option{{Label: "Pro", Value: "pro"}}},
			)}},
			keyboardOf(buttonIDs(8)),
		},
		{
			"empty actions, nested section",
			&card.Card{Children: []card.Child{actionsOf(nil), card.Section{actionsOf([]string{"b1"})}}},
			keyboardOf([]string{"b1"}),
		},
		{
			"blank labels",
			&card.Card{Children: []card.Child{card.Actions{card.Button{ID: "go"}, card.LinkButton{Label: " ", URL: "https://example.com"}}}},
			&InlineKeyboard{Rows: [][]InlineButton{{{Text: "go", CallbackData: `chat:{"a":"go"}`}, {Text: "https://example.com", URL: "https://example.com"}}}},
		},
	}
	for _, tt := range tests {
		got, err := RenderKeyboard(tt.card, func(s string) string { return s })
		if err != nil || !reflect.DeepEqual(got, tt.want) {
			t.Errorf("%s: got %+v, %v\nwant %+v", tt.name, got, err, tt.want)
		}
	}
}

func TestCardTablesAreCode(t *testing.T) {
	c := &card.Card{Title: "T", Children: []card.Child{
		card.Text{Content: "hey"},
		card.Table{Headers: []string{"Name"}, Rows: [][]string{{"Ada"}}},
		card.Section{card.Chart{Kind: card.Pie, Title: "Share", Segments: []card.Point{{Label: "a", Value: 1}}}},
		card.Text{Content: "bye"},
	}}
	b := newTestBot(t, Config{})
	if _, err := b.adapter.PostMessage(t.Context(), "telegram:-100", chat.CardMessage(c)); err != nil {
		t.Fatal(err)
	}
	text, entities, err := parseV2(b.api.callsTo("sendMessage")[0].JSON["text"].(string))
	if err != nil {
		t.Fatal(err)
	}
	var code []string
	for _, e := range entities {
		if e.kind == "pre" {
			code = append(code, e.text)
		}
	}
	if len(code) != 2 || !strings.Contains(code[0], "Name\n----\nAda") || !strings.Contains(code[1], "Label") || !strings.Contains(text, "T\nhey") || !strings.Contains(text, "Share") {
		t.Errorf("shows %q with %q", text, entities)
	}
}

func TestCallbackData(t *testing.T) {
	data, err := EncodeCallbackData("approve", "request-123")
	if err != nil || data != `chat:{"a":"approve","v":"request-123"}` {
		t.Fatalf("EncodeCallbackData = %q, %v", data, err)
	}
	decodes := []struct{ data, action, value string }{
		{data, "approve", "request-123"},
		{"", "telegram_callback", ""},
		{"chat:{not-json", "chat:{not-json", "chat:{not-json"},
		{"legacy_action", "legacy_action", "legacy_action"},
	}
	for _, tt := range decodes {
		if action, value := DecodeCallbackData(tt.data); action != tt.action || value != tt.value {
			t.Errorf("DecodeCallbackData(%q) = %q, %q", tt.data, action, value)
		}
	}

	// The limit is 64 bytes of UTF-8.
	if data, err := EncodeCallbackData(strings.Repeat("x", 51), ""); err != nil || len(data) != 64 {
		t.Errorf("64 bytes: %q, %v", data, err)
	}
	if data, err := EncodeCallbackData(strings.Repeat("é", 25), ""); err != nil || len(data) != 63 {
		t.Errorf("63 bytes: %q, %v", data, err)
	}
	for _, id := range []string{strings.Repeat("x", 52), strings.Repeat("é", 26)} {
		if _, err := EncodeCallbackData(id, ""); !errors.Is(err, ErrCallbackDataTooLong) {
			t.Errorf("%d bytes: error %v", len(id), err)
		}
	}
	if _, err := RenderKeyboard(&card.Card{Children: []card.Child{actionsOf([]string{strings.Repeat("x", 200)})}}, nil); !errors.Is(err, ErrCallbackDataTooLong) {
		t.Errorf("RenderKeyboard error %v", err)
	}
}

func mustKeyboard(t *testing.T, c *card.Card) *InlineKeyboard {
	t.Helper()
	k, err := RenderKeyboard(c, func(s string) string { return s })
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func buttonIDs(n int) []string {
	ids := make([]string, n)
	for i := range ids {
		ids[i] = fmt.Sprintf("b%d", i+1)
	}
	return ids
}

func actionsOf(ids []string) card.Actions {
	var a card.Actions
	for _, id := range ids {
		a = append(a, card.Button{ID: id, Label: id})
	}
	return a
}

func keyboardOf(ids []string) *InlineKeyboard {
	var row []InlineButton
	for _, id := range ids {
		row = append(row, InlineButton{Text: id, CallbackData: `chat:{"a":"` + id + `"}`})
	}
	return &InlineKeyboard{Rows: [][]InlineButton{row}}
}
