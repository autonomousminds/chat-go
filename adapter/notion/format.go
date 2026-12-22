package notion

import (
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/autonomousminds/chat-go/internal/textsplit"
	"github.com/autonomousminds/chat-go/internal/utf16"
	"github.com/autonomousminds/chat-go/markdown"
)

// maxCommentLength is the longest Markdown body sent in one comment, in
// UTF-16 code units. Notion refuses a rich-text run over 2,000; staying
// under 1,900 for the whole comment keeps every run under it.
const maxCommentLength = 1900

var (
	quotePrefix  = regexp.MustCompile(`^(?:[\t ]*>[\t ]?)+`)
	quoteMarker  = regexp.MustCompile(`^[\t ]*>[\t ]?`)
	indentedCode = regexp.MustCompile(`^(?: {4}| {0,3}\t)`)
	headingLine  = regexp.MustCompile(`^#{1,6}\s+(.+)$`)
	// boldOrCode matches bold text, which may hold italic, and what its
	// markers have no meaning in: an escape and inline code.
	boldOrCode     = regexp.MustCompile(literal + `|\*\*(?:` + literal + "|\\*[^*`]+\\*|[^*`\\\\])+\\*\\*")
	thematicBreak  = regexp.MustCompile(`^[\t ]*(?:(?:-[\t ]*){3,}|(?:\*[\t ]*){3,}|(?:_[\t ]*){3,})$`)
	listMarker     = regexp.MustCompile(`^(?:[-*+]|\d+\.)\s+`)
	tableSeparator = regexp.MustCompile(`^\|[-:| ]+$`)
	tableRow       = regexp.MustCompile(`^\|(.+)\|$`)
	// fenceOpen is the first line of a code block, after the markers of the
	// quotes and list items it is in.
	fenceOpen = regexp.MustCompile("^((?:[\\t >]|(?:[-*+]|\\d+[.)])[\\t ]+)*)(?:(`{3,})[^`]*|(~{3,}).*)$")
)

// literal matches what holds no formatting: an escaped character, and inline
// code between one, two or three backticks, which may hold other runs of them.
const literal = "\\\\.|```(?:`{0,2}[^`])+```|``(?:`?[^`])+``|`(?:[^`]|``+)+`"

// flattenMarkdown reduces Markdown to the inline Markdown Notion comments
// take: headings become bold, quote and list markers and
// thematic breaks are dropped, and table rows become their cells joined by
// " — ". A short one-line code block becomes inline code; any other becomes its
// lines, as indented code does, escaped so that Notion shows them as they are.
func flattenMarkdown(md string) string { return flatten(md, false) }

// flatten is flattenMarkdown. With written set, md was written by package
// markdown, where a backslash at the end of a line is a hard line break.
// Elsewhere it may be meant, as in "C:\\".
func flatten(md string, written bool) string {
	var out []string
	lines := strings.Split(strings.ReplaceAll(md, "\r\n", "\n"), "\n")
	// A line indented like code is code after a blank line or other code,
	// unless it goes on a list item.
	inList, codeCanStart := false, true
	rows := 0 // how many lines of a table end here
	for i := 0; i < len(lines); i++ {
		blank := strings.TrimSpace(lines[i]) == ""
		before := rows
		rows = 0
		if !inList && codeCanStart && !blank && indentedCode.MatchString(lines[i]) {
			out = append(out, escapeCode(lines[i]))
			continue
		}
		codeCanStart = blank
		if !blank && strings.TrimLeft(lines[i], "\t ") == lines[i] {
			inList = false
		}
		inList = inList || listMarker.MatchString(strings.TrimLeft(lines[i], "\t "))
		if m := fenceOpen.FindStringSubmatch(lines[i]); m != nil {
			code, end := codeBlock(lines[i+1:], m[1], m[2]+m[3])
			out = append(out, code)
			i += end
			continue
		}
		line := quotePrefix.ReplaceAllString(lines[i], "")
		if thematicBreak.MatchString(line) {
			continue
		}
		if written && i < len(lines)-1 {
			line = withoutHardBreak(line)
		}
		if strings.HasPrefix(strings.TrimLeft(line, "\t "), "|") {
			rows = before + 1
		}
		// The second line only separates the header: a later one that looks
		// like it holds cells of dashes.
		if rows <= 2 && tableSeparator.MatchString(strings.TrimLeft(line, "\t ")) {
			line = ""
		}
		out = append(out, flattenLine(line))
	}
	return strings.TrimSpace(strings.Join(out, "\n"))
}

