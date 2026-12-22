package slack

import (
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"testing"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/card"
)

func TestCardToBlocks(t *testing.T) {
	tests := []struct {
		name string
		card card.Card
		want string // the blocks as JSON
	}{
		{
			name: "title, subtitle and image",
			card: card.Card{Title: "Order :tada:", Subtitle: "Placed today", ImageURL: "https://x.com/a.png"},
			want: `[{"text":{"emoji":true,"text":"Order :tada:","type":"plain_text"},"type":"header"},
				{"elements":[{"text":"Placed today","type":"mrkdwn"}],"type":"context"},
				{"alt_text":"Order :tada:","image_url":"https://x.com/a.png","type":"image"}]`,
		},
		{
			name: "text styles and markdown bold",
			card: card.Card{Children: []card.Child{
				card.Text{Content: "Hello **world**"},
				card.Text{Content: "quiet", Style: card.Muted},
				card.Text{Content: "loud", Style: card.Bold},
			}},
			want: `[{"text":{"text":"Hello *world*","type":"mrkdwn"},"type":"section"},
				{"elements":[{"text":"quiet","type":"mrkdwn"}],"type":"context"},
				{"text":{"text":"*loud*","type":"mrkdwn"},"type":"section"}]`,
		},
		{
			name: "images and a disabled button",
			card: card.Card{Children: []card.Child{
				card.Image{URL: "https://x.com/a.png", Alt: "A chart"},
				card.Image{URL: "https://x.com/b.png"},
				card.Actions{card.Button{ID: "off", Label: "Off", Disabled: true}, card.Button{ID: "on", Label: "On", Style: card.Primary}},
			}},
			want: `[{"alt_text":"A chart","image_url":"https://x.com/a.png","type":"image"},
				{"alt_text":"Image","image_url":"https://x.com/b.png","type":"image"},
				{"elements":[{"action_id":"on","style":"primary","text":{"emoji":true,"text":"On","type":"plain_text"},"type":"button"}],"type":"actions"}]`,
		},
		{
			name: "buttons",
			card: card.Card{Children: []card.Child{card.Actions{
				card.Button{ID: "approve", Label: "Approve", Style: card.Primary},
				card.Button{ID: "reject", Label: "Reject", Style: card.Danger, Value: "data-123"},
				card.Button{ID: "skip", Label: "Skip"},
				card.LinkButton{Label: "Docs", URL: "https://example.com"},
			}}},
			want: `[{"elements":[
				{"action_id":"approve","style":"primary","text":{"emoji":true,"text":"Approve","type":"plain_text"},"type":"button"},
				{"action_id":"reject","style":"danger","text":{"emoji":true,"text":"Reject","type":"plain_text"},"type":"button","value":"data-123"},
				{"action_id":"skip","text":{"emoji":true,"text":"Skip","type":"plain_text"},"type":"button"},
				{"action_id":"link-https://example.com","text":{"emoji":true,"text":"Docs","type":"plain_text"},"type":"button","url":"https://example.com"}
				],"type":"actions"}]`,
		},
		{
			name: "select and radio buttons",
			card: card.Card{Children: []card.Child{card.Actions{
				card.Select{ID: "s", Placeholder: "Pick", InitialOption: "b", Options: []card.Option{{Label: "A", Value: "a"}, {Label: "B", Value: "b", Description: "bee"}}},
				card.RadioSelect{ID: "r", Options: []card.Option{{Label: "*X*", Value: "x"}}},
			}}},
			want: `[{"elements":[
				{"action_id":"s","initial_option":{"description":{"text":"bee","type":"plain_text"},"text":{"text":"B","type":"plain_text"},"value":"b"},
				 "options":[{"text":{"text":"A","type":"plain_text"},"value":"a"},{"description":{"text":"bee","type":"plain_text"},"text":{"text":"B","type":"plain_text"},"value":"b"}],
				 "placeholder":{"text":"Pick","type":"plain_text"},"type":"static_select"},
				{"action_id":"r","options":[{"text":{"text":"*X*","type":"mrkdwn"},"value":"x"}],"type":"radio_buttons"}
				],"type":"actions"}]`,
		},
		{
			name: "fields, link and section",
			card: card.Card{Children: []card.Child{
				card.Fields{{Label: "Status", Value: "**Open**"}},
				card.Section{card.Link{Label: "Docs", URL: "https://example.com"}, card.Divider{}},
			}},
			want: `[{"fields":[{"text":"*Status*\n*Open*","type":"mrkdwn"}],"type":"section"},
				{"text":{"text":"<https://example.com|Docs>","type":"mrkdwn"},"type":"section"},
				{"type":"divider"}]`,
		},
		{
			name: "data table with empty cells, caption and clamped page size",
			card: card.Card{Children: []card.Child{
				card.Table{Headers: []string{"Kind", ""}, Rows: [][]string{{"FORM", ""}}, Caption: "People", PageSize: 250},
			}},
			want: `[{"caption":"People","page_size":100,"rows":[
				[{"text":"Kind","type":"raw_text"},{"text":" ","type":"raw_text"}],
				[{"text":"FORM","type":"raw_text"},{"text":" ","type":"raw_text"}]],"type":"data_table"}]`,
		},
		{
			name: "header-only table",
			card: card.Card{Children: []card.Child{card.Table{Headers: []string{"Name"}}}},
			want: `[{"rows":[[{"text":"Name","type":"raw_text"}]],"type":"table"}]`,
		},
		{
			name: "bar chart normalizes point order",
			card: card.Card{Children: []card.Child{card.Chart{
				Title: "DAU", Kind: card.Bar, Categories: []string{"Mon", "Tue"}, XLabel: "Day", YLabel: "Users",
				Series: []card.Series{{Name: "Mobile", Data: []card.Point{{Label: "Tue", Value: 60}, {Label: "Mon", Value: 50}}}},
			}}},
			want: `[{"chart":{"axis_config":{"categories":["Mon","Tue"],"x_label":"Day","y_label":"Users"},
				"series":[{"data":[{"label":"Mon","value":50},{"label":"Tue","value":60}],"name":"Mobile"}],"type":"bar"},
				"title":"DAU","type":"data_visualization"}]`,
		},
		{
			name: "pie chart",
			card: card.Card{Children: []card.Child{card.Chart{Title: "Share", Kind: card.Pie, Segments: []card.Point{{Label: "A", Value: 1}}}}},
			want: `[{"chart":{"segments":[{"label":"A","value":1}],"type":"pie"},"title":"Share","type":"data_visualization"}]`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := blocksJSON(t, &tt.card)
			var want any
			if err := json.Unmarshal([]byte(tt.want), &want); err != nil {
				t.Fatal(err)
			}
			wantJSON, _ := json.Marshal(want)
			if got != string(wantJSON) {
				t.Errorf("blocks\n got %s\nwant %s", got, wantJSON)
			}
		})
	}
}

