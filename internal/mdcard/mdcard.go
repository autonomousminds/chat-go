// Package mdcard renders cards and finds mentions for platforms whose
// messages are Markdown documents, such as issue trackers: GitHub, GitLab
// and Linear comments.
package mdcard

import (
	"cmp"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/autonomousminds/chat-go/card"
	"github.com/autonomousminds/chat-go/markdown"
)

// Render renders a card as Markdown: a bold title, its elements separated
// by blank lines, buttons as bold labels (a comment cannot be clicked) and
// link buttons as links. Labels and values are escaped, except for emoji
// placeholders; Text content is Markdown and passes through. escapeURL
// escapes link and image URLs; when nil, only what would end the link early
// is escaped.
func Render(c *card.Card, escapeURL func(string) string) string {
	if escapeURL == nil {
		escapeURL = escapeLinkURL
	}
	var lines []string
	if title := escapeLabel(c.Title); title != "" {
		lines = append(lines, "**"+title+"**")
	}
	if strings.TrimSpace(c.Subtitle) != "" {
		if len(lines) > 0 {
			lines[0] += hardBreak
		}
		lines = append(lines, escape(c.Subtitle))
	}
	if len(lines) > 0 && (c.ImageURL != "" || len(c.Children) > 0) {
		lines = append(lines, "")
	}
	if c.ImageURL != "" {
		lines = append(lines, "![]("+escapeURL(c.ImageURL)+")", "")
	}
	for i, child := range c.Children {
		childLines := renderChild(child, escapeURL)
		if len(childLines) == 0 {
			continue
		}
		lines = append(lines, childLines...)
		if i < len(c.Children)-1 {
			lines = append(lines, "")
		}
	}
	return strings.Join(lines, "\n")
}

// MentionsUser reports whether a Markdown document @-mentions one of names,
// a user's name or ID, outside code, block quotes, raw HTML and addresses. A name goes
// on after a dot or a slash: "@milo.smith" is another GitLab user, and
// "@milo/backend" a GitHub team or GitLab group.
func MentionsUser(root *markdown.Root, names ...string) bool {
	text := mentionableText(root)
	for _, name := range names {
		if name == "" {
			continue
		}
		if regexp.MustCompile(`(?i)(?:^|\W)@` + regexp.QuoteMeta(name) + `(?:$|[^\w./-]|[./](?:$|\W))`).MatchString(text) {
			return true
		}
	}
	return false
}

// hardBreak ends a line that the next one must not run on from. GitLab, as
// CommonMark says, shows a plain newline as a space.
const hardBreak = "  "

func renderChild(child card.Child, escapeURL func(string) string) []string {
	switch c := child.(type) {
	case card.Text:
		return renderText(c)
	case card.Fields:
		lines := make([]string, len(c))
		for i, f := range c {
			lines[i] = "**" + escapeLabel(f.Label) + ":** " + escapeInline(f.Value)
			if i < len(c)-1 {
				lines[i] += hardBreak
			}
		}
		return lines
	case card.Actions:
		return renderActions(c, escapeURL)
	case card.Section:
		return renderSection(c, escapeURL)
	case card.Image:
		return []string{"![" + escapeLinkLabel(c.Alt) + "](" + escapeURL(c.URL) + ")"}
	case card.Link:
		return []string{"[" + escapeLinkLabel(c.Label) + "](" + escapeURL(c.URL) + ")"}
	case card.Divider:
		return []string{"---"}
	case card.TextInput:
		if label := escape(oneLine(c.Label)); label != "" {
			return []string{label}
		}
		return nil
	case card.Table:
		return gfmTable(c)
	case card.Chart:
		return chartTable(c)
	}
	if text := card.ChildFallbackText(child); text != "" {
		return []string{text}
	}
	return nil
}

func renderText(t card.Text) []string {
	switch {
	case strings.TrimSpace(t.Content) == "":
		return nil
	case t.Style == card.Bold:
		return []string{emphasize(t.Content, "**")}
	case t.Style == card.Muted:
		return []string{emphasize(t.Content, "_")}
	}
	return []string{t.Content}
}

