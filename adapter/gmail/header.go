package gmail

import (
	"bytes"
	"encoding/base64"
	"errors"
	"io"
	"mime"
	"net/mail"
	"net/textproto"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"golang.org/x/text/encoding"
	"golang.org/x/text/encoding/charmap"
	"golang.org/x/text/encoding/htmlindex"
)

// The readers in this file accept what mail clients accept. net/mail and
// mime reject a whole header over one malformed line, address or parameter,
// which real email is full of, and an email they reject would be lost.

// readHeader splits an entity into its header and body. It skips lines that
// are not header fields, such as an mbox "From " line. In an entity without
// a blank line, the body starts at the first such line.
func readHeader(src []byte) (h textproto.MIMEHeader, body []byte, err error) {
	end := headerEnd(src)
	if end > maxHeaderSize || end < 0 && len(src) > maxHeaderSize {
		return nil, nil, errors.New("a header is over 64 KiB")
	}
	h = textproto.MIMEHeader{}
	var name string
	var value strings.Builder
	add := func() {
		if name != "" {
			h.Add(name, strings.TrimSpace(value.String()))
		}
		name = ""
		value.Reset()
	}
	defer add()
	for len(src) > 0 {
		raw, rest, _ := bytes.Cut(src, []byte("\n"))
		line := string(bytes.TrimSuffix(raw, []byte("\r")))
		if line == "" {
			return h, rest, nil
		}
		if line[0] == ' ' || line[0] == '\t' {
			value.WriteString(" " + toUTF8([]byte(strings.TrimSpace(line)), ""))
			src = rest
			continue
		}
		add()
		k, v, ok := strings.Cut(line, ":")
		k = strings.TrimRight(k, " \t")
		switch {
		case ok && k != "" && !strings.ContainsAny(k, " \t"):
			name = k
			value.WriteString(toUTF8([]byte(v), ""))
		case end < 0:
			return h, src, nil
		}
		src = rest
	}
	return h, nil, nil
}

// headerEnd returns where the header ends, or -1 when no blank line ends it.
func headerEnd(src []byte) int {
	if bytes.HasPrefix(src, []byte("\n")) || bytes.HasPrefix(src, []byte("\r\n")) {
		return 0
	}
	crlf, lf := bytes.Index(src, []byte("\n\r\n")), bytes.Index(src, []byte("\n\n"))
	if crlf < 0 || lf >= 0 && lf < crlf {
		return lf
	}
	return crlf
}

// parseParams splits a header such as Content-Type into its value, in lower
// case, and its parameters by lower-case name, with RFC 2231 continuations
// joined and charsets converted.
func parseParams(v string) (string, map[string]string) {
	fields := splitUnquoted(v, ';')
	var value string
	if f := strings.Fields(fields[0]); len(f) > 0 {
		value = strings.ToLower(f[0])
	}
	type section struct {
		index   int
		encoded bool
		value   string
	}
	params := map[string]string{}
	extended := map[string][]section{}
	for _, field := range fields[1:] {
		name, val, ok := strings.Cut(field, "=")
		name, val = strings.ToLower(strings.TrimSpace(name)), unquote(strings.TrimSpace(val))
		if !ok || name == "" {
			continue
		}
		base, suffix, ok := strings.Cut(name, "*")
		if !ok {
			if _, dup := params[name]; !dup {
				params[name] = val
			}
			continue
		}
		// name*, name*0 or name*0*: a trailing star marks an encoded value.
		s := section{encoded: suffix == "" || strings.HasSuffix(suffix, "*"), value: val}
		if n := strings.TrimSuffix(suffix, "*"); n != "" {
			index, err := strconv.Atoi(n)
			if err != nil {
				continue
			}
			s.index = index
		}
		extended[base] = append(extended[base], s)
	}
	for name, sections := range extended {
		slices.SortStableFunc(sections, func(a, b section) int { return a.index - b.index })
		var charset string
		var data []byte
		for i, s := range sections {
			if !s.encoded {
				data = append(data, s.value...)
				continue
			}
			if i == 0 {
				if parts := strings.SplitN(s.value, "'", 3); len(parts) == 3 {
					charset, s.value = parts[0], parts[2]
				}
			}
			data = append(data, decodeEscapes(s.value, '%')...)
		}
		params[name] = toUTF8(data, charset)
	}
	return value, params
}

