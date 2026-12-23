package slack

import (
	"strings"
	"testing"

	"github.com/autonomousminds/chat-go/markdown"
)

func TestMrkdwnToMarkdown(t *testing.T) {
	tests := []struct{ in, want string }{
		{"Hey <@U123|jane> in <#C123|general>, see <https://example.com|this> and *bold* ~done~",
			"Hey @jane in #general (C123), see [this](https://example.com) and **bold** ~~done~~"},
		{"<!here> <!channel> <!everyone|everyone> <!subteam^S123|@devs> <!subteam^S456>", "@here @channel @everyone @devs @S456"},
		{"<!here> `<!channel>` <!channel>", "@here `<!channel>` @channel"},
		{"<!here> ```<!channel>``` <!channel>", "@here \n```\n<!channel>\n```\n @channel"},
		{"`<!here>` <!channel> `<!everyone>` <!subteam^S123|@devs>", "`<!here>` @channel `<!everyone>` @devs"},
		{"use ` then <!here>", "use ` then @here"},
		{"`first\n<!here> `last", "`first\n@here `last"},
		{"&lt;!here&gt; <!channel>", "<!here> @channel"},
		{"<https://example.com|`label> <!here> `open", "[`label](https://example.com) @here `open"},
		{"*before `<!here>` after* <!channel>", "**before `<!here>` after** @channel"},
		{"```first line\nsecond line\n```", "```\nfirst line\nsecond line\n```"},
		{"before ```code``` after", "before \n```\ncode\n```\n after"},
		{"use ``` to fence code, *see*?", "use ``` to fence code, **see**?"},
		{"`use ``` here`", "`use ``` here`"},
		{"&gt; a ```c``` b", "> a ```c``` b"},
		{"<https://x.com|```code```>", "[```code```](https://x.com)"},
		{"```int *a = *b;```", "```\nint *a = *b;\n```"},
		{"```keep ~x~ raw```", "```\nkeep ~x~ raw\n```"},
		{"```ping <@U123|jane>```", "```\nping @jane\n```"},
		{"```x``` &gt; note", "```\nx\n```\n \\> note"},
		{"```x``` # heading", "```\nx\n```\n \\# heading"},
		{"```x``` - item", "```\nx\n```\n \\- item"},
		{"```x``` 1. item", "```\nx\n```\n 1\\. item"},
		{"see ```x```\tresult is 5", "see \n```\nx\n```\n result is 5"},
		{"see ```x```     result is 5", "see \n```\nx\n```\n result is 5"},
		{"Post in <#C042BLND6R6|general>", "Post in #general (C042BLND6R6)"},
		{"Post in <#C042BLND6R6>", "Post in #C042BLND6R6"},
		{"See <https://example.com>", "See https://example.com"},
		{"See <docs|https://example.com> and <https://a.com|A>", "See [docs](https://example.com) and [A](https://a.com)"},
		{"See <https://a.com|https://b.com>", "See [https://b.com](https://a.com)"},
		{"cost is 2 * 3 seats and 4 * 5 licenses", "cost is 2 * 3 seats and 4 * 5 licenses"},
		{"run `rm -rf *` then 5 * 3", "run `rm -rf *` then 5 * 3"},
		{"keep `*star*` literal", "keep `*star*` literal"},
		{"*bold*", "**bold**"},
		{"*a* and *b c*", "**a** and **b c**"},
		{"*x*", "**x**"},
		{"~done~ and ~a b~", "~~done~~ and ~~a b~~"},
		{"space ~ not ~ strike", "space ~ not ~ strike"},
		{"mail <mailto:a@b.com|a@b.com> please", "mail [a@b.com](mailto:a@b.com) please"},
		{"call <tel:+15551234567|555-123-4567> now", "call [555-123-4567](tel:+15551234567) now"},
		{"mail <mailto:a@b.com> please", "mail [a@b.com](mailto:a@b.com) please"},
		{"call <tel:+15551234567> now", "call [+15551234567](tel:+15551234567) now"},
		{"**bold**", "**bold**"},
		{"~~done~~", "~~done~~"},
		{"***", "***"},
		{"~~~", "~~~"},
		{"****", "****"},
		{"~~~~", "~~~~"},
		{"*before `*code*` after*", "**before `*code*` after**"},
		{"~before `~code~` after~", "~~before `~code~` after~~"},
		{"`first\n*bold*` and *next*", "`first\n**bold**` and **next**"},
		{"`first\r*bold*` and *next*", "`first\r**bold**` and **next**"},
		{"<mailto:a@b.com|https://example.com>", "[https://example.com](mailto:a@b.com)"},
		{"<tel:+15551234567|https://example.com>", "[https://example.com](tel:+15551234567)"},
		{"*<mailto:a*b*c@example.com|email>*", "**[email](mailto:a*b*c@example.com)**"},
		{"<mailto:a~b~c@example.com|email>", "[email](mailto:a~b~c@example.com)"},
		{"<https://example.com/*path*|docs>", "[docs](https://example.com/*path*)"},
		{"See <https://example.com|docs> and <https://example.com>", "See [docs](https://example.com) and https://example.com"},
		{"run `curl <https://api.x.com/v1|api.x.com/v1>` or `<https://x.com>`", "run `curl api.x.com/v1` or `https://x.com`"},
		{"```mail <mailto:a@b.com|a@b.com> <mailto:c@d.com>```", "```\nmail a@b.com c@d.com\n```"},
		{"due <!date^1392734382^{date_short}|Feb 18, 2014>", "due Feb 18, 2014"},
		{"<!date^1^{date}|2026. December *22*>", `2026\. December \*22\*`},
		{"nope <javascript:alert(1)|x>", "nope <javascript:alert(1)|x>"},
	}
	for _, tt := range tests {
		if got := MrkdwnToMarkdown(tt.in); got != tt.want {
			t.Errorf("MrkdwnToMarkdown(%q)\n got %q\nwant %q", tt.in, got, tt.want)
		}
	}
}

