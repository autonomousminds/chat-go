package markdown_test

import (
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/autonomousminds/chat-go/markdown"
)

// testdata/mdast.json holds Markdown with the tree the TypeScript SDK's
// parseMarkdown returns for it, without positions. Apps in both languages
// can share a state store, so the trees must agree.
func TestParseMatchesTypeScript(t *testing.T) {
	for _, tt := range mdastCases(t) {
		// References are resolved while parsing; decoding does the same.
		var want markdown.Root
		if err := json.Unmarshal(tt.MDAST, &want); err != nil {
			t.Fatal(err)
		}
		got := mdast(t, markdown.Parse(tt.Markdown))
		if want := mdast(t, &want); !reflect.DeepEqual(got, want) {
			t.Errorf("Parse(%q)\n got: %v\nwant: %v", tt.Markdown, got, want)
		}
	}
}

func TestDecodeKeepsTypeScriptTrees(t *testing.T) {
	for _, tt := range mdastCases(t) {
		if strings.Contains(tt.Markdown, "]:") {
			continue // references are not kept
		}
		var root markdown.Root
		if err := json.Unmarshal(tt.MDAST, &root); err != nil {
			t.Fatal(err)
		}
		var want any
		if err := json.Unmarshal(tt.MDAST, &want); err != nil {
			t.Fatal(err)
		}
		if got := mdast(t, &root); !reflect.DeepEqual(got, dropNulls(want)) {
			t.Errorf("tree of %q changed\n got: %v\nwant: %v", tt.Markdown, got, want)
		}
	}
}

func TestStringKeepsTrees(t *testing.T) {
	inputs := []string{
		"a **b** *c **d*** e",
		"&#42;not emphasis&#42; &amp;amp;",
		"wow!\\[x](y) \\![x](https://a.b)",
		"* a\n\n  b\n* c",
		"- * a\n  * b\n- 1. c",
		"- - -",
		"- > a\n\n    **b**\n\n>     # **c\n> - d\n\n>     e *f*\n",
		"> - a\n>\n> b",
		"```a`b\nx\n```",
		"~~~a`b\n```\n~~~",
		"# a \\#",
		"+1 is fine, 1986\\. was not, \\- nor this",
		"[a\\]b](<c d> \"e\\\"f\")",
		"a\\\\\\\nb",
	}
	for _, tt := range mdastCases(t) {
		if strings.Contains(tt.Markdown, "| 3\n") {
			continue // a table is written with the same number of cells in every row
		}
		inputs = append(inputs, tt.Markdown)
	}
	inputs = append(inputs, "a[^1]\n\n[^1]: note", "\\[^1](x)", "> [!NOTE]\n> text")
	for _, in := range inputs {
		before := markdown.Parse(in)
		written := markdown.String(before)
		if got, want := mdast(t, markdown.Parse(written)), mdast(t, before); !reflect.DeepEqual(got, want) {
			t.Errorf("%q was written as %q\n got: %v\nwant: %v", in, written, got, want)
		}
	}
}

