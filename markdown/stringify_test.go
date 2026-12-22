package markdown

import "testing"

// With "_" as the marker, two neighbours never work next to each other.
func TestUnderscoresDoNotMeet(t *testing.T) {
	tree := Doc(P(I(T("a")), B(T("b")), T(" c")))
	if got, want := String(tree, StringifyOptions{Emphasis: '_'}), "_a_**b** c\n"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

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
