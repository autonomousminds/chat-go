package whatsapp

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/autonomousminds/chat-go/card"
)

func TestCardText(t *testing.T) {
	tests := []struct {
		name string
		card *card.Card
		want string
	}{
		{"title", &card.Card{Title: "Hello World"}, "*Hello World*"},
		{"subtitle", &card.Card{Title: "Order #1234", Subtitle: "Status update"}, "*Order #1234*\nStatus update"},
		{"text", &card.Card{Title: "Notification", Children: []card.Child{card.Text{Content: "Your order has been shipped!"}}},
			"*Notification*\n\nYour order has been shipped!"},
		{"fields", &card.Card{Children: []card.Child{card.Fields{{Label: "Order ID", Value: "12345"}, {Label: "Status", Value: "Shipped"}}}},
			"*Order ID:* 12345\n*Status:* Shipped"},
		{"buttons", &card.Card{Children: []card.Child{card.Actions{
			card.LinkButton{Label: "Track Order", URL: "https://example.com/track"},
			card.Button{ID: "approve", Label: "Approve"},
		}}}, "Track Order: https://example.com/track | [Approve]"},
		{"image and divider", &card.Card{Title: "Pic", ImageURL: "https://example.com/a.png", Children: []card.Child{
			card.Image{URL: "https://example.com/b.png", Alt: "B"}, card.Divider{}, card.Text{Content: "end", Style: card.Muted},
		}}, "*Pic*\n\nhttps://example.com/a.png\n\nB: https://example.com/b.png\n\n---\n\n_end_"},
		{"escaping", &card.Card{Title: "a*b", Children: []card.Child{card.Text{Content: "snake_case \\~x\\~", Style: card.Bold}}},
			"*a*b*\n\n*snake_case \\~x\\~*"},
		{"a star inside bold", &card.Card{Title: "4* Hotel Adler"}, `*4\* Hotel Adler*`},
		{"space around a title", &card.Card{Title: "Order ", Children: []card.Child{card.Text{Content: " ", Style: card.Bold}, card.Text{Content: "end"}}},
			"*Order* \n\nend"},
		{"styled markdown", &card.Card{Children: []card.Child{
			card.Text{Content: "**Total:** 5", Style: card.Bold}, card.Text{Content: "See **the** [docs](https://x.dev)", Style: card.Muted},
		}}, "*Total: 5*\n\n_See *the* docs (https://x.dev)_"},
		{"markdown", &card.Card{Children: []card.Child{card.Text{Content: "**Total:** 5\n- [Docs](https://x.dev)"}}}, "*Total:* 5\n\n- Docs (https://x.dev)"},
		{"bold lines", &card.Card{Children: []card.Child{card.Text{Content: "a\nb", Style: card.Bold}}}, "*a*\n*b*"},
		{"link and table", &card.Card{Children: []card.Child{
			card.Link{Label: "Docs", URL: "https://x.dev"}, card.Table{Headers: []string{"A"}, Rows: [][]string{{"1"}}},
		}}, "Docs: https://x.dev\n\n```\n" + card.ChildFallbackText(card.Table{Headers: []string{"A"}, Rows: [][]string{{"1"}}}) + "\n```"},
		{"select", &card.Card{Title: "Pick", Children: []card.Child{card.Actions{card.Select{ID: "s", Label: "S"}}, card.Text{Content: "end"}}},
			"*Pick*\n\nend"},
	}
	for _, tt := range tests {
		if got := CardText(tt.card); got != tt.want {
			t.Errorf("%s: CardText = %q, want %q", tt.name, got, tt.want)
		}
	}
}

