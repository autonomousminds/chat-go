package telegram

import (
	"fmt"
	"math/rand/v2"
	"regexp"
	"strings"
	"testing"

	"github.com/autonomousminds/chat-go/internal/utf16"
	"github.com/autonomousminds/chat-go/markdown"
)

func TestEscapeMarkdownV2(t *testing.T) {
	for _, c := range `_*[]()~` + "`" + `>#+-=|{}.!\` {
		if got, want := EscapeMarkdownV2(string(c)), `\`+string(c); got != want {
			t.Errorf("EscapeMarkdownV2(%q) = %q, want %q", c, got, want)
		}
	}
	tests := map[string]string{
		"hello world 123":   "hello world 123",
		"héllo 世界 👋":        "héllo 世界 👋",
		"a.b-c!":            `a\.b\-c\!`,
		"":                  "",
		"price: $5 (today)": `price: $5 \(today\)`,
	}
	for in, want := range tests {
		if got := EscapeMarkdownV2(in); got != want {
			t.Errorf("EscapeMarkdownV2(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestRenderMarkdown(t *testing.T) {
	tests := []struct{ in, want string }{
		{"Hello world", "Hello world"},
		{"**bold text**", "*bold text*"},
		{"*italic text*", "_italic text_"},
		{"~~strikethrough~~", "~strikethrough~"},
		{"**Note: important!**", `*Note: important\!*`},
		{"*price: $50.*", `_price: $50\._`},
		{"Use `foo.bar!` here", "Use `foo.bar!` here"},
		{"```js\nconst a = `x`;\n```", "```js\nconst a = \\`x\\`;\n```"},
		{"```\na\\b\n```", "```\na\\\\b\n```"},
		{"[link](https://example.com)", "[link](https://example.com)"},
		{"[a.b](https://e.co/x_(y)\\z)", `[a\.b](https://e.co/x_(y\)\\z)`},
		{"# Title", "*Title*"},
		{"###### Title", "*Title*"},
		{"- one\n- two", `\- one` + "\n" + `\- two`},
		{"1. first\n2. second", `1\. first` + "\n" + `2\. second`},
		{"3. third\n4. fourth", `3\. third` + "\n" + `4\. fourth`},
		{"> quoted text", ">quoted text"},
		{"---", "———"},
		{"- **important** one\n- plain two", `\- *important* one` + "\n" + `\- plain two`},
		{"", ""},
		{"   ", ""},
		{"Hello\n\n", "Hello"},
		{"before https://example.com/a`b after", "before [https://example\\.com/a\\`b](https://example.com/a`b) after"},
	}
	for _, tt := range tests {
		if got := RenderMarkdown(markdown.Parse(tt.in)); got != tt.want {
			t.Errorf("RenderMarkdown(%q)\n got %q\nwant %q", tt.in, got, tt.want)
		}
	}
}

func TestRenderMarkdownTableIsCode(t *testing.T) {
	got := RenderMarkdown(markdown.Parse("| Name | Age |\n|------|-----|\n| Alice | 30 |"))
	if !strings.HasPrefix(got, "```\n") || !strings.HasSuffix(got, "\n```") {
		t.Errorf("table is not a code block: %q", got)
	}
	if !strings.Contains(got, "Name") || !strings.Contains(got, "Alice") || strings.Contains(got, "| Name |") {
		t.Errorf("table rendered as %q", got)
	}
}

func TestRenderMarkdownDropsHTML(t *testing.T) {
	if got := RenderMarkdown(markdown.Parse("<b>hi</b>")); strings.Contains(got, "<b>") {
		t.Errorf("HTML kept: %q", got)
	}
}

