package telegram

import (
	"regexp"
	"strings"
	"unicode"

	iutf16 "github.com/autonomousminds/chat-go/internal/utf16"
	"github.com/autonomousminds/chat-go/markdown"
)

// Plain text is what the adapter sends when Telegram cannot parse a
// message's MarkdownV2. Links keep their address there, as "label (url)".

// plainWithLinks returns the plain text of root, writing links and images
// as "label (url)". root is not changed.
func plainWithLinks(root *markdown.Root) string {
	return markdown.PlainText(replaceLinks(root))
}

func replaceLinks(n markdown.Node) markdown.Node {
	switch n := n.(type) {
	case *markdown.Link:
		return &markdown.Text{Value: plainLink(markdown.PlainText(&markdown.Paragraph{Container: n.Container}), n.URL)}
	case *markdown.Image:
		return &markdown.Text{Value: plainLink(n.Alt, n.URL)}
	case markdown.Parent:
		kids := n.Nodes()
		out := make([]markdown.Node, len(kids))
		for i, k := range kids {
			out[i] = replaceLinks(k)
		}
		return withChildren(n, out, 0)
	}
	return n
}

var (
	absoluteURL = regexp.MustCompile(`(?i)^(?:[a-z][a-z\d+.-]*:|//)`)
	hostPort    = regexp.MustCompile(`(?i)^[a-z\d-]+(?:\.[a-z\d-]+)+:\d`) // which absoluteURL matches too
	dataURL     = regexp.MustCompile(`(?i)^data:`)
	wwwPrefix   = regexp.MustCompile(`(?i)^www\.`)
	urlStart    = regexp.MustCompile(`(?i)(?:[a-z][a-z\d+.-]*://|www\.)`)
)

// plainLink writes a link as "label (url)", or the address alone when the
// label is empty or is the address. A destination that can't be opened
// from a chat (relative, a fragment, data:) is left out.
func plainLink(label, url string) string {
	label = strings.TrimSpace(label)
	switch {
	case url == "" || !absoluteURL.MatchString(url) || dataURL.MatchString(url):
		return label
	case label == "":
		return url
	case label == url,
		wwwPrefix.MatchString(label) && url == "http://"+label,
		strings.Contains(label, "@") && url == "mailto:"+label:
		return label
	}
	return label + " (" + url + ")"
}

// truncatePlain cuts text to limit UTF-16 code units, ending it with
// "...". When the cut would split a URL that has text in front of it, the
// whole URL is left out: a shortened URL still looks tappable but opens a
// different address.
func truncatePlain(text string, limit int) string {
	if iutf16.Len(text) <= limit {
		return text
	}
	cut := iutf16.Prefix(text, max(limit-3, 0))
	rest := text[len(cut):]
	if rest != "" && !unicode.IsSpace(firstRune(rest)) {
		// The cut is inside a word; drop it when it is a URL.
		start := strings.LastIndexFunc(cut, unicode.IsSpace) + 1
		if loc := urlStart.FindStringIndex(cut[start:]); loc != nil && start+loc[0] > 0 {
			cut = strings.TrimRightFunc(cut[:start+loc[0]], func(r rune) bool { return unicode.IsSpace(r) || r == '(' })
		}
	}
	return cut + "..."
}

func firstRune(s string) rune {
	for _, r := range s {
		return r
	}
	return 0
}