func TestRenderCard(t *testing.T) {
	yesNo := card.Actions{card.Button{ID: "btn_yes", Label: "Yes"}, card.Button{ID: "btn_no", Label: "No", Value: "n"}}
	visit := card.Actions{card.LinkButton{Label: "Visit", URL: "https://example.com"}}
	tests := []struct {
		name string
		card *card.Card
		opts CardOptions
		want string // JSON of the interactive message, or "text"
	}{
		{"reply buttons", &card.Card{Title: "Choose an action", Children: []card.Child{card.Text{Content: "What would you like to do?"}, yesNo}}, CardOptions{},
			`{"type":"button","header":{"type":"text","text":"Choose an action"},"body":{"text":"What would you like to do?"},"action":{"buttons":[{"type":"reply","reply":{"id":"chat:{\"a\":\"btn_yes\"}","title":"Yes"}},{"type":"reply","reply":{"id":"chat:{\"a\":\"btn_no\",\"v\":\"n\"}","title":"No"}}]}}`},
		{"at most three buttons", &card.Card{Children: []card.Child{card.Actions{
			card.Button{ID: "1", Label: "One"}, card.Button{ID: "2", Label: "Two"}, card.Button{ID: "3", Label: "Three"}, card.Button{ID: "4", Label: "Four"},
		}}}, CardOptions{},
			`{"type":"button","body":{"text":"Please choose an option"},"action":{"buttons":[{"type":"reply","reply":{"id":"chat:{\"a\":\"1\"}","title":"One"}},{"type":"reply","reply":{"id":"chat:{\"a\":\"2\"}","title":"Two"}},{"type":"reply","reply":{"id":"chat:{\"a\":\"3\"}","title":"Three"}}]}}`},
		{"markdown in the body", &card.Card{Children: []card.Child{card.Text{Content: "**Total:** 5"}, card.Actions{card.Button{ID: "1", Label: "One"}}}}, CardOptions{},
			`{"type":"button","body":{"text":"*Total:* 5"},"action":{"buttons":[{"type":"reply","reply":{"id":"chat:{\"a\":\"1\"}","title":"One"}}]}}`},
		{"link buttons listed in the body", &card.Card{Children: []card.Child{card.Text{Content: "Pick one"}, card.Actions{
			card.Button{ID: "approve", Label: "Approve"}, card.LinkButton{Label: "Docs", URL: "https://example.com/docs"},
		}}}, CardOptions{},
			`{"type":"button","body":{"text":"Pick one\nDocs: https://example.com/docs"},"action":{"buttons":[{"type":"reply","reply":{"id":"chat:{\"a\":\"approve\"}","title":"Approve"}}]}}`},
		{"literal stars in the body", &card.Card{Subtitle: "*new*", Children: []card.Child{
			card.Fields{{Label: "Files", Value: "*all*"}}, card.Actions{card.Button{ID: "1", Label: "One"}, card.LinkButton{Label: "_All_", URL: "https://x.dev"}},
		}}, CardOptions{},
			`{"type":"button","body":{"text":"\\*new\\*\nFiles: \\*all\\*\n\\_All\\_: https://x.dev"},"action":{"buttons":[{"type":"reply","reply":{"id":"chat:{\"a\":\"1\"}","title":"One"}}]}}`},
		{"buttons in a section", &card.Card{Children: []card.Child{card.Section{card.Text{Content: "Hi"}, yesNo}}}, CardOptions{},
			`{"type":"button","body":{"text":"Hi"},"action":{"buttons":[{"type":"reply","reply":{"id":"chat:{\"a\":\"btn_yes\"}","title":"Yes"}},{"type":"reply","reply":{"id":"chat:{\"a\":\"btn_no\",\"v\":\"n\"}","title":"No"}}]}}`},
		{"buttons of every row", &card.Card{ImageURL: "https://x.dev/a.png", Children: []card.Child{
			card.Actions{card.Button{ID: "1", Label: "One"}}, card.Link{Label: "Docs", URL: "https://x.dev"}, card.Actions{card.Button{ID: "2", Label: "Two"}},
		}}, CardOptions{},
			`{"type":"button","body":{"text":"https://x.dev/a.png\nDocs (https://x.dev)"},"action":{"buttons":[{"type":"reply","reply":{"id":"chat:{\"a\":\"1\"}","title":"One"}},{"type":"reply","reply":{"id":"chat:{\"a\":\"2\"}","title":"Two"}}]}}`},
		{"one link button", &card.Card{Title: "Links only", Children: []card.Child{visit}}, CardOptions{},
			`{"type":"cta_url","header":{"type":"text","text":"Links only"},"body":{"text":"Open link"},"action":{"name":"cta_url","parameters":{"display_text":"Visit","url":"https://example.com"}}}`},
		{"one link button with content", &card.Card{Children: []card.Child{card.Text{Content: "Dates"}, card.Fields{{Label: "When", Value: "May"}}, card.Section{visit}}}, CardOptions{},
			`{"type":"cta_url","body":{"text":"Dates\nWhen: May"},"action":{"name":"cta_url","parameters":{"display_text":"Visit","url":"https://example.com"}}}`},
		{"cta disabled", &card.Card{Children: []card.Child{visit}}, CardOptions{NoCTAURL: true}, "text"},
		{"two link buttons", &card.Card{Children: []card.Child{visit, visit}}, CardOptions{}, "text"},
		{"not a web link", &card.Card{Children: []card.Child{card.Actions{card.LinkButton{Label: "Mail", URL: "mailto:a@b.c"}}}}, CardOptions{}, "text"},
		{"blank label", &card.Card{Children: []card.Child{card.Actions{card.LinkButton{Label: " ", URL: "https://example.com"}}}}, CardOptions{}, "text"},
		{"header image", &card.Card{ImageURL: "https://example.com/a.png", Children: []card.Child{visit}}, CardOptions{}, "text"},
		{"image element", &card.Card{Children: []card.Child{card.Image{URL: "https://example.com/a.png"}, visit}}, CardOptions{}, "text"},
		{"table", &card.Card{Children: []card.Child{card.Table{Headers: []string{"a"}}, visit}}, CardOptions{}, "text"},
		{"no actions", &card.Card{Title: "Info only", Children: []card.Child{card.Text{Content: "Just some info"}}}, CardOptions{}, "text"},
	}
	for _, tt := range tests {
		in, text := RenderCard(tt.card, tt.opts)
		if tt.want == "text" {
			if in != nil || text == "" {
				t.Errorf("%s: got interactive %+v, want text", tt.name, in)
			}
			continue
		}
		got, _ := json.Marshal(in)
		if string(got) != tt.want || text != "" {
			t.Errorf("%s:\n got %s\nwant %s", tt.name, got, tt.want)
		}
	}
}

