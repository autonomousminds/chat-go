package telegram

import (
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/autonomousminds/chat-go/markdown"
)

// Long messages are split on the Markdown tree rather than on rendered
// text, so each part is rendered from whole nodes and its formatting stays
// balanced in both MarkdownV2 and rich-message Markdown.

// splitMarkdown splits root into ordered trees that each satisfy fits.
//
// Top-level blocks are packed greedily. A block that does not fit on its
// own is split by its children, recursively, and its first piece shares a
// part with the blocks packed before it. Text is split at paragraph, line
// or word boundaries and code at line boundaries. Every piece is wrapped in
// copies of its ancestors, so a split bold run or code block is reopened in
// the next part. A node that cannot be split and still does not fit, such
// as an image with a huge URL, becomes a part of its own.
func splitMarkdown(root *markdown.Root, fits func(*markdown.Root) bool) []*markdown.Root {
	if fits(root) {
		return []*markdown.Root{root}
	}
	pieces, ok := splitChildren(root, func(n markdown.Node, _ bool) *markdown.Root { return n.(*markdown.Root) }, fits)
	if !ok {
		pieces = []markdown.Node{root}
	}
	var parts []*markdown.Root
	for _, p := range pieces {
		p = trimEdgeText(p, true)
		if p != nil {
			p = trimEdgeText(p, false)
		}
		if r, ok := p.(*markdown.Root); ok && len(r.Children) > 0 {
			parts = append(parts, r)
		}
	}
	return parts
}

// splitPlain splits text into parts that each satisfy fits, breaking at
// paragraph, line or word boundaries when it can.
func splitPlain(text string, fits func(string) bool) []string {
	return splitValue(text, func(s string, _ bool) bool { return fits(s) }, textBreaks)
}

// breakRules say where a value may be broken.
type breakRules struct {
	// minRatio is the share of the space a separator must keep to be used.
	minRatio float64
	// separators are the places to break, in order of preference.
	separators []string
}

var (
	// Text breaks only where at least half the space is used, so a far-back
	// newline doesn't make a tiny part.
	textBreaks = breakRules{0.5, []string{"\n\n", "\n", " "}}
	// Code breaks between lines, wherever the last fitting newline is; the
	// part boundary stands in for the newline.
	codeBreaks = breakRules{0, []string{"\n"}}

	emojiPlaceholder = regexp.MustCompile(`(?i)\{\{emoji:[^{}\s]+\}\}`)
)

// wrapFunc wraps a piece of a node in copies of its ancestors. first is set
// while sizing the first piece the node emits, which shares its part with
// the siblings packed before it.
type wrapFunc func(n markdown.Node, first bool) *markdown.Root

// buildFunc copies a node with the children starting at firstIndex.
type buildFunc func(items []markdown.Node, firstIndex int) markdown.Node

// splitValue splits value into parts that satisfy fits; first is set while
// sizing the first part. It counts in characters, so it never cuts one.
func splitValue(value string, fits func(s string, first bool) bool, rules breakRules) []string {
	var parts []string
	rest := []rune(value)
	for len(rest) > 0 {
		first := len(parts) == 0
		if fits(string(rest), first) {
			parts = append(parts, string(rest))
			break
		}
		n := largestFitting(len(rest)-1, func(n int) bool { return fits(string(rest[:n]), first) })
		if n == 0 {
			// Not even one character fits inside the surrounding markup.
			parts = append(parts, string(rest))
			break
		}
		end, next := findBreak(rest, n, rules)
		if end == 0 {
			// What fits would cut the leading emoji placeholder.
			parts = append(parts, string(rest))
			break
		}
		parts = append(parts, string(rest[:end]))
		rest = rest[next:]
	}
	return parts
}

