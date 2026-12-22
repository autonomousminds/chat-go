package plaintext

import (
	"testing"

	"github.com/autonomousminds/chat-go/markdown"
)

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