// withoutHardBreak drops the backslash that makes the line break after line
// a hard one: Notion keeps every line break, and shows the backslash.
func withoutHardBreak(line string) string {
	text := strings.TrimRight(line, `\`)
	if (len(line)-len(text))%2 == 1 {
		return line[:len(line)-1]
	}
	return line
}

// flattenLine reduces one line outside a code block to inline Markdown.
func flattenLine(line string) string {
	// Indentation only nests a line in a list, or makes it a code block. A
	// list item may start with a quote or another list.
	for before := ""; line != before; {
		before = line
		line = strings.TrimLeft(quotePrefix.ReplaceAllString(line, ""), "\t ")
		if rest := listMarker.ReplaceAllString(line, ""); rest != "" {
			line = rest // else it may be no list, as "2026. " is not
		}
	}
	if m := headingLine.FindStringSubmatch(line); m != nil {
		// Bold inside a bold line would end it.
		return "**" + boldOrCode.ReplaceAllStringFunc(m[1], func(s string) string {
			return strings.TrimSuffix(strings.TrimPrefix(s, "**"), "**")
		}) + "**"
	}
	if m := tableRow.FindStringSubmatch(line); m != nil {
		// A "|" inside a cell is written "\|".
		const pipe = "\x00"
		var cells []string
		for c := range strings.SplitSeq(strings.ReplaceAll(m[1], `\|`, pipe), "|") {
			if c = strings.TrimSpace(c); c != "" {
				cells = append(cells, strings.ReplaceAll(c, pipe, "|"))
			}
		}
		return strings.Join(cells, " — ")
	}
	return line
}

// codeBlock reads a code block from the lines after its opening fence,
// which followed prefix on its line. It returns the code and how many
// lines it read, up to the closing fence or the end.
func codeBlock(lines []string, prefix, fence string) (code string, read int) {
	var body []string
	quotes := strings.Count(prefix, ">")
	// Of a list item in the innermost quote, or of one outside any.
	indentation := len(strings.TrimPrefix(prefix[strings.LastIndexByte(prefix, '>')+1:], " "))
	if quotes == 0 {
		indentation = len(prefix)
	}
	for _, line := range lines {
		read++
		for range quotes { // any further ">" is the code's
			line = line[len(quoteMarker.FindString(line)):]
		}
		indent := len(line) - len(strings.TrimLeft(line, "\t "))
		line = line[min(indent, indentation):]
		if end := strings.Trim(line, "\t "); strings.HasPrefix(end, fence) && strings.Trim(end, fence[:1]) == "" {
			break
		}
		body = append(body, line)
	}
	code = strings.TrimRight(strings.Trim(strings.Join(body, "\n"), "\n"), "\t\n ")
	if !strings.ContainsAny(code, "\n`") && utf16.Len(code) < 200 && strings.TrimSpace(code) != "" {
		return "`" + strings.TrimSpace(code) + "`", read
	}
	return escapeCode(code), read
}

// escapeCode escapes the characters of code that Notion's inline Markdown
// would read as formatting, a link, an equation or a tag.
func escapeCode(code string) string { return codeEscaper.Replace(code) }

