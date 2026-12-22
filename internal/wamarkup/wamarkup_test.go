package wamarkup

import (
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/autonomousminds/chat-go/internal/utf16"
	"github.com/autonomousminds/chat-go/markdown"
)

func TestRenderKeepsLiteralTextAndFormatting(t *testing.T) {
	tests := []struct{ in, want string }{
		{"(~80 % easy)", "(~80 % easy)"},
		{"~45 min, Pace ~6:29/km", "~45 min, Pace ~6:29/km"},
		{`C:\Users\Luis and foo_bar`, `C:\Users\Luis and foo_bar`},
		{`A backslash before a tilde: \\\~80`, `A backslash before a tilde: \~80`},
		{`Literal \*\*stars\*\*`, `Literal \*\*stars\*\*`},
		{`\_init\_ and \~gone\~`, `\_init\_ and \~gone\~`},
		{"foo_bar_baz", "foo_bar_baz"},
		{`a \* b and c \~ d`, "a * b and c ~ d"},
		{"*un*believable", "unbelievable"},
		{"**Umsatz**steigerung und **合計**は5", "Umsatzsteigerung und 合計は5"},
		{"**a**_b_, 1**b**2", "*a*_b_, 1b2"},
		{"**a**.", "*a*."},
		{"**a**`b` [c](https://x.dev)**d**", "*a*`b` c (https://x.dev)*d*"},
		{"**two\nlines** and ~~a _b  \nc_ d~~", "*two*\n*lines* and ~a _b_~\n~_c_ d~"},
		{"a\n```go\nx := 1\n```", "a\n\n```\nx := 1\n```"},
		{"- a\n  ```sql\n  select 1\n  ```", "- a\n  ```\n  select 1\n  ```"},
		{"line one  \nline two", "line one\nline two"},
		{`\> not a quote`, `\> not a quote`},
		{`1\. not a list`, `1\. not a list`},
		{`\- not a bullet`, `\- not a bullet`},
		{`\* not a bullet`, `\* not a bullet`},
		{"soft break\n\\> not a quote", "soft break\n\\> not a quote"},
		{"`~80 **literal** ~~literal~~`", "`~80 **literal** ~~literal~~`"},
		{"```\n~80 **literal** ~~literal~~ C:\\Users\\Luis\n```", "```\n~80 **literal** ~~literal~~ C:\\Users\\Luis\n```"},
		{"- **Monday** — Rest\n- _Tuesday_ — ~~Tempo~~", "- *Monday* — Rest\n- _Tuesday_ — ~Tempo~"},
		{"**bold _italic_ ~~strike~~**", "*bold _italic_ ~strike~*"},
		{"_use snake_case here_", "_use snake_case here_"},
		{"**2 * 3 = 6**", "*2 * 3 = 6*"},
		{"~~rate ~5 per day~~", "~rate ~5 per day~"},
		{"_a_b_c_", "_a_b_c_"},
		{`**\*b**`, `*\*b*`},
		{`_\_x_`, `_\_x_`},
		{`~~y\~~~`, `~y\~~`},
		{`**see \_this\_ too**`, `*see \_this\_ too*`},
		{"# Main heading", "*Main heading*"},
		{"## **Choose React if:**", "*Choose React if:*"},
		{"# The Honest Answer: **It Depends!** 🤷‍♂️", "*The Honest Answer: It Depends! 🤷‍♂️*"},
		{"See [the **docs**](https://x.dev/a_b_c).", "See the *docs* (https://x.dev/a_b_c)."},
		{"https://x.dev/a_b_ and [x](#top)", "https://x.dev/a_b_ and x"},
		{"![Chart](https://x.dev/c.png)", "Chart (https://x.dev/c.png)"},
		{"above\n\n---\n\nbelow", "above\n\n━━━\n\nbelow"},
	}
	for _, tt := range tests {
		if got := Render(markdown.Parse(tt.in)); got != tt.want {
			t.Errorf("Render(%q)\n got: %q\nwant: %q", tt.in, got, tt.want)
		}
	}
}

