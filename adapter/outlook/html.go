package outlook

import (
	"cmp"
	"fmt"
	"html"
	"net/url"
	"path"
	"slices"
	"strings"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/internal/plaintext"
	"github.com/autonomousminds/chat-go/markdown"
)

// content is a message as an email has it.
type content struct {
	html  string
	files []file
}

// render writes m as HTML, with emoji for the placeholders. A picture is where
// the text shows it by its file name, or else after the text.
func (a *Adapter) render(m chat.PostableMessage) content {
	r := renderer{html: a.cfg.HTML, pictures: map[string]string{}, shown: map[string]bool{}}
	var c content
	for i, f := range m.Files {
		out := file{FileUpload: f}
		// A large one goes through an upload session, which cannot make it
		// part of the text.
		if strings.HasPrefix(f.MIMEType, "image/") && f.MIMEType != "image/svg+xml" && len(f.Data) < maxDirectFile {
			out.contentID = fmt.Sprintf("image%d@chat-go", i+1)
			if r.pictures[f.Filename] == "" {
				r.pictures[f.Filename] = out.contentID
			}
		}
		c.files = append(c.files, out)
	}

	var body string
	switch b := m.Body.(type) {
	case chat.TextBody:
		body = "<p " + paragraphStyle + ">" + escapeLines(string(b)) + "</p>"
	case chat.MarkdownBody:
		body = r.render(markdown.Parse(string(b)).Children)
	case chat.ASTBody:
		body = r.render(b.Root.Children)
	case chat.CardBody:
		body = r.render(markdown.Parse(cmp.Or(b.FallbackText, plaintext.CardText(b.Card))).Children)
	case chat.NativeBody: // supported refuses it
	}
	var s strings.Builder
	s.WriteString(`<div style="font-family:Aptos,Calibri,Arial,sans-serif;font-size:11pt">`)
	s.WriteString(chat.ReplaceEmojiPlaceholders(body, a.emoji.Unicode))
	for _, f := range c.files {
		if f.contentID != "" && !r.shown[f.contentID] {
			s.WriteString("<p " + paragraphStyle + ">" + imageTag(f.contentID, f.Filename) + "</p>")
		}
	}
	s.WriteString("</div><br>")
	c.html = s.String()
	return c
}

// renderer writes the text of one email.
type renderer struct {
	html     bool              // whether HTML in the text counts
	pictures map[string]string // the content ID of each attached picture, by file name
	shown    map[string]bool   // the content IDs that the text shows
	inLink   bool
}

func (r *renderer) render(nodes []markdown.Node) string {
	body := r.renderBlocks(nodes)
	if !r.html {
		return body
	}
	clean, err := r.sanitize(body)
	if err != nil { // nested too deeply
		r.html = false
		return r.renderBlocks(nodes)
	}
	return clean
}

// picture returns the content ID of the attached picture that address names,
// which may have a path in front, or "".
func (r *renderer) picture(address string) string {
	name := path.Base(address)
	if unescaped, err := url.PathUnescape(name); err == nil && r.pictures[name] == "" {
		name = unescaped
	}
	id := r.pictures[name]
	if id == "" || strings.Contains(address, "://") {
		return ""
	}
	r.shown[id] = true
	return id
}

func imageTag(contentID, alt string) string {
	return fmt.Sprintf(`<img src="cid:%s" alt="%s" style="max-width:100%%">`, contentID, html.EscapeString(alt))
}

// The styles are inline because Outlook ignores most of a style sheet.
const (
	paragraphStyle = `style="margin:0 0 10pt 0"`
	cellStyle      = `border:1px solid #c8c8c8;padding:4px 8px;`
	codeStyle      = `font-family:Consolas,Menlo,monospace;background:#f3f3f3`
)

func (r *renderer) renderBlocks(nodes []markdown.Node) string {
	var s strings.Builder
	for _, n := range nodes {
		s.WriteString(r.renderBlock(n))
	}
	return s.String()
}

func (r *renderer) renderBlock(n markdown.Node) string {
	switch n := n.(type) {
	case *markdown.Paragraph:
		return "<p " + paragraphStyle + ">" + r.renderInline(n.Children) + "</p>"
	case *markdown.Heading:
		depth := min(max(n.Depth, 1), 6)
		size := []string{"16pt", "14pt", "12pt", "11pt", "11pt", "11pt"}[depth-1]
		return fmt.Sprintf(`<h%d style="margin:12pt 0 6pt 0;font-size:%s">%s</h%d>`, depth, size, r.renderInline(n.Children), depth)
	case *markdown.ThematicBreak:
		return "<hr>"
	case *markdown.Blockquote:
		return `<blockquote style="margin:0 0 10pt 0;padding-left:8pt;border-left:3px solid #c8c8c8">` + r.renderBlocks(n.Children) + "</blockquote>"
	case *markdown.List:
		return r.renderList(n)
	case *markdown.Code:
		return `<pre style="margin:0 0 10pt 0;padding:8px;` + codeStyle + `">` + html.EscapeString(n.Value) + "</pre>"
	case *markdown.Table:
		return r.renderTable(n)
	case *markdown.HTML:
		if r.html {
			return n.Value // render cleans it
		}
		return "<p " + paragraphStyle + ">" + escapeLines(n.Value) + "</p>"
	}
	return r.renderInline([]markdown.Node{n})
}

