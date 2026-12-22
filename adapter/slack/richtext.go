package slack

import (
	"cmp"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// richTextBody renders the rich_text blocks of a message as mrkdwn with
// Markdown lists. Only the blocks tell markup from punctuation that the author
// typed, and how lists nest, which a message's text flattens to lines that
// start with "•". It reports false for messages without such blocks, and for
// blocks with elements it does not know; their text is the best there is.
func richTextBody(ev *event) (string, bool) {
	var bodies []string
	for _, b := range ev.Blocks {
		if isTable(b) || isWordless(b) {
			continue
		}
		elements := list(b["elements"])
		if b["type"] != "rich_text" || slices.ContainsFunc(elements, isUnknownElement) {
			return "", false
		}
		bodies = append(bodies, richTextBlock(elements))
	}
	all := strings.Join(bodies, "\n\n")
	if strings.TrimSpace(all) == "" {
		return "", false
	}
	return labelTokens(all, ev.Text), true
}

// labelTokens gives the mentions in body, which was made from blocks and so has
// only their IDs, the labels that they have in the message's text.
func labelTokens(body, text string) string {
	labelled := map[string]string{}
	for _, m := range labelledToken.FindAllStringSubmatch(text, -1) {
		labelled["<"+m[1]+">"] = m[0]
	}
	return unlabelledToken.ReplaceAllStringFunc(body, func(token string) string {
		return cmp.Or(labelled[token], token)
	})
}

var (
	labelledToken   = regexp.MustCompile(`<([@#][A-Z0-9_]+|!subteam\^[A-Z0-9_]+)\|[^<>]+>`)
	unlabelledToken = regexp.MustCompile(`<(?:[@#][A-Z0-9_]+|!subteam\^[A-Z0-9_]+)>`)
)

func isList(v any) bool {
	e, _ := v.(Block)
	return e["type"] == "rich_text_list"
}

// isUnknownElement reports whether an element of a rich_text block, or
// something in it, is of a kind richTextBlock cannot render.
func isUnknownElement(v any) bool {
	e, _ := v.(Block)
	children := list(e["elements"])
	switch e["type"] {
	case "rich_text_list":
		return slices.ContainsFunc(children, func(item any) bool {
			i, _ := item.(Block)
			return i["type"] != "rich_text_section" || isUnknownElement(i)
		})
	case "rich_text_section", "rich_text_quote", "rich_text_preformatted":
		return slices.ContainsFunc(children, func(child any) bool {
			c, _ := child.(Block)
			switch c["type"] {
			case "text", "link", "emoji", "user", "broadcast", "channel", "usergroup", "date", "color", "team":
				return false
			}
			return true
		})
	}
	return true
}

// richTextBlock renders the elements of one rich_text block. A blank line
// follows a list or a quote, or else the text after it would join its last
// line.
func richTextBlock(elements []any) string {
	var b strings.Builder
	var parents []listLevel // of the last item, and that item itself
	newlines := 0           // at the end of b
	var previous Block
	for i, v := range elements {
		e, _ := v.(Block)
		var text string
		nested := false
		if isList(e) {
			depth := len(parents)
			text, parents = richTextList(e, parents)
			nested = len(parents) > depth
		} else {
			text, parents = richTextElement(e), nil
		}
		if i > 0 {
			want := 1
			first, _, _ := strings.Cut(text, "\n")
			if isList(e) != isList(previous) || previous["type"] == "rich_text_quote" || bareMarker.MatchString(first) || nested && continuesNumbers(e) {
				want = 2
			}
			b.WriteString(strings.Repeat("\n", max(0, want-newlines)))
		}
		b.WriteString(text)
		newlines = len(text) - len(strings.TrimRight(text, "\n"))
		previous = e
	}
	return strings.TrimRight(b.String(), "\n")
}

// listLevel is a level of nesting: the indent that Slack gives its lists, and
// the column where the content of its last item starts.
type listLevel struct{ indent, column int }

// richTextList renders a rich_text_list below the items in parents, outermost
// first, and returns those of a list after it. A nested list follows its parent
// as a list of its own with a higher indent, so each item is indented to the
// content of the last item one level up. The first list may have an indent too.
func richTextList(e Block, parents []listLevel) (string, []listLevel) {
	number, _ := e["indent"].(float64)
	indent := int(number)
	for len(parents) > 0 && parents[len(parents)-1].indent >= indent {
		parents = parents[:len(parents)-1]
	}
	base := 0
	if len(parents) > 0 {
		base = parents[len(parents)-1].column
	}
	offset, _ := e["offset"].(float64)
	column := base
	var lines []string
	for i, item := range list(e["elements"]) {
		marker := "- "
		if e["style"] == "ordered" {
			marker = strconv.Itoa(int(offset)+i+1) + ". "
		}
		column = base + len(marker)
		// Below a blank first line, the text would not belong to the item.
		text := strings.Trim(richTextElement(item.(Block)), "\n")
		for j, line := range strings.Split(text, "\n") {
			if j == 0 {
				lines = append(lines, strings.Repeat(" ", base)+marker+line)
			} else {
				lines = append(lines, strings.Repeat(" ", column)+line)
			}
		}
	}
	return strings.Join(lines, "\n"), append(parents, listLevel{indent, column})
}

// continuesNumbers reports whether an ordered list starts after 1, which
// Markdown does not take for a list right below a line of text.
func continuesNumbers(e Block) bool {
	offset, _ := e["offset"].(float64)
	return e["style"] == "ordered" && offset > 0
}

// richTextElement renders a section, quote or preformatted element.
func richTextElement(e Block) string {
	children := list(e["elements"])
	switch e["type"] {
	case "rich_text_preformatted":
		var code strings.Builder
		for _, child := range children {
			code.WriteString(elementText(child))
		}
		if strings.Contains(code.String(), codeFence) {
			// The fence in the code would end the block.
			return richTextInline(children)
		}
		return codeFence + "\n" + code.String() + "\n" + codeFence
	case "rich_text_quote":
		text := strings.TrimRight(richTextInline(children), "\n")
		return "&gt; " + strings.ReplaceAll(text, "\n", "\n&gt; ")
	}
	return richTextInline(children)
}

// richTextInline renders inline elements. Neighbours share their markers, so
// that bold "a" before bold italic "b" gives *a _b_*: two pairs of markers
// pressed together would be read as text.
func richTextInline(elements []any) string {
	var runs []run
	for _, e := range elements {
		runs = append(runs, elementRuns(e.(Block))...)
	}
	keepWritableMarks(runs)
	// Spaces that start a line are the author's, not indented code.
	return leadingBlank.ReplaceAllStringFunc(writeRuns(runs), encodeByte)
}

// bareMarker matches a list item without text. Below a line of text a "-" alone
// would make a heading of that line, and a "1." would be read as part of it.
var bareMarker = regexp.MustCompile(`^ *(?:-|\d+\.) *$`)

var leadingBlank = regexp.MustCompile(`(?m)^[ \t]`)

// marks is a set of text styles. In nesting order, from the outside, they
// are bold, italic, strike and code.
type marks uint8

const (
	bold marks = 1 << iota
	italic
	strike
	code

	markCount    = 4
	emphasisMark = bold | italic | strike
)

// markers holds the mrkdwn marker of each mark, in nesting order.
const markers = "*_~`"

// shared returns the outer marks that a and b have in common before the
// first, in nesting order, that only one of them has.
func shared(a, b marks) marks {
	differ := a ^ b
	lowest := differ & -differ
	if differ == 0 {
		return a
	}
	return a & (lowest - 1)
}

// A run is a piece of inline text with one set of marks.
type run struct {
	text  string
	marks marks
	// literal text has yet to be escaped; other text is a <…> token.
	literal bool
	// code is the token as it stands in code, if that differs.
	code string
	// first and last are the characters a marker next to the run touches.
	first, last rune
}

func elementRuns(e Block) []run {
	var m marks
	for i, name := range []string{"bold", "italic", "strike", "code"} {
		if styled(e, name) {
			m |= 1 << i
		}
	}
	switch e["type"] {
	case "text", "date", "color", "team":
		text := Unescape(elementText(e))
		if strings.Contains(text, "`") {
			m &^= code // the backtick would end it
		}
		// A marker does not reach over a line break, so each line is a
		// run.
		var runs []run
		for i, line := range strings.Split(text, "\n") {
			if i > 0 {
				runs = append(runs, run{text: "\n", first: '\n', last: '\n'})
			}
			if line != "" {
				first, _ := utf8.DecodeRuneInString(line)
				last, _ := utf8.DecodeLastRuneInString(line)
				runs = append(runs, run{text: line, marks: m, literal: true, first: first, last: last})
			}
		}
		return runs
	}
	text, edge := elementText(e), 'a' // a mention or a link reads as a word
	inCode := ""
	switch e["type"] {
	case "link":
		if label := str(e["text"]); label != "" {
			inCode = text
			if strings.Contains(label, "`") {
				m &^= code // the backtick would end it
			}
			text = "<" + str(e["url"]) + "|" + asciiPunct.ReplaceAllStringFunc(label, encodeByte) + ">"
		}
	case "broadcast":
		text = wrapped("<!", str(e["range"]), ">")
	case "emoji":
		edge = ':'
	}
	if text == "" {
		return nil
	}
	return []run{{text: text, marks: m, code: inCode, first: edge, last: edge}}
}

// keepWritableMarks drops the marks that begin or end where mrkdwn cannot
// say so, such as bold from the middle of a word. The text stays.
func keepWritableMarks(runs []run) {
	for changed := true; changed; {
		changed = false
		for i := 1; i < len(runs); i++ {
			a, b := &runs[i-1], &runs[i]
			if !canMeet(*a, *b) {
				a.marks &= b.marks
				b.marks = a.marks
				changed = true
			}
		}
	}
}

// canMeet reports whether the markers that change between two neighbours can
// be written there: *, _ and ~ need a space or punctuation outside them, and
// a closing one next to an opening one is neither. Code can begin and end
// anywhere.
func canMeet(a, b run) bool {
	if unicode.IsSpace(a.last) || unicode.IsSpace(b.first) {
		return true
	}
	outer := shared(a.marks, b.marks)
	closing, opening := a.marks&^outer, b.marks&^outer
	switch closes, opens := closing&emphasisMark != 0, opening&emphasisMark != 0; {
	case closes && opens:
		return false
	case closes:
		return opening&code != 0 || isPunct(b.first)
	case opens:
		return closing&code != 0 || isPunct(a.last)
	}
	return true
}

func isPunct(r rune) bool { return unicode.IsPunct(r) || unicode.IsSymbol(r) }

// writeRuns writes runs with their markers, which go inside of blanks, as
// "*bold *" is not bold, and close before a line break.
func writeRuns(runs []run) string {
	var b strings.Builder
	var open marks
	blank := ""
	closeTo := func(m marks) {
		for i := markCount - 1; i >= 0; i-- {
			if (open&^m)&(1<<i) != 0 {
				b.WriteByte(markers[i])
			}
		}
		open = m
	}
	for _, r := range runs {
		text := strings.TrimSpace(r.text)
		if text == "" {
			if strings.Contains(r.text, "\n") {
				closeTo(0)
			}
			blank += r.text
			continue
		}
		start := strings.Index(r.text, text)
		closeTo(shared(open, r.marks))
		b.WriteString(blank + r.text[:start])
		for i := range markCount {
			if (r.marks&^open)&(1<<i) != 0 {
				b.WriteByte(markers[i])
			}
		}
		open = r.marks
		switch {
		case r.code != "" && r.marks&code != 0:
			b.WriteString(r.code)
		case !r.literal:
			b.WriteString(text)
		case r.marks&code != 0:
			b.WriteString(Escape(text))
		default:
			b.WriteString(asciiPunct.ReplaceAllStringFunc(text, encodeByte))
		}
		blank = r.text[start+len(text):]
	}
	closeTo(0)
	return b.String() + blank
}

// asciiPunct matches what Markdown could take for markup.
var asciiPunct = regexp.MustCompile("[!-/:-@\\[-`{-~]")

// encodeByte returns a one-byte string as a character reference, which
// Markdown reads as text.
func encodeByte(s string) string { return "&#" + strconv.Itoa(int(s[0])) + ";" }
