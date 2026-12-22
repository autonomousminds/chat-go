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
			"**\\[build_1\\]**\n\nSee **details**  \n[Run \\*1\\*](https://example.com/a_(b))\n\n**run_id:** a\\b",
		},
		{
			"table and form input",
			&card.Card{Children: []card.Child{card.Table{Headers: []string{"Command"}, Rows: [][]string{{"a | b"}}}, card.TextInput{ID: "notes", Label: "Notes"}}},
			"| Command |\n| --- |\n| a \\| b |\n\nNotes",
		},
		{"emoji placeholder in a title", &card.Card{Title: "{{emoji:thumbs_up}} my_job"}, `**{{emoji:thumbs_up}} my_job**`},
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
			"\\/close\n\n**Log:** a/b  \n\\/merge",
		},
		{
			"block markers in literal text",
			&card.Card{Title: "Issues", Subtitle: "# 5 open", Children: []card.Child{card.Fields{{Label: "Log", Value: "1. a\n- b\n---"}}}},
			"**Issues**  \n\\# 5 open\n\n**Log:** 1. a  \n\\- b  \n\\---",
		},
		{
			"definitions and footnotes in literal text",
			&card.Card{Subtitle: "[!NOTE]: https://example.com\n[^1]: a", Children: []card.Child{card.Fields{{Label: "a", Value: "[^1]"}}}},
			"\\[!NOTE\\]: https://example.com  \n\\[^1\\]: a\n\n**a:** \\[^1\\]",
		},
		{
			"no underline in a subtitle",
			&card.Card{Title: "T", Subtitle: "==="},
			"**T**  \n\\===",
		},
		{
			"strikethrough, entities and addresses in a value",
			&card.Card{Children: []card.Child{card.Fields{{Label: "a", Value: "~~x~~ &copy; https://a.b/x_y_z"}}}},
			"**a:** \\~\\~x\\~\\~ \\&copy; https://a.b/x_y_z",
		},
		{
			"Windows line ends",
			&card.Card{Subtitle: "- a\r\n- b", Children: []card.Child{
				card.Fields{{Label: "Log", Value: "a\r\n# b"}},
				card.Text{Content: "a\r\n\r\nb", Style: card.Bold},
			}},
			"\\- a  \n\\- b\n\n**Log:** a  \n\\# b\n\n**a**\n\n**b**",
		},
		{
			// GitHub takes a backslash that touches an address as part of it.
			"escapes next to an address",
			&card.Card{Title: "[https://a.b/c_d]", Children: []card.Child{
				card.Fields{{Label: "a", Value: "*https://a.b/~c*, www.a.b[1] or https://a.b/c_d."}},
				card.Link{Label: "[https://a.b]", URL: "https://c.d"},
			}},
			`**\[<https://a.b/c_d>\]**` + "\n\n" +
				`**a:** \*<https://a.b/~c>\*, [www.a.b](http://www.a.b)\[1\] or https://a.b/c_d.` + "\n\n" +
				`[\[https://a.b\]](https://c.d)`,
		},
		{
			"parentheses in and around an address",
			&card.Card{Title: "[https://a.b/c_(d)]", Subtitle: "*(see https://a.b/c)*"},
			`**\[<https://a.b/c_(d)>\]**` + "  \n" + `\*(see <https://a.b/c>)\*`,
		},
		{
			"punctuation at either end of an address",
			&card.Card{Title: "[https://_a.b]", Subtitle: "https://a.b([c]) [http://...]"},
			`**\[<https://_a.b>\]**` + "  \n" + `<https://a.b>(\[c\]) \[http&#58;//...\]`,
		},
		{
			// GitHub would link "www.\*.a.b", with the backslash.
			"prefix of what is no address",
			&card.Card{Title: "www.*.a.b", Subtitle: "www.a.b and www. or awww.*"},
			`**www&#46;\*.a.b**` + "  \n" + `www.a.b and www. or awww.\*`,
		},
		{
			"address with a host to fill in",
			&card.Card{Title: "https://$HOST/a", Subtitle: "https://api.${HOST}/_b https://a.b/?c=$D https://$u@a.b"},
			`**https&#58;//\$HOST/a**` + "  \n" + `https&#58;//api.\${HOST}/\_b <https://a.b/?c=$D> <https://$u@a.b>`,
		},
		{
			// GitLab would link "www.a.b\]".
			"address without a scheme in brackets",
			&card.Card{Subtitle: "[www.a.b]"},
			`\[[www.a.b](http://www.a.b)\]`,
		},
		{
			"entity in an address",
			&card.Card{Subtitle: "https://a.b/?c=1&amp;d=2"},
			`[https://a.b/?c=1\&amp;d=2](https://a.b/?c=1\&amp;d=2)`,
		},
		{
			// GitLab would show "HOME/" as a formula.
			"dollar signs in literal text",
			&card.Card{Title: "$HOME/$USER", Children: []card.Child{card.Fields{{Label: "Cost", Value: "$5 or 10$"}}, card.Text{Content: "$a$"}}},
			`**\$HOME/\$USER**` + "\n\n" + `**Cost:** \$5 or 10\$` + "\n\n$a$",
		},
		{
			// GitLab would hide a line that reads as a footnote's definition.
			"caret at the start of a link's label",
			&card.Card{Children: []card.Child{card.Link{Label: "^1]: a", URL: "u"}}},
			`[\^1\]: a](u)`,
		},
		{
			// GitHub shows the escapes in "[^\*a]", for it could be a footnote.
			"caret at the start of a button's label",
			&card.Card{Children: []card.Child{card.Actions{card.Button{Label: "^*a"}, card.Button{Label: "^ https://a.b/c"}}}},
			`**\[^\*a\]** • **\[^ <https://a.b/c>\]**`,
		},
		{
			// GitHub does not show "**~ 5 min**" in bold.
			"tilde at the start of a label",
			&card.Card{Title: "~ 5 min", Children: []card.Child{card.Text{Content: "~ 5 min", Style: card.Muted}}},
			"**\\~ 5 min**\n\n_\\~ 5 min_",
		},
		{
			// GitHub does not show "**✅**a****" in bold.
			"emoji next to markup in styled text",
			&card.Card{Children: []card.Child{
				card.Text{Content: "{{emoji:check}}**a**", Style: card.Bold},
				card.Text{Content: "✅**a**", Style: card.Bold},
				card.Text{Content: "✅ a", Style: card.Bold},
			}},
			"{{emoji:check}}**a**\n\n✅**a**\n\n**✅ a**",
		},
		{
			"other symbols next to markup in styled text",
			&card.Card{Children: []card.Child{
				card.Text{Content: "→**a**", Style: card.Bold},
				card.Text{Content: "€**5**", Style: card.Bold},
				card.Text{Content: "→ &copy; a", Style: card.Bold},
			}},
			"→**a**\n\n€**5**\n\n**→ &copy; a**",
		},
		{
			"star at the end of styled text",
			&card.Card{Children: []card.Child{
				card.Text{Content: "Email *", Style: card.Bold},
				card.Text{Content: "Total*", Style: card.Bold},
				card.Text{Content: "*a b*", Style: card.Bold},
				card.Text{Content: "https://a.b/c*", Style: card.Muted},
			}},
			"**Email \\***\n\n**Total\\***\n\n***a b***\n\n_https://a.b/c*_",
		},
		{
			"tilde at either end of styled text",
			&card.Card{Children: []card.Child{card.Text{Content: "~\n5 min", Style: card.Bold}, card.Text{Content: "a ~", Style: card.Muted}}},
			"**\\~\n5 min**\n\n_a \\~_",
		},
		{
			"label of a form input",
			&card.Card{Children: []card.Child{card.TextInput{Label: "# of *seats*"}}},
			`\# of \*seats\*`,
		},
		{
			"labels on one line",
			&card.Card{Title: " a\n\nb ", Children: []card.Child{card.Link{Label: "c\n\nd", URL: "u"}}},
			"**a b**\n\n[c d](u)",
		},
		{
			"space, blank lines and markup in styled text",
			&card.Card{Children: []card.Child{
				card.Text{Content: "Total: ", Style: card.Bold},
				card.Text{Content: "a\n\nb", Style: card.Bold},
				card.Text{Content: "*a*", Style: card.Bold},
				card.Text{Content: "_a_", Style: card.Muted},
				card.Text{Content: "1. a", Style: card.Bold},
				card.Text{Content: "2026.", Style: card.Bold},
			}},
			"**Total:**\n\n**a**\n\n**b**\n\n***a***\n\n_a_\n\n**1. a**\n\n**2026.**",
		},
		{
			// Markers around a list or a code block would show as they are.
			"blocks in styled text",
			&card.Card{Children: []card.Child{
				card.Text{Content: "- a\n- b", Style: card.Bold},
				card.Text{Content: "```\na\n\nb\n```", Style: card.Muted},
				card.Text{Content: "1. a\n2. b", Style: card.Bold},
				card.Text{Content: "| a | b |\n| - | - |\n| 1 | 2 |", Style: card.Muted},
				card.Text{Content: "## a\n\nb", Style: card.Bold},
				card.Text{Content: "> a", Style: card.Muted},
				card.Text{Content: "- [x] a", Style: card.Bold},
				card.Text{Content: "a\n\n    b", Style: card.Bold},
				card.Text{Content: "a\n- b\n\n  c", Style: card.Bold},
			}},
			"- a\n- b\n\n```\na\n\nb\n```\n\n1. a\n2. b\n\n| a | b |\n| - | - |\n| 1 | 2 |\n\n## a\n\n**b**\n\n> a\n\n- [x] a\n\n**a**\n\n    b\n\na\n- b\n\n  c",
		},
		{
			"nothing for empty elements",
			&card.Card{Children: []card.Child{card.Text{Style: card.Bold}, card.Actions{}, card.Table{}, card.Text{Content: "a"}}},
			"a",
		},
		{
			"alignment and cells beyond the header",
			&card.Card{Children: []card.Child{
				card.Table{Headers: []string{"a", "b"}, Align: []card.Alignment{card.AlignLeft, card.AlignRight}, Rows: [][]string{{"1", "2", "3"}}},
				card.Table{Rows: [][]string{{"x"}}, Align: []card.Alignment{card.AlignCenter}},
			}},
			"| a | b |  |\n| :--- | ---: | --- |\n| 1 | 2 | 3 |\n\n|  |\n| :---: |\n| x |",
		},
		{
			"code in cells",
			&card.Card{Children: []card.Child{card.Table{
				Headers: []string{"`C:\\dir`", `C:\dir`},
				Rows:    [][]string{{"``a`\\d|b`` \\ `\\.`", "a ` \\ |"}},
			}}},
			"| `C:\\dir` | C:\\\\dir |\n| --- | --- |\n| ``a`\\d\\|b`` \\\\ `\\.` | a ` \\\\ \\| |",
		},
		{
			"backtick in a link in a cell",
			&card.Card{Children: []card.Child{card.Table{Headers: []string{"[a](https://a.b/`c) C:\\* `\\d`"}}}},
			"| [a](https://a.b/`c) C:\\\\* `\\d` |\n| --- |",
		},
		{
			"code in what is no link or tag in a cell",
			&card.Card{Children: []card.Child{card.Table{Headers: []string{"<a=`C:\\d`>", "](`C:\\d`)", "<a b='`'> \\* `\\d`"}}}},
			"| <a=`C:\\d`> | ](`C:\\d`) | <a b='`'> \\\\* `\\d` |\n| --- | --- | --- |",
		},
		{
			"indented code at the start of styled text",
			&card.Card{Children: []card.Child{
				card.Text{Content: "\n    a\n\n    b\n", Style: card.Bold},
				card.Text{Content: "    a", Style: card.Muted},
				card.Text{Content: "\n  a", Style: card.Muted},
			}},
			"    a\n\n    b\n\n    a\n\n_a_",
		},
		{
			"URLs that would end the link",
			&card.Card{Children: []card.Child{card.Section{card.Link{Label: "a", URL: "https://example.com/a b"}, card.Link{Label: "b", URL: "https://example.com/b)c"}, card.Link{Label: "c", URL: "https://example.com/)c("}, card.Link{Label: "d", URL: "https://example.com/\t\\"}}}},
			"[a](https://example.com/a%20b)  \n[b](https://example.com/b%29c)  \n[c](https://example.com/%29c%28)  \n[d](https://example.com/%09%5C)",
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

// TestRenderKeepsBlocksApart reads cards back as Markdown: a list or table
// must not take in the item after it, and a chart must be a table.
func TestRenderKeepsBlocksApart(t *testing.T) {
	table := card.Table{Headers: []string{"H"}, Rows: [][]string{{"r"}}}
	series := []card.Series{{Name: "Sales", Data: []card.Point{{Label: "Jan", Value: 1}}}}
	tests := []struct {
		name  string
		child card.Child
		want  string
	}{
		{"list", card.Section{card.Text{Content: "Found:\n- a\n- b"}, card.Actions{card.Button{Label: "Go"}}}, "paragraph list paragraph"},
		{"one bullet", card.Section{card.Text{Content: "- a"}, card.Text{Content: "after"}}, "list paragraph"},
		{"quote", card.Section{card.Text{Content: "> a"}, card.Text{Content: "after"}}, "blockquote paragraph"},
		{"table in text", card.Section{card.Text{Content: "| H |\n| --- |\n| r |"}, card.Text{Content: "after"}}, "table paragraph"},
		{"indented code", card.Section{card.Text{Content: "Above"}, card.Text{Content: "    a", Style: card.Muted}, card.Text{Content: "Mid"}, card.Text{Content: "\ta"}}, "paragraph code paragraph code"},
		{"numbered list after text", card.Section{card.Text{Content: "Steps"}, card.Text{Content: "2. b"}}, "paragraph list"},
		{"rule in text", card.Section{card.Text{Content: "Above"}, card.Text{Content: "---"}, card.Text{Content: "after"}}, "paragraph rule paragraph"},
		{"HTML in text", card.Section{card.Text{Content: "<details>"}, card.Text{Content: "after"}}, "html paragraph"},
		{"underline of a table's header in text", card.Section{card.Text{Content: "Above"}, card.Text{Content: ":---"}, card.Text{Content: "after"}}, "paragraph paragraph paragraph"},
		{"nested section", card.Section{card.Section{table}, card.Text{Content: "after"}}, "table paragraph"},
		{"chart without an axis label", card.Chart{Title: "Sales", Kind: card.Bar, Categories: []string{"Jan"}, Series: series}, "paragraph table"},
		{"pie chart", card.Chart{Title: "Sales", Kind: card.Pie, Segments: []card.Point{{Label: "x", Value: 3}}}, "paragraph table"},
	}
	for _, tt := range tests {
		got := Render(&card.Card{Children: []card.Child{tt.child}}, nil)
		var kinds []string
		for _, n := range markdown.Parse(got).Children {
			kinds = append(kinds, kind(n))
		}
		if strings.Join(kinds, " ") != tt.want {
			t.Errorf("%s: %q reads as %v, want %s", tt.name, got, kinds, tt.want)
		}
	}
	got := Render(&card.Card{Children: []card.Child{card.Section{card.Text{Content: "a[^1]"}, card.Text{Content: "[^1]: b"}}}}, nil)
	if want := "a[^1]\n\n[^1]: b"; got != want {
		t.Errorf("footnote %q, want %q", got, want)
	}
	got = Render(&card.Card{Children: []card.Child{card.Section{card.Text{Content: "[a]"}, card.Text{Content: "[a]: https://a.b"}}}}, nil)
	if want := "[a]\n\n[a]: https://a.b"; got != want {
		t.Errorf("link definition %q, want %q", got, want)
	}
	got = Render(&card.Card{Children: []card.Child{card.Chart{Title: "a_b*", Kind: card.Bar, Categories: []string{"Jan"}, Series: series}}}, nil)
	if want := "a_b\\*\n\n|     | Sales |\n| ----|------ |\n| Jan | 1 |"; got != want {
		t.Errorf("chart %q, want %q", got, want)
	}
	pipes := card.Chart{Kind: card.Bar, Categories: []string{"Jan | EU"}, Series: []card.Series{{Name: "A|B", Data: []card.Point{{Label: "Jan | EU", Value: 42}}}}}
	got = Render(&card.Card{Children: []card.Child{pipes}}, nil)
	rows := markdown.Parse(got).Children[0].(*markdown.Table).Children
	for i, want := range []string{"|A|B", "Jan | EU|42"} {
		var cells []string
		for _, c := range rows[i].(*markdown.TableRow).Children {
			cells = append(cells, markdown.PlainText(c))
		}
		if strings.Join(cells, "|") != want {
			t.Errorf("row %d is %q, want %q", i, cells, want)
		}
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
		{"[@review[bot]](https://example.com)", true},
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

func TestMentionsUserNotALongerName(t *testing.T) {
	for body, want := range map[string]bool{
		"@milo":                 true,
		"cc @Milo, please":      true,
		"thanks @milo.":         true,
		"@milo/@alice":          true,
		"@milo.smith please":    false, // another GitLab user
		"@milo/backend please":  false, // a team or group
		"@milo-2":               false,
		"https://a.b/@milo":     false,
		"www.a.b/@milo":         false,
		"[@milo](https://a.b)":  true,
		"@milo.smith and @milo": true,
		"@milo @milo.smith":     true,
		"jane@milo.com":         false,
		"`@milo`":               false,
	} {
		if got := MentionsUser(markdown.Parse(body), "milo"); got != want {
			t.Errorf("MentionsUser(%q) = %v", body, got)
		}
	}
	if MentionsUser(markdown.Parse("@ x"), "") {
		t.Error("an empty name is mentioned")
	}
}

// kind is the mdast type of a top-level node.
func kind(n markdown.Node) string {
	switch n.(type) {
	case *markdown.Paragraph:
		return "paragraph"
	case *markdown.List:
		return "list"
	case *markdown.Blockquote:
		return "blockquote"
	case *markdown.Table:
		return "table"
	case *markdown.ThematicBreak:
		return "rule"
	case *markdown.HTML:
		return "html"
	case *markdown.Code:
		return "code"
	}
	return "other"
}
