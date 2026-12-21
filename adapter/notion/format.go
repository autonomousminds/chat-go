package notion

import (
	"regexp"
	"strings"

	"github.com/autonomousminds/chat-go/internal/utf16"
)

// maxCommentLength is the longest Markdown body sent in one comment, in
// UTF-16 code units. Notion refuses a rich-text run over 2,000; staying
// under 1,900 for the whole comment keeps every run under it.
const maxCommentLength = 1900

var (
	headingLine    = regexp.MustCompile(`(?m)^#{1,6}\s+(.+)$`)
	fencedCode     = regexp.MustCompile("```\\w*\\n?([\\s\\S]*?)```")
	quotePrefix    = regexp.MustCompile(`(?m)^>\s?`)
	bulletMarker   = regexp.MustCompile(`(?m)^[\t ]*[-*+]\s+`)
	numberMarker   = regexp.MustCompile(`(?m)^[\t ]*\d+\.\s+`)
	tableSeparator = regexp.MustCompile(`(?m)^\|[-:| ]+$`)
	tableRow       = regexp.MustCompile(`(?m)^\|(.+)\|$`)
)

// flattenMarkdown reduces Markdown to the inline Markdown Notion comments
// take: headings become bold, a short one-line code block inline code, and
// quote and list markers are dropped; table rows become their cells joined
// by " — ".
func flattenMarkdown(md string) string {
	md = headingLine.ReplaceAllString(md, "**$1**")
	md = fencedCode.ReplaceAllStringFunc(md, func(block string) string {
		code := strings.TrimSpace(fencedCode.FindStringSubmatch(block)[1])
		if !strings.Contains(code, "\n") && utf16.Len(code) < 200 {
			return "`" + code + "`"
		}
		return code
	})
	md = quotePrefix.ReplaceAllString(md, "")
	md = bulletMarker.ReplaceAllString(md, "")
	md = numberMarker.ReplaceAllString(md, "")
	md = tableSeparator.ReplaceAllString(md, "")
	md = tableRow.ReplaceAllStringFunc(md, func(row string) string {
		var cells []string
		for _, c := range strings.Split(tableRow.FindStringSubmatch(row)[1], "|") {
			if c = strings.TrimSpace(c); c != "" {
				cells = append(cells, c)
			}
		}
		return strings.Join(cells, " — ")
	})
	return strings.TrimSpace(md)
}

var paragraphBreak = regexp.MustCompile(`\n{2,}`)

// splitComment splits Markdown into comment bodies of at most limit UTF-16
// code units: at paragraph breaks, else at line breaks, else anywhere. It
// returns nothing for empty text.
func splitComment(text string, limit int) []string {
	if utf16.Len(text) <= limit {
		if text == "" {
			return nil
		}
		return []string{text}
	}
	var chunks []string
	var current string
	flush := func() {
		if t := strings.TrimSpace(current); t != "" {
			chunks = append(chunks, t)
		}
		current = ""
	}
	for _, para := range paragraphBreak.Split(text, -1) {
		if utf16.Len(para) > limit {
			flush()
			chunks = append(chunks, splitLines(para, limit)...)
			continue
		}
		candidate := para
		if current != "" {
			candidate = current + "\n\n" + para
		}
		if utf16.Len(candidate) > limit {
			flush()
			current = para
		} else {
			current = candidate
		}
	}
	flush()
	return chunks
}

// splitLines splits an over-long paragraph at line breaks, and cuts lines
// that are still too long.
func splitLines(text string, limit int) []string {
	var out []string
	var buf string
	flush := func() {
		if t := strings.TrimSpace(buf); t != "" {
			out = append(out, t)
		}
		buf = ""
	}
	for _, line := range strings.Split(text, "\n") {
		if utf16.Len(line) > limit {
			flush()
			for line != "" {
				head := utf16.Prefix(line, limit)
				if head == "" { // a character wider than the limit
					head = line[:len(string([]rune(line)[0]))]
				}
				out = append(out, head)
				line = line[len(head):]
			}
			continue
		}
		candidate := line
		if buf != "" {
			candidate = buf + "\n" + line
		}
		if utf16.Len(candidate) > limit {
			flush()
			buf = line
		} else {
			buf = candidate
		}
	}
	flush()
	return out
}
