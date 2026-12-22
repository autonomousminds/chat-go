package teams

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/card"
)

func TestCardToAdaptiveCardStructure(t *testing.T) {
	got := render(t, &card.Card{
		Title:    "Order #1234",
		Subtitle: "Status update",
		ImageURL: "https://example.com/hero.png",
		Children: []card.Child{
			card.Text{Content: "Muted", Style: card.Muted, Color: card.ColorGood},
			card.Fields{{Label: "Total", Value: "$50"}},
			card.Image{URL: "https://example.com/a.png"},
			card.Divider{},
			card.Link{Label: "Docs", URL: "https://example.com/docs"},
			card.Actions{
				card.Button{ID: "approve", Label: "Approve", Style: card.Primary, Value: "1", Tooltip: "Ship it"},
				card.Button{ID: "form", Label: "Open", OpensModal: true},
				card.LinkButton{Label: "View", URL: "https://example.com", Style: card.Danger},
			},
		},
	})
	want := `{"$schema":"http://adaptivecards.io/schemas/adaptive-card.json",` +
		`"actions":[` +
		`{"data":{"actionId":"approve","value":"1"},"style":"positive","title":"Approve","tooltip":"Ship it","type":"Action.Submit"},` +
		`{"associatedInputs":"none","data":{"actionId":"form","msteams":{"type":"task/fetch"}},"title":"Open","type":"Action.Submit"},` +
		`{"style":"destructive","title":"View","type":"Action.OpenUrl","url":"https://example.com"}],` +
		`"body":[` +
		`{"size":"Large","text":"Order #1234","type":"TextBlock","weight":"Bolder","wrap":true},` +
		`{"isSubtle":true,"text":"Status update","type":"TextBlock","wrap":true},` +
		`{"size":"Stretch","type":"Image","url":"https://example.com/hero.png"},` +
		`{"color":"Good","isSubtle":true,"text":"Muted","type":"TextBlock","wrap":true},` +
		`{"facts":[{"title":"Total","value":"$50"}],"type":"FactSet"},` +
		`{"altText":"Image","size":"Auto","type":"Image","url":"https://example.com/a.png"},` +
		`{"items":[],"separator":true,"type":"Container"},` +
		`{"text":"[Docs](https://example.com/docs)","type":"TextBlock","wrap":true}],` +
		`"type":"AdaptiveCard","version":"1.5"}`
	if got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
}

func TestCardButtonPlacement(t *testing.T) {
	radio := card.RadioSelect{ID: "status", Label: "Status", Options: []card.Option{{Label: "On", Value: "on"}}}
	tests := []struct {
		name        string
		children    []card.Child
		wantBody    []string
		wantActions int
	}{
		{
			name: "trailing buttons stay in the action bar",
			children: []card.Child{
				card.Text{Content: "Deploy?"},
				card.Actions{card.Button{ID: "approve", Label: "Approve"}},
				card.Actions{card.Button{ID: "deny", Label: "Deny"}},
			},
			wantBody: []string{"TextBlock"}, wantActions: 2,
		},
		{
			name: "content after a button draws every group in place",
			children: []card.Child{
				card.Text{Content: "Goal 1"},
				card.Actions{card.Button{ID: "on", Label: "On track", Value: "g1"}},
				card.Divider{},
				card.Text{Content: "Goal 2"},
				card.Actions{card.Button{ID: "on", Label: "On track", Value: "g2"}},
			},
			wantBody: []string{"TextBlock", "ActionSet", "Container", "TextBlock", "ActionSet"},
		},
		{
			name: "an input after a button counts as content",
			children: []card.Child{
				card.Actions{card.Button{ID: "go", Label: "Go"}},
				card.Actions{radio},
			},
			wantBody: []string{"ActionSet", "Input.ChoiceSet"}, wantActions: 1, // the added Submit
		},
		{
			name: "an empty section after a button is not content",
			children: []card.Child{
				card.Actions{card.Button{ID: "go", Label: "Go"}},
				card.Section{},
			},
			wantBody: []string{}, wantActions: 1,
		},
		{
			name: "several groups of inputs share one added Submit",
			children: []card.Child{
				card.Actions{radio},
				card.Actions{card.Select{ID: "s", Label: "S", Options: []card.Option{{Label: "A", Value: "a"}}}},
			},
			wantBody: []string{"Input.ChoiceSet", "Input.ChoiceSet"}, wantActions: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ac, err := CardToAdaptiveCard(&card.Card{Children: tt.children}, nil)
			if err != nil {
				t.Fatal(err)
			}
			var types []string
			for _, e := range ac["body"].([]Object) {
				types = append(types, e["type"].(string))
			}
			if types == nil {
				types = []string{}
			}
			if !reflect.DeepEqual(types, tt.wantBody) {
				t.Errorf("body = %v, want %v", types, tt.wantBody)
			}
			actions, _ := ac["actions"].([]Object)
			if len(actions) != tt.wantActions {
				t.Errorf("actions = %v, want %d", actions, tt.wantActions)
			}
		})
	}
}