func TestString(t *testing.T) {
	tests := []struct {
		name string
		in   *markdown.Root
		want string
	}{
		{
			name: "spaces inside bold",
			in:   markdown.Doc(markdown.P(markdown.T("a"), markdown.B(markdown.T(" b ")), markdown.T("c"))),
			want: "a **b** c\n",
		},
		{
			name: "heading in a list item",
			in:   markdown.Doc(&markdown.List{Container: markdown.Container{Children: []markdown.Node{&markdown.ListItem{Container: markdown.Container{Children: []markdown.Node{markdown.H(2, markdown.T("a")), markdown.P(markdown.T("b"))}}}}}}),
			want: "* ## a\n  b\n",
		},
		{
			name: "newline in a heading",
			in:   markdown.Doc(&markdown.Heading{Depth: 2, Container: markdown.Container{Children: []markdown.Node{markdown.T("a\nb")}}}),
			want: "## a b\n",
		},
		{
			name: "exclamation mark before a link",
			in:   markdown.Doc(markdown.P(markdown.T("wow!"), markdown.A("https://a.b", markdown.T("x")))),
			want: "wow\\![x](https://a.b)\n",
		},
		{
			name: "email address",
			in:   markdown.Parse("mail a@b.co"),
			want: "mail <a@b.co>\n",
		},
		{
			name: "letter after bold that ends in punctuation",
			in:   markdown.Doc(markdown.P(markdown.B(markdown.T("Status:")), markdown.T("done"))),
			want: "**Status:**&#x64;one\n",
		},
		{
			name: "letter before bold that starts with punctuation",
			in:   markdown.Doc(markdown.P(markdown.T("f"), markdown.B(markdown.T("(x)")), markdown.T(" is"))),
			want: "&#x66;**(x)** is\n",
		},
		{
			name: "letters around bold",
			in:   markdown.Doc(markdown.P(markdown.T("a"), markdown.B(markdown.T("b")), markdown.T("c"))),
			want: "a**b**c\n",
		},
		{
			name: "neighbours formatted alike",
			in:   markdown.Doc(markdown.P(markdown.B(markdown.T("a")), markdown.B(markdown.T("b")), markdown.I(markdown.T("c")))),
			want: "**ab***c*\n",
		},
		{
			name: "checkbox before a code block",
			in: markdown.Doc(&markdown.List{Container: markdown.Container{Children: []markdown.Node{&markdown.ListItem{
				Checked: new(true), Container: markdown.Container{Children: []markdown.Node{markdown.CodeBlock("x", "")}},
			}}}}),
			want: "* [x] \u00a0\n\n  ```\n  x\n  ```\n",
		},
		{
			name: "backslash before a line break in a cell and a heading",
			in: markdown.Doc(&markdown.Table{Container: markdown.Container{Children: []markdown.Node{&markdown.TableRow{Container: markdown.Container{Children: []markdown.Node{
				&markdown.TableCell{Container: markdown.Container{Children: []markdown.Node{markdown.T("a\\\nb"), &markdown.Break{}, markdown.C("c\\\nd"), &markdown.Image{Alt: "\n|-", URL: "u"}}}},
			}}}}}}, &markdown.Heading{Depth: 1, Container: markdown.Container{Children: []markdown.Node{markdown.C("e\\\nf")}}}),
			want: "| a\\ b `c\\ d`![ \\|-](u) |\n| --------------------- |\n\n# `e\\ f`\n",
		},
		{
			name: "footnote",
			in:   markdown.Parse("a[^1]\n\n[^1]: note"),
			want: "a[^1]\n\n[^1]: note\n",
		},
		{
			name: "language that looks like markup",
			in:   markdown.Doc(markdown.CodeBlock("x", `a\*b&amp;`)),
			want: "```a\\\\*b\\&amp;\nx\n```\n",
		},
		{
			name: "heading that ends in a tab and a number sign",
			in:   markdown.Doc(&markdown.Heading{Depth: 1, Container: markdown.Container{Children: []markdown.Node{markdown.T("a\t#")}}}),
			want: "# a\t\\#\n",
		},
		{
			name: "blank line in a title",
			in:   markdown.Doc(markdown.P(&markdown.Link{URL: "https://a.b", Title: "a\n\nb", Container: markdown.Container{Children: []markdown.Node{markdown.T("x")}}})),
			want: "[x](https://a.b \"a\nb\")\n",
		},
		{
			name: "heading that ends in a hash and a space",
			in:   markdown.Doc(&markdown.Heading{Depth: 2, Container: markdown.Container{Children: []markdown.Node{markdown.T("C # ")}}}),
			want: "## C \\#\n",
		},
		{
			name: "cell with a line that starts with a pipe",
			in: markdown.Doc(&markdown.Table{Container: markdown.Container{Children: []markdown.Node{
				&markdown.TableRow{Container: markdown.Container{Children: []markdown.Node{
					&markdown.TableCell{Container: markdown.Container{Children: []markdown.Node{markdown.T("a\n|-"), markdown.C("b\n\\|c")}}},
				}}},
			}}}),
			want: "| a \\|-`b \\\\|c` |\n| ------------- |\n",
		},
		{
			name: "blank start of a list item",
			in: markdown.Doc(&markdown.List{Container: markdown.Container{Children: []markdown.Node{
				&markdown.ListItem{Container: markdown.Container{Children: []markdown.Node{markdown.P(markdown.T(" ")), markdown.P(markdown.T("- a"))}}},
				&markdown.ListItem{Container: markdown.Container{Children: []markdown.Node{markdown.P(markdown.T("\n\n- b"))}}},
				&markdown.ListItem{Container: markdown.Container{Children: []markdown.Node{markdown.P(markdown.T(" ")), &markdown.ThematicBreak{}}}},
				&markdown.ListItem{Checked: new(bool), Container: markdown.Container{Children: []markdown.Node{markdown.P(), &markdown.Heading{Depth: 2, Container: markdown.Container{Children: []markdown.Node{markdown.T("c")}}}}}},
			}}}),
			want: "* \\- a\n* \\- b\n* ___\n* [ ] \u00a0\n\n  ## c\n",
		},
		{
			name: "GitHub alert",
			in:   markdown.Parse("> [!NOTE]\n> text"),
			want: "> [!NOTE]\n> text\n",
		},
	}
	for _, tt := range tests {
		if got := markdown.String(tt.in); got != tt.want {
			t.Errorf("%s: got %q, want %q", tt.name, got, tt.want)
		}
	}
}