// parseSender reads the address of the From header fields in values. It
// returns nil when they name several addresses: mail servers and clients
// differ on which one they check and show, which lets a forged sender pass.
func parseSender(values []string) *Address {
	from := parseAddresses(values)
	if len(from) == 0 {
		return nil
	}
	for _, a := range from[1:] {
		if !strings.EqualFold(a.Address, from[0].Address) {
			return nil
		}
	}
	return &from[0]
}

// parseAddresses reads the addresses of the header fields in values. Group
// names, and entries without an address, are left out.
func parseAddresses(values []string) []Address {
	var out []Address
	for _, v := range values {
		v = joinWords(v)
		parsed, err := addressParser.ParseList(v)
		if err != nil {
			out = append(out, scanAddresses(v)...)
			continue
		}
		for _, a := range parsed {
			// String keeps the quotes of "ann@example.com"@example.org, so
			// that nobody takes it for an address at example.com.
			quoted := (&mail.Address{Address: a.Address}).String()
			out = append(out, Address{Address: quoted[1 : len(quoted)-1], Name: decodeWords(a.Name)})
		}
	}
	return out
}

var addressParser = mail.AddressParser{WordDecoder: &wordDecoder}

// scanAddresses reads the addresses net/mail does not: display names with
// unquoted commas, brackets or addresses, and lists with a malformed entry.
func scanAddresses(s string) []Address {
	var out []Address
	add := func(address, name string) bool {
		address = strings.TrimSpace(address)
		if !plausibleAddress(address) {
			return false
		}
		out = append(out, Address{Address: address, Name: displayName(name)})
		return true
	}
	// bare reads an entry without brackets, and reports whether it held an
	// address. One with several is not guessed at.
	bare := func(entry string) bool {
		text, comments := cutComments(entry)
		fields := strings.Fields(text)
		i := slices.IndexFunc(fields, plausibleAddress)
		if i < 0 {
			return false
		}
		address := fields[i]
		rest := slices.Delete(fields, i, i+1)
		if slices.ContainsFunc(rest, plausibleAddress) {
			return true
		}
		return add(address, strings.Join(append(rest, comments...), " "))
	}
	// name is where the display name starts, entry where the text since the
	// last separator does, and angle the offset of an open "<", or -1.
	name, entry, angle := 0, 0, -1
	quotes := quoteSkipper{s: s}
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case c == '"' || c == '(':
			i = quotes.skip(i)
		case c == '<':
			angle = i
		case c == '>' && angle >= 0:
			add(s[angle+1:i], s[name:angle])
			name, entry, angle = i+1, i+1, -1
		case angle >= 0:
		case c == ',' || c == ';':
			// An entry without an address may be the start of a name with
			// a comma, "Acme, Inc. <a@example.com>".
			if bare(s[entry:i]) || strings.TrimSpace(s[name:i]) == "" {
				name = i + 1
			}
			entry = i + 1
		case c == ':' && !strings.Contains(s[entry:i], "@") && !strings.Contains(s[entry:i], "=?"):
			// The name of a group.
			name, entry = i+1, i+1
		}
	}
	if angle >= 0 {
		add(s[angle+1:], s[name:angle])
	} else {
		bare(s[entry:])
	}
	return out
}

// plausibleAddress reports whether s looks like an address: one "@" with
// text around it, and no space or punctuation that only quotes allow.
func plausibleAddress(s string) bool {
	local, domain, _ := strings.Cut(s, "@")
	return local != "" && domain != "" && !strings.Contains(domain, "@") &&
		!strings.ContainsFunc(s, func(r rune) bool { return r <= ' ' || strings.ContainsRune("<>(),;:\"\x7f", r) })
}

