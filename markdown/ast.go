// Package markdown is the message format shared by every adapter.
//
// Messages are held as a tree of typed nodes whose shape follows mdast
// (https://github.com/syntax-tree/mdast), the Markdown syntax tree the
// TypeScript Chat SDK uses. Adapters parse a platform's own markup into this
// tree and render the tree back out, so a bot written once formats correctly
// on every platform. The tree marshals to and from mdast JSON, so a message
// serialised by the TypeScript SDK can be read here and the other way round.
package markdown

// A Node is one node of the tree.
//
// The set of node types is closed: every Node is one of the pointer types in
// this file. Use a type switch to handle them.
type Node interface {
	// Kind is the node's mdast type name, such as "paragraph" or "text".
	Kind() string
	node()
}

// A Parent is a Node that holds other nodes.
type Parent interface {
	Node
	// Nodes returns the node's children. The slice is the node's own: changes
	// to it change the tree.
	Nodes() []Node
	// SetNodes replaces the node's children.
	SetNodes([]Node)
}

// A Literal is a Node that holds a string value.
type Literal interface {
	Node
	// Text returns the node's value.
	Text() string
}

// Container is embedded by every Parent to hold its children.
type Container struct {
	Children []Node
}

// Nodes returns the children.
func (c *Container) Nodes() []Node { return c.Children }

// SetNodes replaces the children.
func (c *Container) SetNodes(children []Node) { c.Children = children }

// Root is the top of every tree.
type Root struct{ Container }

// Paragraph is a block of inline content.
type Paragraph struct{ Container }

// Heading is a section heading of Depth 1 to 6.
type Heading struct {
	Container
	Depth int
}

// ThematicBreak is a horizontal rule.
type ThematicBreak struct{}

// Blockquote is quoted block content.
type Blockquote struct{ Container }

// List is an ordered or unordered list of ListItem nodes.
type List struct {
	Container
	Ordered bool
	// Start is the number of the first item of an ordered list.
	Start int
	// Spread is true when items are separated by blank lines.
	Spread bool
}

// ListItem is one item of a List.
type ListItem struct {
	Container
	Spread bool
	// Checked is nil for an ordinary item, and points to the state of a task
	// list item ("- [x] done").
	Checked *bool
}

// Code is a fenced or indented code block.
type Code struct {
	Value string
	Lang  string
	Meta  string
}

// HTML is raw HTML, kept as written.
type HTML struct{ Value string }

// Text is plain text.
type Text struct{ Value string }

// Emphasis is emphasised (usually italic) content.
type Emphasis struct{ Container }

// Strong is strongly emphasised (usually bold) content.
type Strong struct{ Container }

// Delete is struck-through content.
type Delete struct{ Container }

// InlineCode is code within a line.
type InlineCode struct{ Value string }

// Break is a hard line break.
type Break struct{}

// Link is a hyperlink.
type Link struct {
	Container
	URL   string
	Title string
}

// Image is an embedded image.
type Image struct {
	URL   string
	Title string
	Alt   string
}

// Align is the alignment of a table column.
type Align string

// Table column alignments. AlignNone leaves the column to the renderer.
const (
	AlignNone   Align = ""
	AlignLeft   Align = "left"
	AlignRight  Align = "right"
	AlignCenter Align = "center"
)

// Table is a GFM table. Its first row is the header row.
type Table struct {
	Container
	Align []Align
}

// TableRow is a row of a Table.
type TableRow struct{ Container }

// TableCell is a cell of a TableRow.
type TableCell struct{ Container }

// Kind implements Node.
func (*Root) Kind() string { return "root" }

// Kind implements Node.
func (*Paragraph) Kind() string { return "paragraph" }

// Kind implements Node.
func (*Heading) Kind() string { return "heading" }

// Kind implements Node.
func (*ThematicBreak) Kind() string { return "thematicBreak" }

// Kind implements Node.
func (*Blockquote) Kind() string { return "blockquote" }

// Kind implements Node.
func (*List) Kind() string { return "list" }

// Kind implements Node.
func (*ListItem) Kind() string { return "listItem" }

// Kind implements Node.
func (*Code) Kind() string { return "code" }

// Kind implements Node.
func (*HTML) Kind() string { return "html" }

// Kind implements Node.
func (*Text) Kind() string { return "text" }

// Kind implements Node.
func (*Emphasis) Kind() string { return "emphasis" }

// Kind implements Node.
func (*Strong) Kind() string { return "strong" }

// Kind implements Node.
func (*Delete) Kind() string { return "delete" }

// Kind implements Node.
func (*InlineCode) Kind() string { return "inlineCode" }

// Kind implements Node.
func (*Break) Kind() string { return "break" }

// Kind implements Node.
func (*Link) Kind() string { return "link" }

// Kind implements Node.
func (*Image) Kind() string { return "image" }

// Kind implements Node.
func (*Table) Kind() string { return "table" }

// Kind implements Node.
func (*TableRow) Kind() string { return "tableRow" }

// Kind implements Node.
func (*TableCell) Kind() string { return "tableCell" }

func (*Root) node()          {}
func (*Paragraph) node()     {}
func (*Heading) node()       {}
func (*ThematicBreak) node() {}
func (*Blockquote) node()    {}
func (*List) node()          {}
func (*ListItem) node()      {}
func (*Code) node()          {}
func (*HTML) node()          {}
func (*Text) node()          {}
func (*Emphasis) node()      {}
func (*Strong) node()        {}
func (*Delete) node()        {}
func (*InlineCode) node()    {}
func (*Break) node()         {}
func (*Link) node()          {}
func (*Image) node()         {}
func (*Table) node()         {}
func (*TableRow) node()      {}
func (*TableCell) node()     {}

// Text implements Literal.
func (n *Code) Text() string { return n.Value }

// Text implements Literal.
func (n *HTML) Text() string { return n.Value }

// Text implements Literal.
func (n *Text) Text() string { return n.Value }

// Text implements Literal.
func (n *InlineCode) Text() string { return n.Value }

// Children returns the children of n, or nil when n holds none.
func Children(n Node) []Node {
	if p, ok := n.(Parent); ok {
		return p.Nodes()
	}
	return nil
}

// Value returns the string value of n, or "" when n holds none.
func Value(n Node) string {
	if l, ok := n.(Literal); ok {
		return l.Text()
	}
	return ""
}
