package markdown

import (
	"regexp"

	gast "github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/text"
)

// references takes link reference definitions, "[label]: url", out of a
// paragraph. It leaves footnotes, "[^1]: note", which goldmark would read as
// a link to "note", as text.
type references struct{}

func (references) Transform(p *gast.Paragraph, reader text.Reader, pc parser.Context) {
	for i := range p.Lines().Len() {
		line := p.Lines().At(i)
		if footnote.Match(line.Value(reader.Source())) {
			return
		}
	}
	parser.LinkReferenceParagraphTransformer.Transform(p, reader, pc)
}

var footnote = regexp.MustCompile(`^ {0,3}\[\^[^\]]+\]:`)