// renderActions renders the actions that Markdown can show, on one line.
func renderActions(actions card.Actions, escapeURL func(string) string) []string {
	var labels []string
	for _, action := range actions {
		if l, ok := actionLabel(action, escapeURL); ok {
			labels = append(labels, l)
		}
	}
	if len(labels) == 0 {
		return nil
	}
	return []string{strings.Join(labels, " • ")}
}

// renderSection renders the children of a section, each on a line of its own
// and blocks between blank lines.
func renderSection(section card.Section, escapeURL func(string) string) []string {
	var lines []string
	afterBlock := false
	for _, item := range section {
		itemLines := renderChild(item, escapeURL)
		if len(itemLines) == 0 {
			continue
		}
		block := isBlock(item)
		if len(lines) > 0 {
			if block || afterBlock {
				lines = append(lines, "")
			} else {
				lines[len(lines)-1] += hardBreak
			}
		}
		lines = append(lines, itemLines...)
		afterBlock = block
	}
	return lines
}

// emphasize puts marker around each paragraph of content, which is Markdown.
// A paragraph that the marker would not style, a block such as a list or a
// table, and content with a block that goes on over blank lines stay as they
// are.
func emphasize(content, marker string) string {
	// The indent of the first line stays, as it can make the line code.
	content = strings.TrimRight(leadingLines.ReplaceAllString(unixLines.Replace(content), ""), " \t\n")
	paragraphs := blankLines.Split(content, -1)
	blocks := markdown.Parse(content).Children
	if len(blocks) != len(paragraphs) {
		return content
	}
	for i, p := range paragraphs {
		p = strings.TrimSpace(p)
		text, ok := lineText(blocks[i], p)
		if !ok {
			continue
		}
		p = tildeAtEdge.ReplaceAllString(p, `$1$3\~$2$4`) // see unescaped
		if strings.HasSuffix(text, "*") {
			p = starAtEnd.ReplaceAllString(p, `$1\*`)
		}
		// Next to a marker a symbol counts as punctuation in CommonMark, but as
		// a letter on GitHub, where "**✅**a****" is not all bold.
		if isStyled(p, marker, text) && isStyled(symbolsAsLetters(p), marker, text) {
			paragraphs[i] = marker + p + marker
		}
	}
	return strings.Join(paragraphs, "\n\n")
}

// lineText returns the plain text of block, which p is the Markdown of, if it
// is a paragraph, or a list item of one line, whose bullet or number can stand
// in styled text as it is.
func lineText(block markdown.Node, p string) (string, bool) {
	switch n := block.(type) {
	case *markdown.Paragraph:
		return markdown.PlainText(n), true
	case *markdown.List:
		item := n.Children[0].(*markdown.ListItem)
		if item.Checked == nil && !strings.Contains(p, "\n") {
			return itemMarker.FindString(p) + markdown.PlainText(item), true
		}
	}
	return "", false
}

// isStyled reports whether marker, "**" for bold or "_" for italics, around p
// styles all of it and still shows text, so that the markup in p is as it was.
func isStyled(p, marker, text string) bool {
	root := markdown.Parse(marker + p + marker)
	if len(root.Children) != 1 {
		return false
	}
	styled, ok := root.Children[0].(*markdown.Paragraph)
	if !ok || len(styled.Children) != 1 || symbolsAsLetters(markdown.PlainText(styled)) != symbolsAsLetters(text) {
		return false
	}
	switch n := styled.Children[0].(type) {
	case *markdown.Strong:
		return marker == "**"
	case *markdown.Emphasis:
		if marker == "_" {
			return true
		}
		// Bold around italics, "***a***", reads the other way round.
		return len(n.Children) == 1 && n.Children[0].Kind() == "strong"
	}
	return false
}

