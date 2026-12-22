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
		{"![](https://x.com/g.png)", "<https://x.com/g.png>"},
	}
	for _, tt := range tests {
		if got := renderMrkdwn(markdown.Parse(tt.in), nil); got != tt.want {
			t.Errorf("renderMrkdwn(%q)\n got %q\nwant %q", tt.in, got, tt.want)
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
	root, text := mrkdwnFallback("hi <@U1|jane>, see <https://example.com|docs> &amp; *stay* <!date^1^{date}|today>")
	if text != "hi @jane, see docs & *stay* today" {
		t.Errorf("text = %q", text)
	}
	if got := markdown.String(root); got != "hi @jane, see [docs](https://example.com) & \\*stay\\* today\n" {
		t.Errorf("tree = %q", got)
	}
}

func TestRenderMrkdwn(t *testing.T) {
	root := markdown.Parse("**bold** _it_ ~~gone~~ [link](https://x.com) `c`\n\n- one\n- two\n\n> quote")
	want := "*bold* _it_ ~gone~ <https://x.com|link> `c`\n\n• one\n• two\n\n> quote"
	if got := renderMrkdwn(root, nil); got != want {
		t.Errorf("renderMrkdwn\n got %q\nwant %q", got, want)
	}
}
