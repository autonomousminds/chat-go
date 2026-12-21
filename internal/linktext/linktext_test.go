package linktext

import (
	"strings"
	"testing"
)

func TestTruncateBytes(t *testing.T) {
	r := strings.Repeat
	tests := []struct {
		name string
		in   string
		n    int
		want string
	}{
		{"fits", "See the docs (https://x.dev/guide)", 34, "See the docs (https://x.dev/guide)"},
		{"plain text", "abcdefghij", 8, "abcde..."},
		{"character boundary", r("🌎", 5), 14, "🌎🌎..."},
		{"ordinary word", "An extraordinarily long word", 12, "An extrao..."},
		{"split parenthesized URL", "Read the docs (https://x.dev/guide/getting-started) today", 40, "Read the docs..."},
		{"split bare URL", "Go to https://x.dev/guide/getting-started today", 30, "Go to..."},
		{"split www URL", "Go to www.x.dev/guide/getting-started", 30, "Go to..."},
		{"cut inside the scheme", "Go to https://x.dev/guide today", 11, "Go to..."},
		{"mailto destination", "Write us (mailto:a-long-address@x.dev) soon", 30, "Write us..."},
		{"tel destination", "Call us (tel:+15550100) today", 20, "Call us..."},
		{"sms destination", "Text (sms:+15550100?body=hello-there) now", 20, "Text..."},
		{"protocol-relative destination", "Get it (//cdn.x.dev/assets/app.js) now", 20, "Get it..."},
		{"uppercase URL", "Go to HTTPS://X.DEV/GUIDE/GETTING-STARTED today", 30, "Go to..."},
		{"uppercase www", "Go to WWW.X.DEV/GUIDE/GETTING-STARTED", 30, "Go to..."},
		{"uppercase mailto", "Write us (MAILTO:A-LONG-ADDRESS@X.DEV) soon", 30, "Write us..."},
		{"cut after a whole URL", "Go to https://x.dev/guide and then read every page of it", 40, "Go to https://x.dev/guide and then re..."},
		{"cut right after a whole URL", "Go to https://x.dev/guide and then read every page of it", 28, "Go to https://x.dev/guide..."},
		{"cut in punctuation after a URL", "Read the docs (https://x.dev/guide), then continue reading", 38, "Read the docs (https://x.dev/guide)..."},
		{"cut before the closing parenthesis", "Read the docs (https://x.dev/guide), then continue reading", 37, "Read the docs (https://x.dev/guide..."},
		{"URL's own parenthesis split", "See https://x.dev/wiki/Foo_(bar) for more", 34, "See..."},
		{"URL's own parenthesis kept", "See https://x.dev/wiki/Foo_(bar) for more", 35, "See https://x.dev/wiki/Foo_(bar)..."},
		{"unspaced text after a URL", "文档 (https://x.dev/guide)请看" + r("文", 20), 50, "文档 (https://x.dev/guide)请看文文文文..."},
		{"unspaced text before a URL", "文档\n" + r("文", 20) + "https://x.dev/guide", 30, "文档\n" + r("文", 6) + "..."},
		{"only the URL dropped", r("文", 5) + "https://x.dev/guide/getting-started", 30, r("文", 5) + "..."},
		{"URL inside a word, cut before it", `Config: {"items":[1,2,3],"url":"https://x.dev/a/b/c"}`, 30, `Config: {"items":[1,2,3],"u...`},
		{"URL inside a word, cut in it", `Config: {"items":[1,2,3],"url":"https://x.dev/a/b/c"}`, 45, `Config: {"items":[1,2,3],"url":"...`},
		{"URL after a digit", "Step 1.https://x.dev/guide/getting-started today", 30, "Step 1...."},
		{"www after punctuation", "文档.www.x.dev/guide/getting-started", 20, "文档...."},
		{"mailto after CJK", "文档mailto:a-long-address@x.dev", 20, "文档..."},
		{"bare mailto", "Go to mailto:a-long-address@x.dev now", 20, "Go to..."},
		{"non-ASCII destination", "the wiki (https://zh.wikipedia.org/wiki/文文文文/page) tail", 50, "the wiki..."},
		{"non-ASCII destination fits", "the wiki (https://zh.wikipedia.org/wiki/文文文文/page) tail", 63, "the wiki (https://zh.wikipedia.org/wiki/文文文文/page) tail"},
		{"text right after a destination", "macOS (https://x.dev/mac)/Linux (https://x.dev/linux) tail", 30, "macOS (https://x.dev/mac)/L..."},
		{"URL's own bracket split", "Go to https://x.dev/items[12] and more", 31, "Go to..."},
		{"URL's own bracket kept", "Go to https://x.dev/items[12] and more", 32, "Go to https://x.dev/items[12]..."},
		{"URL's own brace", "Go to https://x.dev/users/{id} and more", 32, "Go to..."},
		{"quote ends a URL", `Config: {"url":"https://x.dev/a","items":[1,1,1,1,1,1]}`, 34, `Config: {"url":"https://x.dev/a...`},
		{"angle bracket ends a URL", "Hi https://x.dev/guide<b>bold</b> end", 25, "Hi https://x.dev/guide..."},
		{"autolink", "Go to <https://x.dev/guide> now", 29, "Go to <https://x.dev/guide..."},
		{"cut right before a destination", "Read the docs (https://x.dev/guide/getting-started) today", 18, "Read the docs..."},
		{"cut right before a bare URL", "Go to https://x.dev/guide today", 9, "Go to ..."},
		{"any scheme in a destination", "Meet (geo:37.7749,-122.4194,more-detail) there", 20, "Meet..."},
		{"destination's own parenthesis split", "the page (https://x.dev/wiki/Foo_(bar)) tail", 40, "the page..."},
		{"destination's own parenthesis kept", "the page (https://x.dev/wiki/Foo_(bar)) tail", 41, "the page (https://x.dev/wiki/Foo_(bar)..."},
		{"word with a colon", "Stay at hotel:grand-plaza-downtown tonight", 20, "Stay at hotel:gra..."},
		{"spaced label in parentheses", "See (Note: some long text)", 10, "See (No..."},
		{"npm word", "Run npm:install-everything-now please", 20, "Run npm:install-e..."},
		{"bytes in front of a URL", r("é", 10) + " docs (https://x.dev/guide)", 40, r("é", 10) + " docs..."},
		{"URL with nothing in front", "https://x.dev/" + r("a", 40), 20, "https://x.dev/aaa..."},
	}
	for _, mark := range []string{".", ",", ";", ":", "!", "?", "'", ")", "]", "}"} {
		tests = append(tests, struct {
			name string
			in   string
			n    int
			want string
		}{"closing " + mark, "Go to https://x.dev/guide" + mark + " Next step", 28, "Go to https://x.dev/guide..."})
	}
	list := "Summary " + r("k:1,", 300)
	tests = append(tests, struct {
		name string
		in   string
		n    int
		want string
	}{"colon list", list, 1000, list[:997] + "..."})

	for _, tt := range tests {
		if got := TruncateBytes(tt.in, tt.n); got != tt.want {
			t.Errorf("%s: TruncateBytes(%q, %d)\n got %q\nwant %q", tt.name, tt.in, tt.n, got, tt.want)
		} else if len(got) > tt.n {
			t.Errorf("%s: %d bytes, limit %d", tt.name, len(got), tt.n)
		}
	}
}