// largestFitting returns the largest n in [0, limit] for which test holds,
// assuming test is monotonic and holds for 0. It gallops from 1, so probes
// stay near the size of one part rather than the whole message.
func largestFitting(limit int, test func(n int) bool) int {
	if limit < 1 || !test(1) {
		return 0
	}
	low, high := 1, 2
	for high <= limit && test(high) {
		low = high
		high *= 2
	}
	high = min(high, limit+1)
	for high-low > 1 {
		mid := (low + high) / 2
		if test(mid) {
			low = mid
		} else {
			high = mid
		}
	}
	return low
}

// findBreak finds where to end a part of at most limit characters of value
// (end) and where the next part starts (next).
func findBreak(value []rune, limit int, rules breakRules) (end, next int) {
	minimum := int(float64(limit) * rules.minRatio)
	for _, sep := range rules.separators {
		s := []rune(sep)
		for i := min(limit, len(value)-len(s)); i > 0 && i >= minimum; i-- {
			if slices.Equal(value[i:i+len(s)], s) {
				return i, i + len(s)
			}
		}
	}
	end = hardBreak(value, limit)
	return end, end
}

// hardBreak breaks at limit, moved back so the break doesn't cut an emoji
// placeholder, which is converted after rendering and would otherwise reach
// the user as text. It returns 0 when value starts with a placeholder that
// doesn't fit.
func hardBreak(value []rune, limit int) int {
	s := string(value)
	for _, m := range emojiPlaceholder.FindAllStringIndex(s, -1) {
		start := utf8.RuneCountInString(s[:m[0]])
		if start >= limit {
			break
		}
		if limit < start+utf8.RuneCountInString(s[m[0]:m[1]]) {
			return start
		}
	}
	return limit
}

// splitNode splits n into pieces, or reports false when its first piece
// only fits in a part of its own (see splitChildren).
func splitNode(n markdown.Node, wrap wrapFunc, fits func(*markdown.Root) bool) ([]markdown.Node, bool) {
	if p, ok := n.(markdown.Parent); ok && len(p.Nodes()) > 0 {
		return splitChildren(p, wrap, fits)
	}
	if v := markdown.Value(n); v != "" {
		rules := textBreaks
		if _, ok := n.(*markdown.Code); ok {
			rules = codeBreaks
		}
		values := splitValue(v, func(s string, first bool) bool { return fits(wrap(withValue(n, s), first)) }, rules)
		pieces := make([]markdown.Node, len(values))
		for i, s := range values {
			pieces[i] = withValue(n, s)
		}
		return pieces, true
	}
	return []markdown.Node{n}, true
}

// splitChildren splits node into copies that each hold a run of its
// children, packed greedily. A child that does not fit on its own is split,
// and its first piece is sized together with the children packed before it.
//
// It reports false when the first piece of node is being sized beside an
// ancestor's packed siblings and its first child only fits in a part of its
// own: the ancestor then sends those siblings alone rather than split a
// child that didn't need it.
func splitChildren(node markdown.Parent, wrap wrapFunc, fits func(*markdown.Root) bool) ([]markdown.Node, bool) {
	build, header := pieceBuilder(node, wrap, fits)
	s := &childSplitter{children: node.Nodes(), build: build, header: header, wrap: wrap, fits: fits}
	for index := 0; index < len(s.children); {
		index += s.pack(index)
		if index == len(s.children) {
			break
		}
		if fits(wrap(build(s.children[index:index+1], index), false)) {
			// Only the ancestors' packed siblings keep the child out of this
			// part.
			if len(s.batch) == 0 || s.loneHeader() {
				return nil, false
			}
			s.flush()
			continue
		}
		if !s.split(index) {
			return nil, false
		}
		index++
	}
	if len(s.batch) > 0 {
		s.flush()
	}
	return s.pieces, true
}

// childSplitter is the state of splitChildren.
type childSplitter struct {
	children []markdown.Node
	build    buildFunc
	header   markdown.Node // the table header that build repeats, if any
	wrap     wrapFunc
	fits     func(*markdown.Root) bool

	pieces []markdown.Node
	// batch holds the children packed into the piece being built, starting
	// at batchStart. Its first item may be the last piece of a split child.
	batch      []markdown.Node
	batchStart int
}