func TestLongLinkKeepsItsAddress(t *testing.T) {
	c := &card.Card{Children: []card.Child{card.Link{URL: "https://x.com", Label: strings.Repeat("a", 2*sectionTextMax)}}}
	blocks, err := CardToBlocks(c, emoji())
	if err != nil {
		t.Fatal(err)
	}
	text := blocks[0]["text"].(map[string]any)["text"].(string)
	if n := textLen(text); n > sectionTextMax || !strings.HasPrefix(text, "<https://x.com|aaa") || !strings.HasSuffix(text, "a…>") {
		t.Errorf("a link of %d characters: %s … %s", n, text[:20], text[len(text)-10:])
	}
}

func TestCardToBlocksFallsBackToText(t *testing.T) {
	chart := card.Chart{Title: "Share", Kind: card.Pie, Segments: []card.Point{{Label: "A", Value: 1}}}
	c := &card.Card{Children: []card.Child{
		card.Table{Headers: []string{"A"}, Rows: [][]string{{"1"}}},
		card.Table{Headers: []string{"B"}, Rows: [][]string{{"2"}}},
		chart, chart, chart,
		card.Chart{Title: "Bad", Kind: card.Pie, Segments: []card.Point{{Label: "A", Value: 0}}},
	}}
	blocks, err := CardToBlocks(c, emoji())
	if err != nil {
		t.Fatal(err)
	}
	kinds := make([]string, len(blocks))
	for i, b := range blocks {
		kinds[i] = b["type"].(string)
	}
	want := "data_table section data_visualization data_visualization section section"
	if got := strings.Join(kinds, " "); got != want {
		t.Errorf("block types = %s, want %s", got, want)
	}
	if text := blocks[1]["text"].(map[string]any)["text"].(string); !strings.HasPrefix(text, "```\n") {
		t.Errorf("second table = %q, want a code block", text)
	}
}

