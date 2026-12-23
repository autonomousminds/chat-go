package telegram

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"slices"
	"strings"
	"testing"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/internal/utf16"
	"github.com/autonomousminds/chat-go/markdown"
)

func TestRenderedMarkdownShowsAsWritten(t *testing.T) {
	bold := func(s string) v2Entity { return v2Entity{"bold", s} }
	italic := func(s string) v2Entity { return v2Entity{"italic", s} }
	tests := []struct {
		name, in, text string
		entities       []v2Entity
	}{
		{"bold heading", "# **Title**", "Title", []v2Entity{bold("Title")}},
		{"bold in a heading", "# A **b** c", "A b c", []v2Entity{bold("A b c")}},
		{"bold in bold", "**a **b** c**", "a b c", []v2Entity{bold("a b c")}},
		{"italics side by side", "*a*_b_", "ab", []v2Entity{italic("a"), italic("b")}},
		{"quote in a list", "- > quoted", "- > quoted", nil},
		{"quote after text in a list", "- a\n  > b", "- a\nb", []v2Entity{{"blockquote", "b"}}},
		{"quote in a quote", "> a\n>\n> > b", "a\n> b", []v2Entity{{"blockquote", "a\n> b"}}},
		{"code in a quote", "> ```\n> a\n> b\n> ```", "a\nb", []v2Entity{{"code", "a"}, {"code", "b"}, {"blockquote", "a\nb"}}},
		{"nested list", "1. a\n   - b\n     - c\n2. d", "1. a\n  - b\n    - c\n2. d", nil},
		{"image without a description", "![](https://x.com/a.png)", "https://x.com/a.png", []v2Entity{{"link", "https://x.com/a.png"}}},
		{"email link", "[Write to **us**](mailto:hi@x.com)", "Write to us (mailto:hi@x.com)", []v2Entity{bold("us")}},
		{"email address", "Write to <hi@x.com>", "Write to hi@x.com", nil},
		{"phone link", "[Call](tel:+4912)", "Call (tel:+4912)", nil},
		{"Telegram link", "[us](tg://user?id=1)", "us", []v2Entity{{"link", "us"}}},
		{"link to a port", "[a](x.dev:80/a)", "a", []v2Entity{{"link", "a"}}},
		{"link with a blank label", "[ ](https://x.com)", "https://x.com", []v2Entity{{"link", "https://x.com"}}},
		{"italics around nothing", "**b** *![](data:x)* c", "b  c", []v2Entity{bold("b")}},
		{"task list", "- [x] a\n- [ ] b", "- [x] a\n- [ ] b", nil},
		{"backtick in a language", "~~~a`b\nx\n~~~", "x\n", []v2Entity{{"pre", "x\n"}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out := RenderMarkdown(markdown.Parse(tt.in))
			text, entities, err := parseV2(out)
			if err != nil || text != tt.text || !slices.Equal(entities, tt.entities) {
				t.Errorf("%q shows %q with %v, %v; want %q with %v", out, text, entities, err, tt.text, tt.entities)
			}
		})
	}
}

func TestLongFormattedTextIsKept(t *testing.T) {
	letters := strings.Repeat("a", 1023)
	for _, tt := range []struct {
		name, in string
		shown    int // the least characters still shown
	}{
		{"fits without its marks", "*" + letters + "*", 1023},
		{"fits without its escapes", strings.Repeat(`\.`, 1000), 1000},
		{"bold over the limit", "*" + letters + letters + "*", 1000},
		{"code over the limit", "```go\n" + letters + letters + "\n```", 1000},
		{"nested over the limit", "*_" + letters + letters + "_*", 1000},
	} {
		shown, _, err := parseV2(truncate(tt.in, CaptionLimit, modeMarkdownV2))
		if n := len(shown); err != nil || n < tt.shown || n > CaptionLimit {
			t.Errorf("%s: %d characters, error %v", tt.name, n, err)
		}
	}
}

