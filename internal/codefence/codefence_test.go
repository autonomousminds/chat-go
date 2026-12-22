package codefence

import (
	"strings"
	"testing"
)

func TestEscapeBackslashes(t *testing.T) {
	tests := []struct{ in, want string }{
		{`C:\dir`, `C:\dir`},
		{`C:\_dir`, `C:\\\_dir`},
		{`\\server`, `\\\\server`},
		{`a\`, `a\\`},
		{"a\\\nb", "a\\\\\nb"},
		{`\.`, `\\.`},
	}
	for _, tt := range tests {
		if got := EscapeBackslashes(tt.in); got != tt.want {
			t.Errorf("EscapeBackslashes(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestNormalize(t *testing.T) {
	tests := []struct{ name, in, want string }{
		{"first code line survives", "```first line\nsecond line```", "```\nfirst line\nsecond line\n```"},
		{"fences leave surrounding text", "before ```code``` after", "before \n```\ncode\n```\n after"},
		{"no fences", "plain text", "plain text"},
		{"unpaired fence", "use ``` to fence code", "use ``` to fence code"},
		{"fence in inline code", "`use ``` here`", "`use ``` here`"},
		{"fence on a quote line", "> a ```c``` b", "> a ```c``` b"},
		{"quote after fence", "```x``` > note", "```\nx\n```\n \\> note"},
		{"heading after fence", "```x``` # heading", "```\nx\n```\n \\# heading"},
		{"bullet after fence", "```x``` - item", "```\nx\n```\n \\- item"},
		{"ordered item after fence", "```x``` 1. item", "```\nx\n```\n 1\\. item"},
		{"fence after fence", "```a``` ``` b", "```\na\n```\n \\``` b"},
		{"tab after fence", "see ```x```\tresult is 5", "see \n```\nx\n```\n result is 5"},
		{"spaces after fence", "see ```x```     result is 5", "see \n```\nx\n```\n result is 5"},
		{"thematic break after fence", "```x```***", "```\nx\n```\n\\***"},
	}
	for _, tt := range tests {
		if got := Normalize(tt.in, nil); got != tt.want {
			t.Errorf("%s: Normalize(%q) = %q, want %q", tt.name, tt.in, got, tt.want)
		}
	}
}

func TestEscapeLeadingBlockMarker(t *testing.T) {
	tests := []struct{ in, want string }{
		{"- item", `\- item`}, {"+ item", `\+ item`}, {"* item", `\* item`}, {"-item", "-item"}, {"-", `\-`},
		{"1. item", `1\. item`}, {"12) item", `12\) item`}, {"1.5 kg", "1.5 kg"}, {"1", "1"}, {"12 items", "12 items"},
		{"123456789. item", `123456789\. item`}, {"1234567890. item", "1234567890. item"},
		{"# title", `\# title`}, {"#tag", "#tag"}, {"####### x", "####### x"}, {"> x", `\> x`}, {"~~~", `\~~~`}, {"~~x~~", "~~x~~"},
		{"    code", " code"}, {"\t- item", ` \- item`}, {"", ""},
	}
	for _, tt := range tests {
		if got := escapeLeadingBlockMarker(tt.in); got != tt.want {
			t.Errorf("escapeLeadingBlockMarker(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestEscapeRules(t *testing.T) {
	tests := []struct{ in, want string }{
		{"a\n---\nb", "a\n\\---\nb"},
		{"a\n===", "a\n\\==="},
		{"* * *", "\\* * *"},
		{"-- x", "-- x"},
		{"| a |\n| --- |", "| a |\n| --- |"},
		{"```\n---\n```\n---", "```\n---\n```\n\\---"},
		{"- ~~~\n  ---\n  ~~~\n---", "- ~~~\n  ---\n  ~~~\n\\---"},
		{"````\n```\n---\n````", "````\n```\n---\n````"},
		{"    ---", "    ---"},
		{"``` `\n---", "``` `\n\\---"},
		{"2.", `2\.`},
		{"> 10) ", `> 10\) `},
		{"+", `\+`},
		{"2. a", "2. a"},
		{"[ERROR]: timeout", `\[ERROR]: timeout`},
		{"- [x]: a", `- \[x]: a`},
		{"[a](https://x.y): b", "[a](https://x.y): b"},
		{"``` a", "\\`\\`\\` a"},
		{"~~~ a\n---\n[x]: b", "\\~\\~\\~ a\n\\---\n\\[x]: b"},
		{"````\na\n```\nb\n```", "\\`\\`\\`\\`\na\n```\nb\n```"},
		{"> ```\n> ---\n> ```\n---", "> ```\n> ---\n> ```\n\\---"},
		{"> ```\n> > ```\n> ---\n> ```", "> ```\n> > ```\n> ---\n> ```"},
		{"> > ```\n> > ---\n> > ```\n> ---", "> > ```\n> > ---\n> > ```\n> \\---"},
		{">     ```sql\n>     ---\nDone", ">     ```sql\n>     ---\nDone"},
		{"> - a\n>\n>     [x]: b\n>\n>         ---", "> - a\n>\n>     \\[x]: b\n>\n>         ---"},
		{"> - a\n>     ```sql\n>     b", "> - a\n>     \\`\\`\\`sql\n>     b"},
		{"1. a\n\n    [x]: b\n\nc\n\n    [x]: b", "1. a\n\n    \\[x]: b\n\nc\n\n    [x]: b"},
		{"- ``` a\n\n    [x]: b", "- \\`\\`\\` a\n\n    \\[x]: b"},
		{"- a\n```\nb\n```\n\n    [x]: c", "- a\n```\nb\n```\n\n    [x]: c"},
		{"- a\n  ```\n  b\n  ```\n\n    [x]: c", "- a\n  ```\n  b\n  ```\n\n    \\[x]: c"},
		{"> - ```\n>   b\n>   ```\n>\n>     [x]: c", "> - ```\n>   b\n>   ```\n>\n>     \\[x]: c"},
		{"---~~~\n# 1", "---~~~\n\\# 1"},
		{"- > [x]: a", `- > \[x]: a`},
		{"-      ``` a", "-      ``` a"},
		{">    ``` a", ">    \\`\\`\\` a"},
		{"> > ``` a\n> > b\n> c", "> > \\`\\`\\` a\n> > b\n> c"},
		{"> ```\n> a\n---", "> \\`\\`\\`\n> a\n\\---"},
		{"- a\n    - b\n\n      ```\n      ---\n      ```", "- a\n    - b\n\n      ```\n      ---\n      ```"},
		{"      ``` a\n---", "      ``` a\n\\---"},
	}
	for _, tt := range tests {
		if got := EscapeRules(tt.in); got != tt.want {
			t.Errorf("EscapeRules(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestNormalizeConvertsOnlyText(t *testing.T) {
	double := func(s string) string { return strings.ReplaceAll(s, "*", "**") }
	if got, want := Normalize("*a* ```*b*``` *c*", double), "**a** \n```\n*b*\n```\n **c**"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	if got, want := Normalize("*a*", double), "**a**"; got != want {
		t.Errorf("fenceless: got %q, want %q", got, want)
	}
}