// symbolsAsLetters writes a letter for each emoji placeholder, emoji and other
// symbol beyond ASCII, such as "€" and "→".
func symbolsAsLetters(s string) string {
	return strings.Map(func(r rune) rune {
		if r > unicode.MaxASCII && unicode.IsSymbol(r) || r == '\uFE0F' {
			return 'x'
		}
		return r
	}, placeholder.ReplaceAllString(s, "x"))
}

// itemMarker matches the bullet or number of a list item.
var itemMarker = regexp.MustCompile(`^\S+\s*`)

// tildeAtEdge matches a "~" on its own that marker would touch.
var tildeAtEdge = regexp.MustCompile(`^()~(\s|$)|(\s)~()$`)

// starAtEnd matches a word with a "*" after it, as in "Email *" or "Total*",
// which would run into the marker.
var starAtEnd = regexp.MustCompile(`((?:^|\s)[\pL\pN()]*)\*$`)

// leadingLines matches the blank lines that text starts with.
var leadingLines = regexp.MustCompile(`^(?:[ \t]*\n)+`)

var blankLines = regexp.MustCompile(`\n(?:[ \t]*\n)+`)

// isBlock reports whether a child needs a blank line on either side: right
// under text a rule would make that text a heading, and text right under a
// table or list would be one more row or part of the last item. A chart is
// written as a table.
func isBlock(child card.Child) bool {
	switch c := child.(type) {
	case card.Divider, card.Table, card.Chart, card.Section:
		return true
	case card.Text:
		return blockText.MatchString(c.Content)
	}
	return false
}

// blockText matches Markdown that may be more than a line of text: several
// lines, indented code, a list item, a quote, a rule, the underline of a heading or of a
// table's header, a footnote or link definition, or an HTML block, which
// ends at a blank line.
var blockText = regexp.MustCompile(`\n|^ {4}|^ {0,3}(?:\t|>|(?:[-*+]|\d+[.)])\s|[-=:|][-=:| \t]*$|\[[^\]]+\]:|<(?:[/!?]|[A-Za-z][\w-]*[\s/>]))`)

// actionLabel is how an action reads in a comment: a link for a link
// button, the bold label of anything else.
func actionLabel(a card.Action, escapeURL func(string) string) (string, bool) {
	var label string
	switch a := a.(type) {
	case card.LinkButton:
		return "[" + escapeLinkLabel(a.Label) + "](" + escapeURL(a.URL) + ")", true
	case card.Button:
		label = a.Label
	case card.Select:
		label = a.Label
	case card.RadioSelect:
		label = a.Label
	case card.Checkboxes:
		label = a.Label
	case card.MultiSelect:
		label = a.Label
	default:
		return "", false
	}
	if strings.HasPrefix(strings.TrimSpace(label), "^") {
		return "**" + escapeLabel("["+oneLine(label)+"]") + "**", true // GitHub can take "[^" for a footnote
	}
	return "**[" + escapeLabel(label) + "]**", true
}

// gfmTable renders a table as GitHub Flavored Markdown. GitHub drops the
// cells of a row that has more than the header, so a short header is filled
// up with empty cells.
func gfmTable(t card.Table) []string {
	columns := len(t.Headers)
	for _, r := range t.Rows {
		columns = max(columns, len(r))
	}
	if columns == 0 {
		return nil
	}
	row := func(cells []string) string {
		escaped := make([]string, max(len(cells), 1))
		for i, c := range cells {
			escaped[i] = tableCell(c)
		}
		return "| " + strings.Join(escaped, " | ") + " |"
	}
	header := make([]string, columns)
	copy(header, t.Headers)
	rule := make([]string, columns)
	for i := range rule {
		rule[i] = "---"
		if i < len(t.Align) {
			rule[i] = cmp.Or(alignment[t.Align[i]], rule[i])
		}
	}
	lines := []string{row(header), row(rule)}
	for _, r := range t.Rows {
		lines = append(lines, row(r))
	}
	return lines
}

// alignment is the delimiter of a column's alignment.
var alignment = map[card.Alignment]string{card.AlignLeft: ":---", card.AlignCenter: ":---:", card.AlignRight: "---:"}

