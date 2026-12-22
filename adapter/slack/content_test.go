package slack

import (
	"encoding/json"
	"net/url"
	"slices"
	"strings"
	"testing"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/markdown"
)

func TestMessageContent(t *testing.T) {
	tests := []struct {
		name  string
		event string
		want  string // as Markdown
	}{
		{
			name:  "text",
			event: `{"text":"*hi* <@U1>"}`,
			want:  "**hi** @alice",
		},
		{
			name: "layout blocks stand in for the text",
			event: `{"text":"fallback","blocks":[
				{"type":"header","text":{"type":"plain_text","text":"Deploy *failed*"}},
				{"type":"section","text":{"type":"mrkdwn","text":"by <@U1>"},"fields":[{"type":"mrkdwn","text":"*Env*\nprod"}]},
				{"type":"divider"},
				{"type":"context","elements":[{"type":"image","image_url":"x"},{"type":"mrkdwn","text":"at noon"}]},
				{"type":"image","title":{"type":"plain_text","text":"graph"}},
				{"type":"actions","elements":[{"type":"button","text":{"type":"plain_text","text":"Retry"}}]}]}`,
			want: "Deploy \\*failed\\*\n\nby @alice\n\n**Env**\nprod\n\nat noon\n\ngraph",
		},
		{
			name: "rich text among layout blocks",
			event: `{"text":"fallback <@U1|al>","blocks":[
				{"type":"header","text":{"type":"plain_text","text":"Deal"}},
				{"type":"rich_text","elements":[{"type":"rich_text_section","elements":[{"type":"user","user_id":"U1"},{"type":"text","text":" won","style":{"bold":true}}]}]},
				{"type":"section","text":{"type":"mrkdwn","text":"by *us*"}}]}`,
			want: "Deal\n\n@al **won**\n\nby **us**",
		},
		{
			name: "rich text above buttons",
			event: `{"text":"a_b_","blocks":[
				{"type":"rich_text","elements":[{"type":"rich_text_section","elements":[{"type":"text","text":"a"},{"type":"text","text":" b","style":{"bold":true}}]}]},
				{"type":"divider"},{"type":"actions","elements":[]},{"type":"context_actions","elements":[{"type":"feedback_buttons"}]}]}`,
			want: "a **b**",
		},
		{
			name: "a divider above a table is not the text",
			event: `{"text":"after","blocks":[{"type":"divider"},{"type":"table","rows":[[{"type":"raw_text","text":"x"}]]},
				{"type":"rich_text","elements":[{"type":"rich_text_section","elements":[{"type":"text","text":"after"}]}]}]}`,
			want: "|     |\n| --- |\n| x   |\n\nafter",
		},
		{
			name:  "a block of an unknown kind leaves the text",
			event: `{"text":"fallback","blocks":[{"type":"section","text":{"type":"mrkdwn","text":"shown"}},{"type":"new"}]}`,
			want:  "fallback",
		},
		{
			name:  "blocks without text leave the text",
			event: `{"text":"fallback","blocks":[{"type":"divider"},{"type":"section","text":{"type":"mrkdwn","text":" "}}]}`,
			want:  "fallback",
		},
		{
			name: "attachment with plain and mrkdwn fields",
			event: `{"text":"alert","attachments":[{"pretext":"rm *.log","title":"Bug","title_link":"https://x.com/1","text":"*down*",
				"fields":[{"title":"Host","value":"a_b"},{"title":"Up"}],"mrkdwn_in":["text"],"fallback":"unused"}]}`,
			want: "alert\n\nrm \\*.log\\\n[Bug](https://x.com/1)\n\n**down**\n\nHost: a_b\\\nUp",
		},
		{
			name: "attachment with blocks",
			event: `{"attachments":[{"color":"#f00","fallback":"[no preview available]","blocks":[
				{"type":"section","text":{"type":"mrkdwn","text":"*Build* failed"}},
				{"type":"new"},
				{"type":"rich_text","elements":[{"type":"rich_text_section","elements":[{"type":"user","user_id":"U1"}]}]}]}]}`,
			want: "**Build** failed\n\n@alice",
		},
		{
			name:  "attachment with blocks that have no text",
			event: `{"text":"see","attachments":[{"fallback":"[no preview available]","blocks":[{"type":"image","image_url":"x"}]}]}`,
			want:  "see",
		},
		{
			name: "forwarded message",
			event: `{"text":"summarize","attachments":[{"is_msg_unfurl":true,"is_share":true,"from_url":"https://x.slack.com/archives/C7/p1700000000000100",
				"author_name":"Bob *B*","text":"flat","fallback":"unused","message_blocks":[{"team":"T0","channel":"C7","ts":"1700000000.000100","message":{"blocks":[
					{"type":"rich_text","elements":[{"type":"rich_text_section","elements":[{"type":"text","text":"ship "},{"type":"text","text":"it","style":{"bold":true}}]}]}]}}]}]}`,
			want: "summarize\n\n> Bob \\*B\\*:\n\n> ship **it**",
		},
		{
			name:  "forwarded message without blocks or words of its own",
			event: `{"text":"","attachments":[{"is_share":true,"author_name":"Bob","text":"*late* <@U1>"}]}`,
			want:  "> Bob:\n\n> **late** @alice",
		},
		{
			name: "forwarded message with a block of an unknown kind",
			event: `{"attachments":[{"is_share":true,"text":"all of it","message_blocks":[{"message":{"blocks":[
				{"type":"section","text":{"type":"mrkdwn","text":"some"}},{"type":"new"}]}}]}]}`,
			want: "> all of it",
		},
		{
			name:  "attachment with only a fallback",
			event: `{"attachments":[{"fallback":"Build 1 passed"}]}`,
			want:  "Build 1 passed",
		},
		{
			name:  "previews of links are not content",
			event: `{"text":"see","attachments":[{"from_url":"https://x.com","text":"theirs"},{"is_msg_unfurl":true,"text":"theirs"},{"is_app_unfurl":true,"text":"theirs"}]}`,
			want:  "see",
		},
		{
			name: "tables before and after the text",
			event: `{"text":"between","blocks":[
				{"type":"data_table","rows":[[{"type":"raw_text","text":"H"}],[{"type":"raw_number","value":2.5}]]},
				{"type":"rich_text","elements":[]},
				{"type":"table","rows":[[{"type":"rich_text","elements":[{"type":"rich_text_section","elements":[{"type":"user","user_id":"U1"}]}]}]]}]}`,
			want: "| H   |\n| --- |\n| 2.5 |\n\nbetween\n\n|        |\n| ------ |\n| @alice |",
		},
		{
			name: "a list keeps its structure",
			event: `{"text":"• one\n    ◦ two","blocks":[{"type":"rich_text","elements":[
				{"type":"rich_text_section","elements":[{"type":"text","text":"Steps:\n"}]},
				{"type":"rich_text_list","style":"ordered","indent":0,"elements":[{"type":"rich_text_section","elements":[{"type":"text","text":"one "},{"type":"user","user_id":"U1"}]}]},
				{"type":"rich_text_list","style":"bullet","indent":1,"elements":[{"type":"rich_text_section","elements":[{"type":"text","text":"two"}]}]}]}]}`,
			want: "Steps:\n\n1. one @alice\n   * two",
		},
	}
	name := func(s string) string { return strings.ReplaceAll(s, "<@U1>", "<@U1|alice>") }
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := strings.TrimSpace(markdown.String(messageContent(parseEvent(t, tt.event), name))); got != tt.want {
				t.Errorf("content\n got %q\nwant %q", got, tt.want)
			}
		})
	}
}

