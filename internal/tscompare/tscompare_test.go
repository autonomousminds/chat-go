// Package tscompare compares this module with the TypeScript Chat SDK, whose
// bots can share a state store with it. generate.mjs writes what the
// TypeScript SDK makes of a set of inputs; the test skips without it.
package tscompare

import (
	"encoding/json"
	"os"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/card"
	"github.com/autonomousminds/chat-go/markdown"
)

func TestMatchesTypeScript(t *testing.T) {
	want := loadCases(t)

	t.Run("markdown", func(t *testing.T) {
		for _, c := range want.Markdown {
			if differs(c.Input) {
				continue
			}
			// Decoding resolves references, as parsing does.
			var tree markdown.Root
			if err := json.Unmarshal(c.Tree, &tree); err != nil {
				t.Fatal(err)
			}
			got := markdown.Parse(c.Input)
			if g, w := normal(t, got), normal(t, &tree); !reflect.DeepEqual(g, w) {
				t.Errorf("Parse(%q)\n got: %v\nwant: %v", c.Input, g, w)
			} else if text := markdown.PlainText(got); text != c.Text {
				t.Errorf("PlainText of %q\n got: %q\nwant: %q", c.Input, text, c.Text)
			}
		}
	})

	t.Run("messages", func(t *testing.T) {
		for _, stored := range want.Messages {
			var m chat.Message
			if err := json.Unmarshal(stored, &m); err != nil {
				t.Fatal(err)
			}
			if g, w := normal(t, &m), normal(t, stored); !reflect.DeepEqual(g, w) {
				t.Errorf("a stored message changed\n got: %v\nwant: %v", g, w)
			}
		}
	})

	t.Run("cards", func(t *testing.T) {
		for _, c := range want.Cards {
			var decoded card.Card
			if err := json.Unmarshal(c.Card, &decoded); err != nil {
				t.Fatal(err)
			}
			if g, w := normal(t, decoded), normal(t, c.Card); !reflect.DeepEqual(g, w) {
				t.Errorf("a card changed\n got: %v\nwant: %v", g, w)
			}
			for i, child := range decoded.Children {
				if text := card.ChildFallbackText(child); text != c.Text[i] {
					t.Errorf("ChildFallbackText(%#v) = %q, want %q", child, text, c.Text[i])
				}
			}
		}
	})

	t.Run("emoji", func(t *testing.T) {
		r := chat.NewEmojiResolver(nil)
		for _, e := range want.Emoji {
			if g := r.Slack(e.Name); g != e.Slack {
				t.Errorf("Slack(%s) = %q, want %q", string(e.Name), g, e.Slack)
			}
			if g := r.Unicode(e.Name); g != e.Unicode {
				t.Errorf("Unicode(%s) = %q, want %q", string(e.Name), g, e.Unicode)
			}
		}
	})
}

// differs reports the Markdown that is parsed differently on purpose.
// PORTING.md says why.
func differs(input string) bool {
	return lineBreakInCode.MatchString(input) || tableInContainer.MatchString(input) || textAfterTable.MatchString(input) ||
		strings.HasPrefix(input, "<style\n") // only in the line breaks that end it
}

var (
	lineBreakInCode  = regexp.MustCompile("^`+[^`]*\n[^`]*`+\n$")
	tableInContainer = regexp.MustCompile(`(?s)^(-|1\.|>) .*[^\n]\n\| Name`)
	textAfterTable   = regexp.MustCompile(`(?s)^\| Name.* 2 \|\n[^\n]`)
)

// cases is the output of generate.mjs.
type cases struct {
	Markdown []struct {
		Input string          `json:"input"`
		Tree  json.RawMessage `json:"tree"`
		Text  string          `json:"text"`
	} `json:"markdown"`
	Messages []json.RawMessage `json:"messages"`
	Cards    []struct {
		Card json.RawMessage `json:"card"`
		Text []string        `json:"text"` // of each child
	} `json:"cards"`
	Emoji []struct {
		Name    chat.Emoji `json:"name"`
		Slack   string     `json:"slack"`
		Unicode string     `json:"unicode"`
	} `json:"emoji"`
}

func loadCases(t *testing.T) cases {
	t.Helper()
	path := os.Getenv("TYPESCRIPT_CASES")
	if path == "" {
		t.Skip("TYPESCRIPT_CASES does not name the output of generate.mjs")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var c cases
	if err := json.Unmarshal(data, &c); err != nil {
		t.Fatal(err)
	}
	if len(c.Markdown) == 0 || len(c.Messages) == 0 || len(c.Cards) == 0 || len(c.Emoji) == 0 {
		t.Fatalf("%s lacks a group of cases", path)
	}
	return c
}

// normal returns the JSON form of v, decoded, without what means the same as
// nothing: null fields, the positions of Markdown nodes and the zeros that
// end a time.
func normal(t *testing.T, v any) any {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var out any
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatal(err)
	}
	return strip(out)
}

func strip(v any) any {
	switch v := v.(type) {
	case map[string]any:
		for k, field := range v {
			if field == nil || k == "position" {
				delete(v, k)
				continue
			}
			if s, ok := field.(string); ok {
				if at, err := time.Parse(time.RFC3339Nano, s); err == nil {
					v[k] = at.Format(time.RFC3339Nano)
				}
			}
			strip(field)
		}
	case []any:
		for _, e := range v {
			strip(e)
		}
	}
	return v
}
