package markdown

import (
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// StringifyOptions changes how String writes Markdown.
type StringifyOptions struct {
	// Bullet is the marker of unordered list items: '*' (the default), '-'
	// or '+'.
	Bullet byte
	// Emphasis is the emphasis marker: '*' (the default) or '_'.
	Emphasis byte
	// Handlers replace the writer for the node kinds they are keyed by, such
	// as "strong". A handler is responsible for its own escaping; it can call
	// back into w to write children.
	Handlers map[string]func(w *Writer, n Node) string
}

// String writes the tree as GitHub Flavored Markdown.
func String(n Node, opts ...StringifyOptions) string {
	var o StringifyOptions
	if len(opts) > 0 {
		o = opts[0]
	}
	if o.Bullet == 0 {
		o.Bullet = '*'
	}
	if o.Emphasis == 0 {
		o.Emphasis = '*'
	}
	w := &Writer{opts: o}
	return w.Node(n) + "\n"
}

// A Writer writes Markdown for String and for the custom handlers passed to
// it.
type Writer struct {
	opts StringifyOptions
}

// Node returns the Markdown for n.
func (w *Writer) Node(n Node) string {
	if h, ok := w.opts.Handlers[n.Kind()]; ok {
		return h(w, n)
	}
	switch n := n.(type) {
	case *Root:
		return w.Blocks(n.Children)
	case *Paragraph:
		return w.Inline(n.Children)
	case *Heading:
		return strings.Repeat("#", max(1, min(6, n.Depth))) + " " + w.Inline(n.Children)
	case *ThematicBreak:
		return "***"
	case *Blockquote:
		return prefixLines(w.Blocks(n.Children), "> ", ">")
	case *List:
		return w.list(n)
	case *ListItem:
		return w.Blocks(n.Children)
	case *Code:
		return fence(n)
	case *HTML:
		return n.Value
	case *Text:
		return escapeText(n.Value)
	case *Emphasis:
		m := string(w.opts.Emphasis)
		return m + w.Inline(n.Children) + m
	case *Strong:
		m := strings.Repeat(string(w.opts.Emphasis), 2)
		return m + w.Inline(n.Children) + m
	case *Delete:
		return "~~" + w.Inline(n.Children) + "~~"
	case *InlineCode:
		return codeSpan(n.Value)
	case *Break:
		return "\\\n"
	case *Link:
		label := w.Inline(n.Children)
		if n.Title == "" && (label == n.URL || "mailto:"+label == n.URL) && isAutolinkable(n.URL) {
			return "<" + n.URL + ">"
		}
		return "[" + label + "](" + destination(n.URL) + title(n.Title) + ")"
	case *Image:
		return "![" + escapeText(n.Alt) + "](" + destination(n.URL) + title(n.Title) + ")"
	case *Table:
		return w.table(n)
	case *TableRow, *TableCell:
		return w.Inline(Children(n))
	}
	return ""
}

// Blocks writes block nodes separated by blank lines.
func (w *Writer) Blocks(nodes []Node) string { return w.blocks(nodes, "\n\n") }

func (w *Writer) blocks(nodes []Node, sep string) string {
	parts := make([]string, 0, len(nodes))
	for i, n := range nodes {
		// Two adjacent lists would merge into one; a comment keeps them apart.
		if i > 0 {
			if _, ok := n.(*List); ok {
				if _, ok := nodes[i-1].(*List); ok {
					parts = append(parts, "<!---->")
				}
			}
		}
		parts = append(parts, w.Node(n))
	}
	return strings.Join(parts, sep)
}

// Inline writes inline nodes one after another.
func (w *Writer) Inline(nodes []Node) string {
	var b strings.Builder
	for _, n := range nodes {
		b.WriteString(w.Node(n))
	}
	return b.String()
}

func (w *Writer) list(n *List) string {
	sep := "\n"
	if n.Spread {
		sep = "\n\n"
	}
	items := make([]string, 0, len(n.Children))
	for i, item := range n.Children {
		marker := string(w.opts.Bullet) + " "
		if n.Ordered {
			start := n.Start
			if start == 0 {
				start = 1
			}
			marker = strconv.Itoa(start+i) + ". "
		}
		var content string
		if li, ok := item.(*ListItem); ok {
			if li.Checked != nil {
				marker += map[bool]string{true: "[x] ", false: "[ ] "}[*li.Checked]
			}
			sep := "\n"
			if li.Spread || n.Spread {
				sep = "\n\n"
			}
			content = w.blocks(li.Children, sep)
		} else {
			content = w.Node(item)
		}
		indent := strings.Repeat(" ", len(marker))
		lines := strings.Split(content, "\n")
		for j := 1; j < len(lines); j++ {
			if lines[j] != "" {
				lines[j] = indent + lines[j]
			}
		}
		items = append(items, marker+strings.Join(lines, "\n"))
	}
	return strings.Join(items, sep)
}

func (w *Writer) table(n *Table) string {
	rows := make([][]string, 0, len(n.Children))
	cols := len(n.Align)
	for _, row := range n.Children {
		var cells []string
		for _, cell := range Children(row) {
			cells = append(cells, strings.ReplaceAll(w.Inline(Children(cell)), "|", `\|`))
		}
		cols = max(cols, len(cells))
		rows = append(rows, cells)
	}
	if len(rows) == 0 || cols == 0 {
		return ""
	}
	widths := make([]int, cols)
	for i := range widths {
		widths[i] = 3
	}
	for _, row := range rows {
		for i, c := range row {
			widths[i] = max(widths[i], utf8.RuneCountInString(c))
		}
	}
	line := func(cells []string) string {
		var b strings.Builder
		b.WriteString("|")
		for i := range cols {
			c := ""
			if i < len(cells) {
				c = cells[i]
			}
			b.WriteString(" " + c + strings.Repeat(" ", widths[i]-utf8.RuneCountInString(c)) + " |")
		}
		return b.String()
	}
	out := []string{line(rows[0])}
	var delim strings.Builder
	delim.WriteString("|")
	for i := range cols {
		a := AlignNone
		if i < len(n.Align) {
			a = n.Align[i]
		}
		d := strings.Repeat("-", widths[i])
		switch a {
		case AlignLeft:
			d = ":" + d[1:]
		case AlignRight:
			d = d[1:] + ":"
		case AlignCenter:
			d = ":" + d[2:] + ":"
		}
		delim.WriteString(" " + d + " |")
	}
	out = append(out, delim.String())
	for _, r := range rows[1:] {
		out = append(out, line(r))
	}
	return strings.Join(out, "\n")
}

func fence(n *Code) string {
	marker := "```"
	for strings.Contains(n.Value, marker) {
		marker += "`"
	}
	info := n.Lang
	if n.Meta != "" {
		info += " " + n.Meta
	}
	return marker + info + "\n" + n.Value + "\n" + marker
}

// codeSpan wraps value in enough backticks that none inside close it early.
func codeSpan(value string) string {
	longest, run := 0, 0
	for _, r := range value {
		if r == '`' {
			run++
			longest = max(longest, run)
		} else {
			run = 0
		}
	}
	ticks := strings.Repeat("`", longest+1)
	if strings.HasPrefix(value, "`") || strings.HasSuffix(value, "`") ||
		(len(value) > 1 && value[0] == ' ' && value[len(value)-1] == ' ' && strings.TrimSpace(value) != "") {
		value = " " + value + " "
	}
	return ticks + value + ticks
}

// escapeText escapes the characters of a text node that Markdown would
// otherwise read as markup.
func escapeText(s string) string {
	var b strings.Builder
	runes := []rune(s)
	atLineStart := true
	for i, r := range runes {
		switch r {
		case '\\', '*', '`', '[', ']', '<':
			b.WriteByte('\\')
		case '_':
			// An underscore inside a word, as in snake_case, cannot open
			// emphasis.
			if !(i > 0 && i < len(runes)-1 && isWordRune(runes[i-1]) && isWordRune(runes[i+1])) {
				b.WriteByte('\\')
			}
		case '~':
			if i+1 < len(runes) && runes[i+1] == '~' {
				b.WriteByte('\\')
			}
		case '#', '>':
			if atLineStart {
				b.WriteByte('\\')
			}
		case '-', '+':
			if atLineStart && (i+1 == len(runes) || runes[i+1] == ' ') {
				b.WriteByte('\\')
			}
		case '&':
			if looksLikeEntity(runes[i:]) {
				b.WriteByte('\\')
			}
		}
		b.WriteRune(r)
		if r == '\n' {
			atLineStart = true
		} else if r != ' ' {
			atLineStart = false
		}
	}
	return ruleEscape(orderedMarkerEscape(b.String()))
}

// orderedMarkerEscape stops a line such as "1. not a list" from becoming a
// list item.
func orderedMarkerEscape(s string) string {
	lines := strings.Split(s, "\n")
	for i, line := range lines {
		j := 0
		for j < len(line) && j < 9 && line[j] >= '0' && line[j] <= '9' {
			j++
		}
		if j > 0 && j < len(line) && (line[j] == '.' || line[j] == ')') && (j+1 == len(line) || line[j+1] == ' ') {
			lines[i] = line[:j] + `\` + line[j:]
		}
	}
	return strings.Join(lines, "\n")
}

// ruleEscape stops a line of dashes or equals signs from becoming a rule or,
// under another line, the underline of a heading or the delimiter of a table.
func ruleEscape(s string) string {
	if !strings.ContainsAny(s, "-=") {
		return s
	}
	lines := strings.Split(s, "\n")
	for i, line := range lines {
		if i == 0 && (strings.Count(line, "-") < 3 || strings.Trim(line, "- \t") != "") {
			continue // only a rule needs no line above it
		}
		if strings.ContainsAny(line, "-=") && strings.Trim(line, "-=|: \t") == "" {
			start := len(line) - len(strings.TrimLeft(line, " \t"))
			lines[i] = line[:start] + `\` + line[start:]
		}
	}
	return strings.Join(lines, "\n")
}

func looksLikeEntity(rs []rune) bool {
	for i := 1; i < len(rs) && i < 33; i++ {
		switch r := rs[i]; {
		case r == ';':
			return i > 1
		case r == '#' && i == 1, unicode.IsLetter(r), unicode.IsDigit(r):
		default:
			return false
		}
	}
	return false
}

func isWordRune(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }

func isAutolinkable(url string) bool {
	if strings.ContainsAny(url, " <>") {
		return false
	}
	scheme, _, ok := strings.Cut(url, ":")
	return ok && len(scheme) >= 2
}

func destination(url string) string {
	if url == "" || strings.ContainsAny(url, " ()<>") {
		return "<" + strings.NewReplacer("<", `\<`, ">", `\>`).Replace(url) + ">"
	}
	return url
}

func title(t string) string {
	if t == "" {
		return ""
	}
	return ` "` + strings.ReplaceAll(t, `"`, `\"`) + `"`
}

// prefixLines puts prefix before every line of s, and blank before empty
// lines.
func prefixLines(s, prefix, blank string) string {
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		if l == "" {
			lines[i] = blank
		} else {
			lines[i] = prefix + l
		}
	}
	return strings.Join(lines, "\n")
}