func TestRichTextBody(t *testing.T) {
	item := func(elements string) string {
		return `{"type":"rich_text_list","style":"bullet","elements":[{"type":"rich_text_section","elements":[` + elements + `]}]}`
	}
	nested := func(style string, indent, offset int, text string) string {
		b, _ := json.Marshal(map[string]any{"type": "rich_text_list", "style": style, "indent": indent, "offset": offset, "elements": []any{
			map[string]any{"type": "rich_text_section", "elements": []any{map[string]any{"type": "text", "text": text}}},
		}})
		return string(b)
	}
	tests := []struct {
		name     string
		elements string
		mrkdwn   string // "" to leave it unchecked
		text     string // the plain text
	}{
		{"nested lists", nested("ordered", 0, 9, "one") + "," + nested("bullet", 1, 0, "two") + "," + nested("bullet", 2, 0, "three"),
			"10. one\n    - two\n      - three", "one\ntwo\nthree"},
		{"indent without a parent", nested("bullet", 3, 0, "a"), "- a", "a"},
		{"lists side by side that start indented", nested("bullet", 1, 0, "a") + "," + nested("ordered", 1, 2, "b") + "," + nested("bullet", 2, 0, "c"),
			"- a\n3. b\n   - c", "a\n\nb\nc"},
		{"blank first lines", item(`{"type":"text","text":"\n\none*"}`), "- one&#42;", "one*"},
		{"two lines", item(`{"type":"text","text":"one\ntwo"}`), "- one\n  two", "one\ntwo"},
		{"text around a list", `{"type":"rich_text_section","elements":[{"type":"text","text":"before"}]},` + item(`{"type":"text","text":"x"}`) +
			`,{"type":"rich_text_quote","elements":[{"type":"text","text":"q\nr"}]},{"type":"rich_text_section","elements":[{"type":"text","text":"after"}]}`,
			"before\n\n- x\n\n&gt; q\n&gt; r\n\nafter", "before\n\nx\n\nq\nr\n\nafter"},
		{"preformatted", item(`{"type":"text","text":"x"}`) + `,{"type":"rich_text_preformatted","elements":[{"type":"text","text":"a <b> *c*"}]}`,
			"- x\n\n```\na &lt;b&gt; *c*\n```", "x\n\na <b> *c*"},
		{"style inside a style", item(`{"type":"text","text":"make ","style":{"bold":true}},{"type":"text","text":"this","style":{"bold":true,"italic":true}},{"type":"text","text":" work","style":{"bold":true}}`),
			"- *make _this_ work*", "make this work"},
		{"style that changes within a word", item(`{"type":"text","text":"foo","style":{"bold":true}},{"type":"text","text":"bar","style":{"bold":true,"italic":true}}`),
			"- *foobar*", "foobar"},
		{"style that starts within a word", item(`{"type":"text","text":"un"},{"type":"text","text":"bold","style":{"bold":true}},{"type":"text","text":"ed"}`),
			"- unbolded", "unbolded"},
		{"blanks stay outside markers", item(`{"type":"text","text":"a "},{"type":"text","text":" b ","style":{"italic":true}},{"type":"text","text":"c"}`),
			"- a  _b_ c", "a  b c"},
		{"strike and code", item(`{"type":"text","text":"old","style":{"strike":true}},{"type":"text","text":" "},{"type":"text","text":"run","style":{"bold":true,"code":true}}`),
			"- ~old~ *`run`*", "old run"},
		{"broadcast", item(`{"type":"broadcast","range":"here","style":{"code":true}},{"type":"text","text":" and "},{"type":"broadcast","range":"channel"}`),
			"- `<!here>` and <!channel>", "<!here> and @channel"},
		{"labels from the text", item(`{"type":"usergroup","usergroup_id":"S1"},{"type":"text","text":" in "},{"type":"channel","channel_id":"C1"}`),
			"- <!subteam^S1|@devs> in <#C1|general>", "@devs in #general (C1)"},
	}
	for _, literal := range []string{
		"---", "***", "===", "[x] done", "# heading", "> quote", "<b>", "- flag", "1. first", "```", "~~~",
		"*a* _b_ ~c~ `d`", `\*a*`, "    # heading", "a <b> & c &lt; &#35;",
	} {
		b, _ := json.Marshal(literal)
		tests = append(tests, struct{ name, elements, mrkdwn, text string }{"literal " + literal, item(`{"type":"text","text":` + string(b) + `}`), "", literal})
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ev := parseEvent(t, `{"text":"<!subteam^S1|@devs> in <#C1|general>","blocks":[{"type":"rich_text","elements":[`+tt.elements+`]}]}`)
			got, ok := richTextBody(ev)
			if !ok {
				t.Fatal("not rendered")
			}
			if tt.mrkdwn != "" && got != tt.mrkdwn {
				t.Errorf("mrkdwn\n got %q\nwant %q", got, tt.mrkdwn)
			}
			if text := markdown.PlainText(ParseMrkdwn(got)); text != tt.text {
				t.Errorf("text = %q, want %q", text, tt.text)
			}
		})
	}

	for _, blocks := range []string{
		`{"type":"rich_text","elements":[]}`,
		`{"type":"rich_text","elements":[` + item(`{"type":"new"}`) + `]}`,
		`{"type":"rich_text","elements":[` + item(`{"type":"text","text":"x"}`) + `,{"type":"new"}]}`,
		`{"type":"rich_text","elements":[` + item(`{"type":"text","text":"x"}`) + `]},{"type":"section"}`,
	} {
		if got, ok := richTextBody(parseEvent(t, `{"blocks":[`+blocks+`]}`)); ok {
			t.Errorf("rendered %s as %q, want the message's text used", blocks, got)
		}
	}
}

