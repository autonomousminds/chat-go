package discord

import (
	"regexp"

	"github.com/autonomousminds/chat-go/internal/mention"
	"github.com/autonomousminds/chat-go/markdown"
)

// Discord writes standard Markdown with a few extensions: <@user>,
// <#channel> and <@&role> mentions, <:name:id> custom emoji, ||spoilers||,
// and <url> or [text](<url>) for links without a preview.
//
// See https://support.discord.com/hc/en-us/articles/210298617

// maxParseLength is the longest incoming text read as Markdown; longer text
// is kept as one plain text node.
const maxParseLength = 16 << 10

// ParseMessage reads Discord message text as a Markdown tree, with
// mentions, custom emoji and spoilers written out as ToMarkdown does.
func ParseMessage(text string) *markdown.Root {
	if len(text) > maxParseLength {
		return markdown.Doc(markdown.P(markdown.T(text)))
	}
	return markdown.Parse(ToMarkdown(text))
}

// ToMarkdown converts Discord's extensions to plain Markdown: <@id> and
// <@!id> become @id, <#id> becomes #id, <@&id> becomes @&id, custom emoji
// become :name:, and ||spoilers|| become [spoiler: text].
func ToMarkdown(text string) string {
	text = userMention.ReplaceAllString(text, "@$1")
	text = channelMention.ReplaceAllString(text, "#$1")
	text = roleMention.ReplaceAllString(text, "@&$1")
	text = customEmoji.ReplaceAllString(text, ":$1:")
	return spoiler.ReplaceAllString(text, "[spoiler: $1]")
}

// RenderMarkdown renders a Markdown tree as Discord Markdown. Bare @name
// mentions become <@name>, and a link whose text is its URL stays a bare
// URL, since Discord shows [url](url) literally outside embeds.
func RenderMarkdown(root *markdown.Root) string {
	return markdown.RenderBlocks(root, renderer{}.node)
}

// renderMarkdownSource renders Markdown source as Discord Markdown,
// keeping links that the source wrote without a preview, as <url> or
// [text](<url>), that way.
func renderMarkdownSource(src string) string {
	r := renderer{suppressed: map[string]bool{}, suppressedMasked: map[string]bool{}}
	for _, m := range suppressedAutolink.FindAllStringSubmatch(src, -1) {
		r.suppressed[m[1]] = true
	}
	for _, m := range suppressedMaskedLink.FindAllStringSubmatch(src, -1) {
		r.suppressedMasked[m[1]] = true
	}
	return markdown.RenderBlocks(markdown.Parse(src), r.node)
}

// renderer renders Markdown nodes as Discord Markdown. The Markdown tree
// does not keep how a link was written, so links to the URLs in suppressed
// and suppressedMasked are drawn without a preview.
type renderer struct {
	suppressed       map[string]bool
	suppressedMasked map[string]bool
}

func (r renderer) node(n markdown.Node) string {
	switch n := n.(type) {
	case *markdown.Text:
		return mention.ReplaceBare(n.Value, func(_, name string) string { return "<@" + name + ">" })
	case *markdown.Strong:
		return "**" + markdown.RenderChildren(n, r.node) + "**"
	case *markdown.Emphasis:
		return "*" + markdown.RenderChildren(n, r.node) + "*"
	case *markdown.Delete:
		return "~~" + markdown.RenderChildren(n, r.node) + "~~"
	case *markdown.InlineCode:
		return "`" + n.Value + "`"
	case *markdown.Code:
		return "```" + n.Lang + "\n" + n.Value + "\n```"
	case *markdown.Link:
		text := markdown.RenderChildren(n, r.node)
		switch {
		case r.suppressedMasked[n.URL]:
			return "[" + text + "](<" + n.URL + ">)"
		case r.suppressed[n.URL]:
			return "<" + n.URL + ">"
		case text == n.URL:
			return n.URL
		case n.URL == "mailto:"+text || n.URL == "tel:"+text:
			// An address or number Markdown turned into a link.
			return text
		}
		return "[" + text + "](" + n.URL + ")"
	case *markdown.Blockquote:
		// Discord quotes only lines that start with "> ", so blank quoted
		// lines keep the space.
		return markdown.RenderBlockquote(n, r.node, "> ")
	case *markdown.List:
		return markdown.RenderList(n, r.node, markdown.ListStyle{})
	case *markdown.Break:
		return "\n"
	case *markdown.ThematicBreak:
		return "---"
	case *markdown.Table:
		return "```\n" + markdown.TableASCII(n) + "\n```"
	}
	return markdown.RenderChildren(n, r.node)
}

// Go's regular expressions run in linear time, so these are safe on any
// input.
var (
	userMention          = regexp.MustCompile(`<@!?(\w+)>`)
	channelMention       = regexp.MustCompile(`<#(\w+)>`)
	roleMention          = regexp.MustCompile(`<@&(\w+)>`)
	customEmoji          = regexp.MustCompile(`<a?:(\w+):\d+>`)
	customEmojiID        = regexp.MustCompile(`^<a?:(\w+:\d+)>$`)
	spoiler              = regexp.MustCompile(`\|\|([^|]+)\|\|`)
	suppressedAutolink   = regexp.MustCompile(`(?i)(?:^|[^(])<(https?://[^<>\s]+)>`)
	suppressedMaskedLink = regexp.MustCompile(`(?i)\]\(<(https?://[^<>\s]+)>\)`)
)
