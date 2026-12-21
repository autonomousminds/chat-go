package markdown

import (
	"bytes"
	"encoding/json"
	"fmt"
)

// MarshalJSON encodes the tree as mdast JSON.
func (n *Root) MarshalJSON() ([]byte, error) {
	// Keep "&" and "<" as written, as JSON.stringify does.
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(encode(n)); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(b.Bytes(), []byte("\n")), nil
}

// UnmarshalJSON decodes mdast JSON. Node types this package does not model,
// such as footnotes, are kept as their text.
func (n *Root) UnmarshalJSON(data []byte) error {
	var j jsonNode
	if err := json.Unmarshal(data, &j); err != nil {
		return err
	}
	if j.Type != "root" {
		return fmt.Errorf("markdown: decoding mdast: want type %q, got %q", "root", j.Type)
	}
	n.Children = decodeAll(j.Children)
	return nil
}

// jsonNode is the union of the fields of every mdast node.
type jsonNode struct {
	Type     string      `json:"type"`
	Children []*jsonNode `json:"children,omitempty"`
	Value    *string     `json:"value,omitempty"`
	Depth    int         `json:"depth,omitempty"`
	Ordered  *bool       `json:"ordered,omitempty"`
	Start    *int        `json:"start,omitempty"`
	Spread   *bool       `json:"spread,omitempty"`
	Checked  *bool       `json:"checked,omitempty"`
	Lang     string      `json:"lang,omitempty"`
	Meta     string      `json:"meta,omitempty"`
	URL      *string     `json:"url,omitempty"`
	Title    string      `json:"title,omitempty"`
	Alt      string      `json:"alt,omitempty"`
	Align    []*string   `json:"align,omitempty"`
}

func encode(n Node) *jsonNode {
	j := &jsonNode{Type: n.Kind()}
	if p, ok := n.(Parent); ok {
		j.Children = make([]*jsonNode, 0, len(p.Nodes()))
		for _, c := range p.Nodes() {
			j.Children = append(j.Children, encode(c))
		}
	}
	if l, ok := n.(Literal); ok {
		v := l.Text()
		j.Value = &v
	}
	switch n := n.(type) {
	case *Heading:
		j.Depth = n.Depth
	case *List:
		j.Ordered, j.Spread = &n.Ordered, &n.Spread
		if n.Ordered {
			j.Start = &n.Start
		}
	case *ListItem:
		j.Spread, j.Checked = &n.Spread, n.Checked
	case *Code:
		j.Lang, j.Meta = n.Lang, n.Meta
	case *Link:
		j.URL, j.Title = &n.URL, n.Title
	case *Image:
		j.URL, j.Title, j.Alt = &n.URL, n.Title, n.Alt
	case *Table:
		for _, a := range n.Align {
			if a == AlignNone {
				j.Align = append(j.Align, nil)
			} else {
				s := string(a)
				j.Align = append(j.Align, &s)
			}
		}
	}
	return j
}

func decodeAll(js []*jsonNode) []Node {
	out := make([]Node, 0, len(js))
	for _, j := range js {
		if j != nil {
			out = append(out, decode(j)...)
		}
	}
	return out
}

func decode(j *jsonNode) []Node {
	value := deref(j.Value)
	kids := Container{decodeAll(j.Children)}
	switch j.Type {
	case "paragraph":
		return []Node{&Paragraph{kids}}
	case "heading":
		return []Node{&Heading{Container: kids, Depth: j.Depth}}
	case "thematicBreak":
		return []Node{&ThematicBreak{}}
	case "blockquote":
		return []Node{&Blockquote{kids}}
	case "list":
		l := &List{Container: kids, Ordered: deref(j.Ordered), Start: deref(j.Start), Spread: deref(j.Spread)}
		if l.Ordered && j.Start == nil {
			l.Start = 1 // mdast's default
		}
		return []Node{l}
	case "listItem":
		return []Node{&ListItem{Container: kids, Spread: deref(j.Spread), Checked: j.Checked}}
	case "code":
		return []Node{&Code{Value: value, Lang: j.Lang, Meta: j.Meta}}
	case "html":
		return []Node{&HTML{Value: value}}
	case "text":
		return []Node{&Text{Value: value}}
	case "emphasis":
		return []Node{&Emphasis{kids}}
	case "strong":
		return []Node{&Strong{kids}}
	case "delete":
		return []Node{&Delete{kids}}
	case "inlineCode":
		return []Node{&InlineCode{Value: value}}
	case "break":
		return []Node{&Break{}}
	case "link":
		return []Node{&Link{Container: kids, URL: deref(j.URL), Title: j.Title}}
	case "image":
		return []Node{&Image{URL: deref(j.URL), Title: j.Title, Alt: j.Alt}}
	case "table":
		t := &Table{Container: kids}
		for _, a := range j.Align {
			t.Align = append(t.Align, Align(deref(a)))
		}
		return []Node{t}
	case "tableRow":
		return []Node{&TableRow{kids}}
	case "tableCell":
		return []Node{&TableCell{kids}}
	}
	if j.Value != nil {
		return []Node{&Text{Value: value}}
	}
	return kids.Children
}

func deref[T any](p *T) T {
	var zero T
	if p == nil {
		return zero
	}
	return *p
}
