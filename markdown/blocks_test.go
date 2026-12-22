package markdown

import (
	"math/rand/v2"
	"strings"
	"testing"
)

// The scanner must agree with Parse on where the last block is: Finish closes a
// marker there, and leaves one in code or in an earlier block alone.
func TestFinishFollowsTheBlocksOfParse(t *testing.T) {
	prefixes := []string{
		"", "", "", "  ", "   ", "    ", "      ", "> ", ">", "> > ", "  > ", "- ", "-     ", "  - ", "    - ",
		"1. ", "2. ", "10. ", "> - ", ">     ", "- > ",
	}
	texts := []string{"a", "a", "b c", "", "---", "===", "--", "# h", "- - -", "| c |", "|---|", "c | d", "--|:-", "--|:", "-|:-:"}
	r := rand.New(rand.NewPCG(1, 2))
	for range 20_000 {
		lines := make([]string, 1+r.IntN(5))
		for i := range lines {
			prefix, text := prefixes[r.IntN(len(prefixes))], texts[r.IntN(len(texts))]
			if text == "" && strings.ContainsAny(prefix, "-.") {
				text = "a" // goldmark strays from CommonMark after an item with an empty first line
			}
			lines[i] = prefix + text
		}
		last := len(lines) - 1
		marked := r.IntN(len(lines))
		lines[marked] += "~~x"
		if marked < last {
			lines[last] += "y" // more than the marks of a block
		}
		doc := strings.Join(lines, "\n")
		if strings.Contains(doc, "--\n") && strings.Contains(doc, "|---|") {
			continue // goldmark can take a "--" alone for the dashes under a header
		}

		var s StreamRenderer
		s.Push(doc)
		committed := s.Committable()
		got := s.Finish()
		if !strings.HasPrefix(got, committed) {
			t.Errorf("Finish(%q) = %q, but %q was sent", doc, got, committed)
		}
		if want := inLastBlock(Parse(doc), "~~x"); want && strings.Contains(proseOf(Parse(got)), "~~") || !want && got != doc {
			t.Errorf("Finish(%q) = %q, want the marker closed: %t", doc, got, want)
		}
	}
}

// inLastBlock reports whether the last block of n is prose that has text.
func inLastBlock(n Node, text string) bool {
	for {
		p, ok := n.(Parent)
		if !ok || len(p.Nodes()) == 0 {
			return false
		}
		switch n.(type) {
		case *Paragraph, *Heading, *TableCell:
			return strings.Contains(PlainText(n), text)
		}
		last := len(p.Nodes()) - 1
		if _, ok := n.(*TableRow); ok {
			for last > 0 && PlainText(p.Nodes()[last]) == "" {
				last-- // a cell that the row does not have
			}
		}
		n = p.Nodes()[last]
	}
}

// proseOf returns the text of the paragraphs and headings in n.
func proseOf(n Node) string {
	switch n := n.(type) {
	case *Paragraph, *Heading, *TableCell:
		return PlainText(n) + "\n"
	case Parent:
		var b strings.Builder
		for _, c := range n.Nodes() {
			b.WriteString(proseOf(c))
		}
		return b.String()
	}
	return ""
}
