package teams

import (
	"math/rand/v2"
	"strings"
	"testing"

	"github.com/autonomousminds/chat-go/markdown"
)

func TestMessageToMarkdown(t *testing.T) {
	tests := []struct{ in, want string }{
		{"<at>John</at> said hi", "@John said hi"},
		{"<b>bold</b> and <strong>strong</strong>", "**bold** and **strong**"},
		{"<i>a</i> <em>b</em>", "_a_ _b_"},
		{"<s>struck</s>", "~~struck~~"},
		{`<a name="top">no address</a>`, "no address"},
		{`<a href="">no address</a>`, "no address"},
		{`<a href="https://example.com">link</a>`, "[link](https://example.com)"},
		{`<a title="x" href="https://example.com/a?b=1&amp;c=2" target="_blank">docs</a>`, "[docs](https://example.com/a?b=1&c=2)"},
		{"<code>const x</code>", "`const x`"},
		{"<pre>const x = 1;</pre>", "```\nconst x = 1;\n```"},
		{"<div><span>hello</span></div>", "hello"},
		{"one<br>two<br/>\nthree", "one\ntwo\nthree"},
		{"<p>one</p>\n<p class=\"x\">two</p>", "one\n\ntwo"},
		{"<div>one</div>\n<div>two</div>", "one\ntwo"},
		{`<at id="0">Bot</at> hi`, "@Bot hi"},
		{"&lt;b&gt; &amp;lt; &quot;q&quot; &#39;s&#39;", `<b> \&lt; "q" 's'`},
	}
	for _, tt := range tests {
		if got := MessageToMarkdown(tt.in); got != tt.want {
			t.Errorf("MessageToMarkdown(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestParseMessageKeepsLinesOfDashes(t *testing.T) {
	tests := []struct{ in, want string }{
		{"Status<br>---", "Status\n---"},
		{"Status\n---\nok", "Status\n---\nok"},
		{"Status<br>===<br>ok", "Status\n===\nok"},
		{"<p>one</p>\n<p>---</p>\n<p>two</p>", "one\n\n---\n\ntwo"},
		{"<div>a</div><div>* * *</div>", "a\n* * *"},
		{"<p>a</p><p><i>---</i></p><p><b>--</b></p>", "a\n\n---\n\n--"},
	}
	for _, tt := range tests {
		if got := markdown.PlainText(ParseMessage(tt.in)); got != tt.want {
			t.Errorf("ParseMessage(%q) has the text %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestMessageToMarkdownOfRichText(t *testing.T) {
	tests := []struct{ name, in, want string }{
		{"space inside the marker", "<b>hello </b>world", "**hello** world"},
		{"no-break space inside the marker", "<b>Note:&nbsp;</b>x", "**Note:**&nbsp;x"},
		{"nested", "<b>foo <i>bar</i></b> baz", "**foo _bar_** baz"},
		{"inside a word", "a<b>b</b>c<i>d</i>e", "a**b**c*d*e"},
		{"side by side", "<b>a</b><b>b</b>", "**ab**"},
		{"not possible in Markdown", "<b>Note:</b>text", "Note:text"},
		{"over paragraphs", "<b><p>a</p><p>b</p></b>", "a\n\nb"},
		{"never closed", "<b>a <i>b</i>", "a _b_"},
		{"code block", `<pre class="go"><code>if x {<br>&nbsp;&nbsp;y &lt; 1<br>}</code></pre>`, "```\nif x {\n  y < 1\n}\n```"},
		{"code block in a line", "a<pre>b</pre>c", "a\n```\nb\n```\nc"},
		{"code block with blank lines", "<pre>\r\n\r\na\r\n\r\n</pre>b", "```\n\na\n\n\n```\nb"},
		{"code of two lines", "<code>a<br>b</code>", "```\na\nb\n```"},
		{"code in a line", "run <code>ls</code> now", "run `ls` now"},
		{"code next to code", "<code>a</code><code>b</code>", "`a` `b`"},
		{"code with a backtick", "<code>a`b</code>", "``a`b``"},
		{"link with a space", `<a href="https://x.y/a b">l</a>`, "[l](<https://x.y/a b>)"},
		{"link with a bracket", `<a href='https://x.y'>a]b</a>`, `[a\]b](https://x.y)`},
		{"link after an exclamation mark", `Hi!<a href="https://x.y">l</a>`, `Hi\![l](https://x.y)`},
	}
	for _, tt := range tests {
		if got := MessageToMarkdown(tt.in); got != tt.want {
			t.Errorf("%s: MessageToMarkdown(%q) =\n%q\nwant\n%q", tt.name, tt.in, got, tt.want)
		}
	}
}

// TestParseMessageKeepsTheText checks that no combination of tags loses
// text or shows a Markdown marker.
func TestParseMessageKeepsTheText(t *testing.T) {
	parts := []string{
		"<b>", "</b>", "<strong>", "</strong>", "<i>", "</i>", "<s>", "</s>", "<span>", "</span>", "<at>", "</at>",
		"<code>", "</code>", `<a href="https://x.y">`, "</a>", "<br>", "a", "b", "é", " c", "&nbsp;", ":", "!", ".", ",", "(", `"`,
	}
	letters := func(s string) string {
		return strings.Map(func(r rune) rune {
			if strings.ContainsRune(" \n\u00a0@", r) {
				return -1
			}
			return r
		}, s)
	}
	random := rand.New(rand.NewPCG(1, 2))
	for range 5_000 {
		var html strings.Builder
		for range 2 + random.IntN(12) {
			html.WriteString(parts[random.IntN(len(parts))])
		}
		got, want := markdown.PlainText(ParseMessage(html.String())), MessageToPlainText(html.String())
		if letters(got) != letters(want) {
			t.Fatalf("ParseMessage(%q) has the text %q, want %q; Markdown %q", html.String(), got, want, MessageToMarkdown(html.String()))
		}
	}
}

func TestParseMessageKeepsWhatIsOnlyText(t *testing.T) {
	tests := []struct{ in, want string }{
		{`\\server\_share\`, `\\server\_share\`},
		{"type &amp;amp; or &amp;lt;", "type &amp; or &lt;"},
		{"`C:\\_dir &amp;lt;`", `C:\_dir &lt;`},
		{"# 1 issue", "# 1 issue"},
		{"2.", "2."},
		{"[ERROR]: timeout", "[ERROR]: timeout"},
		{"``` a", "``` a"},
		{"&gt; ---", "---"},
		{"1 < 2 and 3 > 2", "1 < 2 and 3 > 2"},
		{"<s>a</s>~b", "a~b"},
		{"<table><tr><td>Name</td><td>Age</td></tr></table>", "Name Age"},
		{"See<blockquote>this</blockquote>", "See\nthis"},
		{"<ul><li>a<ul><li>b</li></ul></li></ul>", "a\nb"},
	}
	for _, tt := range tests {
		if got := markdown.PlainText(ParseMessage(tt.in)); got != tt.want {
			t.Errorf("text of ParseMessage(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestMessageToPlainText(t *testing.T) {
	tests := []struct{ in, want string }{
		{"<table><tr><td>Name</td> <td>Age</td></tr><tr><td>Bob</td><td>3</td></tr></table>", "Name Age\nBob 3"},
		{"Items:<ul><li>a<ul><li>b</li></ul></li></ul>", "Items:\na\nb"},
		{"1 < 2 and 3 > 2", "1 < 2 and 3 > 2"},
		{"<p>one</p><p>two</p>", "one\ntwo"},
		{"a<br>b", "a\nb"},
		{"<at>Ann</at>&nbsp;hi", "@Ann\u00a0hi"},
		{"<p>a</p>\n\n\n\n<p>b</p>", "a\n\nb"},
	}
	for _, tt := range tests {
		if got := MessageToPlainText(tt.in); got != tt.want {
			t.Errorf("MessageToPlainText(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestRenderMarkdown(t *testing.T) {
	tests := []struct{ in, want string }{
		{"**bold** _it_ ~~gone~~", "**bold** _it_ ~~gone~~"},
		{"_first_ word", "_first_ word"},
		{"un*frigging*believable", "un*frigging*believable"},
		{"[link text](https://example.com)", "[link text](https://example.com)"},
		{"Hello @someone", "Hello @someone"},
		{"42.", "42."},
		{"| Name | Age |\n|---|---|\n| Alice | 30 |", "| Name | Age |\n| --- | --- |\n| Alice | 30 |"},
		{"- > first line\n  >\n  > second line", "- > first line\n  >\n  > second line"},
		{"> Thanks.\n>\n> 1. Open **Settings**.\n> 2. Save.", "> Thanks.\n>\n> 1. Open **Settings**.\n> 2. Save."},
		{"```go\nx := 1\n```", "```go\nx := 1\n```"},
		{"````md\n```\ncode\n```\n````", "````md\n```\ncode\n```\n````"},
		{"`` a`b ``", "``a`b``"},
		{"[docs](<https://example.com/a (b)>)", "[docs](https://example.com/a%20%28b%29)"},
		{"![chart](https://example.com/c.png)", "![chart](https://example.com/c.png)"},
		{`call \_\_init\_\_ or \*all\*`, `call \_\_init\_\_ or \*all\*`},
		{"2 * 3 * 4, snake_case, a [1] b", "2 * 3 * 4, snake_case, a [1] b"},
		{`\# not a heading`, `\# not a heading`},
		{`[a\]b](https://example.com)`, `[a\]b](https://example.com)`},
		{"un*believ*able", "un*believ*able"},
		{"one  \ntwo", "one  \ntwo"},
		{"Done!https://x.y", `Done\![https://x.y](https://x.y)`},
		{"**Done!https://x.y**", `**Done\![https://x.y](https://x.y)**`},
		{"# Done!https://x.y", `Done\![https://x.y](https://x.y)`},
		{"| a |\n|---|\n| b!https://x.y |", "| a |\n| --- |\n| b\\![https://x.y](https://x.y) |"},
		{"**un*believ*able**", "**un*believ*able**"},
		{"| Path |\n|---|\n| `C:\\dir` |", "| Path |\n| --- |\n| `C:\\dir` |"},
	}
	for _, tt := range tests {
		if got := renderMarkdown(markdown.Parse(tt.in)); got != tt.want {
			t.Errorf("renderMarkdown(%q) =\n%q\nwant\n%q", tt.in, got, tt.want)
		}
	}
}

func TestOnlyItsOwnMentionAddressesTheBot(t *testing.T) {
	b := newTestBot(t, Config{})
	bot, alice := &Account{ID: "28:" + testAppID}, &Account{ID: "29:alice"}
	for _, tt := range []struct {
		name     string
		entities []Entity
		want     bool
	}{
		{"nobody", nil, false},
		{"someone else", []Entity{{Type: "mention", Mentioned: alice}}, false},
		{"the bot after someone else", []Entity{{Type: "mention", Mentioned: alice}, {Type: "mention", Mentioned: bot}}, true},
		{"a mention of no account", []Entity{{Type: "mention"}}, false},
		{"another kind of entity", []Entity{{Type: "clientInfo"}}, false},
	} {
		if m := b.adapter.message(&Activity{Entities: tt.entities}, "teams:x"); m.IsMention != tt.want {
			t.Errorf("%s: mention %v, want %v", tt.name, m.IsMention, tt.want)
		}
	}
}

func TestIncomingFullNameMentionsRoundTrip(t *testing.T) {
	if got := renderMarkdown(ParseMessage("Hi <at>Alex Smith</at>")); got != "Hi @Alex Smith" {
		t.Errorf("got %q", got)
	}
}