// What someone types in Slack is not Markdown.
func TestElementText(t *testing.T) {
	tests := []struct{ element, want string }{
		{`{"type":"raw_text","text":"a < b"}`, "a &lt; b"},
		{`{"type":"raw_number","value":2.5}`, "2.5"},
		{`{"type":"link","url":"https://x.com"}`, "<https://x.com>"},
		{`{"type":"link","url":"https://x.com","text":"A & B"}`, "<https://x.com|A &amp; B>"},
		{`{"type":"link","text":"no address"}`, "no address"},
		{`{"type":"emoji","name":"wave"}`, ":wave:"},
		{`{"type":"emoji"}`, ""},
		{`{"type":"user","user_id":"U1"}`, "<@U1>"},
		{`{"type":"broadcast","range":"here"}`, "@here"},
		{`{"type":"channel","channel_id":"C1"}`, "<#C1>"},
		{`{"type":"usergroup","usergroup_id":"S1"}`, "<!subteam^S1>"},
		{`{"type":"date","timestamp":1700000000,"fallback":"last year"}`, "last year"},
		{`{"type":"date","timestamp":1700000000}`, "2023-11-14"},
		{`{"type":"date"}`, ""},
		{`{"type":"color","value":"#ff0000"}`, "#ff0000"},
		{`{"type":"team","team_id":"T1"}`, "T1"},
		{`{"type":"new_kind","label":"shown"}`, "shown"},
		{`{"type":"rich_text","elements":[{"type":"text","text":"one"},{"type":"text","text":"two"}]}`, "one\ntwo"},
		{`{"type":"rich_text_section","elements":[{"type":"text","text":"one"},{"type":"text","text":"two"}]}`, "onetwo"},
		{`{}`, ""},
		{`null`, ""},
	}
	for _, tt := range tests {
		var element Block
		if err := json.Unmarshal([]byte(tt.element), &element); err != nil {
			t.Fatal(err)
		}
		if got := elementText(element); got != tt.want {
			t.Errorf("elementText(%s) = %q, want %q", tt.element, got, tt.want)
		}
	}
}

