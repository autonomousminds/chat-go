package utf16

import "testing"

func TestTruncate(t *testing.T) {
	tests := []struct {
		s    string
		n    int
		want string
	}{
		{"hello", 5, "hello"},
		{"hello!", 5, "hell…"},
		{"👍👍👍", 4, "👍…"}, // a surrogate pair is never split
		{"a👍b", 3, "a…"},
		{"abc", 0, ""},
	}
	for _, tt := range tests {
		if got := Truncate(tt.s, tt.n); got != tt.want {
			t.Errorf("Truncate(%q, %d) = %q, want %q", tt.s, tt.n, got, tt.want)
		}
	}
	if Len("a👍") != 3 {
		t.Errorf("Len = %d", Len("a👍"))
	}
}