// What a hand-built tree shows is still there when it is read back.
func TestStringKeepsContent(t *testing.T) {
	T, B, I, S, C := markdown.T, markdown.B, markdown.I, markdown.S, markdown.C
	line := &markdown.Break{}
	tests := []struct {
		name string
		in   []markdown.Node
		want string
	}{
		{"address with an asterisk", []markdown.Node{T("https://a.b/?q=*x")}, "<https://a.b/?q=*x>"},
		{"address with a character reference", []markdown.Node{T("https://a.b/?c&amp;d")}, `[https://a.b/?c\&amp;d](https://a.b/?c\&amp;d)`},
		{"address in a cell of its own", []markdown.Node{&markdown.TableCell{Container: markdown.Container{Children: []markdown.Node{T("https://a.b/*c")}}}}, `https://a.b/\*c`},
		{"italic code twice", []markdown.Node{I(C("a")), I(C("b"))}, "*`a`*_`b`_"},
		{"bold label and italic code", []markdown.Node{B(T("a:")), I(C("b"))}, "**a:**_`b`_"},
		{"code twice", []markdown.Node{C("a"), C("b")}, "`ab`"},
		{"bold in bold", []markdown.Node{B(T("a "), B(T("b")), T(" c"))}, "**a b c**"},
		{"strikethrough in strikethrough", []markdown.Node{S(T("a"), S(T("b")), T("c"))}, "~~abc~~"},
		{"struck text that starts with a tilde", []markdown.Node{S(T("~5 €"))}, `~~\~5 €~~`},
		{"backslash before bold", []markdown.Node{T(`a\ `), B(T("b"))}, `a\\ **b**`},
		{"blank line in bold", []markdown.Node{B(T("a\n\nb"))}, "**a\nb**"},
		{"blank line in a label", []markdown.Node{markdown.A("https://a.b", T("a\n\nb"))}, "[a\nb](https://a.b)"},
		{"blank line in an alt text", []markdown.Node{&markdown.Image{URL: "https://a.b", Alt: "a\n\nb"}}, "![a\nb](https://a.b)"},
		{"blank line in code", []markdown.Node{C("a\n\nb")}, "`a\nb`"},
		{"break before white space", []markdown.Node{T("a"), line, T(" ")}, "a "},
		{"break before a newline", []markdown.Node{T("a"), line, T("\nb")}, "a\\\nb"},
		{"break in bold", []markdown.Node{T("a"), B(line), T("b")}, "a\\\nb"},
		{"italic in italic", []markdown.Node{I(I(T("Tip")), T(" "), C("foo")), I(C("bar"))}, "*Tip `foo`*_`bar`_"},
		{"italic in bold in italic", []markdown.Node{I(B(I(T("a"))))}, "***a***"},
		{"underscore beside an encoded letter", []markdown.Node{I(T("x_a_b"), B(T("(c)")), T("d_e_"))}, `*x_a\_&#x62;**(c)**&#x64;\_e\_*`},
		{"two bold parts in italic", []markdown.Node{I(B(T("a")), T("b"), B(T("c")), T("d"))}, "_**a**b**c**d_"},
		{"neighbours with a literal asterisk", []markdown.Node{B(I(T("a")), T(" *")), I(B(T("b")), T(" *"))}, "***a* \\***___b__ \\*_"},
		{"neighbours with a snake_case word", []markdown.Node{B(I(T("a")), T(" x_y *")), I(B(T("b")), T(" *"))}, "***a* x_y \\***___b__ \\*_"},
		{"backtick in a title between bold parts", []markdown.Node{I(B(T("a")), &markdown.Link{URL: "u", Title: "`", Container: markdown.Container{Children: []markdown.Node{T("x")}}}, T("b"), B(T("c")), T("d"))}, "_**a**[x](u \"`\")b**c**d_"},
		{"neighbouring bold code in italic", []markdown.Node{I(B(C("a")), B(C("b")))}, "***`a`**__`b`__*"},
		{"neighbouring italic code in bold", []markdown.Node{B(I(C("a")), I(C("b")))}, "***`a`*_`b`_**"},
		{"bold next to italic that holds bold", []markdown.Node{B(T("z")), I(T("a "), B(T("b"))), T(".")}, "**z**_a __b___."},
		{"two italic parts in bold", []markdown.Node{B(I(T("a")), T("b"), I(T("c")), T("d"))}, "__*a*b*c*d__"},
		{"bold and bold italic", []markdown.Node{B(T("a")), I(B(T("b")), T("c."))}, "**a**___b__&#x63;._"},
		{"backslash before an encoded letter", []markdown.Node{T(`C:\1`), B(T("(b)"))}, `C:\\&#x31;**(b)**`},
		{"break that ends bold", []markdown.Node{B(T("a"), line), T("b")}, "**a**\\\nb"},
		{"break and a space that end bold", []markdown.Node{B(T("a"), line, T(" ")), T("b")}, "**a**\\\nb"},
		{"break that starts nested italic", []markdown.Node{T("a"), B(I(line, T("b")))}, "a\\\n***b***"},
		{"tab that starts bold", []markdown.Node{B(T("\ta"))}, "**a**"},
		{"newline that starts bold after a break", []markdown.Node{T("a"), line, B(T("\nb"))}, "a\\\n**b**"},
		{"newline in code with two backticks", []markdown.Node{C("``\nb")}, "``` `` b ```"},
		{"address before a break", []markdown.Node{T("see https://a.b"), line, T("next")}, "see <https://a.b>\\\nnext"},
		{"address in brackets", []markdown.Node{T("[https://a.b], https://a.b/c.")}, `\[<https://a.b>\], https://a.b/c.`},
		{"address before an asterisk", []markdown.Node{T("https://a.b*")}, `<https://a.b>\*`},
		{"address before code", []markdown.Node{T("https://a.b"), C("c")}, "<https://a.b>`c`"},
		{"address before bold", []markdown.Node{T("https://a.b/c_d"), B(T("!"))}, "<https://a.b/c_d>**!**"},
		{"address in bold before text", []markdown.Node{B(I(T("https://a.b"))), T("-c https://a.b")}, "***<https://a.b>***-c https://a.b"},
		{"address in bold before punctuation", []markdown.Node{B(T("https://a.b")), T(", c")}, "**https://a.b**, c"},
		{"address after a bold label", []markdown.Node{B(T("Link:")), T("https://a.b")}, "**Link:**<https://a.b>"},
		{"tilde after struck text", []markdown.Node{S(T("a")), T("~5")}, `~~a~~\~5`},
		{"tildes in and around bold", []markdown.Node{T("~-"), B(T("~:"))}, `\~-**\~:**`},
		{"italic before bold that holds italic", []markdown.Node{I(T("a")), B(T("b c"), I(T("x.")))}, "*a*__b &#x63;_x.___"},
		{"escaped underscores beside italic in bold", []markdown.Node{I(T("x")), B(T("_ (_ "), I(T("1.")))}, `*x*__\_ (\_ _1.___`},
		{"old Mac line ends", []markdown.Node{T("a\r- b\r\nc")}, "a\n\\- b\nc"},
		{"address before a no-break space and code", []markdown.Node{T("https://a.b\u00a0"), C("c")}, "<https://a.b>\u00a0`c`"},
		{"address after an encoded letter", []markdown.Node{B(T("a:")), T("bhttps://a.b/c_d"), I(T("e"))}, `**a:**&#x62;https\://a.b/c_d*e*`},
		{"web address after an encoded letter", []markdown.Node{B(T("a:")), T("bwww.a.b"), C("e")}, "**a:**&#x62;www\\.a.b`e`"},
		{"break that ends a label", []markdown.Node{markdown.A("u", T("a"), line), T("b")}, "[a ](u)b"},
		{"label split between italic neighbours", []markdown.Node{I(T("[^1]")), I(T("(x)"))}, `*\[^1\](x)*`},
		{"empty formatting", []markdown.Node{T("a"), C(""), B(T("(b)"))}, "&#x61;**(b)**"},
	}
	for _, tt := range tests {
		if got := markdown.String(markdown.Doc(markdown.P(tt.in...))); got != tt.want+"\n" {
			t.Errorf("%s: got %q, want %q", tt.name, got, tt.want+"\n")
		}
	}
}