func TestTypedTextIsKept(t *testing.T) {
	for _, text := range []string{"2.", "1986. A great year", "# 1", "__init__", `C:\_tmp\*`, "[ref]: http://x", "- x\n- y", "a | b\n--|--", "&copy; <b>"} {
		b, _ := json.Marshal(map[string]any{"text": Escape(text), "blocks": []any{map[string]any{"type": "rich_text", "elements": []any{
			map[string]any{"type": "rich_text_section", "elements": []any{map[string]any{"type": "text", "text": text}}},
		}}}})
		got := markdown.PlainText(messageContent(parseEvent(t, string(b)), func(s string) string { return s }))
		if got != text {
			t.Errorf("text = %q, want %q", got, text)
		}
	}
}

// Slack sends <#C1|> for a channel it does not name.
func TestMentionsWithoutANameAreRead(t *testing.T) {
	const elements = `[{"type":"text","text":"see "},{"type":"channel","channel_id":"C1"},{"type":"text","text":" "},{"type":"usergroup","usergroup_id":"S1"}]`
	for _, ev := range []string{
		`{"text":"see <#C1|> <!subteam^S1|>"}`,
		`{"text":"see <#C1|> <!subteam^S1|>","blocks":[{"type":"rich_text","elements":[{"type":"rich_text_section","elements":` + elements + `}]}]}`,
	} {
		root := messageContent(parseEvent(t, ev), func(s string) string { return s })
		if got, want := markdown.PlainText(root), "see #C1 @S1"; got != want {
			t.Errorf("%s reads %q, want %q", ev, got, want)
		}
	}
}