// chartTable renders a chart as its title over a table of its data. The outer
// pipes keep an empty first header, of a chart without an XLabel, a cell.
func chartTable(c card.Chart) []string {
	var lines []string
	if c.Title != "" {
		lines = append(lines, escape(c.Title), "")
	}
	data := strings.TrimPrefix(card.ChartFallbackText(escapeCells(c)), c.Title+"\n")
	for row := range strings.SplitSeq(data, "\n") {
		lines = append(lines, "| "+row+" |")
	}
	return lines
}

// escapeCells returns c with its names and labels escaped as table cells.
func escapeCells(c card.Chart) card.Chart {
	points := func(ps []card.Point) []card.Point {
		out := slices.Clone(ps)
		for i := range out {
			out[i].Label = tableCell(out[i].Label)
		}
		return out
	}
	c.XLabel = tableCell(c.XLabel)
	c.Segments = points(c.Segments)
	c.Categories = slices.Clone(c.Categories)
	for i, category := range c.Categories {
		c.Categories[i] = tableCell(category)
	}
	c.Series = slices.Clone(c.Series)
	for i, s := range c.Series {
		c.Series[i] = card.Series{Name: tableCell(s.Name), Data: points(s.Data)}
	}
	return c
}

// tableCell escapes the pipes, line ends and backslashes of a cell, whose
// Markdown stays. Code shows its backslashes as they are, and they need
// escaping only before a pipe.
func tableCell(s string) string {
	s = cellLines.Replace(s)
	if !strings.Contains(s, "`") {
		return cellText.Replace(s)
	}
	// The parser tells code from backticks in a URL or in an HTML tag.
	var codes []string
	for n := range markdown.All(markdown.Parse("x " + cellText.Replace(s))) {
		if code, ok := n.(*markdown.InlineCode); ok {
			codes = append(codes, code.Value)
		}
	}
	ticks := backticks.FindAllStringIndex(s, -1)
	var b strings.Builder
	done := 0
	for i := 0; i < len(ticks) && len(codes) > 0; i++ {
		opening := ticks[i]
		n := slices.IndexFunc(ticks[i+1:], func(t []int) bool { return t[1]-t[0] == opening[1]-opening[0] })
		if n < 0 {
			continue
		}
		closing := ticks[i+1+n]
		if cellText.Replace(strings.TrimSpace(s[opening[1]:closing[0]])) != strings.TrimSpace(codes[0]) {
			continue
		}
		b.WriteString(cellText.Replace(s[done:opening[0]]))
		b.WriteString(cellCode.ReplaceAllString(s[opening[0]:closing[1]], `$1$1\|`))
		done, i, codes = closing[1], i+1+n, codes[1:]
	}
	b.WriteString(cellText.Replace(s[done:]))
	return b.String()
}

