package cardmap

import (
	"reflect"
	"strings"
	"testing"

	"github.com/autonomousminds/chat-go/card"
)

func TestTextRewritesOnlyVisibleText(t *testing.T) {
	build := func(s string) *card.Card {
		return &card.Card{Title: s, Subtitle: s, ImageURL: "url", Children: []card.Child{
			card.Text{Content: s}, card.Image{URL: "url", Alt: s}, card.Link{Label: s, URL: "url"},
			card.Section{card.Fields{{Label: s, Value: s}}}, card.Divider{},
			card.Chart{Title: s, XLabel: s, YLabel: s, Segments: []card.Point{{Label: s}}, Categories: []string{s}, Series: []card.Series{{Name: s, Data: []card.Point{{Label: s}}}}},
			card.Table{Headers: []string{s}, Rows: [][]string{{s}}},
			card.Actions{card.Button{ID: "id", Label: s, Value: "v"}, card.LinkButton{Label: s, URL: "url"}, card.Select{ID: "id", Label: s, Placeholder: s, Options: []card.Option{{Label: s, Value: "v", Description: s}}}},
			card.TextInput{ID: "id", Label: s, Placeholder: s, InitialValue: "v"},
		}}
	}
	in := build("x")
	if got := Text(in, strings.ToUpper); !reflect.DeepEqual(got, build("X")) {
		t.Errorf("Text = %+v", got)
	}
	if !reflect.DeepEqual(in, build("x")) {
		t.Errorf("the card was changed: %+v", in)
	}
}