func (r *renderer) renderList(l *markdown.List) string {
	tag, attrs := "ul", ""
	if l.Ordered {
		tag = "ol"
		if l.Start != 1 {
			attrs = fmt.Sprintf(` start="%d"`, l.Start)
		}
	}
	var s strings.Builder
	fmt.Fprintf(&s, `<%s%s style="margin:0 0 10pt 0">`, tag, attrs)
	for _, n := range l.Children {
		item, ok := n.(*markdown.ListItem)
		if !ok {
			s.WriteString("<li>" + r.renderBlock(n) + "</li>")
			continue
		}
		s.WriteString("<li>")
		if item.Checked != nil {
			s.WriteString(map[bool]string{true: "☑ ", false: "☐ "}[*item.Checked])
		}
		for _, child := range item.Children {
			if p, ok := child.(*markdown.Paragraph); ok && !l.Spread && !item.Spread {
				s.WriteString(r.renderInline(p.Children))
				continue
			}
			s.WriteString(r.renderBlock(child))
		}
		s.WriteString("</li>")
	}
	s.WriteString("</" + tag + ">")
	return s.String()
}

func (r *renderer) renderTable(t *markdown.Table) string {
	var s strings.Builder
	s.WriteString(`<table style="border-collapse:collapse;margin:0 0 10pt 0">`)
	for i, n := range t.Children {
		row, ok := n.(*markdown.TableRow)
		if !ok {
			continue
		}
		tag, style := "td", cellStyle
		if i == 0 {
			tag, style = "th", cellStyle+"background:#f3f3f3;"
		}
		s.WriteString("<tr>")
		for j, n := range row.Children {
			cell, ok := n.(*markdown.TableCell)
			if !ok {
				continue
			}
			align := markdown.AlignLeft
			if j < len(t.Align) {
				align = cmp.Or(t.Align[j], align)
			}
			fmt.Fprintf(&s, `<%s style="%stext-align:%s">%s</%s>`, tag, style, align, r.renderInline(cell.Children), tag)
		}
		s.WriteString("</tr>")
	}
	s.WriteString("</table>")
	return s.String()
}

func (r *renderer) renderInline(nodes []markdown.Node) string {
	var s strings.Builder
	for _, n := range nodes {
		switch n := n.(type) {
		case *markdown.Text:
			s.WriteString(escapeLines(n.Value))
		case *markdown.Emphasis:
			s.WriteString("<em>" + r.renderInline(n.Children) + "</em>")
		case *markdown.Strong:
			s.WriteString("<strong>" + r.renderInline(n.Children) + "</strong>")
		case *markdown.Delete:
			s.WriteString("<s>" + r.renderInline(n.Children) + "</s>")
		case *markdown.InlineCode:
			s.WriteString(`<code style="` + codeStyle + `">` + html.EscapeString(n.Value) + "</code>")
		case *markdown.Break:
			s.WriteString("<br>")
		case *markdown.Link:
			r.inLink = mayLink(n.URL)
			label := r.renderInline(n.Children)
			r.inLink = false
			s.WriteString(renderLink(n.URL, label))
		case *markdown.Image:
			if id := r.picture(n.URL); id != "" {
				s.WriteString(imageTag(id, n.Alt))
				continue
			}
			// Mail programs block pictures from elsewhere, so it is a link.
			label := html.EscapeString(cmp.Or(n.Alt, n.URL))
			if !r.inLink { // links don't nest
				label = renderLink(n.URL, label)
			}
			s.WriteString(label)
		case *markdown.HTML:
			if r.html {
				s.WriteString(n.Value) // render cleans it
				continue
			}
			s.WriteString(escapeLines(n.Value))
		case markdown.Parent:
			s.WriteString(r.renderInline(n.Nodes()))
		case markdown.Literal:
			s.WriteString(escapeLines(n.Text()))
		}
	}
	return s.String()
}

// renderLink links label to address, if it is one that an email may open.
func renderLink(address, label string) string {
	if !mayLink(address) {
		return label
	}
	return `<a href="` + html.EscapeString(address) + `">` + cmp.Or(label, html.EscapeString(address)) + "</a>"
}

func mayLink(address string) bool {
	u, err := url.Parse(address)
	return err == nil && slices.Contains([]string{"http", "https", "mailto", "tel"}, strings.ToLower(u.Scheme))
}

func escapeLines(s string) string {
	return strings.ReplaceAll(html.EscapeString(s), "\n", "<br>")
}