func TestApplyEntities(t *testing.T) {
	tests := []struct {
		text     string
		entities []MessageEntity
		want     string
	}{
		{"hello world", nil, "hello world"},
		{"hello world", []MessageEntity{{Type: "bold", Offset: 6, Length: 5}}, "hello **world**"},
		{"see docs", []MessageEntity{{Type: "text_link", Offset: 4, Length: 4, URL: "https://d.io"}}, "see [docs](https://d.io)"},
		{"run ls now", []MessageEntity{{Type: "code", Offset: 4, Length: 2}}, "run `ls` now"},
		// Offsets count UTF-16 code units: the emoji is two.
		{"👋 hi there", []MessageEntity{{Type: "italic", Offset: 3, Length: 2}}, "👋 *hi* there"},
		{"ab", []MessageEntity{{Type: "strikethrough", Offset: 0, Length: 2}}, "~~ab~~"},
		// White space at the edges of an entity goes outside its markup.
		{"hello big world", []MessageEntity{{Type: "bold", Offset: 5, Length: 5}}, "hello **big** world"},
		{"a  b", []MessageEntity{{Type: "italic", Offset: 1, Length: 2}}, "a  b"},
		// Code that holds backticks needs a longer fence.
		{"run a`b", []MessageEntity{{Type: "code", Offset: 4, Length: 3}}, "run ``a`b``"},
		{"`", []MessageEntity{{Type: "code", Offset: 0, Length: 1}}, "`` ` ``"},
		{"```\nx\n```", []MessageEntity{{Type: "pre", Offset: 0, Length: 9}}, "````\n```\nx\n```\n````"},
		{"a", []MessageEntity{{Type: "text_link", Offset: 0, Length: 1, URL: "https://d.io/x)y"}}, `[a](https://d.io/x\)y)`},
		{"a", []MessageEntity{{Type: "text_link", Offset: 0, Length: 1, URL: "https://d.io/x)(y"}}, `[a](https://d.io/x\)\(y)`},
		{"a", []MessageEntity{{Type: "text_link", Offset: 0, Length: 1, URL: `https://d.io/x\_y`}}, "[a](https://d.io/x%5C_y)"},
		// Entities nest: the outer one still covers all of its text.
		{"hello big world", []MessageEntity{{Type: "bold", Offset: 0, Length: 15}, {Type: "italic", Offset: 6, Length: 3}}, "**hello *big* world**"},
		{"a b c d", []MessageEntity{{Type: "italic", Offset: 0, Length: 5}, {Type: "bold", Offset: 2, Length: 1}, {Type: "code", Offset: 6, Length: 1}}, "*a **b** c* `d`"},
		{"x [y]", []MessageEntity{{Type: "text_link", Offset: 0, Length: 5, URL: "https://d.io"}, {Type: "bold", Offset: 2, Length: 3}}, `[x **\[y\]**](https://d.io)`},
		// A code block's fences get lines of their own.
		{"code what does this do?", []MessageEntity{{Type: "pre", Offset: 0, Length: 4}}, "```\ncode\n```\n what does this do?"},
		{"see: a\n\nb end", []MessageEntity{{Type: "code", Offset: 5, Length: 4}}, "see: \n```\na\n\nb\n```\n end"},
		// Emphasis and links are marked line by line.
		{"a\n\n- b", []MessageEntity{{Type: "bold", Offset: 0, Length: 6}}, "**a**\n\n**- b**"},
		{"a\nb", []MessageEntity{{Type: "text_link", Offset: 0, Length: 3, URL: "https://d.io"}}, "[a](https://d.io)\n[b](https://d.io)"},
		// Punctuation between a word and the marks would hide them.
		{"Note:text", []MessageEntity{{Type: "bold", Offset: 0, Length: 5}}, "**Note**:text"},
		{"注意：请", []MessageEntity{{Type: "bold", Offset: 0, Length: 3}}, "**注意**：请"},
		{"a(b)c", []MessageEntity{{Type: "bold", Offset: 1, Length: 3}}, "a(**b**)c"},
		{"Note: text", []MessageEntity{{Type: "bold", Offset: 0, Length: 5}}, "**Note:** text"},
		{"go!here", []MessageEntity{{Type: "text_link", Offset: 3, Length: 4, URL: "https://d.io"}}, `go\![here](https://d.io)`},
		// So would other markup: a link goes outside, other emphasis is dropped.
		{"看文档吧", []MessageEntity{{Type: "text_link", Offset: 1, Length: 2, URL: "https://d.io"}, {Type: "bold", Offset: 1, Length: 2}}, "看[**文档**](https://d.io)吧"},
		{"abc", []MessageEntity{{Type: "strikethrough", Offset: 1, Length: 1}, {Type: "bold", Offset: 1, Length: 1}}, "a~~b~~c"},
	}
	for _, tt := range tests {
		if got := ApplyEntities(tt.text, tt.entities); got != tt.want {
			t.Errorf("ApplyEntities(%q, %v) = %q, want %q", tt.text, tt.entities, got, tt.want)
		}
	}
}

func TestLongLinkOverManyLinesKeepsTheFormatting(t *testing.T) {
	text := "bold\n" + strings.Repeat("a\n", 100) + "[b](https://other.io)"
	md := ApplyEntities(text, []MessageEntity{
		{Type: "bold", Offset: 0, Length: 4},
		{Type: "text_link", Offset: 5, Length: 221, URL: "https://d.io/" + strings.Repeat("x", 500)},
	})
	if len(md) > 3000 || !strings.HasPrefix(md, "**bold**\n[a](https://d.io/xxx") {
		t.Errorf("%d bytes: %.60q", len(md), md)
	}
	if got := markdown.PlainText(markdown.Parse(md)); got != text {
		t.Errorf("reads %q", got)
	}
}

