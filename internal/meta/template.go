package meta

import (
	"slices"
	"strings"
)

// Overflow returns the texts of a card, a line each, when a template that
// shows only the texts in shown would leave out or cut one of them, and ""
// when it shows them all. The adapters send it before the template.
func Overflow(texts, shown []string) string {
	texts = slices.DeleteFunc(texts, func(s string) bool { return s == "" })
	for _, s := range texts {
		if !slices.Contains(shown, s) {
			return strings.Join(texts, "\n")
		}
	}
	return ""
}
