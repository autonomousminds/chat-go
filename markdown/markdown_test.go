package markdown_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/autonomousminds/chat-go/markdown"
)

func TestParse(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string // mdast JSON
	}{
		{
			name: "inline formatting",
			in:   "**bold** *it* ~~gone~~ `code`",
			want: `{"type":"root","children":[{"type":"paragraph","children":[{"type":"strong","children":[{"type":"text","value":"bold"}]},{"type":"text","value":" "},{"type":"emphasis","children":[{"type":"text","value":"it"}]},{"type":"text","value":" "},{"type":"delete","children":[{"type":"text","value":"gone"}]},{"type":"text","value":" "},{"type":"inlineCode","value":"code"}]}]}`,
		},
		{
			name: "escapes and references become one text node",
			in:   `a \*b\* &amp; &#169; \&copy;`,
			want: `{"type":"root","children":[{"type":"paragraph","children":[{"type":"text","value":"a *b* & © &copy;"}]}]}`,
		},
		{
			name: "soft and hard breaks",
			in:   "one\ntwo  \nthree",
			want: `{"type":"root","children":[{"type":"paragraph","children":[{"type":"text","value":"one\ntwo"},{"type":"break"},{"type":"text","value":"three"}]}]}`,
		},
		{
			name: "hard break after an escaped backslash",
			in:   "one\\\\\\\ntwo",
			want: `{"type":"root","children":[{"type":"paragraph","children":[{"type":"text","value":"one\\"},{"type":"break"},{"type":"text","value":"two"}]}]}`,
		},
		{
			name: "no hard break after a backslash and a space",
			in:   "one\\ \ntwo",
			want: `{"type":"root","children":[{"type":"paragraph","children":[{"type":"text","value":"one\\\ntwo"}]}]}`,
		},
		{
			name: "bare URL autolink",
			in:   "see www.example.com",
			want: `{"type":"root","children":[{"type":"paragraph","children":[{"type":"text","value":"see "},{"type":"link","children":[{"type":"text","value":"www.example.com"}],"url":"http://www.example.com"}]}]}`,
		},
		{
			name: "task list",
			in:   "- [x] done\n- todo",
			want: `{"type":"root","children":[{"type":"list","children":[{"type":"listItem","children":[{"type":"paragraph","children":[{"type":"text","value":"done"}]}],"spread":false,"checked":true},{"type":"listItem","children":[{"type":"paragraph","children":[{"type":"text","value":"todo"}]}],"spread":false}],"ordered":false,"spread":false}]}`,
		},
		{
			name: "fenced code with info",
			in:   "```go title=x\nfmt.Println()\n```",
			want: `{"type":"root","children":[{"type":"code","value":"fmt.Println()","lang":"go","meta":"title=x"}]}`,
		},
		{
			name: "table",
			in:   "| a | b |\n|:-|-:|\n| 1 | 2 |",
			want: `{"type":"root","children":[{"type":"table","children":[{"type":"tableRow","children":[{"type":"tableCell","children":[{"type":"text","value":"a"}]},{"type":"tableCell","children":[{"type":"text","value":"b"}]}]},{"type":"tableRow","children":[{"type":"tableCell","children":[{"type":"text","value":"1"}]},{"type":"tableCell","children":[{"type":"text","value":"2"}]}]}],"align":["left","right"]}]}`,
		},
		{
			name: "no checkbox in a heading",
			in:   "- # [x] a",
			want: `{"type":"root","children":[{"type":"list","children":[{"type":"listItem","children":[{"type":"heading","children":[{"type":"text","value":"[x] a"}],"depth":1}],"spread":false}],"ordered":false,"spread":false}]}`,
		},
		{
			name: "tab after a checkbox",
			in:   "- [x]\ta",
			want: `{"type":"root","children":[{"type":"list","children":[{"type":"listItem","children":[{"type":"paragraph","children":[{"type":"text","value":"a"}]}],"spread":false,"checked":true}],"ordered":false,"spread":false}]}`,
		},
		{
			name: "address after an escaped character",
			in:   `\[https://a.b/_c_\]`,
			want: `{"type":"root","children":[{"type":"paragraph","children":[{"type":"text","value":"["},{"type":"link","children":[{"type":"text","value":"https://a.b/_c_"}],"url":"https://a.b/_c_"},{"type":"text","value":"]"}]}]}`,
		},
		{
			name: "email address at a www. host",
			in:   "**a@www.b.co**",
			want: `{"type":"root","children":[{"type":"paragraph","children":[{"type":"strong","children":[{"type":"link","children":[{"type":"text","value":"a@www.b.co"}],"url":"mailto:a@www.b.co"}]}]}]}`,
		},
		{
			name: "escaped pipes in an address and at the end of a row",
			in:   "| a |\n|---|\n| https://a.b/c\\|d |\n| b \\|",
			want: `{"type":"root","children":[{"type":"table","children":[{"type":"tableRow","children":[{"type":"tableCell","children":[{"type":"text","value":"a"}]}]},{"type":"tableRow","children":[{"type":"tableCell","children":[{"type":"link","children":[{"type":"text","value":"https://a.b/c|d"}],"url":"https://a.b/c|d"}]}]},{"type":"tableRow","children":[{"type":"tableCell","children":[{"type":"text","value":"b |"}]}]}],"align":[null]}]}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := markdown.Parse(tt.in).MarshalJSON()
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != tt.want {
				t.Errorf("Parse(%q)\n got: %s\nwant: %s", tt.in, got, tt.want)
			}
		})
	}
}

func TestStringRoundTrips(t *testing.T) {
	inputs := []string{
		"Hello **world**",
		"snake_case stays, but _this_ is emphasis",
		"a \\*literal\\* star and AT&T and \\&copy;",
		"1\\. not a list\n\n\\# not a heading",
		"* one\n* two\n  * nested",
		"1. first\n2. second",
		"* [x] done\n* [ ] todo",
		"> quoted\n>\n> two paragraphs",
		"```go\ncode\n\nwith blank line\n```",
		"| a | b |\n| :- | -: |\n| 1 | 2 |",
		"[label](https://example.com \"title\") and <https://bare.example.com>",
		"![alt](https://example.com/i.png)",
		"`` code with ` tick ``",
		"line\\\nbreak",
	}
	for _, in := range inputs {
		first := markdown.String(markdown.Parse(in))
		second := markdown.String(markdown.Parse(first))
		if first != second {
			t.Errorf("not stable for %q\nfirst:  %q\nsecond: %q", in, first, second)
		}
		a, _ := json.Marshal(markdown.Parse(in))
		b, _ := json.Marshal(markdown.Parse(first))
		if string(a) != string(b) {
			t.Errorf("tree changed for %q\nbefore: %s\nafter:  %s", in, a, b)
		}
	}
}

