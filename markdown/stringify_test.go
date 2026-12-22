package markdown

import "testing"

func TestLiteralSeparatorsAreNotRules(t *testing.T) {
	for src, want := range map[string]string{
		"Status  \n\\===\n": "Status\n===",
		"Status\n\\---\n":   "Status\n---",
		"\\---\n":           "---",
	} {
		out := String(Parse(src))
		if got := FromMarkdownToPlainText(out); got != want {
			t.Errorf("%q was written as %q, which reads %q, want %q", src, out, got, want)
		}
	}
}