func TestRenderMrkdwnKeepsTextOutOfMarkup(t *testing.T) {
	tests := []struct{ in, want string }{
		{"`a &lt; <!here>`", "`a &amp;lt; &lt;!here&gt;`"},
		{"```html\n<https://x.com|y>\n```", "```\n&lt;https://x.com|y&gt;\n```"},
		{"[a > @b](https://x.com/a|b)", "<https://x.com/a%7Cb|a &gt; @b>"},
		{"![graph](https://x.com/g.png)", "<https://x.com/g.png|graph>"},
		{"use List<String> if a<b && c>d", "use List&lt;String&gt; if a&lt;b &amp;&amp; c&gt;d"},
		{"See <#C1|_ops_> & a > b", "See <#C1|_ops_> &amp; a &gt; b"},
		{"open <#C1|x _y_\n\nb > c", "open <#C1|x _y_\n\nb &gt; c"},
		{"`<#C1|_a_>` <x> _y_ > z", "`&lt;#C1|_a_&gt;` &lt;x&gt; _y_ &gt; z"},
		{"<b>hi</b>", "&lt;b&gt;hi&lt;/b&gt;"},
		{"<!here> <@U1> see <#C1> & <https://x.com/a?b&c>", "<!here> <@U1> see <#C1> &amp; <https://x.com/a?b&c|https://x.com/a?b&c>"},
		{"![](https://x.com/g.png)", "<https://x.com/g.png>"},
	}
	for _, tt := range tests {
		if got := renderMrkdwn(markdown.Parse(tt.in), nil); got != tt.want {
			t.Errorf("renderMrkdwn(%q)\n got %q\nwant %q", tt.in, got, tt.want)
		}
	}
}

func TestLinksKeepTheirAddressAndLabel(t *testing.T) {
	tests := []struct{ in, text, url string }{
		{"見て<https://a.com>を見て", "見てhttps://a.comを見て", "https://a.com"},
		{"a:<https://a.com/x><!here>", "a:https://a.com/x@here", "https://a.com/x"},
		{"<https://a.com/?q=what?>", "https://a.com/?q=what?", "https://a.com/?q=what?"},
		{"<https://a.com?a=1&amp;b=2>.", "https://a.com?a=1&b=2.", "https://a.com?a=1&b=2"},
		{"<https://a.com/a)b|label>", "label", "https://a.com/a)b"},
		{"<https://a.com/a_(b)|label>", "label", "https://a.com/a_(b)"},
		{"<https://a.com|a]b>", "a]b", "https://a.com"},
		{"<https://a.com|[A-1] b>", "[A-1] b", "https://a.com"},
	}
	for _, tt := range tests {
		root := ParseMrkdwn(tt.in)
		if got := markdown.PlainText(root); got != tt.text {
			t.Errorf("%q: text = %q, want %q", tt.in, got, tt.text)
		}
		var url string
		for _, n := range markdown.Children(root.Children[0]) {
			if link, ok := n.(*markdown.Link); ok {
				url = link.URL
			}
		}
		if url != tt.url {
			t.Errorf("%q: links to %q, want %q", tt.in, url, tt.url)
		}
	}
}