func TestTruncateUTF16(t *testing.T) {
	r := strings.Repeat
	tests := []struct {
		name string
		in   string
		n    int
		want string
	}{
		{"fits", "See the docs (https://x.dev/guide)", 34, "See the docs (https://x.dev/guide)"},
		{"plain text", r("x", 81), 80, r("x", 79) + "…"},
		{"characters, not bytes", r("é", 10), 10, r("é", 10)},
		{"characters cut", r("é", 11), 10, r("é", 9) + "…"},
		{"surrogate pair", r("x", 78) + "🌎🌎", 80, r("x", 78) + "…"},
		{"split URL", "Read the docs (https://x.dev/guide/getting-started) today", 40, "Read the docs…"},
		{"URL with nothing in front", "https://x.dev/" + r("a", 40), 20, "https://x.dev/aaaaa…"},
		{"zero", "abc", 0, ""},
		{"one", "abc", 1, "…"},
	}
	for _, tt := range tests {
		if got := TruncateUTF16(tt.in, tt.n); got != tt.want {
			t.Errorf("%s: got %q, want %q", tt.name, got, tt.want)
		}
	}
}

// Long words that look almost like URLs must not make truncation slow.
func TestTruncateLongWords(t *testing.T) {
	r := strings.Repeat
	for name, text := range map[string]string{
		"one long word":                  r("a", 200_000),
		"dotted letters":                 r("a.", 100_000),
		"letters and colons":             r("a:", 100_000),
		"a repeated scheme name":         r("http", 50_000),
		"a repeated www. prefix":         r("www.", 50_000),
		"unclosed parenthesized schemes": r("(a:", 66_667),
		"letters that end in ://":        r("a", 200_000) + "://",
	} {
		if got := TruncateBytes(text, 1000); got != text[:997]+"..." {
			t.Errorf("%s: TruncateBytes = %q…", name, got[:min(20, len(got))])
		}
		if got := TruncateUTF16(text, 640); got != text[:639]+"…" {
			t.Errorf("%s: TruncateUTF16 = %q…", name, got[:min(20, len(got))])
		}
	}
}