// pack adds as many children from index on to the batch as fit, and returns
// how many.
func (s *childSplitter) pack(index int) int {
	if len(s.batch) == 0 {
		s.batchStart = index
	}
	n := largestFitting(len(s.children)-index, func(n int) bool {
		return s.fitsWith(s.children[index : index+n])
	})
	s.batch = slices.Concat(s.batch, s.children[index:index+n])
	return n
}

// split splits the child at index, which is too large for any part. Its first
// piece joins the batch when it fits there, and its last becomes the next
// batch.
func (s *childSplitter) split(index int) bool {
	pieces, ok := s.splitBehindBatch(index)
	if len(s.batch) > 0 && !(ok && s.fitsWith(pieces[:1])) {
		// Nothing of the child fits beside the batch, so the batch goes
		// alone. A lone table header is dropped instead, since build
		// repeats it before every later piece.
		if s.loneHeader() {
			s.batch = nil
		} else {
			s.flush()
		}
		pieces, ok = s.splitBehindBatch(index)
	}
	if !ok {
		return false
	}
	if len(s.batch) == 0 {
		s.batchStart = index
	}
	for i, p := range pieces {
		if i > 0 {
			s.flush()
			s.batchStart = index
		}
		s.batch = slices.Concat(s.batch, []markdown.Node{p})
	}
	return true
}

// splitBehindBatch splits the child at index into pieces, the first of them
// sized together with the batch.
func (s *childSplitter) splitBehindBatch(index int) ([]markdown.Node, bool) {
	start := index
	if len(s.batch) > 0 {
		start = s.batchStart
	}
	return splitNode(s.children[index], func(piece markdown.Node, first bool) *markdown.Root {
		if first {
			return s.wrap(s.build(slices.Concat(s.batch, []markdown.Node{piece}), start), len(s.pieces) == 0)
		}
		return s.wrap(s.build([]markdown.Node{piece}, index), false)
	}, s.fits)
}

// flush makes the batch a piece.
func (s *childSplitter) flush() {
	s.pieces = append(s.pieces, s.build(s.batch, s.batchStart))
	s.batch = nil
}

// fitsWith reports whether the batch fits in a part with items added.
func (s *childSplitter) fitsWith(items []markdown.Node) bool {
	return s.fits(s.wrap(s.build(slices.Concat(s.batch, items), s.batchStart), len(s.pieces) == 0))
}

// loneHeader reports whether the batch is only the repeated table header.
func (s *childSplitter) loneHeader() bool {
	return s.header != nil && len(s.batch) == 1 && s.batchStart == 0
}

// pieceBuilder returns how to copy node with the children starting at an
// index, and the table header row that every later part repeats, if any.
func pieceBuilder(node markdown.Parent, wrap wrapFunc, fits func(*markdown.Root) bool) (buildFunc, markdown.Node) {
	children := node.Nodes()
	// Repeat a table's header row in every part, so later parts don't
	// promote their first body row to the header; but not when the header
	// can't share a part with any whole body row, as it would then split
	// every row apart.
	var header markdown.Node
	if _, ok := node.(*markdown.Table); ok && len(children) > 1 {
		for _, row := range children[1:] {
			if fits(wrap(withChildren(node, []markdown.Node{children[0], row}, 0), false)) {
				header = children[0]
				break
			}
		}
	}
	build := func(items []markdown.Node, firstIndex int) markdown.Node {
		if header != nil && firstIndex > 0 {
			return withChildren(node, slices.Concat([]markdown.Node{header}, items), firstIndex)
		}
		if _, ok := node.(*markdown.TableRow); ok {
			// Pad part of a split row with empty cells, so each cell stays in
			// its column.
			row := make([]markdown.Node, 0, len(children))
			for range firstIndex {
				row = append(row, &markdown.TableCell{})
			}
			row = append(row, items...)
			for range len(children) - firstIndex - len(items) {
				row = append(row, &markdown.TableCell{})
			}
			return withChildren(node, row, firstIndex)
		}
		return withChildren(node, items, firstIndex)
	}
	return build, header
}

