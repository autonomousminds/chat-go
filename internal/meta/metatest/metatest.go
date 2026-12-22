// Package metatest checks messages as Meta's Send API does, for the fake
// servers in the tests of the Messenger and Instagram adapters.
package metatest

import (
	"fmt"
	"strings"

	"github.com/autonomousminds/chat-go/internal/utf16"
)

// MessageProblem returns why the Send API would refuse message, the decoded
// JSON of a request's "message" field, or "" when it would send it. fits
// reports whether a text is within the platform's limit.
//
// See https://developers.facebook.com/docs/messenger-platform/reference/send-api
func MessageProblem(message any, fits func(text string) bool) string {
	m, ok := message.(map[string]any)
	if !ok {
		return "param message is required"
	}
	if text, ok := m["text"].(string); ok && (strings.TrimSpace(text) == "" || !fits(text)) {
		return "length of param message[text] is out of range"
	}
	replies, _ := m["quick_replies"].([]any)
	if len(replies) > 13 {
		return "too many quick replies"
	}
	for _, r := range replies {
		if title, _ := r.(map[string]any)["title"].(string); !within(title, 20) {
			return fmt.Sprintf("quick reply title %q", title)
		}
	}
	attachment, _ := m["attachment"].(map[string]any)
	if m["text"] == nil && attachment == nil {
		return "a message needs text or an attachment"
	}
	if attachment["type"] == "template" {
		payload, _ := attachment["payload"].(map[string]any)
		return templateProblem(payload)
	}
	return ""
}

func templateProblem(p map[string]any) string {
	if p["template_type"] == "button" {
		if text, _ := p["text"].(string); !within(text, 640) {
			return "template text"
		}
		return buttonsProblem(p["buttons"])
	}
	elements, _ := p["elements"].([]any)
	if len(elements) == 0 {
		return "a generic template needs elements"
	}
	for _, e := range elements {
		e := e.(map[string]any)
		title, _ := e["title"].(string)
		subtitle, _ := e["subtitle"].(string)
		if !within(title, 80) || utf16.Len(subtitle) > 80 {
			return "element title or subtitle"
		}
		if msg := buttonsProblem(e["buttons"]); msg != "" {
			return msg
		}
	}
	return ""
}

func buttonsProblem(v any) string {
	buttons, _ := v.([]any)
	if len(buttons) == 0 || len(buttons) > 3 {
		return "a template needs one to three buttons"
	}
	for _, b := range buttons {
		b := b.(map[string]any)
		title, _ := b["title"].(string)
		url, _ := b["url"].(string)
		payload, _ := b["payload"].(string)
		switch {
		case !within(title, 20):
			return fmt.Sprintf("button title %q", title)
		case b["type"] == "web_url" && !strings.HasPrefix(url, "https://") && !strings.HasPrefix(url, "http://"):
			return fmt.Sprintf("%q is not a web URL", url)
		case b["type"] == "postback" && !within(payload, 1000):
			return "postback payload"
		}
	}
	return ""
}

// within reports whether s is not empty and at most limit characters.
func within(s string, limit int) bool { return s != "" && utf16.Len(s) <= limit }
