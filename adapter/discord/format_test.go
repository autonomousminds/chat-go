package discord

import (
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/autonomousminds/chat-go/markdown"
)

func TestRenderMarkdownSource(t *testing.T) {
	tests := []struct{ in, want string }{
		{"**bold text**", "**bold text**"},
		{"*italic text*", "*italic text*"},
		{"_italic text_", "*italic text*"},
		{"~~strikethrough~~", "~~strikethrough~~"},
		{"[link text](https://example.com)", "[link text](https://example.com)"},
		{"https://example.com", "https://example.com"},
		{"<https://example.com>", "<https://example.com>"},
		{"[link text](<https://example.com>)", "[link text](<https://example.com>)"},
		{"[https://example.com](<https://example.com>)", "[https://example.com](<https://example.com>)"},
		{"**Bold** and *italic* and [link](https://x.com)", "**Bold** and *italic* and [link](https://x.com)"},
		{"Hello @someone", "Hello <@someone>"},
		{"Contact me at user@example.com", "Contact me at user@example.com"},
		{"read the docs.@everyone please", "read the docs.<@everyone> please"},
		{"see https://github.com/@vercel here", "see https://github.com/@vercel here"},
		{"run `ping @here`", "run `ping @here`"},
		{"> quoted\n>\n> more", "> quoted\n> \n> more"},
		{"```go\nx := 1\n```", "```go\nx := 1\n```"},
		{"``a ` b``", "``a ` b``"},
		{"````\n```\nx\n```\n````", "```\n``\u200b`\nx\n``\u200b`\n```"},
		{"![Chart](https://x.com/a.png)", "[Chart](https://x.com/a.png)"},
		{"![](https://x.com/a.png)", "https://x.com/a.png"},
		{"[](https://x.com)", "https://x.com"},
		{"**a **b** c**", "**a b c**"},
		{`\*not italic\* and \_\_init\_\_`, `\*not italic\* and \_\_init\_\_`},
		{`a snake_case name, 2 * 3 and \~\~x\~\~`, `a snake_case name, 2 * 3 and \~\~x\~\~`},
		{"<:my_:42> ||a secret|| <t:1700000000:R>", "<:my_:42> ||a secret|| <t:1700000000:R>"},
		{`C:\\*.txt`, `C:\\\*.txt`},
		// A URL is its own link however many marks its text has.
		{"https://x.com/a_b_c?d=_e", "https://x.com/a_b_c?d=_e"},
		{"https://x.com/__init__.py", "https://x.com/__init__.py"},
		// Text that Markdown was told is no heading, quote or list.
		{"\\# one\n\\> two\n\\- three\n\\* four", "\\# one\n\\> two\n\\- three\n\\* four"},
		{"-# small print", "-# small print"},
		{"#general", "#general"},
		// A literal mark next to a real one.
		{`\***Required** fields`, `\***Required** fields`},
		{`a \***b**`, `a \***b**`},
		{`C:\\**b**`, `C:\\**b**`},
		{"- [x] done\n- [ ] todo", "- [x] done\n- [ ] todo"},
		// A link that Markdown was told is none, and one that Discord would
		// end early.
		{`\[docs\](https://x.dev)`, `\[docs](https://x.dev)`},
		{`\[**docs**\](https://x.dev)`, `\[**docs**](https://x.dev)`},
		{`\[a \[b\] c\](https://x.dev)`, `\[a [b] c](https://x.dev)`},
		{"see [1] (or [2])", "see [1] (or [2])"},
		{"[docs](<https://x.dev/a b>)", "[docs](https://x.dev/a%20b)"},
		{`[docs](https://x.dev/a\)b)`, "[docs](https://x.dev/a%29b)"},
		{"[![Build *1*](https://x.dev/a.svg)](https://x.dev/ci)", `[Build 1](https://x.dev/ci)`},
		{"by [@bob](https://github.com/bob) and @ann", "by [@bob](https://github.com/bob) and <@ann>"},
		{"![a](<https://x.dev/a b.png>)", "[a](https://x.dev/a%20b.png)"},
	}
	for _, tt := range tests {
		if got := renderMarkdownSource(tt.in); got != tt.want {
			t.Errorf("renderMarkdownSource(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestRenderMarkdownTableIsAFence(t *testing.T) {
	got := RenderMarkdown(markdown.Parse("| Name | Age |\n|---|---|\n| Alice | 30 |"))
	if !strings.HasPrefix(got, "```\n") || !strings.Contains(got, "Alice") {
		t.Errorf("table rendered as %q", got)
	}
}

func TestCodeInAMessageIsKept(t *testing.T) {
	tests := []struct{ in, want string }{
		{"```js\nif (a || b || c) f('<@123>')\n```", "```js\nif (a || b || c) f('<@123>')\n```"},
		{"`a || b || c` by <@123>", "`a || b || c` by @123"},
		{"||see `a || b` and `c`||", "[spoiler: see `a || b` and `c`]"},
		{"``a ` ||b||`` ||c||", "``a ` ||b||`` [spoiler: c]"},
		{"\\`||a||\\`", "\\`[spoiler: a]\\`"},
		{"`||a||", "`[spoiler: a]"},
		{"it`s\n\n||a|| and `b`", "it`s\n\n[spoiler: a] and `b`"},
		{"```\na\n\n||b||\n```", "```\na\n\n||b||\n```"},
		{"a:\n\n    b &amp; c\n    ---", "a:\n\n    b &amp; c\n    ---"},
		{"a\x00||b||", "a[spoiler: b]"},
	}
	for _, tt := range tests {
		if got := ToMarkdown(tt.in); got != tt.want {
			t.Errorf("ToMarkdown(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestCodeBlocksEndWhereDiscordEndsThem(t *testing.T) {
	tests := []struct{ in, want string }{
		{"```js\nf()``` why?", "```js\nf()\n```\n why?"},
		{"look: ```js\nf()\n```", "look: \n```js\nf()\n```"},
		{"```let a = 1\nlet b = 2```", "```\nlet a = 1\nlet b = 2\n```"},
		{"```\na\n``` `b`", "```\na\n```\n `b`"},
		{"```\na``` ``` why?\nb", "```\na\n```\n \\`\\`\\` why?\nb"},
		{"```\na``` *`x`* `y`", "```\na\n```\n *`x`* `y`"},
		{"```\na``` - `x`", "```\na\n```\n \\- `x`"},
		{"```\na``` ---\n", "```\na\n```\n \\-\\-\\-\n"},
		{"> ```js\n> f()``` why?", "> ```js\n> f()\n> ```\n>  why?"},
		{">>> ```\na\n\nb```\n<@1>", "> ```\n> a\n> \n> b\n> ```\n> @1"},
		{"- ```\n  a\n  ```", "- ```\n  a\n  ```"},
		{"- ```\n  a\n  ``` ok", "\\- \n```\n  a\n  ```\n ok"},
		{"```a```", "```a```"},
		{"```py\nx_y\n>>> 2\n<b>", "\\`\\`\\`py\nx_y\n> 2\n> \\<b>"}, // never closed
		{"> 1. ```py\n> x", "> 1. \\`\\`\\`py\n> x"},
		{"\\```py\nx", "\\```py\nx"},
		{"see <https://x.dev/?q=```go>", "see <https://x.dev/?q=```go>"},
		{"https://x.dev/?q=```go", "https://x.dev/?q=```go"},
		{"```py\n>>> 2 + 2\n```\n>>> a\nb", "```py\n>>> 2 + 2\n```\n> a\n> b"},
		{">>> a\n>>> b", "> a\n> \\>>> b"},
		{"```go\r\na()\r\n```\r\n>>> b\r\nc", "```go\na()\n```\n> b\n> c"},
	}
	for _, tt := range tests {
		if got := ToMarkdown(tt.in); got != tt.want {
			t.Errorf("ToMarkdown(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

// TestMessagesReadAsShown puts random lines together, whose text Discord
// shows as it is written.
func TestMessagesReadAsShown(t *testing.T) {
	lines := []struct{ in, shown string }{
		{"hello", "hello"}, {"2.", "2."}, {"1)", "1)"}, {"1) one", "1) one"}, {"-", "-"}, {"+", "+"}, {"+ 5 points", "+ 5 points"},
		{"#", "#"}, {"#### four", "#### four"}, {"---", "---"}, {"***", "***"}, {"===", "==="}, {"~~~", "~~~"},
		{"[done]: yes", "[done]: yes"}, {"&amp; and &#35;", "&amp; and &#35;"}, {"https://x.dev/?a=1&b;=2", "https://x.dev/?a=1&b;=2"},
		{"<div>", "<div>"}, {"<!-- **a** &lt; -->", "<!-- a &lt; -->"}, {"<https://x.dev/?a&lt;>", "https://x.dev/?a&lt;"}, {`\&amp; \<b> \---`, "&amp; <b> ---"}, {"```go\na()\n---```", "a()\n---"}, {"see ```\n2.\n``` ok", "see 2. ok"}, {"> ---", "---"}, {"", ""},
		{"```\na``` ---", "a ---"}, {"```\na``` > b", "a > b"}, {"```\na``` 1. b", "a 1. b"}, {"```\na```# b", "a # b"}, {"```\na``` *`x`*", "a x"}, {"2. ```\na``` b", "2. a b"},
		{"```\na``` 1) &amp; <b>", "a 1) &amp; <b>"}, {"```\na``` - b `c`", "a - b c"}, {"> ```\n> a``` - b", "a - b"},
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
			i := r.IntN(len(in) + 1)
			in = slices.Insert(in, i, "````py")
			at := 0
			for _, l := range in[:i] {
				for _, known := range lines {
					if known.in == l {
						at += len(strings.Fields(known.shown))
					}
				}
			}
			want = slices.Insert(want, at, "````py")
		}
		src := strings.Join(in, "\n")
		if got := strings.Fields(markdown.PlainText(ParseMessage(src))); !slices.Equal(got, want) {
			t.Fatalf("%q reads %q, want %q", src, got, want)
		}
	}
}

// TestManyQuotesStaySmall sends a message of nothing but quotes, which would
// grow with the square of its length if they nested.
func TestManyQuotesStaySmall(t *testing.T) {
	in := strings.Repeat(">>> \n", 1000)
	if got := ToMarkdown(in); len(got) > 4*len(in) {
		t.Errorf("%d bytes became %d", len(in), len(got))
	}
}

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
