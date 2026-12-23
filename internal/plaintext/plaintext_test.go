package plaintext

import (
	"strings"
	"testing"

	"github.com/autonomousminds/chat-go/card"
	"github.com/autonomousminds/chat-go/markdown"
)

func TestParseFindsURLs(t *testing.T) {
	tests := []struct{ text, url string }{
		{"(https://x.dev/a)(https://x.dev/b)", "https://x.dev/a https://x.dev/b"},
		{"see https://x.dev/a.", "https://x.dev/a"},
		{"really https://x.dev/a?b=1, yes", "https://x.dev/a?b=1"},
		{"(https://x.dev/a)", "https://x.dev/a"},
		{"(see https://x.dev/a_(b).)", "https://x.dev/a_(b)"},
		{"https://x.dev/a_(b)", "https://x.dev/a_(b)"},
	}
	for _, tt := range tests {
		root := Parse(tt.text)
		var urls []string
		for _, n := range markdown.Children(root.Children[0]) {
			if l, ok := n.(*markdown.Link); ok {
				urls = append(urls, l.URL)
			}
		}
		if strings.Join(urls, " ") != tt.url {
			t.Errorf("%q has the URLs %q, want %q", tt.text, urls, tt.url)
		}
		if got := markdown.PlainText(root); got != tt.text {
			t.Errorf("%q became %q", tt.text, got)
		}
	}
}

func TestToMarkdownKeepsTextLiteral(t *testing.T) {
	for _, text := range []string{
		"a\n\n---\n\nb", "a\n---\nb", "a\n===", "***", "___", "- - -", "# h", "> q", "- x", "1. x", "1) x", "+ x",
		"```\nx", "<b>x</b>", "[a]: http://x", "| a | b |\n|---|---|\n| 1 | 2 |", "a | b\n--- | :-:\n1 | 2",
		"a &amp; b", `\*x`, "https://x.dev/a_b_", "2 * 3 * 4",
	} {
		md := ToMarkdown(text)
		if got := markdown.FromMarkdownToPlainText(md); got != text {
			t.Errorf("%q became %q, which reads %q", text, md, got)
		}
	}
	if got := ToMarkdown("a", "b"); got != "a\n\nb" {
		t.Errorf("two blocks = %q", got)
	}
}

func TestMarkdownAsItIsShown(t *testing.T) {
	for in, want := range map[string]string{
		`5 \* 3 is [15](https://x.dev/a_\(b)`:       "5 * 3 is [15](https://x.dev/a_%28b)",
		"<https://x.dev> and <mailto:a@x.dev>":      "https://x.dev and mailto:a@x.dev",
		"[site](<https://x.dev/a b>)":               "[site](https://x.dev/a%20b)",
		"[wiki](https://x.dev/Go_(language))":       "[wiki](https://x.dev/Go_(language))",
		"one\\\ntwo":                                "one\ntwo",
		"| A | B |\n|---|---|\n| 1 | 2 |":           "```\nA | B\n--|--\n1 | 2\n```",
		"**bold** with a [a@x.dev](mailto:a@x.dev)": "**bold** with a a@x.dev",
	} {
		if got := Markdown(markdown.Parse(in)); got != want {
			t.Errorf("Markdown(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestCardText(t *testing.T) {
	got := CardText(&card.Card{Title: "Report", ImageURL: "https://x.dev/top.png", Children: []card.Child{
		card.Image{URL: "https://x.dev/chart.png", Alt: "Chart"},
		card.Image{URL: "https://x.dev/logo.png"},
		card.Section{card.Actions{
			card.Button{ID: "approve", Label: "Approve"},
			card.LinkButton{Label: "Open", URL: "https://x.dev/report"},
			card.LinkButton{Label: "Export", URL: "https://x.dev/export"},
		}},
		card.Actions{card.Button{ID: "dismiss", Label: "Dismiss"}},
		card.Text{Content: "Bye"},
	}})
	want := "**Report**\nhttps://x.dev/top.png\nChart (https://x.dev/chart.png)\nhttps://x.dev/logo.png\n" +
		"Open (https://x.dev/report)\nExport (https://x.dev/export)\nBye"
	if got != want {
		t.Errorf("CardText = %q, want %q", got, want)
	}
}

func TestDrawTables(t *testing.T) {
	const in = "| Report | Owner |\n|---|---|\n" +
		"| [Sales](https://x.dev/sales) | **[Ann](mailto:ann@x.dev)** :wave: |\n" +
		"| ![Logo](<https://x.dev/my logo.png>) | bob@x.dev |\n" +
		"| https://x.dev/raw | [again](https://x.dev/sales) [top](#top) |\n\n" +
		"- item\n\n  | A |\n  |---|\n  | [b](https://x.dev/b) |"
	root := markdown.Parse(in)
	before := markdown.String(root)
	drawn := DrawTables(root, func(s string) string { return strings.ReplaceAll(s, ":wave:", "👋") })
	r := Renderer{}
	want := "Report            | Owner\n" +
		"------------------|--------------\n" +
		"Sales [1]         | Ann [2] 👋\n" +
		"Logo [3]          | bob@x.dev\n" +
		"https://x.dev/raw | again [1] top\n\n" +
		"[1] https://x.dev/sales\n[2] ann@x.dev\n[3] https://x.dev/my%20logo.png\n\n" +
		"• item\n\n  A\n  -----\n  b [1]\n\n  [1] https://x.dev/b"
	if got := r.Render(drawn); got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
	if markdown.String(root) != before {
		t.Error("the tree passed in was changed")
	}
}

func TestRenderer(t *testing.T) {
	plain := Renderer{ThematicBreak: "—"}
	custom := Renderer{
		Code:  func(c *markdown.Code) string { return "[" + c.Lang + "] " + c.Value },
		Table: func(*markdown.Table) string { return "(table)" },
	}
	const table = "| A | B |\n|---|---|\n| 1 | 2 |"
	for _, tt := range []struct {
		r        Renderer
		in, want string
	}{
		{plain, "# Hi\n\n**bold** `code` ~~gone~~ <b>", "Hi\n\nbold code gone <b>"},
		{plain, "a\\\nb\n\n---\n\nc", "a\nb\n\n—\n\nc"},
		{custom, "a\n\n---\n\nc", "a\n\nc"},
		{plain, "- a\n- b\n\n1. c", "• a\n• b\n\n1. c"},
		{plain, "> quoted\n>\n> twice", "quoted\n\ntwice"},
		{plain, "[docs](https://x.dev) ![cat](https://x.dev/c.png)", "docs (https://x.dev) cat (https://x.dev/c.png)"},
		{plain, "[![cat](https://x.dev/c.png)](https://x.dev)", "cat (https://x.dev)"},
		{plain, "```go\nx := 1\n```", "x := 1"},
		{custom, "```go\nx := 1\n```", "[go] x := 1"},
		{plain, table, "A | B\n--|--\n1 | 2"},
		{custom, table, "(table)"},
	} {
		if got := tt.r.Render(markdown.Parse(tt.in)); got != tt.want {
			t.Errorf("Render(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
	if got := plain.Inline(markdown.Parse("**a** b").Children[0]); got != "a b" {
		t.Errorf("Inline = %q", got)
	}
}
