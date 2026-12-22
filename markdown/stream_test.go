package markdown

import (
	"math/rand/v2"
	"strings"
	"testing"
	"time"
)

// The cases without a comment are those of the TypeScript SDK's
// streaming-markdown tests, with table wrapping off.
func TestCommittable(t *testing.T) {
	tests := []struct {
		name, pushed, want string
	}{
		{"line being written", "Hello wor", ""},
		{"line being written after a complete one", "One\nTwo", "One\n"},
		{"unclosed bold", "Hello **wor\n", "Hello "},
		{"closed bold", "Hello **world** done\n", "Hello **world** done\n"},
		{"unclosed italic", "Hello *ita\n", "Hello "},
		{"unclosed strikethrough", "Hello ~~str\n", "Hello "},
		{"unclosed code", "Hello `cod\n", "Hello "},
		{"unclosed link", "See [link text\n", "See "},
		{"balanced", "Hello **world** and *italic* done\n", "Hello **world** and *italic* done\n"},
		{"table header", "Text\n\n| A | B |\n", "Text\n\n"},
		{"confirmed table", "Text\n\n| A | B |\n|---|---|\n| 1 | 2 |\n", "Text\n\n| A | B |\n|---|---|\n| 1 | 2 |\n"},
		{"row that was no table", "| a |\nnot a row\n", "| a |\nnot a row\n"},
		{"second table", "| A |\n|---|\n\n| B |\n", "| A |\n|---|\n\n"},
		{"code fence", "```\n| A |\n", "```\n| A |\n"},
		{"line being written in a code fence", "```\n| A", "```\n| A"},

		// Ours: an unclosed marker must not hold back the rest of the reply.
		{"marker left open in an earlier paragraph", "2 *3\n\nNext\n", "2 *3\n\nNext\n"},
		{"marker left open in an earlier list item", "- a *b\n- next\n", "- a *b\n- next\n"},
		{"bold over two lines", "a **b\nc** d\n", "a **b\nc** d\n"},
		{"rule in a list item", "- a ` b\n    ___\n    c\n", "- a ` b\n    ___\n    c\n"},
		{"underscores in code in a list item", "100. a `b\n    ___\n", "100. a "},
		{"line that may end a list item with a fence", "- ```\n ", "- ```\n"},
		{"line in a fence in a list item", "- ```\n  a", "- ```\n  a"},
		{"open bold in a heading", "a\n\n**b\n---\n", "a\n\n"},
		{"open bold in a # heading", "a\n\n# **b\n", "a\n\n# "},
		{"lone bracket in a heading", "# a [ b\n", "# a [ b\n"},
		{"open bold before a pipe", "a\n\n**b\n| c\n", "a\n\n"},
		{"link definition", "a\n\n[b]: /_c\n", "a\n\n[b]: /_c\n"},
		{"list after an underlined heading", "*a\n===\n2. b\n", "*a\n===\n2. b\n"},
		{"arithmetic", "2 * 3\n", "2 * 3\n"},
		{"snake case", "use my_var now\n", "use my_var now\n"},
		{"checkbox", "- [ ] task\n", "- [ ] task\n"},
		{"brackets that are no link", "a [1] b\n", "a [1] b\n"},
		{"link whose URL breaks off", "a [b](http://x\n", "a "},
		{"escaped marker", "5 \\* 3 \\*x\n", "5 \\* 3 \\*x\n"},
		{"marker inside code", "`a*b`\n", "`a*b`\n"},
		{"code with a double backtick", "``a`b``\n", "``a`b``\n"},
		{"bold italic", "***a*** b\n", "***a*** b\n"},
		{"backticks inside a tilde fence", "~~~\n```\n*x", "~~~\n```\n*x"},
		{"line being written in a quoted fence", "> ```\n> a", "> ```\n> a"},
		{"line being written after a quoted fence", "> ```\n> a\n@ali", "> ```\n> a\n"},
		{"address with an asterisk", "see https://a.b/?q=*c\nand\n", "see https://a.b/?q=*c\nand\n"},
		{"address with underscores", "see https://a.b/_c/d\nand\n", "see https://a.b/_c/d\nand\n"},
		{"HTML tag with an asterisk", "a <b title='*'>c\n", "a <b title='*'>c\n"},
		{"marker left open in a link", "[a *b](https://c.d) e\n", "[a *b](https://c.d) e\n"},
		{"marker closed in a link", "*a [b*](https://c.d)\n", ""},
		{"bold that ends next to a letter", "**Note:**see\n", "**Note:**see\n"},
		{"bold that starts next to a letter", "a**(b)** c\n", "a**(b)** c\n"},
		{"longer fence", "````\n```\n| a |\n", "````\n```\n| a |\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var r StreamRenderer
			r.Push(tt.pushed)
			if got := r.Committable(); got != tt.want {
				t.Errorf("Committable after %q = %q, want %q", tt.pushed, got, tt.want)
			}
			r.Finish()
			if got := r.Committable(); got != tt.pushed {
				t.Errorf("Committable after Finish = %q, want all of %q", got, tt.pushed)
			}
		})
	}
}