var (
	cellLines = strings.NewReplacer("\r\n", " ", "\r", " ", "\n", " ")
	cellText  = strings.NewReplacer(`\`, `\\`, `|`, `\|`)
	// cellCode matches a pipe and the backslashes before it.
	cellCode  = regexp.MustCompile(`(\\*)\|`)
	backticks = regexp.MustCompile("`+")
)

// escapeLinkURL escapes the characters that end a link's URL: spaces, angle
// brackets and unbalanced parentheses. A backslash could escape the closing
// parenthesis.
func escapeLinkURL(u string) string {
	u = linkSpecial.Replace(u)
	depth := 0
	for _, r := range u {
		switch r {
		case '(':
			depth++
		case ')':
			depth--
		}
		if depth < 0 {
			break
		}
	}
	if depth != 0 {
		u = parentheses.Replace(u)
	}
	return u
}

var (
	linkSpecial = strings.NewReplacer(" ", "%20", "\t", "%09", `\`, "%5C", "\n", "%0A", "\r", "%0D", "<", "%3C", ">", "%3E")
	parentheses = strings.NewReplacer("(", "%28", ")", "%29")
)

// escape makes text that starts a line literal in Markdown and leaves emoji
// placeholders as they are, for the adapter to replace. A slash that starts
// a line is escaped too, as GitLab would run "/close" there as a quick
// action.
func escape(s string) string {
	return keepLines(literal(&markdown.Paragraph{Container: textIn(unixLines.Replace(s))}))
}

// escapeInline is escape for text that follows other text on its line.
func escapeInline(s string) string {
	first, rest, more := strings.Cut(unixLines.Replace(s), "\n")
	first = literal(&markdown.TableCell{Container: textIn(first)})
	if !more {
		return first
	}
	return keepLines(first + "\n" + escape(rest))
}

// escapeLabel is escapeInline for text inside "**", which must be one line
// without space around it.
func escapeLabel(s string) string {
	return escapeInline(oneLine(s))
}

// escapeLinkLabel is escapeLabel for text inside the "[]" of a link or an
// image, where an address is not a link of its own.
func escapeLinkLabel(s string) string {
	var c markdown.Container
	c.Children = appendText(nil, oneLine(s))
	label := literal(&markdown.TableCell{Container: c})
	if strings.HasPrefix(label, "^") {
		label = `\` + label // GitLab can take "[^" for a footnote
	}
	return label
}

// keepLines ends each line of a paragraph but the last with a hard break.
func keepLines(s string) string {
	lines := strings.Split(s, "\n")
	for i := range len(lines) - 1 {
		if strings.TrimSpace(lines[i]) != "" && strings.TrimSpace(lines[i+1]) != "" {
			lines[i] = strings.TrimRight(lines[i], " ") + hardBreak
		}
	}
	return strings.Join(lines, "\n")
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

// unixLines ends lines with "\n" only, which the Markdown writer looks for.
var unixLines = strings.NewReplacer("\r\n", "\n", "\r", "\n")

// literal writes n, which holds text and the addresses in it.
func literal(n markdown.Node) string {
	s := strings.TrimSuffix(markdown.String(n), "\n")
	s = unescaped.ReplaceAllStringFunc(s, func(m string) string {
		if m == "~" || m == "$" {
			return `\` + m
		}
		return m
	})
	s = placeholder.ReplaceAllStringFunc(s, func(m string) string { return strings.ReplaceAll(m, `\`, "") })
	return quickAction.ReplaceAllString(s, `\/`)
}

// textIn holds s as text. The platforms make a link of a bare address, up to
// the next space or "<", and take the backslash of an escape in there as part
// of it. So an address with an escape in it or right after it becomes a link,
// and the prefix of one that is no address, as in "www.*.com", is written so
// that it does not read as a prefix.
func textIn(s string) markdown.Container {
	var c markdown.Container
	done := 0
	for from := 0; ; {
		at := addressPrefix.FindStringIndex(s[from:])
		if at == nil {
			break
		}
		start, prefixEnd := from+at[0], from+at[1]
		url := s[start:prefixEnd]
		isAddress := false
		if tail := addressTail.FindString(s[prefixEnd:]); tail != "" && !templateHost.MatchString(tail) {
			url, isAddress = trimAddress(url+tail), true
		}
		from = start + len(url)
		run, _, _ := strings.Cut(s[start:], " ")
		run, _, _ = strings.Cut(run, "\n")
		if !strings.Contains(escapeLinkLabel(run), `\`) {
			continue
		}
		www := strings.EqualFold(url[:4], "www.")
		if www && start > 0 && !strings.ContainsRune(" \t\n*_~([", rune(s[start-1])) {
			from = prefixEnd
			continue // it is no link after a letter
		}
		if !isAddress {
			c.Children = appendText(c.Children, s[done:start])
			c.Children = append(c.Children, &markdown.HTML{Value: prefixEntity.Replace(url)})
			done = from
			continue
		}
		target := url
		if www {
			target = "http://" + url
		}
		c.Children = appendText(c.Children, s[done:start])
		link := &markdown.Link{URL: target}
		link.Children = []markdown.Node{&markdown.Text{Value: url}}
		if at := entity.FindStringIndex(url); at != nil {
			// "<https://a.b?c&amp;d>" would show "&". Text in two parts is
			// written as a link with a label, which can hold an escape.
			link.Children = []markdown.Node{&markdown.Text{Value: url[:at[0]]}, &markdown.Text{Value: url[at[0]:]}}
		}
		c.Children = append(c.Children, link)
		done = from
	}
	c.Children = appendText(c.Children, s[done:])
	return c
}

// appendText appends s as text. It is cut after each "[", as the writer keeps
// "[^1]" and "[!NOTE]" whole for GitHub, where they are markup.
func appendText(nodes []markdown.Node, s string) []markdown.Node {
	for part := range strings.SplitAfterSeq(s, "[") {
		nodes = append(nodes, &markdown.Text{Value: part})
	}
	return nodes
}

// trimAddress cuts off what ends the sentence around an address rather than
// the address: punctuation, and a parenthesis opened before or closed after it.
func trimAddress(url string) string {
	for {
		trimmed := strings.TrimRight(url, `?!.,:;_~'"(`)
		if strings.HasSuffix(trimmed, ")") && strings.Count(trimmed, ")") > strings.Count(trimmed, "(") {
			trimmed = strings.TrimSuffix(trimmed, ")")
		}
		if trimmed == url {
			return url
		}
		url = trimmed
	}
}

var (
	addressPrefix = regexp.MustCompile(`(?i)(?:https?|ftp)://|www\.`)
	// addressTail is the rest of an address. It may end in what is not part of
	// it, for trimAddress to cut off, but has more than that.
	addressTail = regexp.MustCompile("^[^\\s<>*`\\[\\]\\\\]*[^\\s<>*`\\[\\]\\\\?!.,:;_~'\")(][^\\s<>*`\\[\\]\\\\]*")
	// templateHost matches a tail whose host is yet to be filled in, as in
	// "https://$HOST/api". What is before an "@" is the user, not the host.
	templateHost = regexp.MustCompile(`^[^/?#]*[${}][^/?#@]*(?:[/?#]|$)`)
	// prefixEntity writes the character that makes a prefix one as an entity.
	prefixEntity = strings.NewReplacer(":", "&#58;", ".", "&#46;")
	entity       = regexp.MustCompile(`&#?[[:alnum:]]+;`)

	placeholder = regexp.MustCompile(`\{\{emoji:[^{}]+\}\}`)
	quickAction = regexp.MustCompile(`(?m)^/`)
	// unescaped matches a "~" or "$" that the writer left alone, and what to
	// pass over: an escape or an address. GitHub can take a lone "~" for the end
	// of a strikethrough, and then "**~ 5 min**" is not bold. GitLab shows what
	// is between two "$" as a formula, as in "$HOME/$USER".
	unescaped = regexp.MustCompile(`\\.|<[^>]*>|[~$]`)
)

// mentionableText is a document's text without code, quotes and HTML,
// which still separate their neighbours.
func mentionableText(n markdown.Node) string {
	switch n := n.(type) {
	case *markdown.Code, *markdown.InlineCode, *markdown.Blockquote, *markdown.HTML:
		return " "
	case *markdown.Break:
		return "\n"
	case *markdown.Link:
		// "https://example.com/@milo" is an address, not a mention.
		if text := markdown.PlainText(n); text == n.URL || "http://"+text == n.URL {
			return " "
		}
	case *markdown.Text:
		return n.Value
	}
	if _, ok := n.(markdown.Parent); !ok {
		return " "
	}
	children := markdown.Children(n)
	sep := "\n"
	switch n.(type) {
	case *markdown.Paragraph, *markdown.Heading, *markdown.Emphasis, *markdown.Strong,
		*markdown.Delete, *markdown.Link, *markdown.TableCell:
		sep = ""
	}
	parts := make([]string, len(children))
	for i, c := range children {
		parts[i] = mentionableText(c)
	}
	return strings.Join(parts, sep)
}