func TestQuestionCardHasInputs(t *testing.T) {
	c := &card.Card{Title: "Which regions?", Children: []card.Child{
		card.Actions{card.Checkboxes{ID: "regions", Label: "Regions", Options: []card.Option{{Label: "EU", Value: "eu", Description: "European Union"}, {Label: "US", Value: "us"}}, InitialOptions: []string{"eu"}}},
		card.TextInput{ID: "notes", Label: "Anything else?", Optional: true},
		card.Actions{card.Button{ID: "submit", Label: "Submit", Style: card.Primary}},
	}}
	blocks, err := CardToBlocks(c, emoji())
	if err != nil {
		t.Fatal(err)
	}
	got := mustJSONString(t, blocks)
	for _, want := range []string{
		`"type":"checkboxes"`, `"action_id":"regions"`, `"initial_options":[{`,
		`"description":{"text":"European Union","type":"plain_text"}`,
		`"type":"input"`, `"type":"plain_text_input"`, `"action_id":"notes"`, `"optional":true`,
		`"action_id":"submit"`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("blocks lack %s: %s", want, got)
		}
	}
}

func TestCardToBlocksLimits(t *testing.T) {
	sectionText := func(c card.Card) string {
		blocks, err := CardToBlocks(&c, emoji())
		if err != nil {
			t.Fatal(err)
		}
		return blocks[0]["text"].(map[string]any)["text"].(string)
	}
	text := func(s string) card.Card { return card.Card{Children: []card.Child{card.Text{Content: s}}} }
	head := strings.Repeat("x", 2980)
	fence := "```\n" + strings.Repeat("c", 2900)
	long := "```\n" + strings.Repeat("c", 5000)
	tests := []struct {
		name string
		got  string
		want string
	}{
		{"header", sectionText(card.Card{Title: strings.Repeat("q", 400)}), strings.Repeat("q", 149) + "…"},
		{"header that fits", sectionText(card.Card{Title: strings.Repeat("q", 150)}), strings.Repeat("q", 150)},
		{"header never splits an emoji", sectionText(card.Card{Title: strings.Repeat("q", 148) + "🙂tail"}), strings.Repeat("q", 148) + "…"},
		{"section", sectionText(text(strings.Repeat("b", 5000))), strings.Repeat("b", 2999) + "…"},
		{"bold keeps its closing asterisk", sectionText(card.Card{Children: []card.Child{card.Text{Content: strings.Repeat("b", 5000), Style: card.Bold}}}),
			"*" + strings.Repeat("b", 2997) + "…*"},
		{"backs up before an unclosed link", sectionText(text(strings.Repeat("x", 2990) + " <https://example.com|docs>")), strings.Repeat("x", 2990) + " …"},
		{"backs up before an entity in a link", sectionText(text(head + " <https://e.co?a=1&amp;b=2|docs>")), head + " …"},
		{"closes an open fence", sectionText(text(fence + " <https://example.com/" + strings.Repeat("u", 200) + ">")), fence + " …\n```"},
		{"cuts further to close a fence", sectionText(text(long)), long[:2995] + "…\n```"},
		{"keeps text after a stray <", sectionText(text("if x < 5 then " + strings.Repeat("y", 5000))), ("if x < 5 then " + strings.Repeat("y", 5000))[:2999] + "…"},
	}
	for _, tt := range tests {
		if tt.got != tt.want {
			t.Errorf("%s:\n got %q\nwant %q", tt.name, tt.got, tt.want)
		}
	}
	for _, content := range []string{strings.Repeat("b", 2996) + "\n\n\n\n\n", strings.Repeat("b\n", 5000)} {
		got := sectionText(card.Card{Children: []card.Child{card.Text{Content: content, Style: card.Bold}}})
		if n := textLen(got); n > sectionTextMax || n < sectionTextMax-10 {
			t.Errorf("bold lines have %d characters, want about %d", n, sectionTextMax)
		}
	}
}