var codeEscaper = strings.NewReplacer(`\`, `\\`, "*", `\*`, "~", `\~`, "`", "\\`", "$", `\$`, "[", `\[`, "]", `\]`, "<", `\<`)

// renderSource is RenderMarkdown for Markdown text. Parsing it would take
// the backslashes of its equations, as in "$\\{a\\}$", for escapes, so marks
// stand in for them and for the other dollar signs until it is rendered.
func (a *Adapter) renderSource(md string) string {
	if markCharacter.MatchString(md) {
		return a.RenderMarkdown(markdown.Parse(md)) // its own would be taken for marks
	}
	var sources, rendered []string
	mark := func(source, text string) string {
		sources, rendered = append(sources, source), append(rendered, text)
		return "\uE000" + strconv.Itoa(len(sources)-1) + "\uE001"
	}
	// The same source has the same mark, so that a reference link still has
	// the label of its definition.
	marks := map[string]string{}
	md = replaceDollars(strings.ReplaceAll(md, "\r\n", "\n"), func(source string, equation bool) string {
		if marks[source] == "" {
			marks[source] = mark(source, dollarText(source, equation))
		}
		return marks[source]
	})
	index := func(mark string) int {
		i, _ := strconv.Atoi(strings.Trim(mark, "\uE000\uE001")) // md has no marks but these
		return i
	}
	unmark := func(s string, with []string) string {
		return dollarMark.ReplaceAllStringFunc(s, func(mark string) string { return with[index(mark)] })
	}
	root := markdown.Parse(md)
	for n := range markdown.All(root) { // what is not text is as written
		switch n := n.(type) {
		case *markdown.TableCell: // where "\|" is a "|", also in an equation
			for n := range markdown.All(n) {
				if text, ok := n.(*markdown.Text); ok {
					text.Value = dollarMark.ReplaceAllStringFunc(text.Value, func(m string) string {
						return mark(sources[index(m)], strings.ReplaceAll(rendered[index(m)], `\|`, "|"))
					})
				}
			}
		case *markdown.Code:
			n.Value = unmark(n.Value, sources)
		case *markdown.InlineCode:
			n.Value = unmark(n.Value, sources)
		case *markdown.HTML:
			n.Value = unmark(n.Value, sources)
		case *markdown.Link:
			n.URL, n.Title = unmark(n.URL, sources), unmark(n.Title, sources)
		case *markdown.Image:
			n.URL, n.Title, n.Alt = unmark(n.URL, sources), unmark(n.Title, sources), unmark(n.Alt, sources)
		}
	}
	return unmark(a.RenderMarkdown(root), rendered)
}

var (
	dollarMark = regexp.MustCompile("\uE000[0-9]+\uE001")
	// markCharacter matches a character of a mark, also as a character
	// reference, which Markdown decodes.
	markCharacter = regexp.MustCompile("[\uE000\uE001]|&#(?:[xX]0*[eE]00[01]|0*5734[45]);")
)

// escapeDollars escapes the dollar signs of inline Markdown that do not
// enclose an equation, so that "$5 to $10" stays two prices.
func escapeDollars(md string) string { return replaceDollars(md, dollarText) }

// dollarText writes an equation, or another dollar sign, for a comment.
func dollarText(source string, equation bool) string {
	if equation {
		return inlineEquation(source)
	}
	return `\$`
}

// replaceDollars replaces each equation in md, and each other dollar sign
// with its escape. An equation has no space inside its dollar signs, does not
// end in "(" or "{", and has no letter or digit after it, nor an amount if its
// last dollar sign belongs to a currency, as in "US$ 5". Between "$$" it
// may also have lines of its own.
func replaceDollars(md string, replace func(source string, equation bool) string) string {
	var b strings.Builder
	for {
		loc := dollars.FindStringIndex(md)
		if loc == nil {
			return b.String() + md
		}
		b.WriteString(md[:loc[0]])
		match, rest := md[loc[0]:loc[1]], md[loc[1]:]
		next, _ := utf8.DecodeRuneInString(rest)
		switch {
		case match == "$" || match[0] == '$' && (unicode.IsLetter(next) || unicode.IsDigit(next) ||
			amount.MatchString(rest) && currencyCode.MatchString(match)):
			b.WriteString(replace("$", false))
			rest = md[loc[0]+1:]
		case match == `\$`:
			b.WriteString(replace(match, false))
		case match[0] == '$':
			b.WriteString(replace(match, true))
		default:
			b.WriteString(match)
		}
		md = rest
	}
}

// inlineEquation writes an equation in the only form comments have, on one
// line between single dollar signs.
func inlineEquation(source string) string {
	expression := strings.TrimSuffix(strings.TrimPrefix(source, "$"), "$")
	if strings.HasPrefix(expression, "$") {
		expression = strings.TrimSuffix(expression[1:], "$")
	}
	return "$" + strings.Join(strings.Fields(expression), " ") + "$"
}

// dollars matches an equation or a lone dollar sign, and what a dollar sign
// needs no escape in: another escape, inline code and URLs.
var dollars = regexp.MustCompile(literal + `|\]\([^)\s]*\)|https?://[^\s)]+` +
	`|\$\$[\t ]*\n(?:[\t ]*(?:\\.|[^\s$\\])(?:\\.|[^$\\\n])*\\?\n)+[\t ]*\$\$` +
	`|\$\$(?:\\.|[^$\\\n])+\$\$|\$(?:\\.|[^\s$\\])(?:(?:\\.|[^$\\\n])*(?:\\\S|[^\s$\\({]))?\$|\$`)

// currencyCode and amount match what comes before and after a dollar sign that
// is a price's and ends no equation, as in "from $5 to US$ 10".
var (
	currencyCode = regexp.MustCompile(`[\s(][A-Z]{1,3}\$$`)
	amount       = regexp.MustCompile(`^[ \x{a0}]\d`)
)