// TestTelegramCanParseAnyMarkdown renders random Markdown, whole and cut at
// every length.
func TestTelegramCanParseAnyMarkdown(t *testing.T) {
	fragments := []string{"*", "**", "***", "_", "~~", "~", "`", "```\n", "a", "word", " ", "  ", "\n", "\n\n", "> ", "- ", "1. ", "# ",
		"[", "](https://x.com/a_b)", "\\", "|", "| a | b |\n|-|-|\n", "é", "😀", "!", "<b>", "(", ")"}
	r := rand.New(rand.NewPCG(1, 2))
	for range 20000 {
		src := ""
		for range 1 + r.IntN(14) {
			src += fragments[r.IntN(len(fragments))]
		}
		out := RenderMarkdown(markdown.Parse(src))
		if _, _, err := parseV2(out); err != nil {
			t.Fatalf("%q renders as %q: %v", src, out, err)
		}
		for limit := 8; limit < len(out); limit++ {
			if closed := closeMarkdownV2(utf16.Prefix(out, limit)); second(parseV2(closed)) != nil {
				t.Fatalf("%q cut to %d is closed as %q", out, limit, closed)
			}
			cut := truncate(out, limit, modeMarkdownV2)
			if shown, _, err := parseV2(cut); err != nil || utf16.Len(shown) > limit {
				t.Fatalf("%q cut to %d is %q: %v", out, limit, cut, err)
			}
		}
	}
}

func TestFilesAreSentWithTheTextAsCaption(t *testing.T) {
	b := newTestBot(t, Config{})
	m := chat.Markdown("**Report**")
	m.Files = []chat.FileUpload{{Data: []byte("a")}}
	sent, err := b.adapter.PostMessage(t.Context(), "telegram:-100:42", m)
	if err != nil {
		t.Fatal(err)
	}
	if c := b.api.callsTo("sendDocument")[0]; c.JSON["caption"] != "*Report*" || c.JSON["message_thread_id"] != float64(42) || c.Files["document"] == "" {
		t.Errorf("sent %+v", c)
	}
	if sent.ThreadID != "telegram:-100:42" {
		t.Errorf("thread %q", sent.ThreadID)
	}
	m.Files = append(m.Files, chat.FileUpload{Filename: "b.txt", Data: []byte("b")})
	if _, err := b.adapter.PostMessage(t.Context(), "telegram:-100", m); err != nil {
		t.Fatal(err)
	}
	if c := b.api.callsTo("sendMediaGroup")[0]; len(c.Files) != 2 {
		t.Errorf("album %+v", c)
	}
}

func TestEditingAMessageWithAFileEditsItsCaption(t *testing.T) {
	for _, rich := range []bool{true, false} {
		b := newTestBot(t, Config{})
		b.api.richOK = rich
		m := chat.Markdown("Working")
		m.Files = []chat.FileUpload{{Filename: "a.txt", Data: []byte("a")}}
		sent, err := b.adapter.PostMessage(t.Context(), "telegram:-100", m)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := b.adapter.EditMessage(t.Context(), sent.ThreadID, sent.ID, chat.Markdown("**Done**")); err != nil {
			t.Fatal(err)
		}
		if edits := b.api.callsTo("editMessageCaption"); len(edits) != 1 || edits[0].JSON["caption"] != "*Done*" {
			t.Errorf("caption edits %v", edits)
		}
	}
}

func TestACaptionCutShortEndsBeforeAURL(t *testing.T) {
	b := newTestBot(t, Config{})
	b.adapter.richOff.Store(true)
	m := chat.Text("Working")
	m.Files = []chat.FileUpload{{Filename: "a.txt", Data: []byte("a")}}
	sent, err := b.adapter.PostMessage(t.Context(), "telegram:-100", m)
	if err != nil {
		t.Fatal(err)
	}
	b.api.failOnce("editMessageCaption", http.StatusBadRequest, "Bad Request: can't parse entities")
	long := strings.Repeat("a", CaptionLimit-20) + " https://example.com/a/long/address/that/is/cut"
	if _, err := b.adapter.EditMessage(t.Context(), sent.ThreadID, sent.ID, chat.Markdown(long)); err != nil {
		t.Fatal(err)
	}
	edits := b.api.callsTo("editMessageCaption")
	if got, want := edits[len(edits)-1].JSON["caption"], strings.Repeat("a", CaptionLimit-20)+"..."; got != want {
		t.Errorf("caption ends %q", got.(string)[CaptionLimit-25:])
	}
}