func TestDisabledButtonsCannotBePressed(t *testing.T) {
	c := &card.Card{Children: []card.Child{card.Actions{card.Button{ID: "off", Label: "Off", Disabled: true}, card.Button{ID: "on", Label: "On"}}}}
	in, _ := RenderCard(c, CardOptions{})
	if in == nil || len(in.Action.Buttons) != 1 || in.Action.Buttons[0].Reply.Title != "On" {
		t.Errorf("RenderCard = %+v", in)
	}
}

func TestRenderCardFitsLimits(t *testing.T) {
	tests := []struct {
		header, body       int
		wantHead, wantBody string
	}{
		{60, 1024, strings.Repeat("h", 60), strings.Repeat("b", 1024)},
		{61, 1025, strings.Repeat("h", 59) + "…", strings.Repeat("h", 61) + "\n" + strings.Repeat("b", 961) + "…"},
	}
	for _, tt := range tests {
		in, _ := RenderCard(&card.Card{Title: strings.Repeat("h", tt.header), Children: []card.Child{
			card.Text{Content: strings.Repeat("b", tt.body)},
			card.Actions{card.Button{ID: "fits", Label: strings.Repeat("a", 20)}, card.Button{ID: "long", Label: strings.Repeat("b", 21)}},
		}}, CardOptions{})
		if in.Header.Text != tt.wantHead || in.Body.Text != tt.wantBody {
			t.Errorf("header %d, body %d: got %d and %d characters", tt.header, tt.body, len(in.Header.Text), len(in.Body.Text))
		}
		if got := in.Action.Buttons[0].Reply.Title; got != strings.Repeat("a", 20) {
			t.Errorf("20-character title cut to %q", got)
		}
		if got := in.Action.Buttons[1].Reply.Title; got != strings.Repeat("b", 19)+"…" {
			t.Errorf("21-character title = %q", got)
		}
	}
}

func TestRenderCardConvertsEmojiBeforeCutting(t *testing.T) {
	in, _ := RenderCard(&card.Card{Children: []card.Child{card.Actions{card.Button{ID: "ok", Label: "{{emoji:thumbs_up}} Yes please, go on now"}}}},
		CardOptions{Emoji: func(s string) string { return strings.ReplaceAll(s, "{{emoji:thumbs_up}}", "👍") }})
	if got := in.Action.Buttons[0].Reply.Title; got != "👍 Yes please, go o…" {
		t.Errorf("title = %q", got)
	}
}

func TestCardEmojiBesideLiteralMarkers(t *testing.T) {
	c := &card.Card{Children: []card.Child{
		card.Fields{{Label: "Status", Value: "_x_ {{emoji:thumbs_up}}"}},
		card.Table{Headers: []string{"A", "B"}, Rows: [][]string{{"{{emoji:thumbs_up}}", "1"}}},
	}}
	_, got := RenderCard(c, CardOptions{Emoji: func(s string) string { return strings.ReplaceAll(s, "{{emoji:thumbs_up}}", "+1") }})
	if want := "*Status:* \\_x\\_ +1\n\n```\nA  | B\n---|--\n+1 | 1\n```"; got != want {
		t.Errorf("card = %q, want %q", got, want)
	}
}

func TestCutButtonTitlesStayDifferent(t *testing.T) {
	in, _ := RenderCard(&card.Card{Title: "Export", Children: []card.Child{card.Actions{
		card.Button{ID: "pdf", Label: "Download the full report as PDF"},
		card.Button{ID: "csv", Label: "Download the full report as CSV"},
		card.Button{ID: "xls", Label: "Download the full report as Excel"},
	}}}, CardOptions{})
	var got []string
	for _, b := range in.Action.Buttons {
		got = append(got, b.Reply.Title)
	}
	// WhatsApp refuses a message with two buttons of the same title.
	if want := "Download the full r…|Download the full… 2|Download the full… 3"; strings.Join(got, "|") != want {
		t.Errorf("titles %q, want %q", strings.Join(got, "|"), want)
	}
}