// cutComments splits s into its text and its comments, without parentheses.
// A parenthesis in a quoted string starts none, and a comment that is not
// closed runs to the end.
func cutComments(s string) (text string, comments []string) {
	var b strings.Builder
	quotes := quoteSkipper{s: s}
	start := 0 // of the text after the last comment
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '"':
			i = quotes.skip(i)
		case '(':
			b.WriteString(s[start:i] + " ")
			end := closing(s, i)
			if end < 0 {
				return b.String(), append(comments, s[i+1:])
			}
			comments = append(comments, s[i+1:end])
			i, start = end, end+1
		}
	}
	return b.String() + s[start:], comments
}

// quoteSkipper skips quoted strings and comments. Once one is not closed,
// it takes the openings after it as plain text without looking further, so
// that a header full of them is not read over and over.
type quoteSkipper struct {
	s              string
	quote, comment bool // whether one was not closed
}

// skip returns the offset of what closes the quote or parenthesis at
// offset i, or i.
func (q *quoteSkipper) skip(i int) int {
	unclosed := &q.quote
	if q.s[i] == '(' {
		unclosed = &q.comment
	}
	if *unclosed {
		return i
	}
	if end := closing(q.s, i); end > 0 {
		return end
	}
	*unclosed = true
	return i
}

// closing returns the offset of the quote or parenthesis that closes the
// one at s[i], or -1.
func closing(s string, i int) int {
	end := byte('"')
	if s[i] == '(' {
		end = ')'
	}
	for j := i + 1; j < len(s); j++ {
		switch s[j] {
		case '\\':
			j++
		case end:
			return j
		}
	}
	return -1
}

// displayName cleans the text before an address: its quotes, escapes and
// encoded words.
func displayName(s string) string {
	s = strings.Trim(s, " \t,;<")
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		switch {
		case s[i] == '\\' && i+1 < len(s):
			i++
			b.WriteByte(s[i])
		case s[i] != '"':
			b.WriteByte(s[i])
		}
	}
	return decodeWords(strings.TrimSpace(b.String()))
}

// decodeWords decodes the RFC 2047 encoded words of a header and replaces
// the line breaks they can hide, which no header may hold, with spaces.
func decodeWords(s string) string {
	if d, err := wordDecoder.DecodeHeader(joinWords(s)); err == nil {
		s = d
	}
	return lineBreaks.ReplaceAllString(s, " ")
}

// maxAddressLen is the longest email address, in bytes.
const maxAddressLen = 320

// joinWords joins neighbouring encoded words of one charset, since some
// mailers cut a text between the bytes of a character. It also mends words
// that package mime refuses, such as base64 without its padding. What looks
// like a word in an email address is part of the address.
func joinWords(s string) string {
	var b strings.Builder
	from := 0
	for _, loc := range wordRun.FindAllStringIndex(s, -1) {
		b.WriteString(s[from:loc[0]])
		run := s[loc[0]:loc[1]]
		rest := s[loc[1]:min(len(s), loc[1]+maxAddressLen)]
		if i := strings.IndexAny(rest, " \t\r\n<>(),;:\""); i >= 0 {
			rest = rest[:i]
		}
		if strings.Contains(rest, "@") || strings.HasSuffix(b.String(), "@") {
			b.WriteString(run)
		} else {
			b.WriteString(joinRun(run))
		}
		from = loc[1]
	}
	return b.String() + s[from:]
}

// joinRun is joinWords for encoded words with only white space between them.
func joinRun(run string) string {
	var out []string
	var charset string // of data, the words not in out yet
	var data []byte
	flush := func() {
		if data != nil {
			out = append(out, "=?"+charset+"?B?"+base64.StdEncoding.EncodeToString(data)+"?=")
		}
		data = nil
	}
	for _, parts := range encodedWord.FindAllStringSubmatch(run, -1) { // word, charset, encoding, text
		text, ok := []byte(nil), false
		if strings.EqualFold(parts[2], "Q") {
			text, ok = decodeEscapes(strings.ReplaceAll(parts[3], "_", " "), '='), true
		} else if d, err := base64.RawStdEncoding.DecodeString(strings.TrimRight(parts[3], "=")); err == nil {
			text, ok = d, true
		}
		if !ok || !strings.EqualFold(parts[1], charset) {
			flush()
		}
		if !ok {
			out = append(out, parts[0])
			continue
		}
		charset, data = parts[1], append(data, text...)
	}
	flush()
	return strings.Join(out, " ")
}

