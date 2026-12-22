package slack

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/autonomousminds/chat-go/card"
)

func TestModalToView(t *testing.T) {
	zero, ten := 0.0, 10.0
	m := &card.Modal{
		CallbackID:    "feedback_form",
		Title:         "Send Feedback",
		NotifyOnClose: true,
		Children: []card.ModalChild{
			card.TextInput{ID: "message", Label: "Your Feedback", Multiline: true, MaxLength: 500},
			card.DateInput{ID: "due", Label: "Due", InitialValue: "2026-02-30"},
			card.NumberInput{ID: "n", Label: "N", Min: &zero, Max: &ten},
			card.Checkboxes{ID: "c", Label: "C", Options: []card.Option{{Label: "*A*", Value: "a"}, {Label: "B", Value: "b"}}, InitialOptions: []string{"b"}},
			card.ExternalSelect{ID: "e", Label: "E", MinQueryLength: 2, InitialOption: &card.Option{Label: "X", Value: "x"}},
		},
	}
	view, err := ModalToView(m, `{"c":"ctx"}`, emoji())
	if err != nil {
		t.Fatal(err)
	}
	got, _ := json.Marshal(view)
	want := `{"blocks":[` +
		`{"block_id":"message","element":{"action_id":"message","max_length":500,"multiline":true,"type":"plain_text_input"},"label":{"text":"Your Feedback","type":"plain_text"},"optional":false,"type":"input"},` +
		`{"block_id":"due","element":{"action_id":"due","type":"datepicker"},"label":{"text":"Due","type":"plain_text"},"optional":false,"type":"input"},` +
		`{"block_id":"n","element":{"action_id":"n","is_decimal_allowed":false,"max_value":"10","min_value":"0","type":"number_input"},"label":{"text":"N","type":"plain_text"},"optional":false,"type":"input"},` +
		`{"block_id":"c","element":{"action_id":"c","initial_options":[{"text":{"text":"B","type":"mrkdwn"},"value":"b"}],"options":[{"text":{"text":"*A*","type":"mrkdwn"},"value":"a"},{"text":{"text":"B","type":"mrkdwn"},"value":"b"}],"type":"checkboxes"},"label":{"text":"C","type":"plain_text"},"optional":false,"type":"input"},` +
		`{"block_id":"e","element":{"action_id":"e","initial_option":{"text":{"text":"X","type":"plain_text"},"value":"x"},"min_query_length":2,"type":"external_select"},"label":{"text":"E","type":"plain_text"},"optional":false,"type":"input"}` +
		`],"callback_id":"feedback_form","close":{"text":"Cancel","type":"plain_text"},"notify_on_close":true,"private_metadata":"{\"c\":\"ctx\"}",` +
		`"submit":{"text":"Submit","type":"plain_text"},"title":{"text":"Send Feedback","type":"plain_text"},"type":"modal"}`
	if string(got) != want {
		t.Errorf("view\n got %s\nwant %s", got, want)
	}
}