// TestEntitiesReadBackAsTheText formats random stretches of random text and
// reads the result as Markdown, which must show the text and nothing else.
func TestEntitiesReadBackAsTheText(t *testing.T) {
	fragments := []string{"word", "a", "请", "：", ".", ":", "(", ")", "!", "\"", " ", "  ", "\n", "\n\n", "😀", "é"}
	kinds := []string{"bold", "italic", "strikethrough", "text_link", "code", "pre"}
	indents := regexp.MustCompile(` {4,}`)
	words := func(s string) string { return strings.Join(strings.Fields(s), "") }
	r := rand.New(rand.NewPCG(3, 4))
	for range 50000 {
		text := ""
		for range 1 + r.IntN(10) {
			text += fragments[r.IntN(len(fragments))]
		}
		text = indents.ReplaceAllString(text, " ") // Markdown reads that indent as code
		var entities []MessageEntity
		from, to := 0, utf16.Len(text) // entities nest inside this range
		for i, k := range r.Perm(4)[:1+r.IntN(3)] {
			from += r.IntN(to - from + 1)
			to = from + r.IntN(to-from+1)
			kind := kinds[k]
			if i == 0 && r.IntN(3) == 0 {
				kind = kinds[4+r.IntN(2)]
			}
			entities = append(entities, MessageEntity{Type: kind, Offset: from, Length: to - from, URL: "https://d.io"})
			if kind == "code" || kind == "pre" {
				break // which nests with nothing
			}
		}
		md := ApplyEntities(text, entities)
		if got := markdown.PlainText(markdown.Parse(md)); words(got) != words(text) {
			t.Fatalf("%q with %v became %q, which reads %q", text, entities, md, got)
		}
	}
}

func TestTruncate(t *testing.T) {
	a := strings.Repeat("a", 80)
	tests := []struct {
		name  string
		in    string
		limit int
		mode  parseMode
		want  string
	}{
		{"under the limit", "hello", 100, modePlain, "hello"},
		{"unpaired markers that fit", "Hello *world* _italic and bold *bold*", 4096, modeMarkdownV2, "Hello *world* _italic and bold *bold*"},
		{"plain", strings.Repeat("a", 200), 100, modePlain, strings.Repeat("a", 97) + "..."},
		{"plain, inside a URL", a + " https://example.com/" + strings.Repeat("x", 100), 100, modePlain, a + "..."},
		{"markdown", strings.Repeat("a", 200), 100, modeMarkdownV2, strings.Repeat("a", 94) + `\.\.\.`},
		{"plain is not trimmed", "Hello *world* _unclosed", 4096, modePlain, "Hello *world* _unclosed"},
		{"inside a link URL", a + "[link](https://example.com/" + strings.Repeat("x", 100) + ")", 100, modeMarkdownV2, a + `\.\.\.`},
		{"inside bold", a + "*" + strings.Repeat("b", 100), 100, modeMarkdownV2, a + `\.\.\.`},
		{"inside underline", "__b__ rest " + strings.Repeat("z", 100), 9, modeMarkdownV2, `\.\.\.`},
		{"after underline", "__b__ rest " + strings.Repeat("z", 100), 11, modeMarkdownV2, `__b__\.\.\.`},
	}
	for _, tt := range tests {
		if got := truncate(tt.in, tt.limit, tt.mode); got != tt.want {
			t.Errorf("%s: got %q, want %q", tt.name, got, tt.want)
		}
	}
}

func TestTruncateNeverLeavesAnOrphanBackslash(t *testing.T) {
	for _, in := range []string{
		strings.Repeat("a", 90) + `\` + strings.Repeat("b", 50),
		EscapeMarkdownV2(strings.Repeat(".", 200)),
	} {
		got := truncate(in, 100, modeMarkdownV2)
		if len(got) > 100 || !strings.HasSuffix(got, `\.\.\.`) {
			t.Errorf("truncate(%q) = %q", in, got)
		}
		if endsWithOrphanBackslash(strings.TrimSuffix(got, `\.\.\.`)) {
			t.Errorf("orphan backslash in %q", got)
		}
	}
}

func TestTruncateKeepsALinkWithUnderscores(t *testing.T) {
	rendered := RenderMarkdown(markdown.Parse("body text\n\n[Read more](https://example.com/page?first_param=a&second_param=b&third_param=c)"))
	got := truncate(rendered+" "+strings.Repeat("z", 100), len(rendered)+6, modeMarkdownV2)
	if want := rendered + `\.\.\.`; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestTruncateRetreatsBeforeAPartialLink(t *testing.T) {
	prefix := "before "
	link := "[x\\]](https://example.com/a\\)`b\\\\)"
	in := prefix + link + " after " + strings.Repeat("z", 100)
	for cut := len(prefix); cut <= len(prefix)+len(link)+1; cut++ {
		want := in[:cut]
		if cut < len(prefix)+len(link) {
			want = prefix
		}
		got := truncate(in, cut+6, modeMarkdownV2)
		if got != want+`\.\.\.` {
			t.Errorf("cut at %d: got %q, want %q", cut, got, want+`\.\.\.`)
		}
	}
}

