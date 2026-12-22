package discord

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/card"
	"github.com/autonomousminds/chat-go/markdown"
)

func TestCardAsEmbed(t *testing.T) {
	got := renderJSON(t, &card.Card{
		Title:    "Order {{emoji:wave}}",
		Subtitle: "Status",
		ImageURL: "https://example.com/hero.png",
		Children: []card.Child{
			card.Text{Content: "Shipped", Style: card.Bold},
			card.Text{Content: "quietly", Style: card.Muted},
			card.Divider{},
			card.Fields{{Label: "Total", Value: "$50"}},
			card.Link{Label: "Docs", URL: "https://example.com/docs"},
			card.Actions{
				card.Button{ID: "approve", Label: "Approve", Style: card.Primary},
				card.Button{ID: "reject", Label: "Reject", Style: card.Danger, Value: "order-1", Disabled: true},
				card.Select{ID: "ignored", Label: "Not in embeds", Options: []card.Option{{Label: "A", Value: "a"}}},
				card.LinkButton{Label: "View", URL: "https://example.com"},
			},
		},
	}, ContentEmbeds)
	want := `{"embeds":[{"title":"Order 👋","description":"Status\n\n**Shipped**\n\n*quietly*\n\n───────────\n\n[Docs](https://example.com/docs)",` +
		`"color":5793266,"image":{"url":"https://example.com/hero.png"},"fields":[{"name":"Total","value":"$50","inline":true}]}],` +
		`"components":[{"type":1,"components":[` +
		`{"type":2,"style":1,"label":"Approve","custom_id":"approve"},` +
		`{"type":2,"style":4,"label":"Reject","custom_id":"reject\norder-1","disabled":true},` +
		`{"type":2,"style":5,"label":"View","url":"https://example.com"}]}]}`
	if got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
}

func TestCardTextThatDiscordWouldShowLiterally(t *testing.T) {
	c := &card.Card{Children: []card.Child{
		card.Link{Label: "https://x.dev", URL: "https://x.dev"},
		card.Link{Label: "Docs", URL: "https://x.dev/a b)"},
		card.Text{Content: "Updated today\n", Style: card.Muted},
		card.Text{Content: " Done ", Style: card.Bold},
		card.Fields{{Value: "no label"}},
	}}
	p, err := RenderCard(c, ContentComponentsV2, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"https://x.dev", "[Docs](https://x.dev/a%20b%29)", "*Updated today*", "**Done**", "no label"}
	for i, shown := range p.Components[0].Components {
		if shown.Content != want[i] {
			t.Errorf("shown as %q, want %q", shown.Content, want[i])
		}
	}
}

func TestCardTablesShowEmoji(t *testing.T) {
	c := &card.Card{Children: []card.Child{card.Table{Headers: []string{"Step"}, Rows: [][]string{{"{{emoji:wave}} hi"}}}}}
	for _, format := range []ContentFormat{ContentEmbeds, ContentComponentsV2} {
		if got := renderJSON(t, c, format); !strings.Contains(got, "| 👋 hi |") {
			t.Errorf("table in %s", got)
		}
	}
}

func TestTablesAreDrawnAroundTheirEmoji(t *testing.T) {
	const table = "> | A | B |\n> |---|---|\n> | {{emoji:thumbs_up}} | 1 |"
	tree := markdown.Parse(table)
	for _, body := range []chat.Body{chat.MarkdownBody(table), chat.ASTBody{Root: tree}} {
		got := New(Config{}).renderText(body)
		if want := "> ```\n> A | B\n> --|--\n> 👍 | 1\n> ```"; got != want {
			t.Errorf("table = %q, want %q", got, want)
		}
	}
	if !strings.Contains(markdown.PlainText(tree), "{{emoji:thumbs_up}}") {
		t.Error("the caller's tree was changed")
	}
}

