package markdown

import (
	"regexp"
	"strings"
	"unicode/utf8"
)

// TableASCII renders a table as padded plain text, for platforms with no
// table markup. Its cells have only text, so the addresses of links are left
// out:
//
//	Name  | Age
//	------|----
//	Alice | 30
func TableASCII(t *Table) string {
	rows := make([][]string, 0, len(t.Children))
	for _, row := range t.Children {
		cells := make([]string, 0, len(Children(row)))
		for _, cell := range Children(row) {
			cells = append(cells, PlainText(cell))
		}
		rows = append(rows, cells)
	}
	if len(rows) == 0 {
		return ""
	}
	return GridASCII(rows[0], rows[1:])
}

// GridASCII renders a header row and data rows as padded plain text, each on
// one line.
func GridASCII(headers []string, rows [][]string) string {
	all := make([][]string, 0, 1+len(rows))
	for _, r := range append([][]string{headers}, rows...) {
		cells := make([]string, len(r))
		for i, c := range r {
			cells[i] = lineBreaks.ReplaceAllString(c, " ")
		}
		all = append(all, cells)
	}
	cols := 0
	for _, r := range all {
		cols = max(cols, len(r))
	}
	if cols == 0 {
		return ""
	}
	widths := make([]int, cols)
	for _, r := range all {
		for i, c := range r {
			widths[i] = max(widths[i], utf8.RuneCountInString(c))
		}
	}
	line := func(cells []string) string {
		padded := make([]string, cols)
		for i := range cols {
			c := ""
			if i < len(cells) {
				c = cells[i]
			}
			padded[i] = c + strings.Repeat(" ", widths[i]-utf8.RuneCountInString(c))
		}
		return strings.TrimRight(strings.Join(padded, " | "), " ")
	}
	dashes := make([]string, cols)
	for i, w := range widths {
		dashes[i] = strings.Repeat("-", w)
	}
	out := []string{line(all[0]), strings.Join(dashes, "-|-")}
	for _, r := range all[1:] {
		out = append(out, line(r))
	}
	return strings.Join(out, "\n")
}

var lineBreaks = regexp.MustCompile(`\r\n|\r|\n`)
