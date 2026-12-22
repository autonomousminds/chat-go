package telegram

import (
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/autonomousminds/chat-go/internal/utf16"
	"github.com/autonomousminds/chat-go/markdown"
)

func TestParseMessage(t *testing.T) {
	entity := func(typ string, offset, length int) MessageEntity {
		return MessageEntity{Type: typ, Offset: offset, Length: length, URL: "https://d.io/a_b"}
	}
	tests := []struct {
		text     string
		entities []MessageEntity
		want     string
	}{
		{"hi *there*", []MessageEntity{entity("bold", 0, 2)}, `**hi** \*there\*`},
		{"a b c", []MessageEntity{entity("bold", 0, 5), entity("italic", 2, 1)}, "**a *b* c**"},
		{"same", []MessageEntity{entity("bold", 0, 4), entity("bold", 0, 4), entity("italic", 0, 4)}, "***same***"},
		{" spaced ", []MessageEntity{entity("bold", 0, 8)}, "**spaced**"},
		{"one\n\ntwo", []MessageEntity{entity("bold", 0, 8)}, "**one**\n\n**two**"},
		{"see it", []MessageEntity{entity("text_link", 4, 2)}, "see [it](https://d.io/a_b)"},
		{"see x.dev, a@x.dev", []MessageEntity{entity("url", 4, 5), entity("email", 11, 7)}, "see [x.dev](http://x.dev), <a@x.dev>"},
		{"see x.dev:80/a", []MessageEntity{entity("url", 4, 10)}, "see [x.dev:80/a](http://x.dev:80/a)"},
		{"run a_b now", []MessageEntity{entity("code", 4, 3), entity("underline", 0, 11)}, "run `a_b` now"},
		{"run:   x  now", []MessageEntity{entity("code", 5, 4)}, "run: `   x  ` now"},
		{" x", []MessageEntity{entity("code", 0, 2)}, "` x`"},
		{"run\nx := 1\nnow", []MessageEntity{{Type: "pre", Offset: 4, Length: 6, Language: "go"}}, "run\n\n```go\nx := 1\n```\n\nnow"},
		{"a\nwise\n\nwords\nb", []MessageEntity{entity("blockquote", 2, 11), entity("italic", 2, 4)}, "a\n\n> *wise*\n>\n> words\n\nb"},
		{"😀 hi", []MessageEntity{entity("bold", 3, 2)}, "😀 **hi**"},
		{"out", []MessageEntity{entity("bold", -5, 90), entity("bold", 90, 5), entity("bold", 2, -1)}, "**out**"},
		{"", nil, ""},
	}
	for _, tt := range tests {
		if got := strings.TrimSpace(markdown.String(ParseMessage(tt.text, tt.entities))); got != tt.want {
			t.Errorf("%q with %v became\n%q, want\n%q", tt.text, tt.entities, got, tt.want)
		}
	}
}

// TestTypedMarksAreText formats random stretches of text full of marks that
// Telegram shows as typed, and reads the tree back as Markdown.
func TestTypedMarksAreText(t *testing.T) {
	fragments := []string{"word", "__init__", "*a*", "&amp;", "[x](y)", "<b>", "\\", "`", "2.", "- a", "# a", "> a", "---", "===", "| a |", "|-|", "请", "：", "!", " ", "\n", "\n\n", "    ", "😀"}
	types := []string{"bold", "italic", "strikethrough", "text_link", "blockquote", "code", "pre"}
	words := func(root *markdown.Root) string { return strings.Join(strings.Fields(markdown.PlainText(root)), "") }
	r := rand.New(rand.NewPCG(5, 6))
	for range 20000 {
		text := ""
		for range 1 + r.IntN(8) {
			text += fragments[r.IntN(len(fragments))]
		}
		var entities []MessageEntity
		from, to := 0, utf16.Len(text)
		for _, i := range slices.Sorted(slices.Values(r.Perm(len(types))[:r.IntN(4)])) {
			from += r.IntN(to - from + 1)
			to = from + r.IntN(to-from+1)
			entities = append(entities, MessageEntity{Type: types[i], Offset: from, Length: to - from, URL: "https://d.io"})
		}
		root := ParseMessage(text, entities)
		want := strings.Join(strings.Fields(text), "")
		if got := words(root); got != want {
			t.Fatalf("%q with %v reads %q", text, entities, got)
		}
		md := markdown.String(root)
		if got := words(markdown.Parse(md)); got != want {
			t.Fatalf("%q with %v became %q, which reads %q", text, entities, md, got)
		}
	}
}