func TestCardButtonsWrapAtFive(t *testing.T) {
	var actions card.Actions
	for _, id := range []string{"a", "b", "c", "d", "e", "f", "g"} {
		actions = append(actions, card.Button{ID: id, Label: id})
	}
	p, err := RenderCard(&card.Card{Children: []card.Child{actions}}, ContentEmbeds, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Components) != 2 || len(p.Components[0].Components) != 5 || len(p.Components[1].Components) != 2 {
		t.Errorf("rows %+v", p.Components)
	}
}

func TestCardAsComponentsV2(t *testing.T) {
	got := renderJSON(t, &card.Card{
		Title: "Deploy",
		Children: []card.Child{
			card.Section{
				card.Text{Content: "Build 42 passed"},
				card.Actions{card.Button{ID: "ship", Label: "Ship", Style: card.Primary}},
			},
			card.Divider{},
			card.Actions{
				card.Button{ID: "retry", Label: "Retry"},
				card.Select{ID: "env", Label: "Environment", InitialOption: "prod", Options: []card.Option{
					{Label: "Staging", Value: "staging", Description: "Test first"}, {Label: "Production", Value: "prod"},
				}},
				card.Checkboxes{ID: "notify", Label: "Notify", Options: []card.Option{{Label: "Team", Value: "team"}, {Label: "Owner", Value: "owner"}}},
			},
			card.Image{URL: "https://example.com/chart.png", Alt: "Chart"},
		},
	}, ContentComponentsV2)
	want := `{"components":[{"type":17,"components":[` +
		`{"type":10,"content":"# Deploy"},` +
		`{"type":9,"components":[{"type":10,"content":"Build 42 passed"}],"accessory":{"type":2,"style":1,"label":"Ship","custom_id":"ship"}},` +
		`{"type":14,"divider":true,"spacing":1},` +
		`{"type":1,"components":[{"type":2,"style":2,"label":"Retry","custom_id":"retry"}]},` +
		`{"type":1,"components":[{"type":3,"custom_id":"env","options":[{"label":"Staging","value":"staging","description":"Test first"},{"label":"Production","value":"prod","default":true}],"placeholder":"Environment","max_values":1}]},` +
		`{"type":1,"components":[{"type":3,"custom_id":"notify","options":[{"label":"Team","value":"team"},{"label":"Owner","value":"owner"}],"placeholder":"Notify","min_values":0,"max_values":2}]},` +
		`{"type":12,"items":[{"media":{"url":"https://example.com/chart.png"},"description":"Chart"}]}` +
		`],"accent_color":5793266}],"flags":32768}`
	if got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
}

func TestCardLimits(t *testing.T) {
	long := card.Button{ID: "approve", Label: "Approve", Value: strings.Repeat("x", 100)}
	if _, err := RenderCard(&card.Card{Children: []card.Child{card.Actions{long}}}, ContentEmbeds, nil); !errors.Is(err, ErrCustomIDTooLong) {
		t.Errorf("long custom_id: %v", err)
	}
	var many []card.Child
	for range 41 {
		many = append(many, card.Text{Content: "x"})
	}
	if _, err := RenderCard(&card.Card{Children: many}, ContentComponentsV2, nil); !errors.Is(err, ErrCardTooLarge) {
		t.Errorf("41 components: %v", err)
	}
	many = nil
	for range 26 {
		many = append(many, card.Fields{{Label: "a", Value: "b"}})
	}
	if _, err := RenderCard(&card.Card{Children: many}, ContentEmbeds, nil); !errors.Is(err, ErrCardTooLarge) {
		t.Errorf("26 fields: %v", err)
	}
	option := card.Select{ID: "s", Options: []card.Option{{Label: "a", Value: strings.Repeat("x", 101)}}}
	if _, err := RenderCard(&card.Card{Children: []card.Child{card.Actions{option}}}, ContentComponentsV2, nil); !errors.Is(err, ErrCustomIDTooLong) {
		t.Errorf("long option value: %v", err)
	}
	if _, err := RenderCard(&card.Card{Children: []card.Child{card.Text{Content: strings.Repeat("x", 4001)}}}, ContentComponentsV2, nil); !errors.Is(err, ErrCardTooLarge) {
		t.Errorf("4,001 characters: %v", err)
	}
}

