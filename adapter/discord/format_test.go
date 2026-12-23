package discord

import (
	"strings"
	"testing"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/markdown"
)

func TestRenderMarkdownSource(t *testing.T) {
	tests := []struct{ in, want string }{
		{"**bold text**", "**bold text**"},
		{`C:\\.config \\( \\é \d`, `C:\\.config \\( \\é \d`},
		{"```python:main.py\nx\n```", "```python\nx\n```"},
		{"```` ``` ````", "` ``` `"},
		{"``` a`b``c ```", "``a`b`\u200b`c``"},
		{"``````\na ````` b\n``````", "```\na ``\u200b``\u200b` b\n```"},
		{"```go\n```", "```go\n\u200b\n```"},
		{"see https://x.com/a*", `see <https://x.com/a>\*`},
		{"see https://x.com/a.", "see https://x.com/a."},
		{"![](https://x.com/a.png)*Q1*", "https://x.com/a.png *Q1*"},
		{"![](https://x.com/a.png), ok", "https://x.com/a.png, ok"},
		{"[https://x.com/a](https://x.com/a).**Q1**", "<https://x.com/a>.**Q1**"},
		{"- ![](data:image/png;base64,AA)\n\n  ```\n  x\n  ```", "- ```\n  x\n  ```"},
		{"*2 * 3*", `*2 \* 3*`},
		{"[Write to **us**](mailto:a_@x.com)", `Write to **us** (mailto:a\_@x.com)`},
		{"![a](data:image/png;base64,AA)", "a"},
		{"a *![](data:image/png;base64,AA)*", "a "},
		{"- #\n\n  ```\n  x\n  ```", "- ```\n  x\n  ```"},
		{"*a*__b__", "*a*\u200b**b**"},
		{"1. ```sh\n   npm i\n   ```\n2. next", "1. ```sh\n   npm i\n   ```\n2. next"},
		{"- a\n  b\n  - c\n    d\n- e", "- a\n  b\n  - c\n    d\n- e"},
		{"- [ ] a\n  b", "- [ ] a\n  b"},
		{"- <b>x</b>", "- <b>x</b>"},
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
		if got := renderMarkdownSource(tt.in, markdown.Parse(tt.in)); got != tt.want {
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

// Discord takes 2,000 characters, and the text after a table matters more than
// the addresses of its links.
func TestTableAddressesDoNotCutTheMessage(t *testing.T) {
	message := "| A |\n|---|\n| [b](https://x.dev/" + strings.Repeat("a", 150) + ") |\n\n" + strings.Repeat("c", 1700) + "\n\nend"
	a := New(Config{})
	if got := a.renderText(chat.MarkdownBody(message)); !strings.Contains(got, "[1] https://x.dev/") {
		t.Errorf("the address is missing in %q", got)
	}
	long := message + "\n\n" + strings.Repeat("d", 150)
	for _, body := range []chat.Body{chat.MarkdownBody(long), chat.ASTBody{Root: markdown.Parse(long)}} {
		if got := truncate(a.renderText(body)); strings.Contains(got, "[1]") || !strings.HasSuffix(got, "d") {
			t.Errorf("%T: got %q", body, got)
		}
	}
}
