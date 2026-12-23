package discord

import (
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/autonomousminds/chat-go/markdown"
)

func TestParseMessage(t *testing.T) {
	tests := []struct{ in, want string }{
		{"Hello <@123456789>", "Hello @123456789"},
		{"Hello <@!123456789>", "Hello @123456789"},
		{"Check <#987654321>", "Check #987654321"},
		{"Hey <@&111222333>", "Hey @&111222333"},
		{"Nice <:thumbsup:123>", "Nice :thumbsup:"},
		{"Cool <a:wave:456>", "Cool :wave:"},
		{"Secret ||hidden text||", "Secret [spoiler: hidden text]"},
		{"**Bold** and *italic*", "Bold and italic"},
	}
	for _, tt := range tests {
		if got := markdown.PlainText(ParseMessage(tt.in)); got != tt.want {
			t.Errorf("plain text of %q = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestMessagesAreReadByDiscordsRules(t *testing.T) {
	tests := []struct {
		name, in string
		want     []markdown.Node
	}{
		// A quote or a list ends with its line.
		{"answer under a quote", "> you said\nI agree", nodes(quote("you said"), p("I agree"))},
		{"quote of two lines", "> a\n> **b**", nodes(markdown.Quote(markdown.P(markdown.T("a\n"), markdown.B(markdown.T("b")))))},
		{"text under a list", "- a\n- b\ndone", nodes(list(0, p("a"), p("b")), p("done"))},
		{"text under a numbered list", "Steps:\n2. a\n3. b\ndone", nodes(p("Steps:"), list(2, p("a"), p("b")), p("done"))},
		{"nested list", "- a\n  - b\n  c\n- d", nodes(&markdown.List{Container: markdown.Container{Children: nodes(
			item(p("a"), list(0, p("b")), p("c")), item(p("d")))}})},
		{"quote of the rest", "a\n>>> b\n>>> c\n\nd", nodes(p("a"), markdown.Quote(p("b\n>>> c"), p("d")))},
		{"no quote", ">a\n>\n>>b", nodes(p(">a\n>\n>>b"))},
		{"heading", "# *A*  \nb\n#### c", nodes(markdown.H(1, markdown.I(markdown.T("A"))), p("b\n#### c"))},

		// Marks need no white space around them.
		{"bold beside a word", "**Note:**text", nodes(markdown.P(markdown.B(markdown.T("Note:")), markdown.T("text")))},
		{"address before a no-break space", "https://x.com/a\u00a0b", nodes(markdown.P(markdown.A("https://x.com/a", markdown.T("https://x.com/a")), markdown.T("\u00a0b")))},
		{"address beside a word", "看https://x.com/a", nodes(markdown.P(markdown.T("看"), markdown.A("https://x.com/a", markdown.T("https://x.com/a"))))},
		{"bold in Chinese", "请看**（注意）**吧", nodes(markdown.P(markdown.T("请看"), markdown.B(markdown.T("（注意）")), markdown.T("吧")))},
		{"bold italic", "***a***", nodes(markdown.P(markdown.I(markdown.B(markdown.T("a")))))},
		{"italic in bold", "**a *b***", nodes(markdown.P(markdown.B(markdown.T("a "), markdown.I(markdown.T("b")))))},
		{"bold over a blank line", "**a\n\nb** c", nodes(markdown.P(markdown.B(markdown.T("a"))), markdown.P(markdown.B(markdown.T("b")), markdown.T(" c")))},
		{"code block in bold", "**a```b```**", nodes(markdown.P(markdown.B(markdown.T("a"))), markdown.CodeBlock("b", ""))},
		{"struck through and underlined", "~~a~~ __b__", nodes(markdown.P(markdown.S(markdown.T("a")), markdown.T(" "), markdown.B(markdown.T("b"))))},
		{"marks alone", "***\n~~~\na", nodes(p("***\n~~~\na"))},
		{"no marks", `2 * 3 * 4, ~5~, a_b_c, *a *b, **, \*c\*`, nodes(p(`2 * 3 * 4, ~5~, a_b_c, *a *b, **, *c*`))},

		// Links go to web addresses only.
		{"link", "[a *b*](https://x.dev/a_(b) \"t\")!", nodes(markdown.P(markdown.A("https://x.dev/a_(b)", markdown.T("a "), markdown.I(markdown.T("b"))), markdown.T("!")))},
		{"link without a preview", "[a](<https://x.dev>)", nodes(markdown.P(markdown.A("https://x.dev", markdown.T("a"))))},
		{"no link", "f[0](x) and [RFC](below)", nodes(p("f[0](x) and [RFC](below)"))},
		{"link that looks like a heading", "[# News](https://x.dev)", nodes(markdown.P(markdown.A("https://x.dev", markdown.T("# News"))))},
		{"link around a code block", "[```x```](https://x.dev)", nodes(markdown.P(markdown.A("https://x.dev", markdown.C("x"))))},
		{"link after an exclamation mark", "Look![a](https://x.dev)", nodes(markdown.P(markdown.T("Look!"), markdown.A("https://x.dev", markdown.T("a"))))},
		{"address", "(https://x.dev/__init__.py), ok", nodes(markdown.P(markdown.T("("), address("https://x.dev/__init__.py"), markdown.T("), ok")))},
		{"address in brackets", "<https://x.dev/?a&lt;>", nodes(markdown.P(address("https://x.dev/?a&lt;")))},
		{"bold address", "**https://x.dev/a**", nodes(markdown.P(markdown.B(address("https://x.dev/a"))))},

		// Backslashes, and what only standard Markdown knows.
		{"path before a new line", "C:\\dir\\\nnext", nodes(p("C:\\dir\\\nnext"))},
		{"shrug", `¯\_(ツ)_/¯`, nodes(p(`¯\_(ツ)_/¯`))},
		{"table", "| a |\n|---|\n| b |", nodes(p("| a |\n|---|\n| b |"))},
		{"indented text", "a\n\n    **b**", nodes(p("a"), markdown.P(markdown.B(markdown.T("b"))))},
		{"task list", "- [x] a", nodes(list(0, p("[x] a")))},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ParseMessage(tt.in)
			if want := markdown.Doc(tt.want...); !sameTree(got, want) {
				t.Errorf("%q reads as\n%s, want\n%s", tt.in, tree(got), tree(want))
			}
		})
	}
}

func TestCodeInAMessageIsKept(t *testing.T) {
	code := func(value, lang string) markdown.Node { return markdown.CodeBlock(value, lang) }
	tests := []struct {
		in   string
		want []markdown.Node
	}{
		{"```js\nif (a || b || c) f('<@123>')\n```", nodes(code("if (a || b || c) f('<@123>')", "js"))},
		{"`a || b || c` by <@123>", nodes(markdown.P(markdown.C("a || b || c"), markdown.T(" by @123")))},
		{"``a ` ||b||`` ||c||", nodes(markdown.P(markdown.C("a ` ||b||"), markdown.T(" [spoiler: c]")))},
		{"`` `a` ``", nodes(markdown.P(markdown.C("`a`")))},
		{"\\`||a||\\`", nodes(p("`[spoiler: a]`"))},
		{"`||a||", nodes(p("`[spoiler: a]"))},

		// A block starts and ends anywhere on a line.
		{"```js\nf()``` why?", nodes(code("f()", "js"), p("why?"))},
		{"look: ```js\nf()\n```", nodes(p("look:"), code("f()", "js"))},
		{"```let a = 1\nlet b = 2```", nodes(code("let a = 1\nlet b = 2", ""))},
		{"```a```", nodes(code("a", ""))},
		{"```\n  a\n\nb\n```\n`c`", nodes(code("  a\n\nb", ""), markdown.P(markdown.C("c")))},
		{"> ```js\n> f()``` why?", nodes(markdown.Quote(code("f()", "js"), p("why?")))},
		{">>> ```\na\n\nb```\n<@1>", nodes(markdown.Quote(code("a\n\nb", ""), p("@1")))},
		{"- ```\n  a\n  ``` ok", nodes(&markdown.List{Container: markdown.Container{Children: nodes(item(code("a", ""), p("ok")))}})},
		{"```py\n>>> 2 + 2\n```\n>>> a\nb", nodes(code(">>> 2 + 2", "py"), quote("a\nb"))},
		{"```go\r\na()\r\n```\r\n>>> b\r\nc", nodes(code("a()", "go"), quote("b\nc"))},

		// One that is never closed is text.
		{"```py\nx_y\n>>> 2\n<b>", nodes(p("```py\nx_y"), quote("2\n<b>"))},
		{"https://x.dev/?q=```go", nodes(markdown.P(address("https://x.dev/?q=```go")))},
	}
	for _, tt := range tests {
		got := ParseMessage(tt.in)
		if want := markdown.Doc(tt.want...); !sameTree(got, want) {
			t.Errorf("%q reads as\n%s, want\n%s", tt.in, tree(got), tree(want))
		}
	}
}

// TestMessagesReadAsShown puts random lines together, whose text Discord
// shows as it is written, and reads them as a message and then as the Markdown
// it was turned into.
func TestMessagesReadAsShown(t *testing.T) {
	lines := []struct{ in, shown string }{
		{"hello", "hello"}, {"2.", "2."}, {"1)", "1)"}, {"1) one", "1) one"}, {"-", "-"}, {"+", "+"}, {"+ 5 points", "+ 5 points"},
		{"#", "#"}, {"#### four", "#### four"}, {"---", "---"}, {"===", "==="}, {"|-|-|", "|-|-|"}, {"| a | b |", "| a | b |"},
		{"[done]: yes", "[done]: yes"}, {"&amp; and &#35;", "&amp; and &#35;"}, {"https://x.dev/?a=1&b;=2", "https://x.dev/?a=1&b;=2"},
		{"<div>", "<div>"}, {"<!-- **a** &lt; -->", "<!-- a &lt; -->"}, {"<https://x.dev/?a&lt;>", "https://x.dev/?a&lt;"}, {`\&amp; \<b> \---`, "&amp; <b> ---"},
		{"```go\na()\n---```", "a()\n---"}, {"see ```\n2.\n``` ok", "see 2. ok"}, {"> ---", "---"}, {"", ""},
		{"```\na``` > b", "a > b"}, {"```\na``` 1. b", "a 1. b"}, {"```\na```# b", "a # b"}, {"```\na``` *`x`*", "a x"}, {"> ```\n> a``` - b", "a - b"},
		{"**Note:**text", "Note:text"}, {`a\`, `a\`}, {"f[0](x)", "f[0](x)"}, {"~~a~~**b**", "ab"}, {`\_a\_ \# \[b](c)`, "_a_ # [b](c)"}, {"- one", "one"}, {"  - two", "two"},
	}
	r := rand.New(rand.NewPCG(1, 2))
	for range 20000 {
		var in, want []string
		for range 1 + r.IntN(5) {
			l := lines[r.IntN(len(lines))]
			in = append(in, l.in)
			want = append(want, strings.Fields(l.shown)...)
		}
		if r.IntN(2) == 0 { // code that is never closed
			in = append(in, "````py")
			want = append(want, "````py")
		}
		src := strings.Join(in, "\n")
		root := ParseMessage(src)
		if got := strings.Fields(markdown.PlainText(root)); !slices.Equal(got, want) {
			t.Fatalf("%q reads %q, want %q", src, got, want)
		}
		md := markdown.String(root)
		if got := strings.Fields(markdown.PlainText(markdown.Parse(md))); !slices.Equal(got, want) {
			t.Fatalf("%q became %q, which reads %q, want %q", src, md, got, want)
		}
	}
}

// TestHostileMessagesAreReadQuickly sends messages whose marks find no end,
// or nest. The limit is far above the milliseconds each takes, as the race
// detector and coverage together make them over a hundred times slower.
func TestHostileMessagesAreReadQuickly(t *testing.T) {
	for _, s := range []string{">>> \n", "> ", "- ", " - a\n", "*", "* a", "**a_", "__a_", "~~_", "||", "|| ", "[", "[a](", "[[a](", "`", "` ``", "```", "\\", "<", "https://", "*a **b "} {
		in := strings.Repeat(s, maxParseLength/len(s))
		start := time.Now()
		root := ParseMessage(in)
		if d := time.Since(start); d > 20*time.Second {
			t.Errorf("%q repeated took %v", s, d)
		}
		if got := markdown.String(root); len(got) > 4*len(in)+10 {
			t.Errorf("%q repeated: %d bytes became %d", s, len(in), len(got))
		}
	}
}

func nodes(n ...markdown.Node) []markdown.Node { return n }

func p(text string) markdown.Node { return markdown.P(markdown.T(text)) }

func quote(text string) markdown.Node { return markdown.Quote(p(text)) }

func address(url string) markdown.Node { return markdown.A(url, markdown.T(url)) }

func item(blocks ...markdown.Node) markdown.Node {
	return &markdown.ListItem{Container: markdown.Container{Children: blocks}}
}

// list returns a list with an item for each of blocks, numbered from start
// unless it is 0.
func list(start int, blocks ...markdown.Node) markdown.Node {
	l := &markdown.List{Ordered: start > 0, Start: start}
	for _, b := range blocks {
		l.Children = append(l.Children, item(b))
	}
	return l
}

// sameTree compares trees, however their text is cut into nodes.
func sameTree(a, b markdown.Node) bool { return tree(a) == tree(b) }

// tree writes n for a test to compare and show.
func tree(n markdown.Node) string {
	var b strings.Builder
	var write func(n markdown.Node)
	write = func(n markdown.Node) {
		b.WriteString(" <" + n.Kind())
		switch n := n.(type) {
		case *markdown.Heading:
			b.WriteByte("0123456"[n.Depth])
		case *markdown.Link:
			b.WriteString(" " + n.URL)
		case *markdown.List:
			if n.Ordered {
				b.WriteByte("0123456789"[n.Start])
			}
		case *markdown.Code:
			b.WriteString(" " + n.Lang)
		}
		b.WriteString(">" + markdown.Value(n))
		inText := false
		for _, c := range markdown.Children(n) {
			if t, ok := c.(*markdown.Text); ok {
				if !inText {
					b.WriteString(" ")
				}
				b.WriteString(t.Value)
				inText = true
				continue
			}
			inText = false
			write(c)
		}
		b.WriteString("</>")
	}
	write(n)
	return b.String()
}
