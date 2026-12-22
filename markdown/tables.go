package markdown

import (
	"bytes"
	"regexp"

	"github.com/yuin/goldmark"
	gast "github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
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
	for i := 1; i < p.Lines().Len(); i++ {
		header, rule := p.Lines().At(i-1), p.Lines().At(i)
		if !tableRule.Match(rule.Value(source)) {
			continue
		}
		if cellCount(header.Value(source)) == cellCount(rule.Value(source)) {
			t.ParagraphTransformer.Transform(p, reader, pc)
		}
		return
	}
}

// tableRule matches the row of dashes under a table's header. A line of
// dashes alone is not one.
var tableRule = regexp.MustCompile(`^[ \t]*(?:[|:][-|: \t]*-|-+[ \t]*[|:])[-|: \t]*\n?$`)

func cellCount(row []byte) int {
	row = bytes.TrimSpace(row)
	row = bytes.TrimPrefix(row, []byte("|"))
	if len(row) == 0 {
		return 0
	}
	n := 1
	for i := range len(row) - 1 { // a "|" that ends the row ends its last cell
		if row[i] == '|' && (i == 0 || row[i-1] != '\\') {
			n++
		}
	}
	return n
}
