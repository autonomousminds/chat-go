package card_test

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/autonomousminds/chat-go/card"
)

func TestCardJSONMatchesTypeScript(t *testing.T) {
	c := &card.Card{
		Title: "Order #1234",
		Children: []card.Child{
			card.Text{Content: "Hello", Style: card.Bold},
			card.Divider{},
			card.Fields{{Label: "Status", Value: "Paid"}},
			card.Actions{
				card.Button{ID: "approve", Label: "Approve", Style: card.Primary, Value: "1234"},
				card.Button{ID: "edit", Label: "Edit", OpensModal: true},
				card.LinkButton{Label: "Open", URL: "https://example.com"},
			},
		},
	}
	got, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"type":"card","title":"Order #1234","children":[` +
		`{"type":"text","content":"Hello","style":"bold"},` +
		`{"type":"divider"},` +
		`{"type":"fields","children":[{"type":"field","label":"Status","value":"Paid"}]},` +
		`{"type":"actions","children":[` +
		`{"type":"button","id":"approve","label":"Approve","value":"1234","style":"primary"},` +
		`{"type":"button","id":"edit","label":"Edit","actionType":"modal"},` +
		`{"type":"link-button","label":"Open","url":"https://example.com"}]}]}`
	if string(got) != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}

func TestCardJSONRoundTrip(t *testing.T) {
	least, initial := 1.0, 3.0
	cards := []*card.Card{
		{
			Title: "All", Subtitle: "elements", ImageURL: "https://example.com/i.png", Width: card.WidthFull,
			Children: []card.Child{
				card.Text{Content: "t", Color: card.ColorGood},
				card.Image{URL: "u", Alt: "a"},
				card.Section{card.Link{Label: "l", URL: "u"}, card.TextInput{ID: "n", Label: "Notes", Multiline: true}},
				card.Table{Headers: []string{"a", "b"}, Rows: [][]string{{"1", "2"}}, Align: []card.Alignment{card.AlignRight}},
				card.Chart{Title: "c", Kind: card.Bar, Categories: []string{"x"}, Series: []card.Series{{Name: "s", Data: []card.Point{{Label: "x", Value: 1.5}}}}},
				card.Chart{Title: "p", Kind: card.Pie, Segments: []card.Point{{Label: "a", Value: 2}}},
				card.Actions{
					card.Select{ID: "s", Label: "Pick", Options: []card.Option{{Label: "A", Value: "a", Description: "first"}}, InitialOption: "a"},
					card.Button{ID: "edit", Label: "Edit", OpensModal: true},
					card.Button{ID: "go", Label: "Go", Value: "1"},
					card.RadioSelect{ID: "r", Label: "One", Options: []card.Option{{Label: "B", Value: "b"}}},
				},
			},
		},
	}
	for _, c := range cards {
		data, err := json.Marshal(c)
		if err != nil {
			t.Fatal(err)
		}
		var back card.Card
		if err := json.Unmarshal(data, &back); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(c, &back) {
			t.Errorf("round trip changed the card\n got %#v\nwant %#v", back, *c)
		}
	}

	m := &card.Modal{
		CallbackID: "feedback", Title: "Feedback", SubmitLabel: "Send", NotifyOnClose: true,
		Children: []card.ModalChild{
			card.TextInput{ID: "t", Label: "T"},
			card.DateInput{ID: "d", Label: "D", InitialValue: "2026-12-21"},
			card.NumberInput{ID: "n", Label: "N", Min: &least, InitialValue: &initial},
			card.ExternalSelect{ID: "e", Label: "E", InitialOption: &card.Option{Label: "X", Value: "x"}, MinQueryLength: 2},
			card.Checkboxes{ID: "c", Label: "C", Options: []card.Option{{Label: "A", Value: "a"}}, InitialOptions: []string{"a"}},
			card.MultiSelect{ID: "m", Label: "M", Options: []card.Option{{Label: "A", Value: "a"}}, MaxSelectedItems: 2},
			card.Text{Content: "hi"},
			card.Fields{{Label: "k", Value: "v"}},
		},
	}
	data, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	var back card.Modal
	if err := json.Unmarshal(data, &back); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(m, &back) {
		t.Errorf("modal round trip changed it\n got %#v\nwant %#v", back, *m)
	}
}

func TestUnknownElementsAreDropped(t *testing.T) {
	var c card.Card
	err := json.Unmarshal([]byte(`{"type":"card","children":[{"type":"hologram"},{"type":"hologram","id":7,"label":{"en":"x"},"options":"all"},{"type":"text","content":"kept"}]}`), &c)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Children) != 1 || c.Children[0] != (card.Text{Content: "kept"}) {
		t.Errorf("got %#v", c.Children)
	}
}

func TestFallbackText(t *testing.T) {
	tests := []struct {
		name string
		card *card.Card
		want string
	}{
		{"title and text", &card.Card{Title: "Hi", Subtitle: "sub", Children: []card.Child{card.Text{Content: "body"}}}, "**Hi**\nsub\nbody"},
		{"text input contributes its label", &card.Card{Title: "Feedback", Children: []card.Child{card.TextInput{ID: "notes", Label: "Notes"}}}, "**Feedback**\nNotes"},
		{"actions and images are left out", &card.Card{Children: []card.Child{card.Image{URL: "u"}, card.Actions{card.Button{ID: "b", Label: "B"}}, card.Text{Content: "x"}}}, "x"},
		{"fields and links", &card.Card{Children: []card.Child{card.Fields{{Label: "A", Value: "1"}, {Label: "B", Value: "2"}}, card.Link{Label: "Docs", URL: "https://d"}}}, "A: 1\nB: 2\nDocs (https://d)"},
		{"section", &card.Card{Children: []card.Child{card.Section{card.TextInput{ID: "n", Label: "Notes"}}}}, "Notes"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := card.FallbackText(tt.card); got != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestChartFallbackText(t *testing.T) {
	pie := card.ChartFallbackText(card.Chart{Title: "Candy Bars", Kind: card.Pie, Segments: []card.Point{{Label: "Kit Kat", Value: 45}, {Label: "Twix", Value: 28}}})
	for _, s := range []string{"Candy Bars", "Kit Kat | 45", "Twix"} {
		if !strings.Contains(pie, s) {
			t.Errorf("pie fallback %q lacks %q", pie, s)
		}
	}
	area := card.ChartFallbackText(card.Chart{
		Title: "DAU", Kind: card.Area, Categories: []string{"Mon", "Tue"}, XLabel: "Day",
		Series: []card.Series{
			{Name: "Web", Data: []card.Point{{Label: "Mon", Value: 100}, {Label: "Tue", Value: 110}}},
			{Name: "Mobile", Data: []card.Point{{Label: "Tue", Value: 60}, {Label: "Mon", Value: 50}}},
		},
	})
	want := "DAU\nDay | Web | Mobile\n----|-----|-------\nMon | 100 | 50\nTue | 110 | 60"
	if area != want {
		t.Errorf("got\n%s\nwant\n%s", area, want)
	}
}

func TestJSONHasNoNullArrays(t *testing.T) {
	c := card.Card{Children: []card.Child{
		card.Table{Rows: [][]string{nil}},
		card.Chart{Kind: card.Pie},
		card.Chart{Kind: card.Line, Series: []card.Series{{Name: "s"}}},
		card.Actions{card.Select{ID: "s", Label: "S"}},
	}}
	got, err := json.Marshal(c) // by value: the encoding must not depend on it
	if err != nil {
		t.Fatal(err)
	}
	want := `{"type":"card","children":[` +
		`{"type":"table","headers":[],"rows":[[]]},` +
		`{"type":"chart","title":"","chart":{"type":"pie","segments":[]}},` +
		`{"type":"chart","title":"","chart":{"type":"line","categories":[],"series":[{"name":"s","data":[]}]}},` +
		`{"type":"actions","children":[{"type":"select","id":"s","label":"S","options":[]}]}]}`
	if string(got) != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}

func TestInvalidElements(t *testing.T) {
	if _, err := json.Marshal(&card.Card{Children: []card.Child{nil}}); err == nil {
		t.Error("a nil element was encoded")
	}
	var m card.Modal
	for _, data := range []string{
		`{"type":"card","children":[]}`,
		`{"type":"modal","children":[{"type":"number_input","initialValue":"three"}]}`,
	} {
		if err := json.Unmarshal([]byte(data), &m); err == nil {
			t.Errorf("%s was decoded", data)
		}
	}
}
