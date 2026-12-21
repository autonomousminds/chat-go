package markdown

// The functions below build trees by hand, for adapters and tests:
//
//	markdown.Doc(markdown.P(markdown.T("Hello "), markdown.B(markdown.T("world"))))

// Doc returns a Root holding children.
func Doc(children ...Node) *Root { return &Root{Container{children}} }

// P returns a Paragraph holding children.
func P(children ...Node) *Paragraph { return &Paragraph{Container{children}} }

// T returns a Text node.
func T(value string) *Text { return &Text{Value: value} }

// B returns a Strong node holding children.
func B(children ...Node) *Strong { return &Strong{Container{children}} }

// I returns an Emphasis node holding children.
func I(children ...Node) *Emphasis { return &Emphasis{Container{children}} }

// S returns a Delete (strikethrough) node holding children.
func S(children ...Node) *Delete { return &Delete{Container{children}} }

// C returns an InlineCode node.
func C(value string) *InlineCode { return &InlineCode{Value: value} }

// CodeBlock returns a Code node in language lang ("" for none).
func CodeBlock(value, lang string) *Code { return &Code{Value: value, Lang: lang} }

// A returns a Link to url holding children.
func A(url string, children ...Node) *Link { return &Link{Container: Container{children}, URL: url} }

// Quote returns a Blockquote holding children.
func Quote(children ...Node) *Blockquote { return &Blockquote{Container{children}} }

// H returns a Heading of the given depth holding children.
func H(depth int, children ...Node) *Heading {
	return &Heading{Container: Container{children}, Depth: depth}
}
