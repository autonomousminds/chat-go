package telegram

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	iutf16 "github.com/autonomousminds/chat-go/internal/utf16"
	"github.com/autonomousminds/chat-go/markdown"
)

func TestSplitPlain(t *testing.T) {
	fits := func(n int) func(string) bool {
		return func(s string) bool { return utf8.RuneCountInString(s) <= n }
	}
	tests := []struct {
		name string
		in   string
		fits func(string) bool
		want []string
	}{
		{"fits", "short", fits(10), []string{"short"}},
		{"paragraph", "aaaa bbbb\n\ncccc", fits(12), []string{"aaaa bbbb", "cccc"}},
		{"line", "aaaa bbbb\ncccc", fits(12), []string{"aaaa bbbb", "cccc"}},
		{"word", "aaaa bbbb cccc", fits(12), []string{"aaaa bbbb", "cccc"}},
		{"hard", strings.Repeat("a", 25), fits(10), []string{strings.Repeat("a", 10), strings.Repeat("a", 10), strings.Repeat("a", 5)}},
		// The newline is below half of what fits, so it is not used.
		{"short part", "a\n" + strings.Repeat("b", 18), fits(10), []string{"a\n" + strings.Repeat("b", 8), strings.Repeat("b", 10)}},
		// Telegram counts UTF-16 units: a pair is never split.
		{"surrogate pair", "aa😀😀", func(s string) bool { return iutf16.Len(s) <= 3 }, []string{"aa", "😀", "😀"}},
	}
	for _, tt := range tests {
		if got := splitPlain(tt.in, tt.fits); !slices.Equal(got, tt.want) {
			t.Errorf("%s: got %q, want %q", tt.name, got, tt.want)
		}
	}
}

