package markdown

import (
	"regexp"

	"github.com/yuin/goldmark"
	gast "github.com/yuin/goldmark/ast"
	east "github.com/yuin/goldmark/extension/ast"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"
)

// taskItems parses the "[x]" that starts a task list item. goldmark's own
// extension does not require a space after it, and so takes the label of a
// link, as in "- [x](https://example.com)", for a checkbox.
type taskItems struct{}

func (taskItems) Extend(m goldmark.Markdown) {
	// Before links, which also start with "[".
	m.Parser().AddOptions(parser.WithInlineParsers(util.Prioritized(checkboxParser{}, 0)))
}

type checkboxParser struct{}

func (checkboxParser) Trigger() []byte { return []byte{'['} }

func (checkboxParser) Parse(parent gast.Node, block text.Reader, _ parser.Context) gast.Node {
	// Only at the start of the item's first block, and not in a heading.
	if parent.HasChildren() || parent.PreviousSibling() != nil || parent.Kind() == gast.KindHeading {
		return nil
	}
	if _, ok := parent.Parent().(*gast.ListItem); !ok {
		return nil
	}
	line, _ := block.PeekLine()
	m := checkbox.FindSubmatch(line)
	if m == nil {
		return nil
	}
	if n := len(m[0]); m[0][n-1] == '\n' {
		block.Advance(n) // the text starts on the next line
	} else {
		block.Advance(len("[x]"))
	}
	return east.NewTaskCheckBox(m[1][0]|0x20 == 'x')
}

var checkbox = regexp.MustCompile(`^\[([ \txX])\][ \t]*(?:[ \t][^ \t\n]|\n)`)
