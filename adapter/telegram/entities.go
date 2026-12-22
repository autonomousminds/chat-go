package telegram

import (
	"cmp"
	"regexp"
	"slices"
	"unicode"

	"github.com/autonomousminds/chat-go/markdown"
)

// ParseMessage turns the text of an incoming message, with its entities, into
// a Markdown tree. As in Telegram, only the entities format the text: marks
// that a person typed, such as the ones in "__init__" or "- a", are text.
func ParseMessage(text string, entities []MessageEntity) *markdown.Root {
	return markdown.Doc(readEntities(text, entities)...)
}

// parseChecklist turns a checklist into its title and a task list.
func parseChecklist(c *Checklist) *markdown.Root {
	title := []markdown.Node{markdown.T("☑️ ")}
	for _, b := range readEntities(c.Title, c.TitleEntities) {
		title = append(title, markdown.Children(b)...)
	}
	root := markdown.Doc(markdown.P(title...))
	if len(c.Tasks) == 0 {
		return root
	}
	list := &markdown.List{}
	for _, task := range c.Tasks {
		done := task.CompletionDate != 0
		item := &markdown.ListItem{Checked: &done}
		item.Children = readEntities(task.Text, task.TextEntities)
		list.Children = append(list.Children, item)
	}
	root.Children = append(root.Children, list)
	return root
}

func readEntities(text string, entities []MessageEntity) []markdown.Node {
	r := entityReader{runes: []rune(text)}
	index := runeIndex(r.runes)
	var spans []readSpan
	for _, e := range entities {
		s := readSpan{MessageEntity: e}
		s.from = index[min(max(e.Offset, 0), len(index)-1)]
		s.to = index[min(max(e.Offset+e.Length, 0), len(index)-1)]
		if s.from < s.to {
			spans = append(spans, s)
		}
	}
	// Outer entities go before those they contain.
	slices.SortStableFunc(spans, func(a, b readSpan) int {
		return cmp.Or(cmp.Compare(a.from, b.from), cmp.Compare(b.to, a.to))
	})
	return r.blocks(0, len(r.runes), spans)
}

// readSpan is an entity and the runes it covers.
type readSpan struct {
	MessageEntity
	from, to int
}

// entityReader reads the text of a message.
type entityReader struct {
	runes []rune
}

// blocks reads the runes between from and to, with their spans, as quotes,
// code blocks and the paragraphs around them.
func (r entityReader) blocks(from, to int, spans []readSpan) []markdown.Node {
	var out []markdown.Node
	at := from
	for i, s := range spans {
		if s.from < at || !r.isBlock(s) {
			continue
		}
		out = append(out, r.paragraphs(at, s.from, spans)...)
		at = min(s.to, to)
		if s.Type == "code" || s.Type == "pre" {
			out = append(out, markdown.CodeBlock(string(r.runes[s.from:at]), s.Language))
		} else if quoted := r.blocks(s.from, at, clip(spans[i+1:], s.from, at)); len(quoted) > 0 {
			out = append(out, markdown.Quote(quoted...))
		}
	}
	return append(out, r.paragraphs(at, to, spans)...)
}

// isBlock reports whether s stands on lines of its own.
func (r entityReader) isBlock(s readSpan) bool {
	switch s.Type {
	case "pre", "blockquote", "expandable_blockquote":
		return true
	case "code":
		return slices.Contains(r.runes[s.from:s.to], '\n')
	}
	return false
}

// paragraphs reads the runes between from and to as paragraphs, which blank
// lines separate.
func (r entityReader) paragraphs(from, to int, spans []readSpan) []markdown.Node {
	var out []markdown.Node
	text := string(r.runes[from:to])
	add := func(text string) {
		end := from + len([]rune(text))
		if start, stop := r.trim(from, end); start < stop {
			for _, s := range spans {
				if s.Type == "code" { // whose white space counts
					if s.from < start && s.to > start {
						start = max(s.from, from)
					}
					if s.from < stop && s.to > stop {
						stop = min(s.to, end)
					}
				}
			}
			out = append(out, markdown.P(r.inline(start, stop, clip(spans, start, stop), nil)...))
		}
		from = end
	}
	last := 0
	for _, m := range blankLines.FindAllStringIndex(text, -1) {
		add(text[last:m[0]])
		from += m[1] - m[0] // white space of one byte each
		last = m[1]
	}
	add(text[last:])
	return out
}

// inline reads the runes between from and to as text, formatted by spans.
// inside are the types of the entities around them.
func (r entityReader) inline(from, to int, spans []readSpan, inside []string) []markdown.Node {
	var out []markdown.Node
	text := func(from, to int) {
		if from < to {
			out = append(out, markdown.T(string(r.runes[from:to])))
		}
	}
	for i, s := range spans {
		// Marks beside white space would not be read as marks.
		start, end := r.trim(s.from, s.to)
		kind := nodeKind(s.Type)
		if s.from < from || start >= end || kind == "" || slices.Contains(inside, kind) {
			continue
		}
		if s.Type == "code" {
			start, end = s.from, s.to
		}
		content := func() []markdown.Node {
			return r.inline(start, end, clip(spans[i+1:], start, end), append(slices.Clip(inside), kind))
		}
		text(from, start)
		covered := string(r.runes[start:end])
		switch s.Type {
		case "bold":
			out = append(out, markdown.B(content()...))
		case "italic":
			out = append(out, markdown.I(content()...))
		case "strikethrough":
			out = append(out, markdown.S(content()...))
		case "code":
			out = append(out, markdown.C(covered))
		default:
			out = append(out, markdown.A(entityAddress(s.MessageEntity, covered), content()...))
		}
		from = end
	}
	text(from, to)
	return out
}

// nodeKind names the inline node that an entity of a type becomes, or
// returns "" when Markdown has none, as for mentions and underlined text.
// Nodes of one kind do not nest.
func nodeKind(entityType string) string {
	switch entityType {
	case "bold", "italic", "strikethrough", "code":
		return entityType
	case "text_link", "url", "email":
		return "link"
	}
	return ""
}

// entityAddress returns where a link entity that covers text leads.
func entityAddress(e MessageEntity, text string) string {
	switch {
	case e.Type == "text_link":
		return e.URL
	case e.Type == "email":
		return "mailto:" + text
	case !absoluteURL.MatchString(text) || hostPort.MatchString(text):
		return "http://" + text // as Telegram opens "example.com"
	}
	return text
}

// trim moves from and to past the white space at the ends of a stretch.
func (r entityReader) trim(from, to int) (int, int) {
	for from < to && unicode.IsSpace(r.runes[from]) {
		from++
	}
	for from < to && unicode.IsSpace(r.runes[to-1]) {
		to--
	}
	return from, to
}

// clip returns the parts of spans that lie between from and to.
func clip(spans []readSpan, from, to int) []readSpan {
	var out []readSpan
	for _, s := range spans {
		s.from, s.to = max(s.from, from), min(s.to, to)
		if s.from < s.to {
			out = append(out, s)
		}
	}
	return out
}

var blankLines = regexp.MustCompile(`\n[ \t]*\n[ \t\n]*`)
