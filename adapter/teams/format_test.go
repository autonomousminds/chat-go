package teams

import (
	"testing"

	"github.com/autonomousminds/chat-go/markdown"
)

func TestMessageToMarkdown(t *testing.T) {
	tests := []struct{ in, want string }{
		{"<at>John</at> said hi", "@John said hi"},
		{"<b>bold</b> and <strong>strong</strong>", "**bold** and **strong**"},
		{"<i>a</i> <em>b</em>", "_a_ _b_"},
		{"<s>struck</s>", "~~struck~~"},
		{`<a href="https://example.com">link</a>`, "[link](https://example.com)"},
		{`<a title="x" href="https://example.com/a?b=1&amp;c=2" target="_blank">docs</a>`, "[docs](https://example.com/a?b=1&c=2)"},
		{"<code>const x</code>", "`const x`"},
		{"<pre>const x = 1;</pre>", "```\nconst x = 1;\n```"},
		{"<div><span>hello</span></div>", "hello"},
		{"one<br>two<br/>\nthree", "one\ntwo\nthree"},
		{"<p>one</p>\n<p class=\"x\">two</p>", "one\n\ntwo"},
		{"<div>one</div>\n<div>two</div>", "one\ntwo"},
		{`<at id="0">Bot</at> hi`, "@Bot hi"},
		{"&lt;b&gt; &amp;lt; &quot;q&quot; &#39;s&#39;", `<b> &lt; "q" 's'`},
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

func TestMessageToPlainText(t *testing.T) {
	tests := []struct{ in, want string }{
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
		{"[link text](https://example.com)", "[link text](https://example.com)"},
		{"Hello @someone", "Hello @someone"},
		{"| Name | Age |\n|---|---|\n| Alice | 30 |", "| Name | Age |\n| --- | --- |\n| Alice | 30 |"},
		{"- > first line\n  >\n  > second line", "- > first line\n  >\n  > second line"},
		{"> Thanks.\n>\n> 1. Open **Settings**.\n> 2. Save.", "> Thanks.\n>\n> 1. Open **Settings**.\n> 2. Save."},
		{"```go\nx := 1\n```", "```go\nx := 1\n```"},
		{"````md\n```\ncode\n```\n````", "````md\n```\ncode\n```\n````"},
		{"`` a`b ``", "``a`b``"},
		{"[docs](<https://example.com/a (b)>)", "[docs](https://example.com/a%20%28b%29)"},
		{"![chart](https://example.com/c.png)", "![chart](https://example.com/c.png)"},
	}
	for _, tt := range tests {
		if got := renderMarkdown(markdown.Parse(tt.in)); got != tt.want {
			t.Errorf("renderMarkdown(%q) =\n%q\nwant\n%q", tt.in, got, tt.want)
		}
	}
}

func TestIncomingFullNameMentionsRoundTrip(t *testing.T) {
	if got := renderMarkdown(ParseMessage("Hi <at>Alex Smith</at>")); got != "Hi @Alex Smith" {
		t.Errorf("got %q", got)
	}
}
