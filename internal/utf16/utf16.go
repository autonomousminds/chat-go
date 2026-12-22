// Package utf16 measures and cuts text in UTF-16 code units, the unit in
// which platform APIs written in JavaScript or Java, such as WhatsApp's and
// Twilio's, count message lengths.
package utf16

// Len returns the length of s in UTF-16 code units.
func Len(s string) int {
	n := 0
	for _, r := range s {
		n += width(r)
	}
	return n
}

// Prefix returns the longest prefix of s of at most n code units, never
// splitting a character.
func Prefix(s string, n int) string {
	units := 0
	for i, r := range s {
		if units+width(r) > n {
			return s[:i]
		}
		units += width(r)
	}
	return s
}

// Truncate cuts s to at most n code units, ending it with "…" when it was
// cut.
func Truncate(s string, n int) string {
	if Len(s) <= n {
		return s
	}
	if n < 1 {
		return ""
	}
	return Prefix(s, n-1) + "…"
}

func width(r rune) int {
	if r > 0xFFFF {
		return 2
	}
	return 1
}

// ByteOffset returns the byte offset in s of the character that starts n
// code units in, or len(s) when s is shorter. An offset inside a surrogate
// pair rounds up to the next character.
func ByteOffset(s string, n int) int {
	units := 0
	for i, r := range s {
		if units >= n {
			return i
		}
		units += width(r)
	}
	return len(s)
}