func TestCardToBlocksRejectsTooManyVisibleUsers(t *testing.T) {
	users := []string{"U1", "U1"}
	for i := range 11 {
		users = append(users, "V"+string(rune('A'+i)))
	}
	_, err := CardToBlocks(&card.Card{Children: []card.Child{card.Actions{card.Button{ID: "b", Label: "B", VisibleTo: users}}}}, emoji())
	if err == nil {
		t.Fatal("no error for 12 unique users")
	}
	blocks, err := CardToBlocks(&card.Card{Children: []card.Child{card.Actions{card.Button{ID: "b", Label: "B", VisibleTo: []string{"U1", "U1", "U2"}}}}}, emoji())
	if err != nil {
		t.Fatal(err)
	}
	el := blocks[0]["elements"].([]any)[0].(Block)
	if got, _ := json.Marshal(el["visible_to_user_ids"]); string(got) != `["U1","U2"]` {
		t.Errorf("visible_to_user_ids = %s", got)
	}
}

func TestCardToBlocksSplitsWhatIsTooMuchForABlock(t *testing.T) {
	fields := make(card.Fields, 23)
	buttons := make(card.Actions, 26)
	for i := range fields {
		fields[i] = card.Field{Label: "L", Value: "v"}
	}
	for i := range buttons {
		buttons[i] = card.Button{ID: "b" + strconv.Itoa(i), Label: "B"}
	}
	blocks, err := CardToBlocks(&card.Card{Children: []card.Child{fields, buttons}}, emoji())
	if err != nil {
		t.Fatal(err)
	}
	var sizes []int
	for _, b := range blocks {
		if f, ok := b["fields"].([]any); ok {
			sizes = append(sizes, len(f))
		}
		if e, ok := b["elements"].([]any); ok {
			sizes = append(sizes, len(e))
		}
	}
	if want := []int{10, 10, 3, 25, 1}; !slices.Equal(sizes, want) {
		t.Errorf("block sizes = %v, want %v", sizes, want)
	}
}

func TestCardToBlocksLeavesOutEmptyBlocks(t *testing.T) {
	c := card.Card{Children: []card.Child{card.Text{}, card.Text{Content: " \n", Style: card.Bold}, card.Actions{}, card.Actions{card.Button{ID: "b", Label: "B", Disabled: true}}, card.Fields{}, card.Text{Content: "x"}}}
	if got, want := blocksJSON(t, &c), `[{"text":{"text":"x","type":"mrkdwn"},"type":"section"}]`; got != want {
		t.Errorf("blocks = %s, want %s", got, want)
	}
}

func TestBoldInsideBoldIsNotMarkedTwice(t *testing.T) {
	c := card.Card{Children: []card.Child{card.Text{Content: "a **b**", Style: card.Bold}, card.Fields{{Label: "**L**", Value: "**v**"}}}}
	want := `[{"text":{"text":"*a b*","type":"mrkdwn"},"type":"section"},{"fields":[{"text":"*L*\n*v*","type":"mrkdwn"}],"type":"section"}]`
	if got := blocksJSON(t, &c); got != want {
		t.Errorf("blocks = %s, want %s", got, want)
	}
}