// trimEdgeText trims whitespace from the text at the start (or end) of n,
// copying the path to it. A split between inline nodes can leave a part
// starting or ending with a space. It returns nil when trimming empties n;
// table cells are kept empty instead, so a row keeps its columns.
func trimEdgeText(n markdown.Node, start bool) markdown.Node {
	if t, ok := n.(*markdown.Text); ok {
		v := strings.TrimRightFunc(t.Value, unicode.IsSpace)
		if start {
			v = strings.TrimLeftFunc(t.Value, unicode.IsSpace)
		}
		switch {
		case v == t.Value:
			return n
		case v == "":
			return nil
		}
		return &markdown.Text{Value: v}
	}
	p, ok := n.(markdown.Parent)
	if !ok || len(p.Nodes()) == 0 {
		return n
	}
	children := slices.Clone(p.Nodes())
	changed := false
	for len(children) > 0 {
		i := len(children) - 1
		if start {
			i = 0
		}
		trimmed := trimEdgeText(children[i], start)
		if trimmed == children[i] {
			break
		}
		changed = true
		if trimmed != nil {
			children[i] = trimmed
			break
		}
		children = slices.Delete(children, i, i+1)
	}
	if !changed {
		return n
	}
	switch n.(type) {
	case *markdown.Root, *markdown.TableCell:
	default:
		if len(children) == 0 {
			return nil
		}
	}
	return withChildren(p, children, 0)
}

// withChildren returns a copy of n with other children. The copy of an
// ordered list keeps its numbering continuous from firstIndex.
func withChildren(n markdown.Parent, children []markdown.Node, firstIndex int) markdown.Parent {
	c := markdown.Container{Children: children}
	switch n := n.(type) {
	case *markdown.Root:
		return &markdown.Root{Container: c}
	case *markdown.Paragraph:
		return &markdown.Paragraph{Container: c}
	case *markdown.Heading:
		return &markdown.Heading{Container: c, Depth: n.Depth}
	case *markdown.Blockquote:
		return &markdown.Blockquote{Container: c}
	case *markdown.List:
		l := *n
		l.Container = c
		if l.Ordered {
			l.Start = max(n.Start, 1) + firstIndex
		}
		return &l
	case *markdown.ListItem:
		return &markdown.ListItem{Container: c, Spread: n.Spread, Checked: n.Checked}
	case *markdown.Emphasis:
		return &markdown.Emphasis{Container: c}
	case *markdown.Strong:
		return &markdown.Strong{Container: c}
	case *markdown.Delete:
		return &markdown.Delete{Container: c}
	case *markdown.Link:
		return &markdown.Link{Container: c, URL: n.URL, Title: n.Title}
	case *markdown.Table:
		return &markdown.Table{Container: c, Align: n.Align}
	case *markdown.TableRow:
		return &markdown.TableRow{Container: c}
	case *markdown.TableCell:
		return &markdown.TableCell{Container: c}
	}
	n.SetNodes(children)
	return n
}

// withValue returns a copy of a text-holding node with another value.
func withValue(n markdown.Node, v string) markdown.Node {
	switch n := n.(type) {
	case *markdown.Text:
		return &markdown.Text{Value: v}
	case *markdown.Code:
		return &markdown.Code{Value: v, Lang: n.Lang, Meta: n.Meta}
	case *markdown.InlineCode:
		return &markdown.InlineCode{Value: v}
	case *markdown.HTML:
		return &markdown.HTML{Value: v}
	}
	return n
}
