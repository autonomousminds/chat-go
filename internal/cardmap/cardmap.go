// Package cardmap rewrites the visible text of a card, so that an adapter
// can replace emoji placeholders before it cuts text to its platform's
// limits.
package cardmap

import (
	"slices"

	"github.com/autonomousminds/chat-go/card"
)

// Text returns a copy of c with f applied to every text a person reads.
// IDs, values and URLs stay as they are, and c is not changed.
func Text(c *card.Card, f func(string) string) *card.Card {
	out := *c
	out.Title, out.Subtitle = f(c.Title), f(c.Subtitle)
	out.Children = children(c.Children, f)
	return &out
}

func children(in []card.Child, f func(string) string) []card.Child {
	out := slices.Clone(in)
	for i, child := range out {
		out[i] = element(child, f)
	}
	return out
}

func element(child card.Child, f func(string) string) card.Child {
	switch c := child.(type) {
	case card.Text:
		c.Content = f(c.Content)
		return c
	case card.Image:
		c.Alt = f(c.Alt)
		return c
	case card.Section:
		return card.Section(children(c, f))
	case card.Link:
		c.Label = f(c.Label)
		return c
	case card.Fields:
		out := slices.Clone(c)
		for i := range out {
			out[i].Label, out[i].Value = f(out[i].Label), f(out[i].Value)
		}
		return out
	case card.Actions:
		out := slices.Clone(c)
		for i, a := range out {
			out[i] = action(a, f)
		}
		return out
	case card.Table:
		c.Headers = texts(c.Headers, f)
		c.Rows = slices.Clone(c.Rows)
		for i, row := range c.Rows {
			c.Rows[i] = texts(row, f)
		}
		return c
	case card.Chart:
		c.Title, c.XLabel, c.YLabel = f(c.Title), f(c.XLabel), f(c.YLabel)
		c.Segments, c.Categories = points(c.Segments, f), texts(c.Categories, f)
		c.Series = slices.Clone(c.Series)
		for i, s := range c.Series {
			c.Series[i].Name, c.Series[i].Data = f(s.Name), points(s.Data, f)
		}
		return c
	case card.TextInput:
		c.Label, c.Placeholder = f(c.Label), f(c.Placeholder)
		return c
	}
	return child
}

func action(a card.Action, f func(string) string) card.Action {
	switch b := a.(type) {
	case card.Button:
		b.Label = f(b.Label)
		return b
	case card.LinkButton:
		b.Label = f(b.Label)
		return b
	case card.Select:
		b.Label, b.Placeholder, b.Options = f(b.Label), f(b.Placeholder), options(b.Options, f)
		return b
	case card.RadioSelect:
		b.Label, b.Options = f(b.Label), options(b.Options, f)
		return b
	case card.Checkboxes:
		b.Label, b.Options = f(b.Label), options(b.Options, f)
		return b
	case card.MultiSelect:
		b.Label, b.Placeholder, b.Options = f(b.Label), f(b.Placeholder), options(b.Options, f)
		return b
	}
	return a
}

func options(in []card.Option, f func(string) string) []card.Option {
	out := slices.Clone(in)
	for i, o := range out {
		out[i].Label, out[i].Description = f(o.Label), f(o.Description)
	}
	return out
}

func points(in []card.Point, f func(string) string) []card.Point {
	out := slices.Clone(in)
	for i, p := range out {
		out[i].Label = f(p.Label)
	}
	return out
}

func texts(in []string, f func(string) string) []string {
	out := slices.Clone(in)
	for i, s := range out {
		out[i] = f(s)
	}
	return out
}