func TestTruncateRetreatsBeforeCode(t *testing.T) {
	prefix := "[x](https://example.com/a`b) "
	for _, code := range []string{"`code`", "```js\ncode\n```"} {
		in := prefix + code + " " + strings.Repeat("z", 100)
		for cut := 1; cut < len(code); cut++ {
			if got := truncate(in, len(prefix)+cut+6, modeMarkdownV2); got != prefix+`\.\.\.` {
				t.Errorf("%q cut at %d: got %q", code, cut, got)
			}
		}
	}
}

func TestTrimMarkdownV2(t *testing.T) {
	unchanged := []string{
		"*bold* _italic_ ~strike~ `code`",
		"__underline__ and _italic_",
		"```python\nprint(*args, **kwargs)\n```",
		"Result: `` done",
		"``x`` done",
		"`` x\n\n```\ncode\n```",
		"[a] b",
		"see [ref] and *bold*",
		"*b* [x](u) [y] z",
		"before [x](https://example.com/a`b_*~) after",
		"before [x](https://example.com/a```b_*~) after",
		"[x](https://example.com/a`b)",
		"`before` [x](https://example.com/a`b) `after`",
		"```js\nbefore\n```\n[x](https://example.com/a`b)\n```js\nafter\n```",
		"before [x\\]](https://example.com/a\\)`b\\\\) after",
		"before [x](https://example.com/a\\`b) after",
		"before [x](https://example.com/a\\\\`b) after",
		"`[x](https://example.com/a\\`b)`",
		"```\n[x](https://example.com/a\\`b)\n```",
		"[x](https://e.co/?a_b=1)",
		"[x](https://e.co/?a_b=1&c_d=2&e_f=3)",
		"text *bold* [x](https://e.co/?a_b=1)",
		"[x](https://e.co/?glob=*.ts&home=~user)",
	}
	for _, in := range unchanged {
		if got := trimMarkdownV2(in); got != in {
			t.Errorf("trimMarkdownV2(%q) = %q, want it unchanged", in, got)
		}
	}
	tests := []struct{ in, want string }{
		{"Hello *world* _italic and bold *bold*", "Hello *world* "},
		{"_oops [x](https://e.co/?a_b=1)", ""},
		{"__b", ""},
		{"_a_ __b__ _c", "_a_ __b__ "},
		{"before [x]", "before "},
		{"before [x](https://e", "before "},
		{"a `", "a "},
		{"a ``", "a "},
		{"a ```js\ncode", "a "},
		{"before \\`literal", "before \\`literal"},
		{"before \\\\`unfinished", "before \\\\"},
		{"`a\\`b`", "`a\\`b`"},
		{"```\na\\`b\n```", "```\na\\`b\n```"},
		{"`a``b`", "`a``b`"},
		{"\\*a*", "\\*a"},
		{"\\\\*a", "\\\\"},
		{"\\_a_", "\\_a"},
		{"\\\\_a", "\\\\"},
		{"\\~a~", "\\~a"},
		{"\\\\~a", "\\\\"},
		{"before [x](https://example.com/a`b) `unfinished", "before [x](https://example.com/a`b) "},
		{"before [x](https://example.com/a`b) ```js\nunfinished", "before [x](https://example.com/a`b) "},
	}
	for _, tt := range tests {
		if got := trimMarkdownV2(tt.in); got != tt.want {
			t.Errorf("trimMarkdownV2(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestEndsWithOrphanBackslash(t *testing.T) {
	tests := map[string]bool{`abc\`: true, `abc\\`: false, `abc\\\`: true, "abc": false, "": false}
	for in, want := range tests {
		if got := endsWithOrphanBackslash(in); got != want {
			t.Errorf("endsWithOrphanBackslash(%q) = %v", in, got)
		}
	}
}

func ExampleRenderMarkdown() {
	fmt.Println(RenderMarkdown(markdown.Parse("**Deploy** finished in 2.5s (see [logs](https://ci.example.com/42))")))
	// Output: *Deploy* finished in 2\.5s \(see [logs](https://ci.example.com/42)\)
}