func TestCardTextStaysInItsMarkup(t *testing.T) {
	tests := []struct {
		child card.Child
		want  string
	}{
		{card.Text{Content: "one\n\n two ", Style: card.Bold}, "*one*\n\n *two* "},
		{card.Text{Content: "see [the **docs**](https://x.com/a_(b)) <https://y.com|y> `[a](https://z.com)` [x] (y)"}, "see <https://x.com/a_(b)|the *docs*> <https://y.com|y> `[a](https://z.com)` [x] (y)"},
		{card.Text{Content: "`` `a` [a](https://z.com) `` [b](https://z.com) ``` [c](https://z.com) ```"}, "`` `a` [a](https://z.com) `` <https://z.com|b> ``` [c](https://z.com) ```"},
		{card.Text{Content: `up 5% [[1]](https://x.com/a) [Q1 [draft]](https://x.com/b "The plan") [ ] \[c\](https://x.com/c)`}, `up 5% <https://x.com/a|[1]> <https://x.com/b|Q1 [draft]> [ ] \[c\](https://x.com/c)`},
		{card.Text{Content: `\[Q1 [draft]](https://x.com) \\[a](https://x.com) \![b](https://x.com)`}, `\[Q1 [draft]](https://x.com) \\<https://x.com|a> \!<https://x.com|b>`},
		{card.Text{Content: "[![Build **ok**](https://x.com/a.png)](https://x.com/b) [see [docs](https://x.com/c)](https://x.com/d)"}, "<https://x.com/b|Build *ok*> <https://x.com/d|see docs>"},
		{card.Text{Content: "see [docs](https://x.com)", Style: card.Bold}, "*see <https://x.com|docs>*"},
		{card.Link{Label: "Q1 > Q2 <new>", URL: "https://x.com/a|b"}, "<https://x.com/a%7Cb|Q1 &gt; Q2 &lt;new&gt;>"},
		{card.Link{URL: "https://x.com"}, "<https://x.com>"},
		{card.Table{Headers: []string{"<b> &lt;"}, Rows: make([][]string, 201)}, "&lt;b&gt; &amp;lt;"},
	}
	for _, tt := range tests {
		blocks, err := CardToBlocks(&card.Card{Children: []card.Child{tt.child}}, emoji())
		if err != nil {
			t.Fatal(err)
		}
		if got := blocks[0]["text"].(map[string]any)["text"].(string); got != tt.want && !strings.HasPrefix(got, "```\n"+tt.want) {
			t.Errorf("%T = %q, want %q", tt.child, got, tt.want)
		}
	}
	fields := card.Card{Children: []card.Child{card.Fields{{Label: "", Value: "v"}, {Label: "Total ", Value: "3"}}}}
	if got, want := blocksJSON(t, &fields), `[{"fields":[{"text":"\nv","type":"mrkdwn"},{"text":"*Total* \n3","type":"mrkdwn"}],"type":"section"}]`; got != want {
		t.Errorf("fields = %s, want %s", got, want)
	}
}

func TestTableRowsHaveTheSameLength(t *testing.T) {
	c := card.Card{Children: []card.Child{card.Table{Headers: []string{"A", "B"}, Rows: [][]string{{"1"}, {"1", "2", "3"}}}}}
	want := `[{"caption":"Table","rows":[` +
		`[{"text":"A","type":"raw_text"},{"text":"B","type":"raw_text"},{"text":" ","type":"raw_text"}],` +
		`[{"text":"1","type":"raw_text"},{"text":" ","type":"raw_text"},{"text":" ","type":"raw_text"}],` +
		`[{"text":"1","type":"raw_text"},{"text":"2","type":"raw_text"},{"text":"3","type":"raw_text"}]],"type":"data_table"}]`
	if got := blocksJSON(t, &c); got != want {
		t.Errorf("blocks\n got %s\nwant %s", got, want)
	}
	if got := blocksJSON(t, &card.Card{Children: []card.Child{card.Table{}}}); got != "null" {
		t.Errorf("an empty table = %s, want no block", got)
	}
}

