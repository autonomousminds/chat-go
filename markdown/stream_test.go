package markdown

import (
	"strings"
	"testing"
)

func TestCommittableHoldsTablesUntilTheirSeparator(t *testing.T) {
	tests := []struct {
		pushed string
		want   string
	}{
		{"Hello **wor", "Hello **wor"},
		{"Intro\n|", "Intro\n"},
		{"Intro\n| a | b |", "Intro\n"},
		{"Intro\n| a | b |\n", "Intro\n"},
		{"Intro\n| a | b |\n|---|---|\n", "Intro\n| a | b |\n|---|---|\n"},
		{"| a |\nnot a row\n", "| a |\nnot a row\n"},
	}
	for _, tt := range tests {
		var r StreamRenderer
		r.Push(tt.pushed)
		if got := r.Committable(); got != tt.want {
			t.Errorf("Committable after %q = %q, want %q", tt.pushed, got, tt.want)
		}
	}
}

func TestCommittableOnlyGrows(t *testing.T) {
	docs := []string{
		"Intro\n\n| a | b |\n|---|---|\n| 1 | 2 |\n\nAfter **bold** text\n",
		"```go\n| x |\n```\n| a |\nplain\n",
		"| a |\n| b |\n| c\nend",
	}
	for _, doc := range docs {
		var r StreamRenderer
		prev := ""
		for _, c := range doc {
			r.Push(string(c))
			got := r.Committable()
			if !strings.HasPrefix(got, prev) {
				t.Fatalf("Committable went from %q to %q", prev, got)
			}
			prev = got
		}
		r.Finish()
		if got := r.Committable(); got != doc {
			t.Errorf("Committable after Finish = %q, want %q", got, doc)
		}
	}
}