func TestSplitPlainKeepsEmojiPlaceholders(t *testing.T) {
	// The longest fitting prefix ends inside the placeholder.
	in := "aaaaaaaa{{emoji:thumbs_up}}bbbb"
	got := splitPlain(in, func(s string) bool {
		return utf8.RuneCountInString(strings.ReplaceAll(s, "{{emoji:thumbs_up}}", "👍")) <= 10
	})
	if want := []string{"aaaaaaaa", "{{emoji:thumbs_up}}bbbb"}; !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestSplitMarkdownReturnsARootThatFits(t *testing.T) {
	root := markdown.Parse("hello")
	parts := splitMarkdown(root, fitsRendered(100))
	if len(parts) != 1 || parts[0] != root {
		t.Errorf("got %d parts", len(parts))
	}
}

func TestSplitMarkdownSendsAnUnsplittableValueWhole(t *testing.T) {
	url := "https://example.com/" + strings.Repeat("x", 200)
	parts := splitMarkdown(markdown.Parse("[click here]("+url+")"), fitsRendered(100))
	if len(parts) != 1 || markdown.String(parts[0]) != "[click here]("+url+")\n" {
		t.Errorf("got %d parts: %q", len(parts), RenderMarkdown(parts[0]))
	}
}

func TestSplitMarkdownPacksBlocks(t *testing.T) {
	var src []string
	for i := range 40 {
		src = append(src, fmt.Sprintf("## Section %d\n\n- value_%d.", i+1, i))
	}
	root := markdown.Parse(strings.Join(src, "\n\n"))
	fits := fitsRendered(200)
	parts := splitMarkdown(root, fits)
	if len(parts) < 2 {
		t.Fatalf("got %d parts", len(parts))
	}
	var joined []string
	for i, p := range parts {
		if !fits(p) {
			t.Errorf("part %d does not fit: %q", i, RenderMarkdown(p))
		}
		if i+1 < len(parts) && fits(markdown.Doc(append(slices.Clone(p.Children), parts[i+1].Children[0])...)) {
			t.Errorf("part %d is not full", i)
		}
		joined = append(joined, strings.TrimSpace(markdown.String(p)))
	}
	if got, want := strings.Join(joined, "\n\n"), strings.TrimSpace(markdown.String(root)); got != want {
		t.Errorf("content changed:\n got %q\nwant %q", got, want)
	}
}

func TestSplitMarkdownReopensBold(t *testing.T) {
	words := wordList(60, "word")
	parts := splitMarkdown(markdown.Parse("**"+strings.Join(words, " ")+"**"), fitsRendered(100))
	if len(parts) < 2 {
		t.Fatalf("got %d parts", len(parts))
	}
	var inner []string
	for _, p := range parts {
		s := RenderMarkdown(p)
		if len(s) > 100 || !strings.HasPrefix(s, "*") || !strings.HasSuffix(s, "*") {
			t.Errorf("part %q", s)
		}
		inner = append(inner, s[1:len(s)-1])
	}
	if got := strings.Join(inner, " "); got != strings.Join(words, " ") {
		t.Errorf("words changed: %q", got)
	}
}

func TestSplitMarkdownCode(t *testing.T) {
	var lines []string
	for i := range 50 {
		lines = append(lines, fmt.Sprintf("line %d", i))
	}
	fits := fitsRendered(120)
	parts := splitMarkdown(markdown.Parse("```ts\n"+strings.Join(lines, "\n")+"\n```"), fits)
	if len(parts) < 2 {
		t.Fatalf("got %d parts", len(parts))
	}
	var values []string
	for _, p := range parts {
		code, ok := p.Children[0].(*markdown.Code)
		if len(p.Children) != 1 || !ok || code.Lang != "ts" || !fits(p) {
			t.Fatalf("part %q", RenderMarkdown(p))
		}
		values = append(values, code.Value)
	}
	if got := strings.Join(values, "\n"); got != strings.Join(lines, "\n") {
		t.Errorf("code changed: %q", got)
	}

	tests := []struct {
		value string
		want  []string
	}{
		// Code breaks at newlines, even one below half of a part.
		{"short\nalpha beta gamma delta epsilon\nzeta eta", []string{"short", "alpha beta gamma delta epsilon", "zeta eta"}},
		// A line longer than a part is cut, not broken at spaces.
		{"one two three four five six seven eight", []string{"one two three four five six seve", "n eight"}},
	}
	for _, tt := range tests {
		var got []string
		for _, p := range splitMarkdown(markdown.Doc(markdown.CodeBlock(tt.value, "")), fitsRendered(40)) {
			got = append(got, textOf(p))
		}
		if !slices.Equal(got, tt.want) {
			t.Errorf("%q: got %q, want %q", tt.value, got, tt.want)
		}
	}
}

func TestSplitMarkdownContinuesListNumbers(t *testing.T) {
	var src, want []string
	for i := 1; i <= 30; i++ {
		src = append(src, fmt.Sprintf("%d. item number %d", i, i))
		want = append(want, fmt.Sprintf(`%d\. item number %d`, i, i))
	}
	parts := splitMarkdown(markdown.Parse(strings.Join(src, "\n")), fitsRendered(150))
	if len(parts) < 2 {
		t.Fatalf("got %d parts", len(parts))
	}
	var got []string
	for _, p := range parts {
		got = append(got, strings.Split(RenderMarkdown(p), "\n")...)
	}
	if !slices.Equal(got, want) {
		t.Errorf("got %q", got)
	}
}

func TestSplitMarkdownRepeatsTableHeaders(t *testing.T) {
	src := "| Name | Value |\n|---|---|\n"
	var want []string
	for i := range 30 {
		src += fmt.Sprintf("| r%d | v%d |\n", i, i)
		want = append(want, fmt.Sprintf("r%d|v%d", i, i))
	}
	parts := splitMarkdown(markdown.Parse(src), fitsRendered(200))
	if len(parts) < 2 {
		t.Fatalf("got %d parts", len(parts))
	}
	var seen []string
	for _, p := range parts {
		rendered := RenderMarkdown(p)
		lines := strings.Split(rendered, "\n")
		if len(rendered) > 200 || lines[0] != "```" || !strings.HasPrefix(strings.TrimSpace(lines[1]), "Name") {
			t.Errorf("part %q", rendered)
		}
		rows := tableRows(p)
		if !slices.Equal(rows[0], []string{"Name", "Value"}) {
			t.Errorf("header %q", rows[0])
		}
		for _, r := range rows[1:] {
			seen = append(seen, strings.Join(r, "|"))
		}
	}
	if !slices.Equal(seen, want) {
		t.Errorf("rows %q", seen)
	}
}

func TestSplitMarkdownKeepsSplitCellsInTheirColumns(t *testing.T) {
	words := wordList(12, "w")
	fits := func(r *markdown.Root) bool { return utf8.RuneCountInString(markdown.String(r)) <= 70 }
	parts := splitMarkdown(markdown.Parse("| A | B | C |\n|---|---|---|\n| p | q | r |\n| x | "+strings.Join(words, " ")+" | z |"), fits)
	if len(parts) < 2 {
		t.Fatalf("got %d parts", len(parts))
	}
	var split [][]string
	for i, p := range parts {
		rows := tableRows(p)
		if !fits(p) || !slices.Equal(rows[0], []string{"A", "B", "C"}) {
			t.Errorf("part %d: %q", i, markdown.String(p))
		}
		for _, r := range rows {
			if len(r) != 3 {
				t.Errorf("row %q", r)
			}
		}
		split = append(split, rows[1:]...)
	}
	if !slices.Equal(split[0], []string{"p", "q", "r"}) {
		t.Errorf("first row %q", split[0])
	}
	split = split[1:]
	var middle []string
	for i, r := range split {
		if (i == 0) != (r[0] == "x") || (i == len(split)-1) != (r[2] == "z") {
			t.Errorf("row %d out of column: %q", i, r)
		}
		middle = append(middle, r[1])
	}
	if got := strings.Join(middle, " "); got != strings.Join(words, " ") {
		t.Errorf("cell text %q", got)
	}
}

func fitsRendered(limit int) func(*markdown.Root) bool {
	return func(r *markdown.Root) bool { return len(RenderMarkdown(r)) <= limit }
}

func wordList(n int, prefix string) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("%s%d", prefix, i)
	}
	return out
}

func tableRows(r *markdown.Root) [][]string {
	var rows [][]string
	for _, child := range r.Children {
		table, ok := child.(*markdown.Table)
		if !ok {
			continue
		}
		for _, row := range table.Children {
			var cells []string
			for _, cell := range markdown.Children(row) {
				cells = append(cells, textOf(cell))
			}
			rows = append(rows, cells)
		}
	}
	return rows
}

// textOf is the text of n's leaves, without separators.
func textOf(n markdown.Node) string {
	if v := markdown.Value(n); v != "" {
		return v
	}
	var b strings.Builder
	for _, c := range markdown.Children(n) {
		b.WriteString(textOf(c))
	}
	return b.String()
}
