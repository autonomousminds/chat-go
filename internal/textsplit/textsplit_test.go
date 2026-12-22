package textsplit

import (
	"slices"
	"strings"
	"testing"
	"unicode/utf16"
	"unicode/utf8"
)

func TestUTF16(t *testing.T) {
	tests := []struct {
		name, text string
		limit      int
		want       []string
	}{
		{"empty", "", 5, []string{""}},
		{"fits", "hello", 5, []string{"hello"}},
		{"paragraph before line", "aaaaaa\n\nbb\ncc", 11, []string{"aaaaaa", "bb\ncc"}},
		{"line before space", "aaaaaa\nb c dddd", 12, []string{"aaaaaa", "b c dddd"}},
		{"space", "hello big world", 11, []string{"hello big", "world"}},
		{"break right at the limit", "hello world", 5, []string{"hello", "world"}},
		{"early break ignored", "a\nbbbbbbbbbbbb", 8, []string{"a\nbbbbbb", "bbbbbb"}},
		{"long word", "abcdefgh", 3, []string{"abc", "def", "gh"}},
		{"surrogate pair kept", "a🙂🙂", 2, []string{"a", "🙂", "🙂"}},
		{"character over the limit", "🙂🙂", 1, []string{"🙂", "🙂"}},
		{"early space before a word that fits", "a https://x.y", 11, []string{"a", "https://x.y"}},
		{"indentation kept", "if x {\n\n\treturn\n}", 9, []string{"if x {", "\treturn\n}"}},
		{"leading space", "      abcdef", 6, []string{"abcdef"}},
	}
	for _, tt := range tests {
		if got := UTF16(tt.text, tt.limit); !slices.Equal(got, tt.want) {
			t.Errorf("%s: UTF16(%q, %d) = %q, want %q", tt.name, tt.text, tt.limit, got, tt.want)
		}
	}
}

func TestBytesCountsBytes(t *testing.T) {
	if got, want := Bytes("ééé éé", 7), []string{"ééé", "éé"}; !slices.Equal(got, want) {
		t.Errorf("Bytes = %q, want %q", got, want)
	}
}

func FuzzSplit(f *testing.F) {
	f.Add("one two\n\nthree 🙂 four", 5)
	f.Fuzz(func(t *testing.T, text string, limit int) {
		if limit < 4 || limit > 1<<16 || !utf8.ValidString(text) {
			t.Skip() // every character fits in 4 units
		}
		check := func(pieces []string, size func(string) int) {
			if got, want := squash(strings.Join(pieces, "")), squash(text); got != want {
				t.Fatalf("pieces hold %q, want %q", got, want)
			}
			for _, p := range pieces {
				if size(p) > limit {
					t.Fatalf("piece %q is over %d", p, limit)
				}
			}
		}
		check(UTF16(text, limit), func(s string) int { return len(utf16.Encode([]rune(s))) })
		check(Bytes(text, limit), func(s string) int { return len(s) })
	})
}

// squash removes the whitespace splitting may drop.
func squash(s string) string { return strings.Join(strings.Fields(s), "") }