func TestEmptyItemMakesNoHeading(t *testing.T) {
	ev := parseEvent(t, `{"blocks":[{"type":"rich_text","elements":[
		{"type":"rich_text_list","style":"bullet","indent":0,"elements":[{"type":"rich_text_section","elements":[{"type":"text","text":"one"}]}]},
		{"type":"rich_text_list","style":"bullet","indent":1,"elements":[{"type":"rich_text_section","elements":[]},{"type":"rich_text_section","elements":[{"type":"text","text":"two"}]}]}]}]}`)
	root := messageContent(ev, func(s string) string { return s })
	if got := markdown.String(root); strings.Contains(got, "#") {
		t.Errorf("got %q, which has a heading", got)
	}
}

func TestNestedListsStayLists(t *testing.T) {
	for name, nested := range map[string]string{
		"empty item":   `"elements":[{"type":"rich_text_section","elements":[]}]`,
		"later number": `"offset":2,"elements":[{"type":"rich_text_section","elements":[{"type":"text","text":"two"}]}]`,
	} {
		ev := parseEvent(t, `{"blocks":[{"type":"rich_text","elements":[
			{"type":"rich_text_list","style":"bullet","indent":0,"elements":[{"type":"rich_text_section","elements":[{"type":"text","text":"one"}]}]},
			{"type":"rich_text_list","style":"ordered","indent":1,`+nested+`}]}]}`)
		if got := markdown.PlainText(messageContent(ev, func(s string) string { return s })); strings.Contains(got, ".") {
			t.Errorf("%s: text = %q, which has the number", name, got)
		}
	}
}

func TestLongListIsReadable(t *testing.T) {
	line := strings.Repeat("a.b-c ", 1500)
	event, _ := json.Marshal(map[string]any{"text": "• " + line, "blocks": []any{map[string]any{"type": "rich_text", "elements": []any{
		map[string]any{"type": "rich_text_list", "style": "bullet", "elements": []any{
			map[string]any{"type": "rich_text_section", "elements": []any{map[string]any{"type": "text", "text": line}}},
		}},
	}}}})
	got := markdown.PlainText(messageContent(parseEvent(t, string(event)), func(s string) string { return s }))
	if want := "• " + strings.TrimSpace(line); strings.TrimSpace(got) != want {
		t.Errorf("text = %.60q, want %.60q", got, want)
	}
}

// Text too long to parse as Markdown reads as it was typed, also among blocks.
func TestLongRichTextAmongBlocksIsReadable(t *testing.T) {
	line := strings.TrimSpace(strings.Repeat("a.b-c ", 1500))
	event, _ := json.Marshal(map[string]any{"text": "fallback", "blocks": []any{
		map[string]any{"type": "header", "text": map[string]any{"type": "plain_text", "text": "Log"}},
		map[string]any{"type": "rich_text", "elements": []any{
			map[string]any{"type": "rich_text_section", "elements": []any{map[string]any{"type": "text", "text": line}}},
		}},
	}})
	got := markdown.PlainText(messageContent(parseEvent(t, string(event)), func(s string) string { return s }))
	if want := "Log\n\n" + line; got != want {
		t.Errorf("text = %.60q, want %.60q", got, want)
	}
}

