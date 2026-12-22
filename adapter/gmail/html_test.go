package gmail

import (
	"strings"
	"testing"
)

func TestHiddenElementsAreNotText(t *testing.T) {
	for _, name := range []string{"script", "style", "title", "template", "noscript"} {
		if got := htmlToText("a<" + name + ">hidden</" + name + ">b"); got != "ab" {
			t.Errorf("<%s>: %q", name, got)
		}
	}
}

// An element without an end tag that counted as open would nest what follows
// until it is too deep to show.
func TestVoidElementsDoNotNest(t *testing.T) {
	for _, name := range []string{"area", "base", "br", "col", "embed", "hr", "img", "input", "link", "meta", "source", "track", "wbr"} {
		if got := htmlToText(strings.Repeat("<"+name+">", maxHTMLDepth+1) + "text"); !strings.HasSuffix(got, "text") {
			t.Errorf("<%s>: %q", name, got)
		}
	}
}

func TestBlocksAreSetApart(t *testing.T) {
	for breaks, names := range map[string][]string{
		"\n\n": {"p", "h1", "h2", "h3", "h4", "h5", "h6", "pre", "table", "ul", "ol"},
		"\n": {"div", "tr", "section", "article", "header", "footer", "main", "nav", "aside", "form", "center", "address",
			"figure", "figcaption", "fieldset", "caption", "dt", "dd"},
	} {
		for _, name := range names {
			if got, want := htmlToText("a<"+name+">b</"+name+">c"), "a"+breaks+"b"+breaks+"c"; got != want {
				t.Errorf("<%s>: %q, want %q", name, got, want)
			}
		}
	}
}

func TestRulesAndImages(t *testing.T) {
	for in, want := range map[string]string{
		"a<hr>b":                           "a\n---\nb",
		"a<br><hr>b":                       "a\n---\nb",
		`<img alt="Logo"> Acme`:            "Logo Acme",
		"<script><img alt=x><hr></script>": "",
	} {
		if got := htmlToText(in); got != want {
			t.Errorf("%s: %q, want %q", in, got, want)
		}
	}
}

func TestLinks(t *testing.T) {
	for in, want := range map[string]string{
		`<a href="#top">up</a>`:                  "up",
		`<a href="JavaScript:x()">run</a>`:       "run",
		`<a>name</a>`:                            "name",
		`<a href="mailto:a@example.com">Ann</a>`: "Ann [a@example.com]",
	} {
		if got := htmlToText(in); got != want {
			t.Errorf("%s: %q, want %q", in, got, want)
		}
	}
}

// Cells, rows and definitions without end tags, deeper than text is shown if they nested.
func TestLongTablesAndListsWithoutEndTags(t *testing.T) {
	got := htmlToText("<table>" + strings.Repeat("<tr><td>a<td>b", maxHTMLDepth) + "</table>")
	if want := strings.TrimSuffix(strings.Repeat("a\tb\n", maxHTMLDepth), "\n"); got != want {
		t.Errorf("%d rows: %.60q…", strings.Count(got, "\n")+1, got)
	}
	got = htmlToText("<table><tr>" + strings.Repeat("<td>a", maxHTMLDepth+1) + "</table>")
	if want := strings.TrimSuffix(strings.Repeat("a\t", maxHTMLDepth+1), "\t"); got != want {
		t.Errorf("cells: %.60q…", got)
	}
	got = htmlToText("<dl>" + strings.Repeat("<dt>a<dd>b", maxHTMLDepth) + "</dl>")
	if want := strings.TrimSuffix(strings.Repeat("a\nb\n", maxHTMLDepth), "\n"); got != want {
		t.Errorf("definitions: %.60q…", got)
	}
	// A table in a cell ends neither the cell nor its row.
	if got := htmlToText("<table><tr><td>a<table><tr><td>b</table>c<td>d</table>"); got != "a\n\nb\n\nc\td" {
		t.Errorf("nested table: %q", got)
	}
}

func TestDepthLimits(t *testing.T) {
	nest := func(n int, name, s string) string {
		return strings.Repeat("<"+name+">", n) + s + strings.Repeat("</"+name+">", n)
	}
	if got := htmlToText(nest(maxHTMLDepth, "b", "text")); got != "text" {
		t.Errorf("text at the depth limit: %q", got)
	}
	if got := htmlToText(nest(maxHTMLDepth+1, "b", "text") + " after"); got != "... after" {
		t.Errorf("text below the depth limit: %q", got)
	}
	if got, want := htmlToText(nest(maxQuoteDepth, "blockquote", "text")), strings.Repeat("> ", maxQuoteDepth)+"text"; got != want {
		t.Errorf("quote at the limit: %q", got)
	}
	if got, want := htmlToText(nest(maxQuoteDepth+1, "blockquote", "text")), strings.Repeat("> ", maxQuoteDepth)+"text"; got != want {
		t.Errorf("quote over the limit: %q", got)
	}
}

func TestListNumber(t *testing.T) {
	tests := []struct {
		n    int
		kind string
		want string
	}{
		{0, "", "0"}, {12, "1", "12"}, {-1, "a", "-1"}, {0, "a", "0"},
		{1, "a", "a"}, {26, "a", "z"}, {27, "A", "AA"}, {52, "a", "az"}, {53, "a", "ba"}, {702, "a", "zz"}, {703, "a", "aaa"},
		{0, "i", "0"}, {1, "i", "i"}, {3, "i", "iii"}, {4, "i", "iv"}, {5, "i", "v"}, {8, "i", "viii"}, {9, "i", "ix"}, {10, "i", "x"},
		{40, "i", "xl"}, {50, "i", "l"}, {90, "i", "xc"}, {100, "i", "c"}, {400, "i", "cd"}, {500, "i", "d"}, {900, "i", "cm"}, {1000, "i", "m"},
		{1994, "I", "MCMXCIV"}, {3999, "I", "MMMCMXCIX"}, {4000, "I", "4000"},
	}
	for _, tt := range tests {
		if got := listNumber(tt.n, tt.kind); got != tt.want {
			t.Errorf("listNumber(%d, %q) = %q, want %q", tt.n, tt.kind, got, tt.want)
		}
	}
}