// StreamRenderer looks only at the end of the text. That must not change what
// it shows.
func TestRenderEqualsHeal(t *testing.T) {
	docs := []string{
		"- a\n  ```go\n  x *y\n  ```\n- **b\n  c**",
		"> ```\n> x\n\nafter *it*",
		"~~~\n```\n~~~\n[a](https://b.c)",
		"> *a\n> b\n> c* d",
		"# **a\nb** c",
		"> # **a\n> b",
		"- # **a\n\nb",
		"> *a\n---\nb",
		"- a\n\n    b **c**\n\n      # **d\n\n        e *f\n\n    g *h*",
		"- ```\n  x\n  ```\n\n    b **c",
		"> - a\n>\n>     b **c**\n>     d",
	}
	for _, tt := range mdastCases(t) {
		docs = append(docs, tt.Markdown)
	}
	for _, doc := range docs {
		if strings.Contains(doc, "|") {
			continue // tables are held back
		}
		var r markdown.StreamRenderer
		for i := range len(doc) {
			r.Push(doc[i : i+1])
			if got, want := r.Render(), markdown.Heal(doc[:i+1]); got != want {
				t.Errorf("Render after %q = %q, want %q", doc[:i+1], got, want)
				break
			}
		}
	}
}

func TestFinishKeepsText(t *testing.T) {
	tests := []struct{ in, want string }{
		{"see [l](http://x", "see [l](http://x"},
		{"use [ to open", "use [ to open"},
		{"**bold", "**bold**"},
		{"```\na *b", "```\na *b\n```"},
		{"a\n--", "a\n--"},
		{"https://a.b/?q=*c", "https://a.b/?q=*c"},
		{"**a *", "**a** *"},
		{"a *b\n--", "a *b*\n--"},
		{"````\n```\nx\n```", "````\n```\nx\n```\n````"},
		{"~~~\n> ~~~\n~~~\nafter", "~~~\n> ~~~\n~~~\nafter"},
		{"> ~~~\n> > ~~~\n> ~~~\nafter", "> ~~~\n> > ~~~\n> ~~~\nafter"},
		{"```\n    ```\n```\nafter", "```\n    ```\n```\nafter"},
	}
	for _, tt := range tests {
		var r markdown.StreamRenderer
		r.Push(tt.in)
		if got := r.Finish(); got != tt.want {
			t.Errorf("Finish after %q = %q, want %q", tt.in, got, tt.want)
		}
	}
}

