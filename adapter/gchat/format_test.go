package gchat

import (
	"strings"
	"testing"

	"github.com/autonomousminds/chat-go/markdown"
)

func TestRenderMarkdown(t *testing.T) {
	tests := []struct{ in, want string }{
		{"**bold text**", "*bold text*"},
		{"_italic text_", "_italic text_"},
		{"~~strikethrough~~", "~strikethrough~"},
		{"[https://example.com](https://example.com)", "https://example.com"},
		{"https://example.com", "https://example.com"},
		{"[click here](https://example.com)", "<https://example.com|click here>"},
		{"hello@example.com", "hello@example.com"},
		{"[contact](mailto:hello@example.com)", "<mailto:hello@example.com|contact>"},
		{"+1555123456", "+1555123456"},
		{"42.", "42."},
		{"[+1555123456](tel:+1555123456)", "+1555123456"},
		{"line1  \nline2", "line1\nline2"},
		{"**one  \ntwo** _a\nb_", "*one*\n*two* _a_\n_b_"},
		{"`code`", "`code`"},
		{"[a|b](https://example.com)", "a|b (https://example.com)"},
		{"[a > b](https://example.com)", "a > b (https://example.com)"},
		{"[](https://example.com)", "https://example.com"},
		{"![chart](https://example.com/c.png)", "<https://example.com/c.png|chart>"},
	}
	for _, tt := range tests {
		if got := RenderMarkdown(markdown.Parse(tt.in)); got != tt.want {
			t.Errorf("RenderMarkdown(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestLinkWithABarKeepsItsURL(t *testing.T) {
	if got, want := RenderMarkdown(markdown.Parse("[a](https://x.y/?q=1|2)")), "<https://x.y/?q=1%7C2|a>"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestRenderMarkdownTableIsAFence(t *testing.T) {
	got := RenderMarkdown(markdown.Parse("| Name | Age |\n|------|-----|\n| Alice | 30 |"))
	if !strings.HasPrefix(got, "```") || !strings.Contains(got, "Name") || !strings.Contains(got, "Alice") {
		t.Errorf("table rendered as %q", got)
	}
}

func TestToMarkdown(t *testing.T) {
	tests := []struct{ in, want string }{
		{"*bold* _italic_ ~struck~", "**bold** _italic_ ~~struck~~"},
		{"```\ncode\n```", "```\ncode\n```"},
		{"2 * 3 and 4 * 5, ~10 to ~20", "2 * 3 and 4 * 5, ~10 to ~20"},
		{"*total*: 2 * 3", "**total**: 2 * 3"},
		{"`rm -rf *` and `a*b*c`", "`rm -rf *` and `a*b*c`"},
		{"```\nx = *a*\n```", "```\nx = *a*\n```"},
		{"*bold with `*` inside*", "**bold with `*` inside**"},
		{"run `npm i` then *restart*", "run `npm i` then **restart**"},
		{"```\na *1*\n```\n*bold*\n```\nb *2*\n```", "```\na *1*\n```\n**bold**\n```\nb *2*\n```"},
	}
	for _, tt := range tests {
		if got := ToMarkdown(tt.in); got != tt.want {
			t.Errorf("ToMarkdown(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestLabelledLinksAreRead(t *testing.T) {
	tests := []struct{ in, url, label string }{
		{"<https://x.y/a_b?c=1&d=(2)|my label>", "https://x.y/a_b?c=1&d=(2)", "my label"},
		{"*<https://x.y|[1] a>*", "https://x.y", "[1] a"},
		{"<https://x.y/?a&amp;b|l>", "https://x.y/?a&amp;b", "l"},
		{"<mailto:a@x.y|Ann>", "mailto:a@x.y", "Ann"},
	}
	for _, tt := range tests {
		root := ParseMessage(tt.in)
		p := root.Children[0].(*markdown.Paragraph)
		if s, ok := p.Children[0].(*markdown.Strong); ok {
			p.Children = s.Children
		}
		link, ok := p.Children[0].(*markdown.Link)
		if !ok || len(p.Children) != 1 || link.URL != tt.url || markdown.PlainText(link) != tt.label {
			t.Errorf("ParseMessage(%q) = %s, want a link to %s", tt.in, markdown.String(root), tt.url)
		}
	}
	for in, want := range map[string]string{
		"See this!<https://x.y|Docs>":  "See this\\![Docs](https://x.y)\n",
		"<https://x.y|Run `make [a]`>": "[Run `make [a]`](https://x.y)\n",
	} {
		if got := markdown.String(ParseMessage(in)); got != want {
			t.Errorf("ParseMessage(%q) = %q, want %q", in, got, want)
		}
	}
	if got := markdown.PlainText(ParseMessage("`<https://x.y|l>`")); got != "<https://x.y|l>" {
		t.Errorf("a link in code became %q", got)
	}
}

func TestPastedURLIsUnchanged(t *testing.T) {
	const url = "https://example.com/?a=1&amp;b=2"
	p := ParseMessage("see " + url).Children[0].(*markdown.Paragraph)
	if link, ok := p.Children[1].(*markdown.Link); !ok || link.URL != url || markdown.PlainText(p) != "see "+url {
		t.Errorf("got %q linking to %+v", markdown.PlainText(p), p.Children[1])
	}
}

func TestParseMessageKeepsAllText(t *testing.T) {
	tests := []struct{ in, want string }{
		{"```foo\nbar```", "foo\nbar"},
		{"see ```a\nb``` then", "see\n\na\nb\n\nthen"},
		{"```\ncode\n``` more *text*", "code\n\nmore text"},
		{"Status\n---", "Status\n---"},
		{"Status\n===\nok", "Status\n===\nok"},
		{"```\n---\n```", "---"},
		{"> ```\n> *ptr*\n> ```\n*b*", "*ptr*\n\nb"},
		{"```\r\nx\r\n```", "x"},
		{"# 1 issue", "# 1 issue"},
		{"> ---", "---"},
		{`\\server\_share\`, `\\server\_share\`},
		{"`C:\\_dir` and *C:\\_dir*", `C:\_dir and C:\_dir`},
		{"write &amp; not &", "write &amp; not &"},
		{"see https://x.y/*a*b/~me~/ *now*", "see https://x.y/*a*b/~me~/ now"},
		{"*https://x.y/z*", "https://x.y/z"},
		{"```code``` - item", "code\n\n- item"},
		{"```code``` \\- item", "code\n\n\\- item"},
		{"2.", "2."},
		{"[ERROR]: timeout", "[ERROR]: timeout"},
		{"``` a", "``` a"},
		{"> > ``` a\n> > b\n> c", "``` a\nb\nc"},
		{"```sql\nselect 2 * 3", "```sql\nselect 2 * 3"},
	}
	for _, tt := range tests {
		if got := markdown.PlainText(ParseMessage(tt.in)); got != tt.want {
			t.Errorf("plain text of %q = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestParseMessage(t *testing.T) {
	tests := []struct{ in, want string }{
		{"*bold* _italic_ ~struck~", "bold italic struck"},
		{"", ""},
		{"Hello world", "Hello world"},
		{"`const x = 1`", "const x = 1"},
	}
	for _, tt := range tests {
		if got := markdown.PlainText(ParseMessage(tt.in)); got != tt.want {
			t.Errorf("plain text of %q = %q, want %q", tt.in, got, tt.want)
		}
	}
	long := strings.Repeat("*a* ", maxParseLength/4+1)
	root := ParseMessage(long)
	if got := markdown.PlainText(root); got != long {
		t.Errorf("text over the parse budget was changed")
	}
}