var paragraphBreak = regexp.MustCompile(`\n{2,}`)

// splitComment splits Markdown into comment bodies of at most limit UTF-16
// code units: at paragraph breaks, else at line breaks, else at spaces. It
// returns nothing for empty text.
func splitComment(text string, limit int) []string {
	if utf16.Len(text) <= limit {
		if text == "" {
			return nil
		}
		return []string{text}
	}
	var chunks []string
	var current string
	flush := func() {
		if t := trimBlank(current); t != "" {
			chunks = append(chunks, t)
		}
		current = ""
	}
	for _, para := range paragraphBreak.Split(text, -1) {
		if utf16.Len(para) > limit {
			flush()
			chunks = append(chunks, splitLines(para, limit)...)
			continue
		}
		candidate := para
		if current != "" {
			candidate = current + "\n\n" + para
		}
		if utf16.Len(candidate) > limit {
			flush()
			current = para
		} else {
			current = candidate
		}
	}
	flush()
	return chunks
}

// splitLines splits an over-long paragraph at line breaks, and lines that
// are still too long between words.
func splitLines(text string, limit int) []string {
	var out []string
	var buf string
	flush := func() {
		if t := trimBlank(buf); t != "" {
			out = append(out, t)
		}
		buf = ""
	}
	for _, line := range strings.Split(text, "\n") {
		if utf16.Len(line) > limit {
			flush()
			out = append(out, splitLine(line, limit)...)
			continue
		}
		candidate := line
		if buf != "" {
			candidate = buf + "\n" + line
		}
		if utf16.Len(candidate) > limit {
			flush()
			buf = line
		} else {
			buf = candidate
		}
	}
	flush()
	return out
}

// splitLine splits an over-long line between words, and outside links, code
// and styled text, which end with their comment. Only one of those that is
// too long itself is cut inside. The line, which may be code, keeps its
// indentation.
func splitLine(line string, limit int) []string {
	var out []string
	for utf16.Len(line) > limit {
		end := len(utf16.Prefix(line, limit))
		// Far enough to see the end of any unit that fits in a comment.
		window := line[:min(len(line), end+3*limit)]
		cut, from := 0, 0 // the last good place, and the end of the last unit
		for _, unit := range append(inlineUnit.FindAllStringIndex(window, -1), []int{len(line), len(line)}) {
			if from > end {
				break
			}
			if i := strings.LastIndexAny(line[from:min(unit[0], end+1)], " \t"); i >= 0 {
				cut = from + i
			}
			from = unit[1]
		}
		piece := strings.TrimRightFunc(line[:cut], unicode.IsSpace)
		if piece == "" {
			text := strings.TrimLeftFunc(line, unicode.IsSpace)
			indent := line[:len(line)-len(text)]
			if len(indent) > limit/2 {
				indent = ""
			}
			line = indent + text
			piece = indent + textsplit.UTF16(text, limit-len(indent))[0]
			cut = len(piece)
		}
		if strings.TrimSpace(piece) != "" {
			out = append(out, piece)
		}
		line = strings.TrimSpace(line[cut:])
	}
	if strings.TrimSpace(line) != "" {
		out = append(out, line)
	}
	return out
}

// trimBlank drops the white space at the end of text and its blank first
// lines, but not the indentation of the line after them, which may be code.
func trimBlank(text string) string {
	return blankStart.ReplaceAllString(strings.TrimRightFunc(text, unicode.IsSpace), "")
}

var blankStart = regexp.MustCompile(`^(?:[\t ]*\n)+`)

// inlineUnit matches the inline Markdown that works only in one piece, and
// escaped characters, which start none.
var inlineUnit = func() *regexp.Regexp {
	const (
		link   = `\[(?:` + literal + `|[^\]\\])*\]\((?:<[^>]*>|\([^()\s]*\)|[^()\s])*(?:\s+"[^"]*")?\)`
		piece  = literal + "|" + link
		bold   = `\*\*(?:` + piece + `|\*(?:` + piece + `|[^*\\])+\*|[^*\\])+\*\*`
		italic = `\*(?:` + piece + `|[^*\s\\])(?:` + piece + `|\*\*(?:` + piece + `|[^*\\])+\*\*|[^*\\])*\*`
		strike = `~~(?:` + piece + `|[^~\\])+~~`
	)
	return regexp.MustCompile(piece + `|<[^>]+>|` + bold + "|" + italic + "|" + strike + `|\$(?:\\.|[^$\\])+\$`)
}()