func TestNamesAreNotMarkup(t *testing.T) {
	for in, want := range map[string]string{
		"<@U1|_sam_> hi":                 "@_sam_ hi",
		"in <#C1|_a_>":                   "in #_a_ (C1)",
		"<!subteam^S1|@_ops_> hi":        "@_ops_ hi",
		"`<@U1|_sam_>` ok":               "@_sam_ ok",
		"```<@U1|_sam_> <#C1|_a_>``` ok": "@_sam_ #_a_ (C1)\n\nok",
	} {
		if got := markdown.PlainText(ParseMrkdwn(in)); got != want {
			t.Errorf("%q reads %q, want %q", in, got, want)
		}
	}
}

func TestMrkdwnToMarkdownIsLinear(t *testing.T) {
	for _, text := range []string{strings.Repeat("<", 40_000), strings.Repeat("`*x*` ", 6000)} {
		if got := MrkdwnToMarkdown(text); got != text {
			t.Errorf("long input changed")
		}
	}
}

func TestMrkdwnFallback(t *testing.T) {
	tests := []struct{ in, text, tree string }{
		{
			"hi <@U1|jane>, see <https://example.com|docs> &amp; *stay* <!date^1^{date}|today>",
			"hi @jane, see docs & *stay* today",
			"hi @jane, see [docs](https://example.com) & \\*stay\\* today",
		},
		{"<@U1> <#C1> <#C1|general>", "@U1 #C1 #general (C1)", "@U1 #C1 #general (C1)"},
		{"<!here> <!subteam^S1> <!subteam^S1|@ops>", "@here @S1 @ops", ""},
		{"<https://example.com>", "https://example.com", ""},
		{"<mailto:a@example.com> <tel:123|call>", "a@example.com call", "<a@example.com> [call](tel:123)"},
		{"<https://example.com/a b|docs>", "[docs](https://example.com/a b)", ""},
		{"<https://>", "https://", ""},
		{"<#C1|> <@U1|> <!subteam^S1|>", "#C1 @U1 @S1", ""},
		{"<other> <U1|>", "<other> <U1|>", ""},
	}
	for _, tt := range tests {
		root, text := mrkdwnFallback(tt.in)
		if text != tt.text {
			t.Errorf("mrkdwnFallback(%q) text = %q, want %q", tt.in, text, tt.text)
		}
		if got := strings.TrimSpace(markdown.String(root)); tt.tree != "" && got != tt.tree {
			t.Errorf("mrkdwnFallback(%q) tree = %q, want %q", tt.in, got, tt.tree)
		}
	}
	long := strings.Repeat("a", maxParseLength) + " *b* <https://example.com|docs>"
	if got := markdown.PlainText(ParseMrkdwn(long)); !strings.HasSuffix(got, " *b* docs") {
		t.Errorf("a very long text ends with %q", got[len(got)-20:])
	}
}

func TestIsThematicBreak(t *testing.T) {
	for line, want := range map[string]bool{
		"---": true, "* * *": true, "___\ntext": true, "-\t-\t-": true,
		"--": false, "- -": false, "--- a": false, " ---": false, "": false,
	} {
		if got := isThematicBreak(line); got != want {
			t.Errorf("isThematicBreak(%q) = %t, want %t", line, got, want)
		}
	}
}

func TestRenderMrkdwn(t *testing.T) {
	root := markdown.Parse("**bold** _it_ ~~gone~~ [link](https://x.com) `c`\n\n- one\n- two\n\n> quote")
	want := "*bold* _it_ ~gone~ <https://x.com|link> `c`\n\n• one\n• two\n\n> quote"
	if got := renderMrkdwn(root, nil); got != want {
		t.Errorf("renderMrkdwn\n got %q\nwant %q", got, want)
	}
	root = markdown.Parse("| A |\n|---|\n| [b](https://x.com) |")
	want = "```\nA\n-----\nb [1]\n```\n\n[1] <https://x.com|https://x.com>"
	if got := renderMrkdwn(root, nil); got != want {
		t.Errorf("renderMrkdwn of a table\n got %q\nwant %q", got, want)
	}
}