// A card with selects gets a Submit button only if none of its own submits them.
func TestCardAutoSubmit(t *testing.T) {
	choice := card.Actions{card.RadioSelect{ID: "choice", Options: []card.Option{{Label: "A", Value: "a"}}}}
	for _, tc := range []struct {
		name     string
		children []card.Child
		want     []string // the action IDs of the action bar
	}{
		{"no button", []card.Child{choice}, []string{AutoSubmitActionID}},
		{"only a link", []card.Child{choice, card.Actions{card.LinkButton{Label: "Docs", URL: "https://example.com"}}}, []string{AutoSubmitActionID, ""}},
		{"a button in another row", []card.Child{choice, card.TextInput{ID: "other"}, card.Actions{card.Button{ID: "send", Label: "Send"}}}, []string{"send"}},
		{"only a dialog", []card.Child{choice, card.Actions{card.Button{ID: "open", Label: "Open", OpensModal: true}}}, []string{AutoSubmitActionID, "open"}},
		{"a button in a section", []card.Child{choice, card.Section{card.Actions{card.Button{ID: "send", Label: "Send"}}}}, []string{"send"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ac, err := CardToAdaptiveCard(&card.Card{Children: tc.children}, nil)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, action := range ac["actions"].([]Object) {
				data, _ := action["data"].(Object)
				id, _ := data["actionId"].(string)
				got = append(got, id)
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("actions = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestCardSelectCannotUseAButtonsKey(t *testing.T) {
	plain, valued := card.Button{ID: "send", Label: "Send"}, card.Button{ID: "send", Label: "Send", Value: "1"}
	for _, tc := range []struct {
		id      string
		button  card.Button
		refused bool
	}{{"value", valued, true}, {"value", plain, false}, {"actionId", plain, true}, {"risk", valued, false}} {
		menu := card.MultiSelect{ID: tc.id, Options: []card.Option{{Label: "A", Value: "a"}}}
		children := []card.Child{card.Section{card.Actions{menu}}, card.Actions{tc.button}}
		if _, err := CardToAdaptiveCard(&card.Card{Children: children}, nil); (err != nil) != tc.refused {
			t.Errorf("select %q beside a button with the value %q: error %v", tc.id, tc.button.Value, err)
		}
	}
}

func TestCardTable(t *testing.T) {
	tests := []struct {
		name  string
		table card.Table
		want  string
	}{
		{
			name:  "headers, widths and alignment",
			table: card.Table{Headers: []string{"Name", "Score"}, Rows: [][]string{{"Alice", "98"}, {"Bob"}}, Widths: []int{2, 0}, Align: []card.Alignment{"", card.AlignRight}},
			want: `[{"columns":[{"width":2},{"horizontalCellContentAlignment":"Right","width":1}],"firstRowAsHeaders":true,"rows":[` +
				`{"cells":[{"items":[{"text":"Name","type":"TextBlock","weight":"Bolder","wrap":true}],"type":"TableCell"},{"items":[{"text":"Score","type":"TextBlock","weight":"Bolder","wrap":true}],"type":"TableCell"}],"type":"TableRow"},` +
				`{"cells":[{"items":[{"text":"Alice","type":"TextBlock","wrap":true}],"type":"TableCell"},{"items":[{"text":"98","type":"TextBlock","wrap":true}],"type":"TableCell"}],"type":"TableRow"},` +
				`{"cells":[{"items":[{"text":"Bob","type":"TextBlock","wrap":true}],"type":"TableCell"},{"items":[{"text":"","type":"TextBlock","wrap":true}],"type":"TableCell"}],"type":"TableRow"}],` +
				`"showGridLines":true,"type":"Table"}]`,
		},
		{
			name:  "headerless, no grid lines, styled",
			table: card.Table{Rows: [][]string{{"x"}}, HideGridLines: true, GridStyle: card.GridAccent, VerticalAlign: card.AlignBottom},
			want: `[{"columns":[{"width":1}],"firstRowAsHeaders":false,"gridStyle":"accent","rows":[{"cells":[{"items":[{"text":"x","type":"TextBlock","wrap":true}],"type":"TableCell"}],"type":"TableRow"}],` +
				`"showGridLines":false,"type":"Table","verticalCellContentAlignment":"Bottom"}]`,
		},
		{name: "no columns", table: card.Table{}, want: `[]`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ac, err := CardToAdaptiveCard(&card.Card{Children: []card.Child{tt.table}}, nil)
			if err != nil {
				t.Fatal(err)
			}
			if got := mustJSON(t, ac["body"]); got != tt.want {
				t.Errorf("got\n%s\nwant\n%s", got, tt.want)
			}
		})
	}
}

// Teams joins lines that only one line break keeps apart, except in a list.
func TestCardTextKeepsItsLines(t *testing.T) {
	tests := []struct{ in, want string }{
		{"one", "one"},
		{"one\ntwo\r\nthree", "one\n\ntwo\n\nthree"},
		{"one\n\ntwo\n", "one\n\ntwo\n"},
		{"Items:\n- a\n  more\n- b\nEnd", "Items:\n\n- a\n  more\n- b\n\nEnd"},
		{"See [Deployment\nlogs](https://x.y)\nnow", "See [Deployment\nlogs](https://x.y)\n\nnow"},
		{"**a\nb\nc**\n**d**\ne", "**a\nb\nc**\n\n**d**\n\ne"},
		{"1. a\n2. b\n\ntext\n  indented", "1. a\n2. b\n\ntext\n\n  indented"},
	}
	for _, tt := range tests {
		c, err := CardToAdaptiveCard(&card.Card{Children: []card.Child{
			card.Text{Content: tt.in}, card.Fields{{Label: "Note", Value: tt.in}},
		}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		body := c["body"].([]Object)
		fact := body[1]["facts"].([]Object)[0]
		if body[0]["text"] != tt.want || fact["value"] != tt.want {
			t.Errorf("%q is drawn as %q, and in a field as %q, want %q", tt.in, body[0]["text"], fact["value"], tt.want)
		}
	}
}

func TestCardTextInput(t *testing.T) {
	got := render(t, &card.Card{Children: []card.Child{
		card.TextInput{ID: "comment", Label: "Comment {{emoji:wave}}", Multiline: true, Placeholder: "Say", MaxLength: 200, InitialValue: "hi"},
	}})
	if !strings.Contains(got, `{"id":"comment","isMultiline":true,"isRequired":true,"label":"Comment 👋","maxLength":200,"placeholder":"Say","type":"Input.Text","value":"hi"}`) {
		t.Errorf("got %s", got)
	}
	if _, err := CardToAdaptiveCard(&card.Card{Children: []card.Child{card.TextInput{ID: "value", Label: "V"}}}, nil); err == nil {
		t.Error("a TextInput with a reserved ID was accepted")
	}
}

func TestCardSummary(t *testing.T) {
	c := &card.Card{Title: "Order", Subtitle: "Shipped", Children: []card.Child{
		card.Text{Content: "On its way {{emoji:rocket}}"},
		card.Fields{{Label: "ETA", Value: "Monday"}},
		card.Actions{card.Button{ID: "x", Label: "Track"}},
	}}
	want := "Order\n\nShipped\n\nOn its way 🚀\n\nETA: Monday"
	if got := cardSummary(c, chat.NewEmojiResolver(nil)); got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestCardInputValues(t *testing.T) {
	data := map[string]any{"actionId": "a", "value": "v", "msteams": map[string]any{}, "name": "Ann", "age": 42.0, "flag": true}
	got := cardInputValues(data, buttonSubmitKeys)
	want := map[string]string{"name": "Ann", "age": "42"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("button inputs = %v, want %v", got, want)
	}
	if got := cardInputValues(map[string]any{"actionId": AutoSubmitActionID, "value": "x"}, autoSubmitKeys); got["value"] != "x" {
		t.Errorf("auto-submit inputs = %v; an input named value must be kept", got)
	}
}

func render(t *testing.T, c *card.Card) string {
	t.Helper()
	ac, err := CardToAdaptiveCard(c, nil)
	if err != nil {
		t.Fatal(err)
	}
	return mustJSON(t, ac)
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestFileTypeMIME(t *testing.T) {
	const unknown = "application/octet-stream"
	tests := []struct{ name, fileType, want string }{
		{"", "pdf", "application/pdf"},
		{"", ".PNG", "image/png"},
		{"plan.docx", "", "application/vnd.openxmlformats-officedocument.wordprocessingml.document"},
		{"photo.jpg", "png", "image/png"},
		{"", "nosuchtype", unknown},
		{"README", "", unknown},
	}
	for _, tt := range tests {
		if got := fileMIMEType(tt.name, tt.fileType); got != tt.want {
			t.Errorf("fileMIMEType(%q, %q) = %q, want %q", tt.name, tt.fileType, got, tt.want)
		}
	}
}

func TestEmojiPlaceholdersInEveryLabel(t *testing.T) {
	const rocket = "{{emoji:rocket}}"
	c, err := CardToAdaptiveCard(&card.Card{Children: []card.Child{
		card.Image{URL: "https://example.com/i.png", Alt: rocket},
		card.TextInput{ID: "t", Placeholder: rocket},
		card.Actions{card.Select{ID: "s", Placeholder: rocket, Options: []card.Option{{Label: rocket, Value: "a"}}}},
	}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	dialog := modalResponse(&card.Modal{Title: rocket, SubmitLabel: rocket, Children: []card.ModalChild{
		card.DateInput{ID: "d", Placeholder: rocket},
	}}, "", chat.NewEmojiResolver(nil))
	for _, o := range []Object{c, dialog} {
		raw, err := json.Marshal(o)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), "{{emoji") || !strings.Contains(string(raw), "🚀") {
			t.Errorf("a placeholder is left: %s", raw)
		}
	}
}

func TestDisabledButtonCannotBePressed(t *testing.T) {
	ac, err := CardToAdaptiveCard(&card.Card{Children: []card.Child{card.Actions{
		card.Button{ID: "approve", Label: "Approve", Disabled: true},
		card.Button{ID: "open", Label: "Open", Disabled: true, OpensModal: true},
		card.Select{ID: "why", Label: "Why", Options: []card.Option{{Label: "A", Value: "a"}}},
	}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	body := ac["body"].([]Object)
	if len(body) != 3 || body[0]["text"] != "Approve" || body[1]["text"] != "Open" {
		t.Errorf("body = %v, want the two labels and the select", body)
	}
	// Neither button can send the select, so the card has its own Submit.
	actions := ac["actions"].([]Object)
	if len(actions) != 1 || actions[0]["title"] != "Submit" {
		t.Errorf("actions = %v, want only the added Submit", actions)
	}
}