// The table is held back, and what is above it is healed as ever.
func TestRenderAboveHeldTable(t *testing.T) {
	var r StreamRenderer
	r.Push("**a\n| b |\n")
	if got, want := r.Render(), "**a**\n"; got != want {
		t.Errorf("Render = %q, want %q", got, want)
	}
}

func TestFinishKeepsLinkDefinitions(t *testing.T) {
	for _, s := range []string{
		"[a][b]\n\n[b]: /_c",
		"[a][b]\n\n[b]: /_c\n---\n",
		"[a][b]\n\n[b]: </_c d> \"e\"\n[f]: /_g\n",
		"[a][b]\n\n> [b]: /_c\n",
	} {
		var r StreamRenderer
		r.Push(s)
		if got := r.Finish(); got != s {
			t.Errorf("Finish after %q = %q", s, got)
		}
		if got := Heal(s); got != s {
			t.Errorf("Heal(%q) = %q", s, got)
		}
	}
}

func TestRenderOpenFence(t *testing.T) {
	tests := []struct{ pushed, want string }{
		{"~~~\ncode", "~~~\ncode\n~~~"},
		{"````\n```\n", "````\n```\n````"},
		{"```go\nx\n```", "```go\nx\n```"},
		{"```\n[key", "```\n[key\n```"},
		{"**a\n\n```\n*x", "**a\n\n```\n*x\n```"},
	}
	for _, tt := range tests {
		var r StreamRenderer
		r.Push(tt.pushed)
		if got := r.Render(); got != tt.want {
			t.Errorf("Render after %q = %q, want %q", tt.pushed, got, tt.want)
		}
		if got := r.Finish(); got != tt.want {
			t.Errorf("Finish after %q = %q, want %q", tt.pushed, got, tt.want)
		}
	}
}

// However the text is cut into chunks, what was committed is never taken
// back, and the result does not depend on the cuts.
func FuzzStreamRenderer(f *testing.F) {
	for _, s := range []string{
		"Intro\n\n| a | b |\n|---|---|\n| 1 | 2 |\n\nAfter **bold** text\n",
		"```go\n| x |\n```\n| a |\nplain\n",
		"| a |\n| b |\n| c\nend",
		"> ```\n> a\n@alice **b**\n",
		"a *b\n- c* [d](e) `f\n> g` ~~h~~\n# i_\n",
	} {
		f.Add(s, uint8(0))
		f.Add(s, uint8(1))
		f.Add(s, uint8(7))
	}
	f.Fuzz(func(t *testing.T, doc string, size uint8) {
		checkStream(t, doc, int(size)%16+1)
	})
}

// reply is a message as a model writes one.
const reply = "## Summary\n\nThe **build** passed in `2m 31s`, see [the log](https://example.com/log).\n\n" +
	"- first *point*\n- second point\n  1. nested\n\n| Name | Count |\n| --- | --- |\n| a | 1 |\n\n```go\nfmt.Println(\"hi\")\n```\n"

func BenchmarkParse(b *testing.B) {
	for name, text := range map[string]string{"short": "Hello **there**, how are you?", "reply": reply, "long": strings.Repeat(reply, 50)} {
		b.Run(name, func(b *testing.B) {
			b.SetBytes(int64(len(text)))
			b.ReportAllocs()
			for b.Loop() {
				Parse(text)
			}
		})
	}
}

func BenchmarkString(b *testing.B) {
	tree := Parse(reply)
	b.ReportAllocs()
	for b.Loop() {
		_ = String(tree)
	}
}

