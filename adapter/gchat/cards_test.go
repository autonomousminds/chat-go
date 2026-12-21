package gchat

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/autonomousminds/chat-go/card"
)

func TestRenderCard(t *testing.T) {
	got := renderJSON(t, &card.Card{
		Title:    "Product",
		Subtitle: "On its way",
		ImageURL: "https://example.com/product.png",
		Children: []card.Child{
			card.Text{Content: "Regular text"},
			card.Text{Content: "Bold text", Style: card.Bold},
			card.Image{URL: "https://example.com/img.png", Alt: "My image"},
			card.Divider{},
			card.Actions{
				card.Button{ID: "approve", Label: "Approve", Style: card.Primary},
				card.Button{ID: "reject", Label: "Reject", Style: card.Danger, Value: "data-123", Disabled: true},
				card.LinkButton{Label: "View Docs", URL: "https://example.com/docs"},
			},
		},
	}, CardOptions{CardID: "c1"})
	want := `{"cardId":"c1","card":{` +
		`"header":{"title":"Product","subtitle":"On its way","imageUrl":"https://example.com/product.png","imageType":"SQUARE"},` +
		`"sections":[{"widgets":[` +
		`{"textParagraph":{"text":"Regular text"}},` +
		`{"textParagraph":{"text":"*Bold text*"}},` +
		`{"image":{"imageUrl":"https://example.com/img.png","altText":"My image"}},` +
		`{"divider":{}},` +
		`{"buttonList":{"buttons":[` +
		`{"text":"Approve","color":{"red":0.2,"green":0.5,"blue":0.9},"onClick":{"action":{"function":"approve","parameters":[{"key":"actionId","value":"approve"}]}}},` +
		`{"text":"Reject","color":{"red":0.9,"green":0.2,"blue":0.2},"disabled":true,"onClick":{"action":{"function":"reject","parameters":[{"key":"actionId","value":"reject"},{"key":"value","value":"data-123"}]}}},` +
		`{"text":"View Docs","onClick":{"openLink":{"url":"https://example.com/docs"}}}]}}]}]}}`
	if got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
}

func TestCardButtonsCallTheEndpoint(t *testing.T) {
	got := renderJSON(t, &card.Card{Children: []card.Child{card.Actions{
		card.Button{ID: "approve", Label: "Approve"},
		card.Select{ID: "priority", Label: "Priority", InitialOption: "normal", Options: []card.Option{
			{Label: "High", Value: "high", Description: "Urgent"}, {Label: "Normal", Value: "normal"},
		}},
		card.RadioSelect{ID: "status", Label: "Status", Options: []card.Option{{Label: "Open", Value: "open"}}},
	}}}, CardOptions{EndpointURL: "https://example.com/api/webhooks/gchat"})
	for _, want := range []string{
		`{"text":"Approve","onClick":{"action":{"function":"https://example.com/api/webhooks/gchat","parameters":[{"key":"actionId","value":"approve"}]}}}`,
		`{"selectionInput":{"name":"priority","label":"Priority","type":"DROPDOWN","items":[{"text":"High","value":"high"},{"text":"Normal","value":"normal","selected":true}],` +
			`"onChangeAction":{"function":"https://example.com/api/webhooks/gchat","parameters":[{"key":"actionId","value":"priority"}]}}}`,
		`{"selectionInput":{"name":"status","label":"Status","type":"RADIO_BUTTON","items":[{"text":"Open","value":"open"}],`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("card lacks\n%s\nin\n%s", want, got)
		}
	}
	// Button, then the selection inputs, in order.
	if a, s, r := strings.Index(got, `"Approve"`), strings.Index(got, `"priority"`), strings.Index(got, `"status"`); !(a < s && s < r) {
		t.Errorf("actions out of order: %s", got)
	}
}

func TestQuestionCardInputs(t *testing.T) {
	got := renderJSON(t, &card.Card{Children: []card.Child{
		card.TextInput{ID: "notes", Label: "Notes", Multiline: true, Placeholder: "Anything else?"},
		card.Actions{
			card.Checkboxes{ID: "days", Label: "Days", Options: []card.Option{{Label: "Mon", Value: "mon"}, {Label: "Tue", Value: "tue"}}, InitialOptions: []string{"tue"}},
			card.MultiSelect{ID: "tags", Label: "Tags", Options: []card.Option{{Label: "A", Value: "a"}}},
			card.Button{ID: "submit", Label: "Submit"},
		},
	}}, CardOptions{})
	for _, want := range []string{
		`"textInput":{"name":"notes","label":"Notes","type":"MULTIPLE_LINE","hintText":"Anything else?"}`,
		`"selectionInput":{"name":"days","label":"Days","type":"CHECK_BOX","items":[{"text":"Mon","value":"mon"},{"text":"Tue","value":"tue","selected":true}]`,
		`"selectionInput":{"name":"tags","label":"Tags","type":"MULTI_SELECT"`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("card lacks\n%s\nin\n%s", want, got)
		}
	}
}

func TestEmptyCardHasAWidget(t *testing.T) {
	got := renderJSON(t, &card.Card{}, CardOptions{})
	if got != `{"card":{"sections":[{"widgets":[{"textParagraph":{"text":""}}]}]}}` {
		t.Errorf("empty card: %s", got)
	}
}

func TestCardText(t *testing.T) {
	got := CardText(&card.Card{
		Title: "Order",
		Children: []card.Child{
			card.Text{Content: "Shipped"},
			card.Divider{},
			card.Fields{{Label: "Total", Value: "$50"}},
		},
	}, nil)
	for _, want := range []string{"*Order*", "Shipped", "---", "Total", "$50"} {
		if !strings.Contains(got, want) {
			t.Errorf("fallback text %q lacks %q", got, want)
		}
	}
}

func renderJSON(t *testing.T, c *card.Card, opts CardOptions) string {
	t.Helper()
	b, err := json.Marshal(RenderCard(c, opts))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