// The text after a table matters more than the addresses of its links.
func TestTableAddressesDoNotCutTheText(t *testing.T) {
	message := func(limit int) chat.PostableMessage {
		return chat.Markdown("| A |\n|---|\n| [b](https://x.dev/" + strings.Repeat("a", 200) + ") |\n\n" + strings.Repeat("c", limit-200) + "\n\nend")
	}
	check := func(t *testing.T, text any) {
		t.Helper()
		if s, _ := text.(string); !strings.HasSuffix(s, "end") || strings.Contains(s, "[1") || strings.Contains(s, `\[1`) {
			t.Errorf("sent %q", s)
		}
	}
	newBot := func(t *testing.T) *testBot {
		b := newTestBot(t, Config{})
		b.adapter.richOff.Store(true)
		return b
	}
	withFile := func(m chat.PostableMessage) chat.PostableMessage {
		m.Files = []chat.FileUpload{{Filename: "a.txt", Data: []byte("a")}}
		return m
	}
	t.Run("message", func(t *testing.T) {
		b := newBot(t)
		if _, err := b.adapter.PostMessage(t.Context(), "telegram:-100", message(MessageLimit)); err != nil {
			t.Fatal(err)
		}
		check(t, b.api.callsTo("sendMessage")[0].JSON["text"])
	})
	t.Run("caption", func(t *testing.T) {
		b := newBot(t)
		if _, err := b.adapter.PostMessage(t.Context(), "telegram:-100", withFile(message(CaptionLimit))); err != nil {
			t.Fatal(err)
		}
		check(t, b.api.callsTo("sendDocument")[0].JSON["caption"])
	})
	t.Run("edited caption", func(t *testing.T) {
		b := newBot(t)
		sent, err := b.adapter.PostMessage(t.Context(), "telegram:-100", withFile(chat.Markdown("Working")))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := b.adapter.EditMessage(t.Context(), sent.ThreadID, sent.ID, message(CaptionLimit)); err != nil {
			t.Fatal(err)
		}
		check(t, b.api.callsTo("editMessageCaption")[0].JSON["caption"])
	})
	t.Run("draft", func(t *testing.T) {
		d := &draft{a: newBot(t).adapter}
		check(t, d.markdownV2(string(message(MessageLimit).Body.(chat.MarkdownBody))))
	})
	t.Run("split", func(t *testing.T) {
		b := newTestBot(t, Config{LongMessages: LongMessagesSplit})
		b.adapter.richOff.Store(true)
		if _, err := b.adapter.PostMessage(t.Context(), "telegram:-100", message(MessageLimit)); err != nil {
			t.Fatal(err)
		}
		var all strings.Builder
		for _, c := range b.api.callsTo("sendMessage") {
			all.WriteString(c.JSON["text"].(string))
		}
		if s := all.String(); !strings.HasSuffix(s, "end") || !strings.Contains(s, "x\\.dev") {
			t.Errorf("sent %q", s)
		}
	})
}

func TestEditsRefuseFiles(t *testing.T) {
	b := newTestBot(t, Config{})
	m := chat.Text("new")
	m.Files = []chat.FileUpload{{Filename: "a.txt", Data: []byte("a")}}
	if _, err := b.adapter.EditMessage(t.Context(), "telegram:-100", "-100:1", m); !errors.Is(err, chat.ErrNotSupported) {
		t.Errorf("error %v", err)
	}
}

func TestAPressOnAnOldMessageStaysInItsTopic(t *testing.T) {
	b := newTestBot(t, Config{})
	sent, err := b.adapter.PostMessage(t.Context(), "telegram:-100:42", chat.Text("Pick"))
	if err != nil {
		t.Fatal(err)
	}
	var thread string
	b.chat.OnAction("x", func(_ context.Context, e *chat.ActionEvent) error { thread = e.ThreadID; return nil })
	b.mustPost([]byte(`{"update_id":1,"callback_query":{"id":"q","from":{"id":5,"first_name":"A"},"data":"x","message":{"message_id":1,"date":0,"chat":{"id":-100,"type":"supergroup"}}}}`))
	if thread != sent.ThreadID {
		t.Errorf("action in %q, want %q", thread, sent.ThreadID)
	}
}