// Pieces of markup in any order find what neither whole documents nor random
// bytes do.
func TestStreamRendererOnMarkupInAnyOrder(t *testing.T) {
	pieces := []string{
		"a", "b c", " ", "\n", "\n\n", "\n-", "\n- ", "\n--", "\n=", "\n1. ", "\n> ", "\n   - ", "# ",
		"*", "**", "***", "_", "~~", "`", "``", "\n```\n", "\\", "[", "]", "![", "](", "](u \"t", "\")", ")",
		"[x](u)", "<", ">", "<b>", "https://a.b/_c*", "|", "\n|-|\n", "[ ] ", "é", "😀",
	}
	r := rand.New(rand.NewPCG(1, 2))
	for range 20_000 {
		var doc strings.Builder
		for range 1 + r.IntN(12) {
			doc.WriteString(pieces[r.IntN(len(pieces))])
		}
		checkStream(t, doc.String(), 1)
	}
}

func BenchmarkStreamRenderer(b *testing.B) {
	words := strings.SplitAfter(strings.Repeat("Some **bold** text and `code` in a paragraph.\n\n", 1000), " ")
	b.ReportAllocs()
	for b.Loop() {
		var r StreamRenderer
		for i, w := range words {
			r.Push(w)
			_ = r.Committable()
			if i%50 == 0 {
				_ = r.Render()
			}
		}
	}
}

// A paragraph of many lines is read once, not again with every line.
func TestStreamRendererGoesOnWhereItStopped(t *testing.T) {
	for _, line := range []string{"plain *it* text\n", "2 *3 [a\n", "**`open\n"} {
		var r StreamRenderer
		for range 100 {
			r.Push(line)
			read := r.inline.pos
			if r.inline.inCode {
				read = r.inline.searched
			}
			if read != r.line || r.inlineBlock != 0 {
				t.Fatalf("%q: read up to %d of %d", line, read, r.line)
			}
		}
	}
}

// The state kept between lines must not change what is found.
func TestCommittableInOnePieceOrLines(t *testing.T) {
	for _, doc := range []string{
		"a `b\nc` *d\ne* [f\ng](h \"i\nj\") k\n",
		"a ![b\nc](d) **e [f*\ng](h) i** `` j\n` k`` l\n",
		"[a](b \"c\nd\ne\" f *g\nh* i\n",
	} {
		var lines, whole StreamRenderer
		for line := range strings.Lines(doc) {
			lines.Push(line)
		}
		whole.Push(doc)
		if a, b := lines.Committable(), whole.Committable(); a != b || a != doc {
			t.Errorf("committed %q in lines and %q in one piece, want all of it", a, b)
		}
	}
}

// A long reply must not take longer per token than a short one. Slow alone may
// be a busy machine, so a slow run is compared with one of half the length.
func TestStreamRendererIsLinear(t *testing.T) {
	stream := func(tokens int) time.Duration {
		started := time.Now()
		var r StreamRenderer
		for range tokens {
			r.Push("*word* ")
			_ = r.Committable()
		}
		return time.Since(started)
	}
	for range 3 {
		took := stream(200_000)
		if took < time.Second || took < 3*stream(100_000) {
			return
		}
	}
	t.Error("streaming a line takes more than linear time")
}

// checkStream streams doc in chunks of n bytes and checks that text is only
// ever added to what is committed.
func checkStream(t *testing.T, doc string, n int) {
	t.Helper()
	var r StreamRenderer
	sent := ""
	for rest := doc; rest != ""; {
		chunk := rest[:min(n, len(rest))]
		rest = rest[len(chunk):]
		r.Push(chunk)
		got := r.Committable()
		if !strings.HasPrefix(got, sent) {
			t.Fatalf("committed %q, then %q", sent, got)
		}
		sent = got
		_ = r.Render()
	}
	var whole StreamRenderer
	whole.Push(doc)
	if a, b := r.Committable(), whole.Committable(); a != b && !strings.HasPrefix(a, b) {
		t.Errorf("committed %q in chunks and %q at once", a, b)
	}
	r.Finish()
	if got := r.Committable(); got != doc {
		t.Errorf("Committable after Finish = %q, want %q", got, doc)
	}
}