func TestMentionsBot(t *testing.T) {
	const (
		user     = `{"type":"user","user_id":"UBOT"}`
		codeText = `{"type":"text","text":"<@UBOT>","style":{"code":true}}`
	)
	richText := func(elements string) string {
		return `"blocks":[{"type":"rich_text","elements":[{"type":"rich_text_section","elements":[` + elements + `]}]}]`
	}
	tests := []struct {
		name  string
		event string // with type message unless it says otherwise
		want  bool
	}{
		{"mention", `{"text":"hi <@UBOT>"}`, true},
		{"labelled mention", `{"text":"hi <@UBOT|bot>"}`, true},
		{"old form and other case", `{"text":"hi <@!ubot>"}`, true},
		{"someone else", `{"text":"hi <@U1>"}`, false},
		{"longer ID", `{"text":"hi <@UBOT2>"}`, false},
		{"in code", `{"type":"app_mention","text":"run ` + "`<@UBOT>`" + ` for <@U1>"}`, false},
		{"another ID of the bot", `{"type":"app_mention","text":"hi <@WBOT>"}`, true},
		{"another ID in code", `{"type":"app_mention","text":"hi ` + "`<@WBOT>`" + `"}`, false},
		{"rich text", `{"text":"<@UBOT>",` + richText(user) + `}`, true},
		{"rich text in code", `{"text":"<@UBOT>",` + richText(codeText) + `}`, false},
		{"rich text in code and outside", `{"text":"<@UBOT>",` + richText(codeText+","+user) + `}`, true},
		{"text that rich text does not show", `{"text":"<@UBOT>",` + richText(`{"type":"text","text":"x"}`) + `}`, false},
		{"section", `{"text":"new","blocks":[{"type":"section","text":{"type":"mrkdwn","text":"<@UBOT> look"}}]}`, true},
		{"section in code", `{"text":"<@UBOT>","blocks":[{"type":"section","text":{"type":"mrkdwn","text":"` + "`<@UBOT>`" + `"}}]}`, false},
		{"plain text object", `{"text":"new","blocks":[{"type":"section","text":{"type":"plain_text","text":"<@UBOT>"}}]}`, false},
		{"attachment", `{"attachments":[{"text":"<@UBOT> look"}]}`, true},
		{"attachment in code", `{"attachments":[{"text":"` + "`<@UBOT>`" + `","mrkdwn_in":["text"]}]}`, false},
		{"attachment blocks", `{"attachments":[{` + richText(user) + `}]}`, true},
		{"link preview", `{"attachments":[{"from_url":"https://x.com","text":"<@UBOT>"}]}`, false},
		{"forwarded message", `{"attachments":[{"is_share":true,"text":"<@UBOT>"}]}`, false},
	}
	for _, tt := range tests {
		if mentioned, checked := mentionsBot(parseEvent(t, tt.event), "UBOT"); mentioned != tt.want || !checked {
			t.Errorf("%s: mentionsBot = %v, %v, want %v, true", tt.name, mentioned, checked, tt.want)
		}
	}

	// Without the bot's ID only an app_mention can be decided.
	if _, checked := mentionsBot(parseEvent(t, `{"type":"message","text":"<@UBOT>"}`), ""); checked {
		t.Error("decided a message without the bot's ID")
	}
	if mentioned, checked := mentionsBot(parseEvent(t, `{"type":"app_mention","text":"<@UBOT>"}`), ""); !mentioned || !checked {
		t.Error("an app_mention without the bot's ID is not a mention")
	}
}