var (
	encodedWord = regexp.MustCompile(`=\?([^?\s]+)\?([bBqQ])\?([^?\s]*)\?=`)
	// wordRun matches encoded words with only white space between them, or one.
	wordRun     = regexp.MustCompile(encodedWord.String() + `(?:\s+` + encodedWord.String() + `)*`)
	lineBreaks  = regexp.MustCompile(`[\r\n\x00]+`)
	wordDecoder = mime.WordDecoder{CharsetReader: func(charset string, r io.Reader) (io.Reader, error) {
		data, err := io.ReadAll(r)
		if err != nil {
			return nil, err
		}
		return strings.NewReader(toUTF8(data, charset)), nil
	}}
)

// splitUnquoted splits s at each sep outside a quoted string.
func splitUnquoted(s string, sep byte) []string {
	var out []string
	start := 0
	quotes := quoteSkipper{s: s}
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '"':
			i = quotes.skip(i)
		case sep:
			out = append(out, s[start:i])
			start = i + 1
		}
	}
	return append(out, s[start:])
}

// unquote removes the quotes and escapes of a quoted string. Only quotes and
// backslashes count as escaped, so that a Windows path keeps its backslashes.
func unquote(s string) string {
	if !strings.HasPrefix(s, `"`) {
		return s
	}
	if end := closing(s, 0); end > 0 {
		s = s[:end]
	}
	return strings.NewReplacer(`\"`, `"`, `\\`, `\`).Replace(s[1:])
}

// decodeEscapes decodes each escape character followed by two hexadecimal
// digits, and keeps one that is not.
func decodeEscapes(s string, escape byte) []byte {
	out := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == escape && i+2 < len(s) {
			if n, err := strconv.ParseUint(s[i+1:i+3], 16, 8); err == nil {
				out = append(out, byte(n))
				i += 2
				continue
			}
		}
		out = append(out, s[i])
	}
	return out
}

// toUTF8 converts text in charset to UTF-8, without a byte order mark.
// Undeclared or unknown text that is not UTF-8 is read as Windows-1252, the
// superset of ASCII and Latin-1 that browsers assume.
func toUTF8(data []byte, charset string) string {
	charset, _, _ = strings.Cut(strings.ToLower(strings.TrimSpace(charset)), "*") // RFC 2231 allows "charset*language"
	if f := strings.Fields(charset); len(f) > 0 {
		charset = f[0]
	}
	data = bytes.TrimPrefix(data, []byte("\uFEFF"))
	switch charset {
	case "utf-8", "utf8":
		return strings.ToValidUTF8(string(data), "\uFFFD")
	case "", "us-ascii", "ascii":
	default:
		if charset == "utf-16" && bytes.HasPrefix(data, []byte("\xfe\xff")) {
			charset = "utf-16be" // the byte order mark decides
		}
		// Browsers replace the text of some old charsets, such as
		// iso-2022-kr, with U+FFFD. Its ASCII is worth reading.
		if enc, err := htmlindex.Get(charset); err == nil && enc != encoding.Replacement && enc != charmap.XUserDefined {
			if out, err := enc.NewDecoder().Bytes(data); err == nil {
				return string(bytes.TrimPrefix(out, []byte("\uFEFF")))
			}
		}
	}
	if utf8.Valid(data) {
		return string(data)
	}
	out, err := charmap.Windows1252.NewDecoder().Bytes(data)
	if err != nil {
		return strings.ToValidUTF8(string(data), "\uFFFD")
	}
	return string(out)
}