func second(_ string, _ []v2Entity, err error) error { return err }

// v2Entity is an entity parseV2 found, by the text it covers.
type v2Entity struct{ kind, text string }

// parseV2 reads MarkdownV2 as the Bot API does, and refuses what it
// refuses. It returns the text without markup and its entities.
func parseV2(s string) (string, []v2Entity, error) {
	type open struct {
		kind string
		at   int
	}
	var out strings.Builder
	var stack []open
	var found []v2Entity
	top := func() string {
		if len(stack) == 0 {
			return ""
		}
		return stack[len(stack)-1].kind
	}
	end := func() {
		o := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if text := out.String()[o.at:]; text != "" {
			found = append(found, v2Entity{o.kind, text})
		}
	}
	lineStart := true
	inQuote := func() bool { return len(stack) > 0 && stack[0].kind == "blockquote" }
	for i := 0; i < len(s); i++ {
		c := s[i]
		rest := s[i:]
		if c == '\\' && i+1 < len(s) && s[i+1] <= 126 {
			i++
			out.WriteByte(s[i])
			lineStart = false
			continue
		}
		if top() == "code" || top() == "pre" {
			switch {
			case c != '`':
				out.WriteByte(c)
			case top() == "code":
				end()
			case strings.HasPrefix(rest, "```"):
				i += 2
				end()
			default:
				return "", nil, errors.New("can't parse entities: unexpected ` in pre")
			}
			lineStart = false
			continue
		}
		if c == '\n' {
			if inQuote() && !strings.HasPrefix(rest, "\n>") {
				if top() != "blockquote" {
					return "", nil, fmt.Errorf("can't parse entities: can't find end of %s", top())
				}
				end()
			}
			out.WriteByte(c)
			lineStart = true
			continue
		}
		start := lineStart
		lineStart = false
		if !strings.ContainsRune("_*[]()~`>#+-=|{}.!", rune(c)) {
			out.WriteByte(c)
			continue
		}
		toggle := func(kind string) {
			if top() == kind {
				end()
			} else {
				stack = append(stack, open{kind, out.Len()})
			}
		}
		switch {
		case c == '>' && start:
			if !inQuote() {
				if len(stack) > 0 {
					return "", nil, errors.New("can't parse entities: blockquote inside an entity")
				}
				stack = append(stack, open{"blockquote", out.Len()})
			}
		case strings.HasPrefix(rest, "__"):
			i++
			toggle("underline")
		case c == '_':
			toggle("italic")
		case c == '*':
			toggle("bold")
		case c == '~':
			toggle("strikethrough")
		case strings.HasPrefix(rest, "||"):
			i++
			toggle("spoiler")
		case strings.HasPrefix(rest, "```"):
			i += 2
			if nl := strings.IndexAny(s[i+1:], " \n`"); nl >= 0 && s[i+1+nl] == '\n' {
				i += nl + 1
			}
			stack = append(stack, open{"pre", out.Len()})
		case c == '`':
			stack = append(stack, open{"code", out.Len()})
		case c == '[':
			stack = append(stack, open{"link", out.Len()})
		case c == ']' && top() == "link":
			end()
			if i+1 < len(s) && s[i+1] == '(' {
				i += 2
				for ; i < len(s) && s[i] != ')'; i++ {
					if s[i] == '\\' {
						i++
					}
				}
				if i >= len(s) {
					return "", nil, errors.New("can't parse entities: can't find end of a URL")
				}
			}
		default:
			return "", nil, fmt.Errorf("can't parse entities: character %q is reserved and must be escaped", string(c))
		}
	}
	if top() == "blockquote" {
		end()
	}
	if len(stack) > 0 {
		return "", nil, fmt.Errorf("can't parse entities: can't find end of %s", top())
	}
	return out.String(), found, nil
}