func TestLinks(t *testing.T) {
	a := New(Config{})
	tests := []struct {
		name  string
		event string
		want  []string
	}{
		{"text", `{"text":"<https://a.com|A> <https://b.com?x=1&amp;y=2> <https://a.com>"}`, []string{"https://a.com", "https://b.com?x=1&y=2"}},
		{"rich text list", `{"text":"x","blocks":[{"type":"rich_text","elements":[{"type":"rich_text_list","elements":[{"type":"rich_text_section","elements":[{"type":"link","url":"https://a.com"}]}]}]}]}`, []string{"https://a.com"}},
		{"layout blocks, not the fallback", `{"text":"<https://no.com>","blocks":[{"type":"section","text":{"type":"mrkdwn","text":"<https://a.com>"}}]}`, []string{"https://a.com"}},
		{"rich text among layout blocks", `{"text":"<https://no.com>","blocks":[{"type":"section","text":{"type":"mrkdwn","text":"<https://a.com>"}},{"type":"rich_text","elements":[{"type":"rich_text_section","elements":[{"type":"link","url":"mailto:a@b.com","text":"B"}]}]},{"type":"section","text":{"type":"mrkdwn","text":"<https://c.com>"}}]}`, []string{"https://a.com", "mailto:a@b.com", "https://c.com"}},
		{"attachment title", `{"text":"x","attachments":[{"title":"T","title_link":"https://a.com"}]}`, []string{"https://a.com"}},
		{"forwarded message", `{"text":"<https://a.com>","attachments":[
			{"is_share":true,"from_url":"https://x.slack.com/archives/C7/p1","text":"<https://no.com>","message_blocks":[{"message":{"blocks":[{"type":"rich_text","elements":[{"type":"rich_text_section","elements":[
				{"type":"link","url":"https://b.com","text":"plan"},{"type":"link","url":"https://a.com"}]}]}]}}]},
			{"is_share":true,"text":"<https://c.com|C>"}]}`, []string{"https://a.com", "https://x.slack.com/archives/C7/p1", "https://b.com", "https://c.com"}},
		{"attachment blocks", `{"text":"x","attachments":[{"blocks":[{"type":"section","text":{"type":"mrkdwn","text":"<https://a.com|A>"}}]}]}`, []string{"https://a.com"}},
	}
	for _, tt := range tests {
		var got []string
		for _, l := range a.links(parseEvent(t, tt.event)) {
			got = append(got, l.URL)
		}
		if !slices.Equal(got, tt.want) {
			t.Errorf("%s: links %v, want %v", tt.name, got, tt.want)
		}
	}

	links := a.links(parseEvent(t, `{"text":"<https://a.com/>","attachments":[{"from_url":"https://a.com","title":"T","text":"D","thumb_url":"I","service_name":"S"}]}`))
	if len(links) != 1 || links[0].URL != "https://a.com/" || links[0].Title != "T" || links[0].Description != "D" || links[0].ImageURL != "I" || links[0].SiteName != "S" {
		t.Errorf("links = %+v, want one with its preview", links)
	}
}

