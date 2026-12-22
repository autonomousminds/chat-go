package plaintext

import (
	"strings"
	"testing"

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
