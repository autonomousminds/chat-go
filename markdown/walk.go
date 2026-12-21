package markdown

import "iter"

// All yields every node of the tree under n, n first, depth first.
//
//	for node := range markdown.All(root) {
//		if link, ok := node.(*markdown.Link); ok { ... }
//	}
func All(n Node) iter.Seq[Node] {
	return func(yield func(Node) bool) {
		walk(n, yield)
	}
}

func walk(n Node, yield func(Node) bool) bool {
	if !yield(n) {
		return false
	}
	for _, c := range Children(n) {
		if !walk(c, yield) {
			return false
		}
	}
	return true
}

// Transform rewrites the tree under n bottom-up. fn is called on every node
// below n, after its own children were transformed, and returns the nodes to
// put in its place: none to drop it, itself to keep it, or any others.
func Transform(n Node, fn func(Node) []Node) {
	p, ok := n.(Parent)
	if !ok {
		return
	}
	var out []Node
	for _, c := range p.Nodes() {
		Transform(c, fn)
		out = append(out, fn(c)...)
	}
	p.SetNodes(out)
}
