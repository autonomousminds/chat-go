package telegram

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/autonomousminds/chat-go/markdown"
)

func TestRichToMarkdown(t *testing.T) {
	m := richMessage(t, `{"blocks":[
		{"type":"heading","size":2,"text":"Summary"},
		{"type":"paragraph","text":["Read ",{"type":"url","text":"the guide","url":"https://example.com"}," and ",{"type":"bold","text":"continue"}]},
		{"type":"table","cells":[
			[{"align":"left","is_header":true,"text":"Name","valign":"top"},{"align":"right","is_header":true,"text":"Status","valign":"top"}],
			[{"align":"left","text":"Build","valign":"top"},{"align":"right","text":"Ready","valign":"top"}]]}]}`)
	want := "## Summary\n\nRead [the guide](<https://example.com>) and **continue**\n\n| Name | Status |\n| --- | --- |\n| Build | Ready |"
	if got := RichToMarkdown(m); got != want {
		t.Errorf("RichToMarkdown\n got %q\nwant %q", got, want)
	}
	if got := RichToText(m); !strings.Contains(got, "Read the guide and continue") {
		t.Errorf("RichToText = %q", got)
	}
}

func TestRichEntitiesKeepTheirText(t *testing.T) {
	m := richMessage(t, `{"blocks":[{"type":"paragraph","text":[
		{"type":"mention","text":"@chat_sdk","username":"chat_sdk"}," ",{"type":"hashtag","hashtag":"release","text":"#release"}]}]}`)
	if got := RichToText(m); got != "@chat_sdk #release" {
		t.Errorf("RichToText = %q", got)
	}
	if got := markdown.PlainText(markdown.Parse(RichToMarkdown(m))); got != "@chat_sdk #release" {
		t.Errorf("markdown reads %q", got)
	}
}

func TestRichLiteralTextIsEscaped(t *testing.T) {
	m := richMessage(t, `{"blocks":[
		{"type":"paragraph","text":[{"type":"code","text":" a `+"`"+` b "},{"type":"code","text":""}," ",
			{"type":"url","text":"label ] x","url":"https://example.com/a_(b)"},"\n# literal\n- item\n~~plain~~"]},
		{"type":"pre","language":"type`+"`"+`script","text":"const fence = `+"```"+`;"}]}`)
	root := markdown.Parse(RichToMarkdown(m))
	if len(root.Children) != 2 {
		t.Fatalf("parsed as %q", markdown.String(root))
	}
	var code, link, text bool
	for _, n := range markdown.Children(root.Children[0]) {
		switch n := n.(type) {
		case *markdown.InlineCode:
			code = code || n.Value == " a ` b "
		case *markdown.Link:
			link = n.URL == "https://example.com/a_(b)" && textOf(n) == "label ] x"
		case *markdown.Text:
			text = text || n.Value == "\n# literal\n- item\n~~plain~~"
		}
	}
	if !code || !link || !text {
		t.Errorf("paragraph parsed as %q (code %v, link %v, text %v)", markdown.String(root.Children[0]), code, link, text)
	}
	pre, ok := root.Children[1].(*markdown.Code)
	if !ok || pre.Lang != "typescript" || pre.Value != "const fence = ```;" {
		t.Errorf("code block parsed as %#v", root.Children[1])
	}
}

func TestRichEmphasisNextToWords(t *testing.T) {
	tests := []struct{ in, want string }{
		{`[{"type":"bold","text":"Note:"},"text"]`, `**Note**\:text`},
		{`[{"type":"bold","text":"Hello "},"world"]`, `**Hello** world`},
		{`["请看",{"type":"bold","text":"（注意）"},"吧"]`, `请看（**注意**）吧`},
		{`["un",{"type":"italic","text":"believ"},"able"]`, `un*believ*able`},
		{`["a",{"type":"bold","text":{"type":"strikethrough","text":"b"}},"c"]`, `a~~b~~c`},
		{`["a ",{"type":"bold","text":["b ",{"type":"italic","text":"c!"}]}," d"]`, `a **b _c\!_** d`},
		{`["a",{"type":"bold","text":" "},"b"]`, `a b`},
	}
	for _, tt := range tests {
		m := richMessage(t, `{"blocks":[{"type":"paragraph","text":`+tt.in+`}]}`)
		got := RichToMarkdown(m)
		if got != tt.want {
			t.Errorf("%s = %q, want %q", tt.in, got, tt.want)
		}
		if shown := markdown.PlainText(markdown.Parse(got)); shown != RichToText(m) {
			t.Errorf("%q shows %q, want %q", got, shown, RichToText(m))
		}
	}
}

func TestRichToText(t *testing.T) {
	m := richMessage(t, `{"blocks":[
		{"type":"paragraph","text":[{"type":"underline","text":"underlined"}," ",{"type":"subscript","text":"subscript"}," ",{"type":"marked","text":"marked"}]},
		{"type":"table","cells":[
			[{"align":"left","text":"Name","valign":"top"},{"align":"left","text":"Status","valign":"top"}],
			[{"align":"left","text":"Build","valign":"top"},{"align":"left","text":"Ready","valign":"top"}]]}]}`)
	if got, want := RichToText(m), "underlined subscript marked\n\nName\tStatus\nBuild\tReady"; got != want {
		t.Errorf("RichToText = %q, want %q", got, want)
	}
}

func TestRichMessageRoundTrips(t *testing.T) {
	src := `{"blocks":[{"type":"paragraph","text":["a",{"type":"bold","text":"b"}]},{"type":"table","caption":"T","cells":[[{"text":"x"}]]}]}`
	var m RichMessage
	if err := json.Unmarshal([]byte(src), &m); err != nil {
		t.Fatal(err)
	}
	out, err := json.Marshal(&m)
	if err != nil {
		t.Fatal(err)
	}
	var again RichMessage
	if err := json.Unmarshal(out, &again); err != nil {
		t.Fatal(err)
	}
	if RichToMarkdown(&m) != RichToMarkdown(&again) {
		t.Errorf("round trip changed %s into %s", src, out)
	}
}

func TestRichLimit(t *testing.T) {
	long := truncateRich(strings.Repeat("a", RichMessageLimit+100))
	if n := len([]rune(long)); n > RichMessageLimit || !strings.HasSuffix(long, "...") {
		t.Errorf("truncated to %d code points, ending %q", n, long[len(long)-5:])
	}
	// The limit counts code points, not UTF-16 units.
	emoji := strings.Repeat("😀", RichMessageLimit)
	if !fitsRich(emoji) || truncateRich(emoji) != emoji || fitsRich(emoji+"a") {
		t.Error("emoji counted wrongly")
	}
	if !fitsRich(strings.Repeat("a", RichMessageLimit)) || fitsRich(strings.Repeat("a", RichMessageLimit+1)) {
		t.Error("ASCII counted wrongly")
	}
	tail := strings.Repeat("a", RichMessageLimit-12) + "\n| tail |"
	if got := truncateRich(tail + strings.Repeat("b", 100)); !strings.Contains(got, "| tail |") {
		t.Errorf("table-like line lost: %q", got[len(got)-20:])
	}
}

func richMessage(t *testing.T, src string) *RichMessage {
	t.Helper()
	var m RichMessage
	if err := json.Unmarshal([]byte(src), &m); err != nil {
		t.Fatal(err)
	}
	return &m
}
