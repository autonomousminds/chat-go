package discord

import (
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
		{"a\x00||b||", "a[spoiler: b]"},
	}
	for _, tt := range tests {
		if got := ToMarkdown(tt.in); got != tt.want {
			t.Errorf("ToMarkdown(%q) = %q, want %q", tt.in, got, tt.want)
		}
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
