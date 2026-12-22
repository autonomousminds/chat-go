package slack

import (
	"cmp"
	"context"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"

	chat "github.com/autonomousminds/chat-go"
)

// links returns the links in a message, in order and without repeats, with
// what Slack's previews say about them. A link to a Slack message can fetch
// it.
func (a *Adapter) links(ev *event) []chat.LinkPreview {
	urls := bodyLinks(ev)
	add := func(url string) {
		if url != "" && !slices.Contains(urls, url) {
			urls = append(urls, url)
		}
	}
	previews := map[string]Block{}
	for _, att := range ev.Attachments {
		var shown []part
		if !isPreview(att) {
			add(str(att["title_link"]))
			shown, _ = blockListParts(list(att["blocks"]), "")
		} else if u := unfurledURL(att); u != "" && cmp.Or(str(att["title"]), str(att["text"])) != "" {
			bare := strings.TrimSuffix(u, "/")
			previews[bare] = att
			// The message may spell the address without the last slash.
			if !slices.Contains(urls, bare) && !slices.Contains(urls, bare+"/") {
				add(u)
			}
		}
		if isShare(att) {
			shown = sharedMessage(att)
		}
		for _, u := range partLinks(shown) {
			add(u)
		}
	}
	var links []chat.LinkPreview
	for _, u := range urls {
		link := chat.LinkPreview{URL: u, FetchMessage: a.messageFetcher(u)}
		if att, ok := previews[strings.TrimSuffix(u, "/")]; ok {
			link.Title, link.Description = str(att["title"]), str(att["text"])
			link.ImageURL = cmp.Or(str(att["image_url"]), str(att["thumb_url"]))
			link.SiteName = str(att["service_name"])
		}
		links = append(links, link)
	}
	return links
}

// RehydrateLink implements chat.LinkRehydrater: it restores FetchMessage for a
// link to a Slack message.
func (a *Adapter) RehydrateLink(link chat.LinkPreview) chat.LinkPreview {
	link.FetchMessage = a.messageFetcher(link.URL)
	return link
}

// bodyLinks returns the addresses that a message's own text links to, in order
// and without repeats.
func bodyLinks(ev *event) []string {
	var urls []string
	add := func(found []string) {
		for _, u := range found {
			if u != "" && !slices.Contains(urls, u) {
				urls = append(urls, u)
			}
		}
	}
	if body := layoutParts(ev); body != nil {
		add(partLinks(body))
		return urls
	}
	for _, b := range ev.Blocks {
		if b["type"] == "rich_text" {
			add(linkElements(b))
		}
	}
	if len(urls) == 0 {
		// The text also says what rich_text blocks do, and stands in for
		// blocks this package cannot read.
		add(linkTokens(ev.Text))
	}
	return urls
}

// partLinks returns the addresses that parts link to, tables aside.
func partLinks(parts []part) []string {
	var urls []string
	for _, p := range parts {
		if p.links != nil {
			urls = append(urls, p.links...)
		} else {
			urls = append(urls, linkTokens(p.mrkdwn)...)
		}
	}
	return urls
}

// linkElements returns the addresses of the link elements in a rich_text
// block.
func linkElements(b Block) []string {
	var urls []string
	for _, v := range list(b["elements"]) {
		e, _ := v.(Block)
		if e["type"] == "link" {
			urls = append(urls, str(e["url"]))
		}
		urls = append(urls, linkElements(e)...)
	}
	return urls
}

// linkTokens returns the addresses of the web links in mrkdwn text.
func linkTokens(text string) []string {
	var urls []string
	for _, m := range linkPattern.FindAllStringSubmatch(text, -1) {
		urls = append(urls, Unescape(m[1]))
	}
	return urls
}

var linkPattern = regexp.MustCompile(`<(https?://[^|<>]+)(?:\|[^<>]*)?>`)

// messageFetcher returns a function that loads the message a Slack permalink
// points to, or nil when rawURL is not one.
func (a *Adapter) messageFetcher(rawURL string) func(context.Context) (*chat.Message, error) {
	m := permalinkPattern.FindStringSubmatch(rawURL)
	if m == nil {
		return nil
	}
	channel, ts := m[1], m[2]+"."+m[3]
	thread := ThreadID{Channel: channel, ThreadTS: ts}
	if u, err := url.Parse(rawURL); err == nil && u.Query().Get("thread_ts") != "" {
		thread.ThreadTS = u.Query().Get("thread_ts") // the message is a reply
	}
	return func(ctx context.Context) (*chat.Message, error) {
		msg, err := a.FetchMessage(ctx, thread.String(), ts)
		if err == nil && msg == nil {
			err = fmt.Errorf("slack: no message at %s", rawURL)
		}
		return msg, err
	}
}

// permalinkPattern matches the address of a Slack message, whose ts is there
// without its dot.
var permalinkPattern = regexp.MustCompile(`^https?://[^/]+\.slack\.com/archives/([A-Z0-9]+)/p(\d+)(\d{6})(?:\?.*)?$`)
