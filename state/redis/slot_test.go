package redis

import (
	"slices"
	"testing"
)

// Redis Cluster refuses a script whose keys are in different hash slots, which
// their tags decide.
func TestNotesShareTheSlotOfTheirKey(t *testing.T) {
	s := &Store{prefix: "p"}
	tests := []struct {
		key  string
		want []string
	}{
		{"p:queue:1", []string{"p:queue:1", "p:note:{p:queue:1}:n"}},
		{"p:queue:{team}:1", []string{"p:queue:{team}:1", "p:note:p:queue:{team}:1:n"}},
		{"p:queue:a}b", []string{"p:queue:a}b"}}, // no name would do
	}
	for _, tt := range tests {
		if got := s.withNote(tt.key, "note", "n"); !slices.Equal(got, tt.want) {
			t.Errorf("withNote(%q) = %q, want %q", tt.key, got, tt.want)
		}
	}
	for key, want := range map[string]string{"a": "a", "a{b}c": "b", "a{}b": "a{}b", "a{b": "a{b", "a}b{c}": "c", "{a}{b}": "a"} {
		if got := hashTag(key); got != want {
			t.Errorf("hashTag(%q) = %q, want %q", key, got, want)
		}
	}
}