// Webhooks deliver text that anyone may have written.
func TestHostileTextIsFast(t *testing.T) {
	for _, s := range []string{
		"[](", "([]", "[a](<", "[a](b \"", "](", "*\n_", "*a ", "**a *b_ ", "~a ", "a\n@",
		"awww.", "www._", "www.\n!", "http://a(", "> ", "- ", "`", "<", "<!--", "<a ", "<a b='", "<a:", "[a](<b", "![a](b)[", "|", "&",
	} {
		read := func(size int) time.Duration {
			text := strings.Repeat(s, size/len(s))
			start := time.Now()
			tree := markdown.Parse(text)
			_ = markdown.String(tree)
			_ = markdown.PlainText(tree)
			_ = markdown.Heal(text)
			return time.Since(start)
		}
		// Slow alone may be a busy machine. Slow, and slower still for more
		// text, is not: twice the text may take twice as long, not four times.
		slow := 0
		for slow < 3 {
			took := read(64 << 10)
			if took < time.Second || took < 3*read(32<<10) {
				break
			}
			slow++
		}
		if slow == 3 {
			t.Errorf("reading %q many times takes more than linear time", s)
		}
	}
}

func TestDeepNestingSurvivesJSON(t *testing.T) {
	data, err := json.Marshal(markdown.Parse(strings.Repeat("> ", 20_000) + "deep"))
	if err != nil {
		t.Fatal(err)
	}
	var tree markdown.Root
	if err := json.Unmarshal(data, &tree); err != nil {
		t.Fatal(err)
	}
	if got := markdown.PlainText(&tree); got != "deep" {
		t.Errorf("plain text = %q", got)
	}
}