func TestPlainText(t *testing.T) {
	tests := []struct{ in, want string }{
		{"**Hello** _world_", "Hello world"},
		{"# Title\n\nBody", "Title\n\nBody"},
		{"- a\n- b", "a\nb"},
		{"| x | y |\n|-|-|\n| 1 |  |", "x\ty\n1\t"},
		{"![a cat](c.png)", "a cat"},
		{"[link](https://x.y)", "link"},
		{"2026.", "2026."},
		{"The answer:\n\n42.", "The answer:\n\n42."},
		{"- a\n-", "a"},
		{"- a\n\n  1.", "a"},
	}
	for _, tt := range tests {
		if got := markdown.FromMarkdownToPlainText(tt.in); got != tt.want {
			t.Errorf("PlainText(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestJSONRoundTrip(t *testing.T) {
	in := markdown.Parse("# Hi\n\n1. a\n2. [b](u)\n\n| x |\n|:-:|\n| y |\n\n> q `c`")
	data, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	var out markdown.Root
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatal(err)
	}
	if markdown.String(in) != markdown.String(&out) {
		t.Errorf("JSON round trip changed the tree:\n%s\n%s", markdown.String(in), markdown.String(&out))
	}
}

func TestTableASCII(t *testing.T) {
	root := markdown.Parse("| Name | Age |\n|-|-|\n| Alice | 30 |\n| Bob | 5 |")
	got := markdown.TableASCII(root.Children[0].(*markdown.Table))
	want := "Name  | Age\n------|----\nAlice | 30\nBob   | 5"
	if got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
}

func TestGridASCIIKeepsRowsOnOneLine(t *testing.T) {
	got := markdown.GridASCII([]string{"Name", "Note"}, [][]string{{"Al\r\nice", "a\nb"}})
	if want := "Name   | Note\n-------|-----\nAl ice | a b"; got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
}

func TestAllAndTransform(t *testing.T) {
	root := markdown.Parse("a [x](u1) b [y](u2)")
	var urls []string
	for n := range markdown.All(root) {
		if l, ok := n.(*markdown.Link); ok {
			urls = append(urls, l.URL)
		}
	}
	if len(urls) != 2 || urls[0] != "u1" || urls[1] != "u2" {
		t.Fatalf("All found %v", urls)
	}
	markdown.Transform(root, func(n markdown.Node) []markdown.Node {
		if l, ok := n.(*markdown.Link); ok {
			return l.Children
		}
		return []markdown.Node{n}
	})
	if got := markdown.String(root); got != "a x b y\n" {
		t.Errorf("Transform left %q", got)
	}
}

func TestHeal(t *testing.T) {
	tests := []struct{ in, want string }{
		{"Hello **wor", "Hello **wor**"},
		{"Hello *wor", "Hello *wor*"},
		{"run `go te", "run `go te`"},
		{"~~gone", "~~gone~~"},
		{"**bold *both", "**bold *both***"},
		{"see [the docs](https://exa", "see the docs"},
		{"see [the do", "see the do"},
		{"see [the docs]", "see the docs"},
		{"see [the docs] ", "see [the docs] "},
		{"see ![a cat]", "see "},
		{"```go\nfmt.", "```go\nfmt.\n```"},
		{"snake_case is fine", "snake_case is fine"},
		{"* a list item", "* a list item"},
		{"complete **bold** text", "complete **bold** text"},

		// Markers close from the inside out, wherever they were opened.
		{"_a **b", "_a **b**_"},
		{"**a _b", "**a _b_**"},
		{"***both", "***both***"},
		{"~~a *b `c", "~~a *b `c`*~~"},
		{"**bold*", "**bold**"},
		{"__bold_", "__bold__"},
		{"~~gone~", "~~gone~~"},
		{"``a ` b`", "``a ` b``"},
		{"**bold ", "**bold**"},
		{"**bold\n", "**bold**\n"},
		{"what **", "what **"},
		{"what `", "what `"},

		// Characters that are not markers are left alone.
		{"2 * 3 and 4*5 is", "2 * 3 and 4*5 is"},
		{"a \\*star", "a \\*star"},
		{"in ~5 minutes", "in ~5 minutes"},
		{"https://a.b/_c and", "https://a.b/_c and"},
		{"[x](https://a.b/_c) and", "[x](https://a.b/_c) and"},
		{"`a_b *` and", "`a_b *` and"},
		{"arr[0 is\nfine", "arr[0 is\nfine"},
		{"f[a](b c", "f[a](b c"},

		// Only the last block is open.
		{"5 *stars\n\nnext *one", "5 *stars\n\nnext *one*"},
		{"# *Title\ntext", "# *Title\ntext"},
		{"- *a\n- b", "- *a\n- b"},
		{"- a\n- **b", "- a\n- **b**"},
		{"> **a\n> b", "> **a\n> b**"},
		{"| **a | b", "| **a | b"},
		{"| a | **b", "| a | **b**"},

		{"see ![a cat](https://exa", "see "},
		{"see ![a c", "see "},
		{"see [the **do", "see the **do**"},
		{"see [**docs**](https://exa", "see **docs**"},
		{"[a](https://x.y \"tit", "a"},
		{"[a](https://x.y) and [b](h", "[a](https://x.y) and b"},
		{"[![a](https://x.y)](h", "![a](https://x.y)"},

		{"~~~\ncode", "~~~\ncode\n~~~"},
		{"````md\n```go\n```\nx", "````md\n```go\n```\nx\n````"},
		{"```\ncode\n``", "```\ncode\n```"},
		{"- a\n  ```go\n  x", "- a\n  ```go\n  x\n  ```"},
		{"- ```go\n  x", "- ```go\n  x\n  ```"},
		{"> ```\n> x", "> ```\n> x\n> ```"},
		{"> ```\n> x\n\nafter *it", "> ```\n> x\n\nafter *it*"},
		{"```x``` and *it", "```x``` and *it*"},

		{"Intro:\n-", "Intro:\n-\u200b"},
		{"Intro:\n- ", "Intro:\n-\u200b"},
		{"Intro:\n- a", "Intro:\n- a"},
		{"- a\n-", "- a\n-"},
		{"1. *a*\n   -", "1. *a*\n   -\u200b"},
		{"1. a\n   - [", "1. a\n   - \u200b"},
		{"a [^1]", "a [^1]"},
		{"a [^1", "a "},
		{"- [x]", "- [x]"},
		{"see [a](b \"c\n-", "see a"},
		{"x\nsee *[a](b \"c\n-", "x\nsee *a*"},
		{"*see [a*](b) c", "*see [a*](b) c*"},
		{"**[**a**](b)", "**[**a**](b)**"},
		{"1. a\n   - [ ]", "1. a\n   - \u200b"},
		{"1. a\n   - b\n   -", "1. a\n   - b\n   -"},
		{"a *b\n-", "a *b*\n-\u200b"},

		// Asterisks, underscores and tildes in an address or an HTML tag.
		{"https://a.b/?q=*c and", "https://a.b/?q=*c and"},
		{"**https://a.b/_c", "**https://a.b/_c**"},
		{"**https://a.b/c** and", "**https://a.b/c** and"},
		{"<https://a.b/ *c> and", "<https://a.b/ *c> and*"},
		{"<https://a.b/*c> and", "<https://a.b/*c> and"},
		{`<a title=" *b"> and`, `<a title=" *b"> and`},

		// What a closing marker would not work after.
		{"*a **", "*a*"},
		{"**a *", "**a**"},
		{"**a `", "**a**"},
		{"**a \\", "**a**"},
		{"**a \\\\", "**a \\\\**"},
		{"~~a ~~b", "~~a ~~b~~"},

		// Emphasis inside a link does not reach out of it.
		{"[a *b](https://c.d) e", "[a *b](https://c.d) e"},
		{"*a [b](https://c.d) e", "*a [b](https://c.d) e*"},
		{"see [a](<https://b.c/d e", "see a"},
		{"[a](<https://b.c/d e>) *f", "[a](<https://b.c/d e>) *f*"},

		// A pair next to a letter that is not emphasis by the rules leaves
		// nothing open.
		{"**Note:**see this", "**Note:**see this"},
		{"**「重要」**です", "**「重要」**です"},
		{"call f**(x)** now", "call f**(x)** now"},
		{"**Note:**see *thi", "**Note:**see *thi*"},
		{"**a *(b)*c", "**a *(b)*c**"},
		// Nor does a pair whose lengths do not go together.
		{"*~~**(a v1.2**~~*, yes", "*~~**(a v1.2**~~*, yes"},
		{"_**snake_case is**_ ok", "_**snake_case is**_ ok"},

		// The start of bold italic text is not shown as a rule.
		{"Intro\n\n***", "Intro\n\n"},
		{"Intro\n\n***\n", "Intro\n\n***\n"},
		{"Intro\n\n---", "Intro\n\n---"},
		{"* a\n* **", "* a\n"},
		{"> * ***", "> "},
		{"* a\n* **b", "* a\n* **b**"},
		{"1. [***", "1. "},
		{"> a\n> ***", "> a\n"},

		// A code block ends with the list item it starts.
		{"- ```\n  x\nafter *it", "- ```\n  x\nafter *it*"},
		{"- ```\n  x\n\n  y", "- ```\n  x\n\n  y\n  ```"},

		// A paragraph goes on without the marks of its quote.
		{"> *a\nb", "> *a\nb*"},
		{"a\n> *b\nc", "a\n> *b\nc*"},

		{"> *a\n---\nb", "> *a\n---\nb"},
		{"> *a\n***\nb", "> *a\n***\nb"},
		{"*a\n---\nb", "*a\n---\nb"},
		{"*a\n===\nb", "*a\n===\nb"},
		{"- a\n    # **b\n", "- a\n    # **b**\n"},
		{"a\n    -     **b", "a\n    -     **b**"},
		{"**a | b\n--- | :\nc | d", "**a | b\n--- | :\nc | d**"},
		{"a\n2. *b\n===\n", "a\n2. *b*\n===\n"},
		{"1. a\n2. **b", "1. a\n2. **b**"},
		{"- a *b\n2. **c", "- a *b\n2. **c**"},
		{"-     a\n\n    **b", "-     a\n\n    **b**"},
		{"- > a\n\n    **b\n", "- > a\n\n    **b**\n"},
		{"> - a\n>\n>     **b\n", "> - a\n>\n>     **b**\n"},
		{"- a\n\n    b **c", "- a\n\n    b **c**"},
		{"- a\n    - b\n\n        c **d", "- a\n    - b\n\n        c **d**"},
		{"- a\n\nb\n\n    c **d", "- a\n\nb\n\n    c **d"},
		{"`a\n    ---\nb` c", "`a\n    ---\nb` c"},
		{"> *a\n===\nb", "> *a\n===\nb*"},
		{"> *a\n--", "> *a*\n"},

		// A line that may go on with the paragraph is not shown until it is
		// clear that it does.
		{"**a\n*", "**a**\n"},
		{"**a\n#", "**a**\n"},
		{"**a\n ", "**a**\n"},
		{"**a\n> ", "**a**\n"},

		// Right behind an opening marker, another does not close anything.
		{"*_*a", "*_*a*_*"},

		{"- [x", "- \u200b"},
		{"- [X", "- \u200b"},
	}
	for _, tt := range tests {
		if got := markdown.Heal(tt.in); got != tt.want {
			t.Errorf("Heal(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

// Text that is complete is finished as it is.
func TestFinishLeavesCompleteTextAlone(t *testing.T) {
	for _, in := range []string{
		"**Note:**see the docs",
		"| a | b |\n--- | ---\n| **c | d |\n| e | f |\n",
		"a | b\n:-- | --:\n**c | d\ne | f",
		"**「重要」**です。次へ",
		"a**(b)**c",
		"*~~**(see a/b v1.2**~~*, yes",
		"***",
		"- ```\n  x\nafter",
		"-\t```\n    x\n    ```\n",
		"> -\t```\n>   x\n>   ```\n",
		"> *a\nb* c",
		"> *a\n---",
		"> *a\n---\nb",
		"    # **a\n",
		"    `a\n    ---\n",
		"a\n\n    `a\n    b",
		"- a\n\n      `b\n",
		"- a\n\n>     # **b\n",
		"- a\n  1. b `c\n    ___\n",
		"- a\n  1. b `c\n    ==\n    d` e",
		"-     **a\n      ===\n  b",
		"- > *a\n> 2. b",
		"a `b\n1986. c` d",
		"- - a `b\n   ___\n",
		"`a\n    ---\nb` c",
		"`a\n    ===\nb` c",
		"> `a\n>     ---\n> b` c",
		"**a\n> ",
		"- [x",
	} {
		var r markdown.StreamRenderer
		r.Push(in)
		if got := r.Finish(); got != in {
			t.Errorf("Finish after %q = %q", in, got)
		}
	}
}

func TestStreamRendererHoldsBackTables(t *testing.T) {
	var r markdown.StreamRenderer
	for _, chunk := range []string{"Intro\n\n| a", " | b |", "\n"} {
		r.Push(chunk)
		if got := r.Render(); got != "Intro\n\n" {
			t.Errorf("table header shown before its separator: %q", got)
		}
	}
	r.Push("|---|---|\n| 1 | 2 |\n")
	if got := r.Render(); got != "Intro\n\n| a | b |\n|---|---|\n| 1 | 2 |\n" {
		t.Errorf("table not shown after its separator: %q", got)
	}
	r.Push("Partial **li")
	if got := r.Finish(); got != "Intro\n\n| a | b |\n|---|---|\n| 1 | 2 |\nPartial **li**" {
		t.Errorf("Finish = %q", got)
	}
}

// A reader of a reply that is still being written sees the beginning of what
// the whole reply shows, and no markup.
func TestRenderShowsABeginningOfTheReply(t *testing.T) {
	const reply = `# Plan for **Q3**

Costs rose *5%*, see [the report](<https://x.co/a b>) or
https://x.co/search?q=*cost&page=_next_ for ` + "`a * b`" + `, and ***all*** of ~~it~~ that.

1. **Collect** the _data_
   - from [Drive](https://x.co/go_(game))
   - from <https://x.co/_z_>
2. **Check it: ` + "`SELECT *`" + ` works**

| Name | Cost |
|------|------|
| *A*  | 5    |

> **Note:** 2 * 3 is 6
`
	whole := visible(reply)
	var r markdown.StreamRenderer
	for i, c := range reply {
		r.Push(string(c))
		// A marker or a bracket at the end may still become anything.
		shown := strings.TrimRight(visible(r.Render()), "*_~`<>[]|#-12.")
		if tag := strings.LastIndexByte(shown, '<'); tag > strings.LastIndexByte(shown, '>') {
			shown = shown[:tag]
		}
		if !strings.HasPrefix(whole, shown) {
			t.Fatalf("after %q the reader sees %q", reply[:i+1], shown)
		}
	}
	if got := r.Finish(); got != reply {
		t.Errorf("Finish = %q, want the reply unchanged", got)
	}
}

// visible returns the characters that a reader of src sees.
func visible(src string) string {
	text := markdown.FromMarkdownToPlainText(src)
	return strings.Join(strings.Fields(strings.ReplaceAll(text, "\u200b", "")), "")
}

func TestTableKeepsExcessCells(t *testing.T) {
	tree := markdown.Parse("before\n| a |\n|---|\n| 1 | *2* | 3\n| 4 |")
	if got, want := markdown.PlainText(tree), "before\n\na\n1\t2\t3\n4"; got != want {
		t.Errorf("PlainText = %q, want %q", got, want)
	}
}

func TestStrikethroughRunsCloseRunsOfTheirLength(t *testing.T) {
	tests := []struct {
		in   string
		want markdown.Node
	}{
		{"~a~", markdown.P(markdown.S(markdown.T("a")))},
		{"~~a~~", markdown.P(markdown.S(markdown.T("a")))},
		{"~~rate ~5 per day~~", markdown.P(markdown.S(markdown.T("rate ~5 per day")))},
		{`~~y\~~~`, markdown.P(markdown.S(markdown.T("y~")))},
		{"~~a~ b", markdown.P(markdown.T("~~a~ b"))},
	}
	for _, tt := range tests {
		got, _ := json.Marshal(markdown.Parse(tt.in))
		want, _ := json.Marshal(markdown.Doc(tt.want))
		if string(got) != string(want) {
			t.Errorf("Parse(%q) = %s, want %s", tt.in, got, want)
		}
	}
}

func TestPlainTextWithLinks(t *testing.T) {
	tests := []struct{ in, want string }{
		{"See [the docs](https://x.dev/guide).", "See the docs (https://x.dev/guide)."},
		{"Visit https://x.dev today", "Visit https://x.dev today"},
		{"Visit www.x.dev today", "Visit www.x.dev today"},
		{"Mail a@x.dev", "Mail a@x.dev"},
		{"![A chart](https://x.dev/c.png)", "A chart (https://x.dev/c.png)"},
		{"[](https://x.dev)", "https://x.dev"},
		{"[Top](#top) and [rel](/docs) and [img](data:image/png;base64,AA)", "Top and rel and img"},
		{"[Write](mailto:a@x.dev) or [**call**](tel:+1555)", "Write (mailto:a@x.dev) or call (tel:+1555)"},
		{"[ref][r]\n\n[r]: https://x.dev/ref", "ref (https://x.dev/ref)"},
	}
	for _, tt := range tests {
		if got := markdown.PlainTextWithLinks(markdown.Parse(tt.in)); got != tt.want {
			t.Errorf("PlainTextWithLinks(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
	if got := markdown.PlainText(markdown.Parse("See [the docs](https://x.dev).")); got != "See the docs." {
		t.Errorf("PlainText = %q", got)
	}
}

func TestRenderListIndentsByCharacters(t *testing.T) {
	root := markdown.Parse("- one\n  two\n  - nested")
	convert := func(n markdown.Node) string {
		return markdown.RenderChildren(n, markdown.Value)
	}
	got := markdown.RenderList(root.Children[0].(*markdown.List), convert, markdown.ListStyle{Bullet: "•", IndentContinuation: true})
	if want := "• one\n  two\n  • nested"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

// A text such as "2026." is a list to Markdown, and would show as nothing.
func TestRenderListKeepsEmptyItems(t *testing.T) {
	for in, want := range map[string]string{
		"2026.":          "2026.",
		"1. a\n2.\n3. b": "1. a\n2.\n3. b",
		"- a\n-\n  - \n": "• a\n• •",
	} {
		root := markdown.Parse(in)
		if got := markdown.RenderList(root.Children[0].(*markdown.List), markdown.PlainText, markdown.ListStyle{Bullet: "•"}); got != want {
			t.Errorf("RenderList(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestRenderListKeepsTaskStates(t *testing.T) {
	root := markdown.Parse("- [x] done\n  - [ ] nested\n- plain")
	convert := func(n markdown.Node) string { return markdown.RenderChildren(n, markdown.Value) }
	got := markdown.RenderList(root.Children[0].(*markdown.List), convert, markdown.ListStyle{Bullet: "•"})
	if want := "• [x] done\n  • [ ] nested\n• plain"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	// A code block starts on a line of its own.
	item := &markdown.ListItem{Checked: new(true)}
	item.Children = []markdown.Node{markdown.CodeBlock("x", "sh")}
	got = markdown.RenderList(&markdown.List{Container: markdown.Container{Children: []markdown.Node{item}}},
		func(n markdown.Node) string { return "```\n" + markdown.Value(n) + "\n```" }, markdown.ListStyle{IndentContinuation: true})
	if want := "- [x]\n\n  ```\n  x\n  ```"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

// A footnote's lines are not definitions, but those before it are.
func TestDefinitionsBeforeFootnote(t *testing.T) {
	tests := []struct{ in, want string }{
		{"[a][b]\n\n[b]: /c\n[^1]: note", "[a](/c)\n\n[^1]: note\n"},
		{"[a][b]\n\n[b]: /c\ntext\n[^1]: note", "[a](/c)\n\ntext\n[^1]: note\n"},
		{"[^1]: note\n[b]: /c", "[^1]: note\n\\[b\\]: /c\n"},
	}
	for _, tt := range tests {
		if got := markdown.String(markdown.Parse(tt.in)); got != tt.want {
			t.Errorf("Parse(%q).String() = %q, want %q", tt.in, got, tt.want)
		}
	}
}