func TestLongTableIsShownWhole(t *testing.T) {
	rows := make([][]string, 200)
	for i := range rows {
		rows[i] = []string{strings.Repeat("x", 90)}
	}
	blocks, err := CardToBlocks(&card.Card{Children: []card.Child{card.Table{Headers: []string{"A"}, Rows: rows}}}, emoji())
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := blocks[0]["rows"].([][]Block); len(got) != 201 {
		t.Errorf("%s block with %d rows, want a data_table with 201", blocks[0]["type"], len(got))
	}
}

// The blanks that fill short rows count towards Slack's limit.
func TestTableTooLongOnceFilledIsText(t *testing.T) {
	headers := make([]string, 20)
	for i := range headers {
		headers[i] = "H"
	}
	rows := make([][]string, 150)
	for i := range rows {
		rows[i] = []string{strings.Repeat("x", 130)}
	}
	blocks, err := CardToBlocks(&card.Card{Children: []card.Child{card.Table{Headers: headers, Rows: rows}}}, emoji())
	if err != nil {
		t.Fatal(err)
	}
	if blocks[0]["type"] != "section" {
		t.Errorf("a %v block, want text", blocks[0]["type"])
	}
}

func TestActionIDsAreUniqueInABlock(t *testing.T) {
	long := "https://x.com/" + strings.Repeat("a", 300)
	c := &card.Card{Children: []card.Child{card.Actions{
		card.LinkButton{Label: "A", URL: "https://x.com"}, card.LinkButton{Label: "B", URL: "https://x.com"}, card.LinkButton{Label: "C", URL: "https://x.com"},
		card.LinkButton{Label: "D", URL: long + "1"}, card.LinkButton{Label: "E", URL: long + "2"},
		card.Button{ID: "vote", Label: "Yes", Value: "y"}, card.Button{ID: "vote", Label: "No", Value: "n"},
	}}}
	blocks, err := CardToBlocks(c, emoji())
	if err != nil {
		t.Fatal(err)
	}
	total := 0
	for _, b := range blocks {
		seen := map[any]bool{}
		for _, el := range b["elements"].([]any) {
			id := el.(Block)["action_id"]
			if seen[id] {
				t.Errorf("action ID %q is twice in a block", id)
			}
			seen[id] = true
			total++
		}
	}
	if len(blocks) != 2 || total != 7 {
		t.Errorf("%d buttons in %d blocks, want 7 in 2", total, len(blocks))
	}
}

func TestOptions(t *testing.T) {
	long := card.Option{Label: strings.Repeat("é", 80), Value: "v", Description: strings.Repeat("d", 80)}
	for _, action := range []card.Action{
		card.Select{ID: "a", Options: []card.Option{long}},
		card.RadioSelect{ID: "a", Options: []card.Option{long}},
		card.MultiSelect{ID: "a", Options: []card.Option{long}},
		card.Checkboxes{ID: "a", Options: []card.Option{long}},
	} {
		got := blocksJSON(t, &card.Card{Children: []card.Child{card.Actions{action}}})
		if !strings.Contains(got, `"`+strings.Repeat("é", 74)+`…"`) || !strings.Contains(got, `"`+strings.Repeat("d", 74)+`…"`) {
			t.Errorf("%T: texts not cut to 75 characters: %s", action, got)
		}
	}
	many := make([]card.Option, 101)
	for _, action := range []card.Action{card.Select{ID: "a", Options: many}, card.MultiSelect{ID: "a", Options: many}} {
		if _, err := CardToBlocks(&card.Card{Children: []card.Child{card.Actions{action}}}, emoji()); err == nil {
			t.Errorf("%T: no error for 101 options", action)
		}
	}
}

func blocksJSON(t *testing.T, c *card.Card) string {
	t.Helper()
	blocks, err := CardToBlocks(c, emoji())
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(blocks)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func emoji() *chat.EmojiResolver { return chat.NewEmojiResolver(nil) }

func mustJSONString(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