func FuzzMarkdown(f *testing.F) {
	for _, tt := range mdastCases(f) {
		f.Add(tt.Markdown)
	}
	f.Fuzz(func(t *testing.T, s string) {
		tree := markdown.Parse(s)
		data, err := json.Marshal(tree)
		if err != nil {
			t.Fatal(err)
		}
		var decoded markdown.Root
		if err := json.Unmarshal(data, &decoded); err != nil {
			t.Fatal(err)
		}
		if again, _ := json.Marshal(&decoded); string(again) != string(data) {
			t.Errorf("tree changed in JSON\nbefore: %s\nafter:  %s", data, again)
		}
		markdown.Parse(markdown.String(tree))
		for i := range s {
			if i < 64 {
				markdown.Heal(s[:i])
			}
		}
	})
}

type mdastCase struct {
	Markdown string          `json:"markdown"`
	MDAST    json.RawMessage `json:"mdast"`
}

func mdastCases(t testing.TB) []mdastCase {
	t.Helper()
	data, err := os.ReadFile("testdata/mdast.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []mdastCase
	if err := json.Unmarshal(data, &cases); err != nil {
		t.Fatal(err)
	}
	return cases
}

// mdast returns the JSON form of tree, decoded.
func mdast(t testing.TB, tree *markdown.Root) any {
	t.Helper()
	data, err := json.Marshal(tree)
	if err != nil {
		t.Fatal(err)
	}
	var v any
	if err := json.Unmarshal(data, &v); err != nil {
		t.Fatal(err)
	}
	return dropNulls(v)
}

// dropNulls removes the null fields of objects, which mean the same as
// missing ones.
func dropNulls(v any) any {
	switch v := v.(type) {
	case map[string]any:
		for k, field := range v {
			if field == nil {
				delete(v, k)
			}
			dropNulls(field)
		}
	case []any:
		for _, item := range v {
			dropNulls(item)
		}
	}
	return v
}
