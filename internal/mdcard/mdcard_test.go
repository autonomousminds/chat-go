package mdcard

import (
	"strings"
	"testing"

	"github.com/autonomousminds/chat-go/card"
	"github.com/autonomousminds/chat-go/markdown"
)

func TestRender(t *testing.T) {
	tests := []struct {
		name string
		card *card.Card
		want string
	}{
		{"title", &card.Card{Title: "Hello World"}, "**Hello World**"},
		{"subtitle", &card.Card{Title: "Order #1234", Subtitle: "Status update"}, "**Order #1234**  \nStatus update"},
		{"text", &card.Card{Title: "Notification", Children: []card.Child{card.Text{Content: "Your order has been shipped!"}}}, "**Notification**\n\nYour order has been shipped!"},
		{"link", &card.Card{Children: []card.Child{card.Link{URL: "https://example.com", Label: "Click here"}}}, "[Click here](https://example.com)"},
		{
			"escaped labels, Markdown body",
			&card.Card{Title: "[build_1]", Children: []card.Child{
				card.Section{card.Text{Content: "See **details**"}, card.Link{Label: "Run *1*", URL: "https://example.com/a_(b)"}},
				card.Fields{{Label: "run_id", Value: `a\b`}},
			}},
			"**\\[build\\_1\\]**\n\nSee **details**  \n[Run \\*1\\*](https://example.com/a_(b))\n\n**run\\_id:** a\\\\b",
		},
		{
			"table and form input",
			&card.Card{Children: []card.Child{card.Table{Headers: []string{"Command"}, Rows: [][]string{{"a | b"}}}, card.TextInput{ID: "notes", Label: "Notes"}}},
			"| Command |\n| --- |\n| a \\| b |\n\nNotes",
		},
		{"emoji placeholder in a title", &card.Card{Title: "{{emoji:thumbs_up}} my_job"}, `**{{emoji:thumbs_up}} my\_job**`},
		{
			"HTML and code in a value",
			&card.Card{Children: []card.Child{card.Fields{{Label: "Type", Value: "List<T> `x`"}}}},
			"**Type:** List\\<T> \\`x\\`",
		},
		{
			"divider in a section",
			&card.Card{Children: []card.Child{card.Section{card.Text{Content: "Above"}, card.Divider{}, card.Text{Content: "Below"}}}},
			"Above\n\n---\n\nBelow",
		},
		{
			"each field on its own line",
			&card.Card{Children: []card.Child{card.Fields{{Label: "Order", Value: "1"}, {Label: "Status", Value: "Shipped"}}}},
			"**Order:** 1  \n**Status:** Shipped",
		},
		{
			// A line right after a table is one more row of it.
			"table in a section",
			&card.Card{Children: []card.Child{card.Section{
				card.Text{Content: "Above"},
				card.Table{Headers: []string{"H"}, Rows: [][]string{{"r"}}},
				card.Text{Content: "Below"},
			}}},
			"Above\n\n| H |\n| --- |\n| r |\n\nBelow",
		},
		{
			"title over an image",
			&card.Card{Title: "Chart", ImageURL: "https://example.com/i.png"},
			"**Chart**\n\n![](https://example.com/i.png)\n",
		},
		{
			// GitLab runs a line that starts with a quick action.
			"quick actions in literal text",
			&card.Card{Subtitle: "/close", Children: []card.Child{card.Fields{{Label: "Log", Value: "a/b\n/merge"}}}},
			"\\/close\n\n**Log:** a/b\n\\/merge",
		},
		{
			"URLs that would end the link",
			&card.Card{Children: []card.Child{card.Section{card.Link{Label: "a", URL: "https://example.com/a b"}, card.Link{Label: "b", URL: "https://example.com/b)c"}}}},
			"[a](https://example.com/a%20b)  \n[b](https://example.com/b%29c)",
		},
		{
			"everything else",
			&card.Card{Children: []card.Child{
				card.Fields{{Label: "Order ID", Value: "12345"}},
				card.Actions{card.LinkButton{URL: "https://example.com/track", Label: "Track"}, card.Button{ID: "approve", Label: "Approve"}},
				card.Image{URL: "https://example.com/i.png", Alt: "Example"},
				card.Divider{},
				card.Text{Content: "Bold", Style: card.Bold},
				card.Text{Content: "Muted", Style: card.Muted},
			}},
			"**Order ID:** 12345\n\n[Track](https://example.com/track) • **[Approve]**\n\n![Example](https://example.com/i.png)\n\n---\n\n**Bold**\n\n_Muted_",
		},
	}
	for _, tt := range tests {
		if got := Render(tt.card, nil); got != tt.want {
			t.Errorf("%s:\n got %q\nwant %q", tt.name, got, tt.want)
		}
	}
	got := Render(&card.Card{ImageURL: "a b"}, func(u string) string { return strings.ReplaceAll(u, " ", "%20") })
	if got != "![](a%20b)\n" {
		t.Errorf("escaped URL: %q", got)
	}
}

func TestMentionsUser(t *testing.T) {
	tests := []struct {
		body string
		want bool
	}{
		{"@review[bot]", true},
		{"@reviewb", false},
		{"@review[bot]**extra**", false},
		{"**name**@review[bot]", false},
		{"name<br>@review[bot]", true},
		{"name`example`@review[bot]", true},
		{"@review`example`[bot]", false},
		{"- first\n- @review[bot]", true},
		{"> @review[bot]", false},
		{"```\n@review[bot]\n```", false},
		{"thanks @REVIEW[bot]!", true},
	}
	for _, tt := range tests {
		if got := MentionsUser(markdown.Parse(tt.body), "review[bot]", ""); got != tt.want {
			t.Errorf("MentionsUser(%q) = %v", tt.body, got)
		}
	}
	if !MentionsUser(markdown.Parse("cc @12345"), "bot", "12345") {
		t.Error("user ID not matched")
	}
}

func TestMentionsGitLabUser(t *testing.T) {
	for body, want := range map[string]bool{
		"@milo":                 true,
		"cc @Milo, please":      true,
		"thanks @milo.":         true,
		"@milo/@alice":          true,
		"@milo.smith please":    false, // another user
		"@milo/backend please":  false, // a group
		"@milo-2":               false,
		"@milo.smith and @milo": true,
		"@milo @milo.smith":     true,
		"jane@milo.com":         false,
		"`@milo`":               false,
	} {
		if got := MentionsGitLabUser(markdown.Parse(body), "milo"); got != want {
			t.Errorf("MentionsGitLabUser(%q) = %v", body, got)
		}
	}
	if MentionsGitLabUser(markdown.Parse("@ x"), "") {
		t.Error("an empty name is mentioned")
	}
}