func TestSlackLinksFetchTheirMessage(t *testing.T) {
	tests := []struct {
		url    string
		thread string
	}{
		{"https://x.slack.com/archives/C7/p1700000000000100", "1700000000.000100"},
		{"https://x.slack.com/archives/C7/p1700000000000100?thread_ts=1600000000.000200&amp;cid=C7", "1600000000.000200"},
	}
	for _, tt := range tests {
		b := newTestBot(t, Config{})
		b.api.respond("conversations.replies", func(v url.Values) any {
			return map[string]any{"ok": true, "messages": []any{message(v.Get("ts")), message("1700000000.000100")}}
		})
		link := b.adapter.links(&event{Text: "<" + tt.url + ">"})[0]
		if link.FetchMessage == nil {
			t.Fatalf("%s: no FetchMessage", tt.url)
		}
		m, err := link.FetchMessage(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if m.ID != "1700000000.000100" || m.ThreadID != "slack:C7:"+tt.thread {
			t.Errorf("%s: message %s in %s", tt.url, m.ID, m.ThreadID)
		}
		if stored := b.adapter.RehydrateLink(chat.LinkPreview{URL: link.URL}); stored.FetchMessage == nil {
			t.Errorf("%s: no FetchMessage after storing", tt.url)
		}
	}
	if link := New(Config{}).links(&event{Text: "<https://x.com/archives/C7/p1700000000000100>"})[0]; link.FetchMessage != nil {
		t.Error("FetchMessage set for a link outside Slack")
	}
}

func TestTableCellsKeepTheirText(t *testing.T) {
	texts := []string{"#", "- 5", "1. a", "*x* a_b_", "__init__", "5 < 6 &lt;", "`a", "<@U1>"}
	for _, kind := range []string{"raw_text", "rich_text"} {
		for _, size := range []int{0, maxParseLength} {
			for _, text := range texts {
				cell := Block{"type": "raw_text", "text": text}
				if kind == "rich_text" {
					cell = Block{"type": "rich_text", "elements": []any{
						Block{"type": "rich_text_section", "elements": []any{Block{"type": "text", "text": text}}},
					}}
				}
				ev := parseEvent(t, mustJSONString(t, Block{"text": strings.Repeat("a", size), "blocks": []any{Block{"type": "data_table", "rows": []any{[]any{cell}}}}}))
				root := messageContent(ev, func(s string) string { return s })
				if got := strings.TrimSpace(markdown.PlainText(root.Children[0])); got != text {
					t.Errorf("%s cell %q reads %q (text of %d bytes)", kind, text, got, size)
				}
			}
		}
	}
	styled := parseEvent(t, `{"blocks":[{"type":"data_table","rows":[[{"type":"rich_text","elements":[{"type":"rich_text_section","elements":[
		{"type":"text","text":"a_b","style":{"bold":true}},{"type":"link","url":"https://x.com","text":"x"}]}]}]]}]}`)
	if got := markdown.String(messageContent(styled, func(s string) string { return s })); !strings.Contains(got, "[x](https://x.com)") {
		t.Errorf("table = %q, want the link", got)
	}
}

func TestRichTextThatLooksLikeMarkup(t *testing.T) {
	tests := []struct{ name, element, want string }{
		{"date", `{"type":"rich_text_section","elements":[{"type":"date","timestamp":1,"fallback":"2. Januar 2026"}]}`, "2. Januar 2026"},
		{"backtick in code", "{\"type\":\"rich_text_section\",\"elements\":[{\"type\":\"text\",\"text\":\"a ` b\",\"style\":{\"code\":true}},{\"type\":\"text\",\"text\":\" c\"}]}", "a ` b c"},
		{"link that cannot be code", `{"type":"rich_text_section","elements":[{"type":"link","url":"https://x.com","text":"a*b* c","style":{"code":true,"bold":true}},
			{"type":"text","text":"d","style":{"italic":true}}]}`, "a*b* cd"},
		{"backtick in the label of code", "{\"type\":\"rich_text_section\",\"elements\":[{\"type\":\"link\",\"url\":\"https://x.com\",\"text\":\"a ` b\",\"style\":{\"code\":true}},{\"type\":\"text\",\"text\":\" c\"}]}", "a ` b c"},
		{"fence in code", "{\"type\":\"rich_text_preformatted\",\"elements\":[{\"type\":\"text\",\"text\":\"# a\\n```\\n*b*\\n```\"}]}", "# a\n```\n*b*\n```"},
	}
	for _, tt := range tests {
		ev := parseEvent(t, `{"text":"","blocks":[{"type":"rich_text","elements":[`+tt.element+`]}]}`)
		if got := markdown.PlainText(messageContent(ev, func(s string) string { return s })); got != tt.want {
			t.Errorf("%s: text = %q, want %q", tt.name, got, tt.want)
		}
	}
}

func parseEvent(t *testing.T, s string) *event {
	t.Helper()
	var ev event
	if err := json.Unmarshal([]byte(s), &ev); err != nil {
		t.Fatal(err)
	}
	return &ev
}
