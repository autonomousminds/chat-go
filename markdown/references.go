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
	lines := p.Lines()
	n := 0
	for n < lines.Len() {
		line := lines.At(n)
		if footnote.Match(line.Value(reader.Source())) {
			break
		}
		n++
	}
	switch n {
	case 0:
		return
	case lines.Len():
		parser.LinkReferenceParagraphTransformer.Transform(p, reader, pc)
		return
	}
	// A footnote runs to the end of the paragraph, so only what is before it
	// can define links.
	before := gast.NewParagraph()
	before.SetBlankPreviousLines(p.HasBlankPreviousLines())
	before.Lines().AppendAll(lines.Sliced(0, n))
	p.Parent().InsertBefore(p.Parent(), p, before)
	parser.LinkReferenceParagraphTransformer.Transform(before, reader, pc)

	rest := text.NewSegments()
	if before.Parent() != nil { // not all of it was definitions
		rest.AppendAll(before.Lines().Sliced(0, before.Lines().Len()))
		before.Parent().RemoveChild(before.Parent(), before)
	}
	rest.AppendAll(lines.Sliced(n, lines.Len()))
	p.SetLines(rest)
}

var footnote = regexp.MustCompile(`^ {0,3}\[\^[^\]]+\]:`)