func TestModalElements(t *testing.T) {
	options := []card.Option{{Label: "A", Value: "a"}, {Label: "B", Value: "b"}}
	tests := []struct {
		name  string
		child card.ModalChild
		want  string // the block as JSON
	}{
		{"menu", card.Select{ID: "s", Label: "S", Placeholder: "Pick", Options: options, InitialOption: "b", DispatchAction: true},
			`{"block_id":"s","dispatch_action":true,"element":{"action_id":"s","initial_option":` + optionB + `,"options":[` + optionA + `,` + optionB + `],"placeholder":{"text":"Pick","type":"plain_text"},"type":"static_select"},` + labelled("S")},
		{"menu for several", card.MultiSelect{ID: "m", Label: "M", Options: options, InitialOptions: []string{"a"}},
			`{"block_id":"m","element":{"action_id":"m","initial_options":[` + optionA + `],"options":[` + optionA + `,` + optionB + `],"type":"multi_static_select"},` + labelled("M")},
		{"radio buttons", card.RadioSelect{ID: "r", Label: "R", Options: options, InitialOption: "a"},
			`{"block_id":"r","element":{"action_id":"r","initial_option":` + markup(optionA) + `,"options":[` + markup(optionA) + `,` + markup(optionB) + `],"type":"radio_buttons"},` + labelled("R")},
		{"text with a value", card.TextInput{ID: "t", Label: "T", InitialValue: "draft"},
			`{"block_id":"t","element":{"action_id":"t","initial_value":"draft","multiline":false,"type":"plain_text_input"},` + labelled("T")},
		{"date with a value", card.DateInput{ID: "d", Label: "D", InitialValue: "2026-02-28"},
			`{"block_id":"d","element":{"action_id":"d","initial_date":"2026-02-28","type":"datepicker"},` + labelled("D")},
		{"text", card.Text{Content: "**Read** this"}, `{"text":{"text":"*Read* this","type":"mrkdwn"},"type":"section"}`},
		{"fields", card.Fields{{Label: "Env", Value: "prod"}}, `{"fields":[{"text":"*Env*\nprod","type":"mrkdwn"}],"type":"section"}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			view, err := ModalToView(&card.Modal{CallbackID: "x", Title: "X", Children: []card.ModalChild{tt.child}}, "", emoji())
			if err != nil {
				t.Fatal(err)
			}
			got, _ := json.Marshal(view["blocks"])
			if want := "[" + tt.want + "]"; string(got) != want {
				t.Errorf("block\n got %s\nwant %s", got, want)
			}
		})
	}
}

const (
	optionA = `{"text":{"text":"A","type":"plain_text"},"value":"a"}`
	optionB = `{"text":{"text":"B","type":"plain_text"},"value":"b"}`
)

// markup turns an option's plain label into mrkdwn, which radio buttons take.
func markup(option string) string { return strings.Replace(option, "plain_text", "mrkdwn", 1) }

// labelled is the end of a required input block with that label.
func labelled(label string) string {
	return `"label":{"text":"` + label + `","type":"plain_text"},"optional":false,"type":"input"}`
}

func TestModalToViewRejectsTooManyCheckboxes(t *testing.T) {
	opts := make([]card.Option, 11)
	m := &card.Modal{CallbackID: "x", Title: "X", Children: []card.ModalChild{card.Checkboxes{ID: "c", Options: opts}}}
	if _, err := ModalToView(m, "", emoji()); err == nil {
		t.Error("no error for 11 checkboxes")
	}
}

func TestModalLabel(t *testing.T) {
	tests := []struct{ in, want string }{
		{"Choose a project for your team", "Choose a project for yo…"},
		{strings.Repeat("t", 23) + "🚀", strings.Repeat("t", 23) + "…"},
		{strings.Repeat("s", 21) + "👩🏽‍💻 Send", strings.Repeat("s", 21) + "…"},
		{strings.Repeat("c", 21) + "🚀 Close", strings.Repeat("c", 21) + "🚀…"},
		{strings.Repeat("a", 22) + "🚀", strings.Repeat("a", 22) + "🚀"},
		{strings.Repeat("g", 19) + "🇩🇪🇫🇷", strings.Repeat("g", 19) + "🇩🇪…"},
		{strings.Repeat("e", 22) + "e\u0301 done", strings.Repeat("e", 22) + "…"},
		{strings.Repeat("h", 22) + "❤\ufe0f more", strings.Repeat("h", 22) + "…"},
		{strings.Repeat("f", 22) + "🇩🇪🇫🇷", strings.Repeat("f", 22) + "…"},
	}
	for _, tt := range tests {
		if got := modalLabel(tt.in); got != tt.want {
			t.Errorf("modalLabel(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestModalMetadata(t *testing.T) {
	tests := []struct {
		meta modalMetadata
		raw  string
	}{
		{modalMetadata{}, ""},
		{modalMetadata{ContextID: "ctx"}, `{"c":"ctx"}`},
		{modalMetadata{PrivateMetadata: "m"}, `{"m":"m"}`},
		{modalMetadata{ContextID: "ctx", PrivateMetadata: "m"}, `{"c":"ctx","m":"m"}`},
	}
	for _, tt := range tests {
		if got := tt.meta.encode(); got != tt.raw {
			t.Errorf("encode(%+v) = %q, want %q", tt.meta, got, tt.raw)
		}
		if got := decodeModalMetadata(tt.raw); got != tt.meta {
			t.Errorf("decode(%q) = %+v, want %+v", tt.raw, got, tt.meta)
		}
	}
	for _, raw := range []string{"plain-context", `{"other":1}`} {
		if got := decodeModalMetadata(raw); got != (modalMetadata{ContextID: raw}) {
			t.Errorf("decode(%q) = %+v, want it as a context ID", raw, got)
		}
	}
}
