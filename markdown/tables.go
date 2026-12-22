package markdown

import (
	"regexp"
	"slices"

	"github.com/yuin/goldmark"
	gast "github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	east "github.com/yuin/goldmark/extension/ast"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"
)

// tables parses tables. goldmark's own extension takes more than GitHub does
// for one: a header row with fewer cells than the row of dashes under it,
// and a quote followed by "--".
type tables struct{}

func (tables) Extend(m goldmark.Markdown) {
	m.Parser().AddOptions(
		parser.WithParagraphTransformers(util.Prioritized(tableTransformer{extension.NewTableParagraphTransformer()}, 200)),
		parser.WithASTTransformers(util.Prioritized(extension.NewTableASTTransformer(), 0)),
	)
}

type tableTransformer struct {
	parser.ParagraphTransformer
}

func (t tableTransformer) Transform(p *gast.Paragraph, reader text.Reader, pc parser.Context) {
	source := reader.Source()
	lines := p.Lines().Sliced(0, p.Lines().Len())
	for i := 1; i < len(lines); i++ {
		if !tableRule.Match(lines[i].Value(source)) {
			continue
		}
		if len(cells(lines[i-1], source)) == len(cells(lines[i], source)) {
			parent, previous, blank := p.Parent(), p.PreviousSibling(), p.HasBlankPreviousLines()
			rows := slices.Clone(lines[i+1:])
			t.ParagraphTransformer.Transform(p, reader, pc)
			if p.Parent() == nil { // the table took its place
				table := parent.FirstChild()
				if previous != nil {
					table = previous.NextSibling()
				}
				table.SetBlankPreviousLines(blank)
				addExcessCells(table, rows, source)
			} else if table, ok := p.NextSibling().(*east.Table); ok {
				addExcessCells(table, rows, source)
			}
		}
		return
	}
}

// addExcessCells gives the rows of a table the cells they have beyond those
// of its header. goldmark drops them, and with them a part of the message.
func addExcessCells(table gast.Node, rows []text.Segment, source []byte) {
	row := table.FirstChild() // the header
	for _, line := range rows {
		if row = row.NextSibling(); row == nil {
			return
		}
		all := cells(line, source)
		for _, content := range all[min(row.ChildCount(), len(all)):] {
			cell := east.NewTableCell()
			cell.SetAttributeString(excessCell, true)
			cell.Lines().Append(content)
			row.AppendChild(row, cell)
		}
	}
}

// excessCell is the attribute of the cells that addExcessCells added.
const excessCell = "excess"

// inExcessCell reports whether addExcessCells added the cell that holds n.
func inExcessCell(n gast.Node) bool {
	for ; n != nil; n = n.Parent() {
		if n.Kind() == east.KindTableCell {
			_, excess := n.AttributeString(excessCell)
			return excess
		}
	}
	return false
}

// tableRule matches the row of dashes under a table's header. A line of
// dashes alone is not one.
var tableRule = regexp.MustCompile(`^[ \t]*(?:[|:][-|: \t]*-|-+[ \t]*[|:])[-|: \t]*\n?$`)

// cells returns the content of each cell of a table row.
func cells(row text.Segment, source []byte) []text.Segment {
	row = row.TrimLeftSpace(source)
	row = row.TrimRightSpace(source)
	line := row.Value(source)
	var out []text.Segment
	start := 0
	if len(line) > 0 && line[0] == '|' {
		start = 1
	}
	for i := start; i <= len(line); i++ {
		if i < len(line) && (line[i] != '|' || i > 0 && line[i-1] == '\\') {
			continue
		}
		if i == len(line) && i == start { // a "|" that ends the row ends its last cell
			break
		}
		cell := text.NewSegment(row.Start+start, row.Start+i)
		cell = cell.TrimLeftSpace(source)
		out = append(out, cell.TrimRightSpace(source))
		start = i + 1
	}
	return out
}
