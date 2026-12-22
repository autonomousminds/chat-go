package meta

import "testing"

func TestIsWebURL(t *testing.T) {
	for u, want := range map[string]bool{"https://x.dev": true, "HTTP://x.dev": true, "mailto:a@x.dev": false, "x.dev": false, "": false} {
		if got := IsWebURL(u); got != want {
			t.Errorf("IsWebURL(%q) = %v", u, got)
		}
	}
}

func TestOverflow(t *testing.T) {
	for _, tt := range []struct {
		texts, shown []string
		want         string
	}{
		{[]string{"Title", "", "Body"}, []string{"Title", "Body"}, ""},
		{[]string{"Title", "A long body"}, []string{"Title", "A long…"}, "Title\nA long body"},
		{[]string{"Title", "", "Body"}, []string{"Title"}, "Title\nBody"},
		{nil, []string{"Menu"}, ""},
	} {
		if got := Overflow(tt.texts, tt.shown); got != tt.want {
			t.Errorf("Overflow(%q, %q) = %q, want %q", tt.texts, tt.shown, got, tt.want)
		}
	}
}