func TestRenderMakesNoMarkersThatShow(t *testing.T) {
	for in, want := range map[string]string{
		"# ":                                  "",
		"# \n\ntext":                          "text",
		"# *a **b***":                         "*_a b_*",
		"**a _b **c** d_ e**":                 "*a _b c d_ e*",
		"\\_a\\_ {{emoji:thumbs_up}} \\_b\\_": "\\_a\\_ {{emoji:thumbs_up}} \\_b\\_",
	} {
		if got := Render(markdown.Parse(in)); got != want {
			t.Errorf("Render(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestRenderEscapesMarkersThatWouldPairWithFormatting(t *testing.T) {
	for in, want := range map[string]string{
		"*Prices exclude VAT. **Contact us** for more.": `\*Prices exclude VAT. *Contact us* for more.`,
		"_id is a *required* field":                     `\_id is a _required_ field`,
		"~5 min, ~~10 min~~":                            `\~5 min, ~10 min~`,
		"**Total** 5* and *more*":                       "*Total* 5* and _more_",
		"2 * **3**":                                     "2 * *3*",
		"**from ~$50** ~~$80~~":                         `*from \~$50* ~$80~`,
		"[*a](https://x.dev) **b**":                     `\*a (https://x.dev) *b*`,
		"# 4* Hotel":                                    `*4\* Hotel*`,
		`**4\* Hotel** and more`:                        `*4\* Hotel* and more`,
		"~~[5~ deal](https://x.dev) now~~":              `~5\~ deal (https://x.dev) now~`,
		"# `5*` https://x.dev/a_b_ 2*3 5 * 3":           "*`5*` https://x.dev/a_b_ 2*3 5 * 3*",
	} {
		if got := Render(markdown.Parse(in)); got != want {
			t.Errorf("Render(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestRenderKeepsAFenceInsideACodeBlock(t *testing.T) {
	for n := 3; n <= 9; n++ {
		inner := strings.Repeat("`", n)
		got := Render(markdown.Doc(markdown.CodeBlock(inner+"go\nx := 1\n"+inner, "md")))
		if fences := strings.Count(got, "```"); fences != 2 || strings.ReplaceAll(got, "\u200b", "") != "```\n"+inner+"go\nx := 1\n"+inner+"\n```" {
			t.Errorf("Render = %q, with %d fences, want 2", got, fences)
		}
	}
}

func TestRenderWritesCodeWithBackticksAsText(t *testing.T) {
	in, want := "Use `` ``` `` to open, `` ``` `` to close, ``a`b`` or `c`", "Use \\`\\`\\` to open, \\`\\`\\` to close, a\\`b or `c`"
	if got := Render(markdown.Parse(in)); got != want {
		t.Errorf("Render(%q) = %q, want %q", in, got, want)
	}
}

func TestRenderKeepsALiteralBacktickApartFromCode(t *testing.T) {
	for in, want := range map[string]string{
		"```a``b`c``` or `d`":                        "a\\`\\`b\\`c or `d`",
		"the \\` key, `x`":                           "the \\` key, `x`",
		"Get-ChildItem \\`\n  -Force\nor `Get-Help`": "Get-ChildItem `\n-Force\nor `Get-Help`",
		"the \\` key, **x**":                         "the ` key, *x*",
	} {
		got := Render(markdown.Parse(in))
		if got != want {
			t.Errorf("Render(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestRenderTablesBecomeCodeBlocks(t *testing.T) {
	got := Render(markdown.Parse("| A | B |\n| --- | --- |\n| 1 | 2 |"))
	if !strings.HasPrefix(got, "```\n") || strings.Contains(got, "| --- |") {
		t.Errorf("table rendered as %q", got)
	}
}

func TestRenderDeepNestingIsLinear(t *testing.T) {
	const depth = 23
	md := "end"
	for i := range depth {
		m := "**"
		if i%2 == 1 {
			m = "~~"
		}
		md = "text " + m + md + " end" + m
	}
	// Bold in bold, and strikethrough in strikethrough, change nothing.
	want := "text *text ~" + strings.Repeat("text ", depth-2) + "end" + strings.Repeat(" end", depth-1) + "~ end*"
	if got := Render(markdown.Parse(md)); got != want {
		t.Errorf("got %q\nwant %q", got, want)
	}
}

func TestRenderAIResponse(t *testing.T) {
	in := strings.Join([]string{
		"# The Answer: **It Depends!**",
		"",
		"There's no universal *better* choice.",
		"",
		"## **Choose React if:**",
		"- Building **large-scale** apps",
		"- Need the biggest *ecosystem*",
		"- **Examples:** Facebook, Netflix",
		"",
		"## **Choose Vue if:**",
		"- Want *faster* learning curve",
		"- Prefer ~~complex~~ cleaner templates",
		"",
		"---",
		"",
		"## Real Talk:",
		"**All three are excellent.** Learn *React* first!",
	}, "\n")
	want := `*The Answer: It Depends!*

There's no universal _better_ choice.

*Choose React if:*

- Building *large-scale* apps
- Need the biggest _ecosystem_
- *Examples:* Facebook, Netflix

*Choose Vue if:*

- Want _faster_ learning curve
- Prefer ~complex~ cleaner templates

━━━

*Real Talk:*

*All three are excellent.* Learn _React_ first!`
	if got := Render(markdown.Parse(in)); got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
}

func TestPlainText(t *testing.T) {
	tests := []struct{ in, want string }{
		{"*bold* _soft_ ~gone~ *_both_*", "bold soft gone both"},
		{"2*3*4, 5 * 3 * 2, my_file_name, **x**", "2*3*4, 5 * 3 * 2, my_file_name, **x**"},
		{"1. one\n2. two\n# three\n---", "1. one\n2. two\n# three\n---"},
		{"[a](https://x.dev/a_b_c) &amp;", "[a](https://x.dev/a_b_c) &amp;"},
		{"run `*go* test` now", "run *go* test now"},
		{"*Use `*` here*", "Use * here"},
		{"_see_ https://x.dev/_archive_/a, *https://x.dev/~me~/b*", "see https://x.dev/_archive_/a, https://x.dev/~me~/b"},
		{"```*a* `b```` ok", "*a* `b` ok"},
		{"*a* ``` *b*", "a ``` b"},
		{"*Hello*_world_, _a_*b* ~c~`d`", "Helloworld, ab cd"},
	}
	for _, tt := range tests {
		if got := PlainText(tt.in); got != tt.want {
			t.Errorf("PlainText(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestLiteral(t *testing.T) {
	tests := []struct{ in, want string }{
		{"# Order *42*\n---\n```\n    return 2 * 3\n```\ndone", "# Order 42\n---\n\n    return 2 * 3\n\ndone"},
		{"1. next ``` open", "1. next ``` open"},
		{"Use --mode=```fast```.", "Use --mode=fast."},
	}
	for _, tt := range tests {
		md := Literal(tt.in)
		if got := markdown.FromMarkdownToPlainText(md); got != tt.want {
			t.Errorf("Literal(%q) = %q, which reads %q, want %q", tt.in, md, got, tt.want)
		}
	}
	if got := Literal("a", "b"); got != "a\n\nb" {
		t.Errorf("two texts = %q", got)
	}
}

func TestLiteralEnd(t *testing.T) {
	for _, tt := range []struct {
		in   string
		want int
	}{
		{"{{emoji:wave}}", 14}, {"{{EMOJI:wave}} hi", 14}, {"{{emoji:two words}}", 0}, {"{{emoji:open", 0},
		{"https://a.example/_b_/c d", 23}, {"word", 0},
	} {
		if got := literalEnd(tt.in, 0); got != tt.want {
			t.Errorf("literalEnd(%q) = %d, want %d", tt.in, got, tt.want)
		}
		if got := literalEnd("*"+tt.in, 1); got != tt.want+1 {
			t.Errorf("literalEnd(%q, 1) = %d, want %d", "*"+tt.in, got, tt.want+1)
		}
	}
}

func TestEscape(t *testing.T) {
	tests := []struct{ in, want string }{
		{"snake_case 5 * 3 * 2", "snake_case 5 * 3 * 2"},
		{"*bold*", `\*bold\*`},
		{"https://x.dev/_archive_/a", "https://x.dev/_archive_/a"},
		{"_soft_ https://x.dev/_archive_/a", `\_soft\_ https://x.dev/_archive_/a`},
		{"_https://x.dev/a_b_", `\_https://x.dev/a_b\_`},
	}
	for _, tt := range tests {
		if got := Escape(tt.in, "\n", "\n"); got != tt.want {
			t.Errorf("Escape(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestSplitKeepsCodeBlocks(t *testing.T) {
	tests := []struct {
		name, in string
		limit    int
		want     []string
	}{
		{"fits", "```\na\n```", 9, []string{"```\na\n```"}},
		{"no code", "aaaa bbbb", 5, []string{"aaaa", "bbbb"}},
		{"cut in a block", "```\n| 1 |\n| 2 |\n| 3 |\n```\nend", 24, []string{"```\n| 1 |\n| 2 |\n```", "```\n| 3 |\n```\nend"}},
		{"cut before the end of a block", "```\n123456789012\n```\nend", 23, []string{"```\n123456789012\n```", "end"}},
		{"cut after the start of a block", "some text here\n```\n1234567890\n```", 26, []string{"some text here", "```\n1234567890\n```"}},
		{"cut after the start of an indented block", "- some text here\n  ```\n  1234567890\n  ```", 28, []string{"- some text here", "  ```\n  1234567890\n```"}},
		{"cut before the end of an indented block", "  ```\n  12345678901\n  ```\nend", 27, []string{"  ```\n  12345678901\n```", "end"}},
		{"a fence that is never closed", "type ``` to start, then some more text", 24, []string{"type ``` to", "start, then some", "more text"}},
	}
	for _, tt := range tests {
		if got := Split(tt.in, tt.limit); !slices.Equal(got, tt.want) {
			t.Errorf("%s: %q, want %q", tt.name, got, tt.want)
		}
	}
}

func TestParse(t *testing.T) {
	tests := []struct{ in, want string }{
		{"Hello world", "Hello world\n"},
		{"*bold*", "**bold**\n"},
		{"_italic_", "*italic*\n"},
		{"~strike~", "~~strike~~\n"},
		{"*not\nbold*", "*not\nbold*\n"},
		{"```const x = 1;\nreturn x;```", "```\nconst x = 1;\nreturn x;\n```\n"},
		{"```*a* ~b~```", "```\n*a* ~b~\n```\n"},
		{"use ``` alone", "use \\`\\`\\` alone\n"},
		{"2*3*4 and 1~2~3", "2\\*3\\*4 and 1\\~2\\~3\n"},
		{"*Use `*` here*", "**Use `*` here**\n"},
		{"https://x.dev/_archive_/a", "<https://x.dev/_archive_/a>\n"},
		{"*2*3*", "**2\\*3**\n"},
		{"5 * 3 * 2", "5 \\* 3 \\* 2\n"},
		{"`*a* 2*3`", "`*a* 2*3`\n"},
		{"**bold**", "**bold**\n"},
		{"- one\n- two", "* one\n* two\n"},
	}
	for _, tt := range tests {
		if got := markdown.String(Parse(tt.in)); got != tt.want {
			t.Errorf("Parse(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestParseKeepsWhatWhatsAppShowsAsItIs(t *testing.T) {
	for in, want := range map[string]string{
		"Order 5\n---\nnext":         "Order 5\n---\nnext",
		"# 5 pizzas":                 "# 5 pizzas",
		`\\srv\_new_\x`:              `\\srv\new\x`,
		"`C:\\_a_` in C:\\Users\\":   `C:\_a_ in C:\Users\`,
		"*a*\\":                      `a\`,
		"see\n\n    C:\\.cache\\":    "see\n\nC:\\.cache\\",
		"see\n    C:\\.cache":        "see\nC:\\.cache",
		"> ```\n> C:\\.cache\n> ```": `C:\.cache`,
		"- a\n\n    C:\\.cache":      "a\nC:\\.cache",
		"- a\n\nb\n\n    C:\\.cache": "a\n\nb\n\nC:\\.cache",
		"`config`    C:\\.cache":     `config    C:\.cache`,
		"> Use ``` to start.\n\nOpen C:\\.cache.\n\n> Use ``` to end.": "Use ``` to start.\n\nOpen C:\\.cache.\n\nUse ``` to end.",
		"    `a` C:\\.b":            "`a` C:\\.b",
		"~~~ party\nsee you":        "~~~ party\nsee you",
		"> ```\n> ~~~ party\n> ```": "~~~ party",
		"\n\n    ~~~ x\n":           "~~~ x",
		"~~~ party\nsee ⁓":          "~~~ party\nsee ⁓",
		"~~~~draft~":                "~~~~draft~",
		"~~~a~~~ *b* ~c~":           "~~~a~~~ b c",
		"- a\n  ~~~~":               "a\n~~~~",
		"- a\n\n      C:\\.b":       "a\nC:\\.b",
		`https://x.dev/a\_b \*c\*`:  `https://x.dev/a\_b \c\`,
	} {
		if got := markdown.PlainText(Parse(in)); got != want {
			t.Errorf("Parse(%q) reads %q, want %q", in, got, want)
		}
	}
}

func TestParseLinksAnAddressWithoutTheTildesAfterIt(t *testing.T) {
	root := Parse("See https://x.dev/help.~~~")
	links := 0
	for n := range markdown.All(root) {
		if link, ok := n.(*markdown.Link); ok {
			links++
			if link.URL != "https://x.dev/help" {
				t.Errorf("link to %q", link.URL)
			}
		}
	}
	if got, want := markdown.PlainText(root), "See https://x.dev/help.~~~"; got != want || links != 1 {
		t.Errorf("reads %q with %d links, want %q with 1", got, links, want)
	}
}

func TestToMarkdownKeepsALineOfTildes(t *testing.T) {
	for _, in := range []string{"~~~ party\nsee you", "~~~~draft~"} {
		if got := markdown.FromMarkdownToPlainText(ToMarkdown(in)); got != in {
			t.Errorf("ToMarkdown(%q) reads %q", in, got)
		}
	}
}

func TestParseKeepsLongTextPlain(t *testing.T) {
	long := strings.Repeat("_a", maxParseLength)
	root := Parse(long)
	if got := markdown.PlainText(root); got != long {
		t.Errorf("long text was changed")
	}
}

func FuzzSplit(f *testing.F) {
	f.Add("intro\n```\none two\n\n  three\n```\nend ```x``` y", 20)
	f.Fuzz(func(t *testing.T, text string, limit int) {
		if limit < 16 || limit > 1<<12 || !utf8.ValidString(text) {
			t.Skip()
		}
		var got strings.Builder
		for _, piece := range Split(text, limit) {
			if n := utf16.Len(piece); n > limit {
				t.Fatalf("piece %q is over %d", piece, limit)
			}
			got.WriteString(piece)
		}
		// Only white space and whole fences may come and go.
		squash := func(s string) string {
			return strings.Join(strings.Fields(strings.ReplaceAll(s, "`", "")), "")
		}
		if squash(got.String()) != squash(text) {
			t.Fatalf("pieces hold %q, want %q", got.String(), text)
		}
	})
}
