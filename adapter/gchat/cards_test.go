package gchat

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/autonomousminds/chat-go/card"
	"github.com/autonomousminds/chat-go/markdown"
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
		`{"textParagraph":{"text":"<b>Bold text</b>"}},` +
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

func TestCardTextIsHTML(t *testing.T) {
	tests := []struct {
		name  string
		child card.Child
		want  string
	}{
		{"markdown", card.Text{Content: "**Total** _net_ ~~old~~ `x<y`"}, "<b>Total</b> <i>net</i> <s>old</s> <code>x&lt;y</code>"},
		{"markup in text", card.Text{Content: "if a < b && c > d"}, "if a &lt; b &amp;&amp; c &gt; d"},
		{"lines", card.Text{Content: "one\ntwo\n\nthree"}, "one<br>two<br><br>three"},
		{"quote", card.Text{Content: "> a\n>\n> b"}, "a<br><br>b"},
		{"list", card.Text{Content: "- a\n- b"}, "<ul><li>a</li><li>b</li></ul>"},
		{"task list", card.Text{Content: "- [ ] a\n- [x] b"}, "<ul><li>☐ a</li><li>☑ b</li></ul>"},
		{"list from 2", card.Text{Content: "2. a\n3. b"}, "2. a<br>3. b"},
		{"link", card.Text{Content: `[A&B](https://example.com/?a=1&b="2")`}, `<a href="https://example.com/?a=1&amp;b=%222%22">A&amp;B</a>`},
		{"bold", card.Text{Content: "Ship it", Style: card.Bold}, "<b>Ship it</b>"},
		{"link element", card.Link{Label: "Docs", URL: "https://example.com"}, `<a href="https://example.com">Docs</a>`},
		{"table", card.Table{Headers: []string{"K", "V"}, Rows: [][]string{{"a", "<b>"}}}, "<pre><code>K | V\n--|----\na | &lt;b&gt;</code></pre>"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := RenderCard(&card.Card{Children: []card.Child{tt.child}}, CardOptions{}).Card.Sections[0].Widgets[0].TextParagraph.Text
			if got != tt.want {
				t.Errorf("got  %s\nwant %s", got, tt.want)
			}
		})
	}

	fields := RenderCard(&card.Card{Children: []card.Child{card.Fields{{Label: "**Sum**", Value: "**5** < 6"}}}}, CardOptions{})
	if d := fields.Card.Sections[0].Widgets[0].DecoratedText; d.TopLabel != "Sum" || d.Text != "<b>5</b> &lt; 6" {
		t.Errorf("field = %+v", d)
	}
}

func TestEmojiPlaceholdersInEveryLabel(t *testing.T) {
	got := renderJSON(t, &card.Card{Children: []card.Child{
		card.Table{Headers: []string{"{{emoji:rocket}}"}, Rows: [][]string{{"{{emoji:fire}}"}}},
		card.Image{URL: "https://example.com/i.png", Alt: "{{emoji:rocket}}"},
	}}, CardOptions{})
	if strings.Contains(got, "{{emoji") || !strings.Contains(got, "🔥") {
		t.Errorf("card has a placeholder left: %s", got)
	}
}

func TestLinksInTheTableOfACard(t *testing.T) {
	got := cardHTML(markdown.Parse("| A |\n|---|\n| [b](https://x.dev) |"))
	if want := `<pre><code>A
-----
b [1]</code></pre><br><br>[1] <a href="https://x.dev">https://x.dev</a>`; got != want {
		t.Errorf("got %s, want %s", got, want)
	}
}

func TestListItemBlocksAreKeptApart(t *testing.T) {
	if got, want := cardHTML(markdown.Parse("- a\n\n  b\n  - c")), "<ul><li>a<br>b<ul><li>c</li></ul></li></ul>"; got != want {
		t.Errorf("got %s, want %s", got, want)
	}
}

func TestNumberedLinesInAListItemStartOnTheirOwnLine(t *testing.T) {
	if got, want := cardHTML(markdown.Parse("- a\n\n  2. x\n  3. y\n\n  b")), "<ul><li>a<br>2. x<br>3. y<br>b</li></ul>"; got != want {
		t.Errorf("got %s, want %s", got, want)
	}
}

func TestEmptySectionIsLeftOut(t *testing.T) {
	got := renderJSON(t, &card.Card{Children: []card.Child{card.Section{}, card.Text{Content: "x"}}}, CardOptions{})
	if got != `{"card":{"sections":[{"widgets":[{"textParagraph":{"text":"x"}}]}]}}` {
		t.Errorf("card: %s", got)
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
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(RenderCard(c, opts)); err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(b.String())
}

func TestMultiSelectIsNotLimitedToThree(t *testing.T) {
	// Google Chat allows three choices when a menu names no limit.
	for limit, want := range map[int]int{0: 4, 2: 2} {
		c := RenderCard(&card.Card{Children: []card.Child{card.Actions{card.MultiSelect{
			ID: "m", MaxSelectedItems: limit, Options: []card.Option{{Value: "1"}, {Value: "2"}, {Value: "3"}, {Value: "4"}},
		}}}}, CardOptions{})
		if got := c.Card.Sections[0].Widgets[0].SelectionInput.MultiSelectMaxSelectedItems; got != want {
			t.Errorf("limit %d is sent as %d, want %d", limit, got, want)
		}
	}
}

// Each level must be rendered once, or the work doubles with every level.
func TestDeeplyNestedNumberedListIsRenderedOnce(t *testing.T) {
	list := &markdown.List{Ordered: true, Start: 2}
	root := markdown.Doc(list)
	for range 60 {
		inner := &markdown.List{Ordered: true, Start: 2}
		item := &markdown.ListItem{}
		item.Children = []markdown.Node{inner}
		list.Children = []markdown.Node{item}
		list = inner
	}
	if got, want := cardHTML(root), strings.Repeat("2. ", 60); got != want {
		t.Errorf("got %q", got)
	}
}
