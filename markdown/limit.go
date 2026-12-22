package markdown

import (
	gast "github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"
)

// goldmark matches emphasis markers against every open one, and reads ahead
// to the end of the line after each "](". Within one block both take
// quadratic time, so that a message of 64 KB can keep it busy for seconds.
// Markers beyond these limits, which no written text reaches, are kept as
// text.
const (
	maxBlockEmphasis = 2048
	maxBlockLinks    = 1024
)

// limitedInlineParsers returns the parsers of inline markup, with limits on
// those whose work grows faster than the text.
func limitedInlineParsers() []util.PrioritizedValue {
	delimiters := parser.NewContextKey()
	links := parser.NewContextKey()
	return []util.PrioritizedValue{
		util.Prioritized(parser.NewCodeSpanParser(), 100),
		util.Prioritized(limited{parser.NewLinkParser(), links, maxBlockLinks}, 200),
		util.Prioritized(parser.NewAutoLinkParser(), 300),
		util.Prioritized(parser.NewRawHTMLParser(), 400),
		util.Prioritized(limited{parser.NewEmphasisParser(), delimiters, maxBlockEmphasis}, 500),
		util.Prioritized(limited{strikethroughParser{}, delimiters, maxBlockEmphasis}, 500),
	}
}

// limited is an inline parser that gives up on a block in which it has been
// tried max times.
type limited struct {
	parser.InlineParser
	key parser.ContextKey // of the blockCount
	max int
}

type blockCount struct {
	block gast.Node
	n     int
}

func (l limited) Parse(parent gast.Node, block text.Reader, pc parser.Context) gast.Node {
	count, _ := pc.Get(l.key).(*blockCount)
	if count == nil {
		count = new(blockCount)
		pc.Set(l.key, count)
	}
	if count.block != parent {
		*count = blockCount{block: parent}
	}
	if count.n++; count.n > l.max {
		return nil
	}
	return l.InlineParser.Parse(parent, block, pc)
}

// CloseBlock ends the block, for parsers that need to know.
func (l limited) CloseBlock(parent gast.Node, block text.Reader, pc parser.Context) {
	if c, ok := l.InlineParser.(parser.CloseBlocker); ok {
		c.CloseBlock(parent, block, pc)
	}
}