// TestDiscordTakesLongAndEmptyCardTexts sends cards whose texts are at odds
// with Discord's limits, which the fake API enforces.
func TestDiscordTakesLongAndEmptyCardTexts(t *testing.T) {
	long := strings.Repeat("x", 1500)
	c := &card.Card{Title: long, Children: []card.Child{
		card.Text{}, card.Text{Style: card.Bold}, card.Text{Content: long},
		card.Fields{{Label: long, Value: long}, {}},
		card.Link{URL: "https://example.com"},
		card.Section{card.Text{}, card.Actions{card.Button{ID: "nameless"}}},
		card.Actions{
			card.Button{ID: "long", Label: long}, card.LinkButton{URL: "https://example.com"},
			card.Select{ID: "env", Label: long, Options: []card.Option{{Label: long, Value: "a", Description: long}}},
		},
	}}
	for _, format := range []ContentFormat{ContentEmbeds, ContentComponentsV2} {
		if format == ContentComponentsV2 {
			c.Title, c.Children[3] = "Title", card.Fields{{Label: "a", Value: "b"}}
		}
		b := newTestBot(t, Config{ContentFormat: format})
		if _, err := b.adapter.PostMessage(t.Context(), "discord:111:222", chat.CardMessage(c)); err != nil {
			t.Errorf("format %v: %v", format, err)
		}
	}
}

func TestDiscordTakesACardThatShowsNoText(t *testing.T) {
	button := card.Actions{card.Button{ID: "go", Label: "Go"}}
	for _, c := range []*card.Card{
		{Children: []card.Child{button}},
		{Title: " ", Subtitle: "\n", Children: []card.Child{button}},
	} {
		b := newTestBot(t, Config{})
		if _, err := b.adapter.PostMessage(t.Context(), "discord:111:222", chat.CardMessage(c)); err != nil {
			t.Error(err)
		}
	}
}

func TestDiscordTakesBlankFields(t *testing.T) {
	button := card.Actions{card.Button{ID: "go", Label: "Go"}}
	for _, fields := range []card.Fields{{{}}, {{Label: " ", Value: "\n"}}, {{}, {}}} {
		for _, child := range []card.Child{fields, card.Section{fields, button}} {
			b := newTestBot(t, Config{ContentFormat: ContentComponentsV2})
			msg := chat.CardMessage(&card.Card{Title: "Title", Children: []card.Child{child}})
			if _, err := b.adapter.PostMessage(t.Context(), "discord:111:222", msg); err != nil {
				t.Errorf("%q: %v", fields, err)
			}
		}
	}
}

func TestCustomIDRoundTrip(t *testing.T) {
	id, err := EncodeCustomID("approve", "order\n1")
	if err != nil {
		t.Fatal(err)
	}
	if action, value := DecodeCustomID(id); action != "approve" || value != "order\n1" {
		t.Errorf("decoded %q, %q", action, value)
	}
	if action, value := DecodeCustomID("plain"); action != "plain" || value != "" {
		t.Errorf("decoded %q, %q", action, value)
	}
}

func renderJSON(t *testing.T, c *card.Card, format ContentFormat) string {
	t.Helper()
	p, err := RenderCard(c, format, nil)
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestCustomIDLengthCountsCharacters(t *testing.T) {
	if _, err := EncodeCustomID("wählen", strings.Repeat("ü", 90)); err != nil {
		t.Errorf("97 characters refused: %v", err)
	}
	if _, err := EncodeCustomID("a", strings.Repeat("ü", 99)); !errors.Is(err, ErrCustomIDTooLong) {
		t.Errorf("101 characters: error %v", err)
	}
}
