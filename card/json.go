package card

import (
	"encoding/json"
	"fmt"
)

// The JSON encoding of cards and modals is the TypeScript Chat SDK's: every
// element is an object with a "type" tag, such as {"type":"button",...}.

// MarshalJSON encodes c as the TypeScript SDK's CardElement.
func (c Card) MarshalJSON() ([]byte, error) {
	children, err := marshalAll(c.Children)
	if err != nil {
		return nil, err
	}
	return json.Marshal(struct {
		Type     string            `json:"type"`
		Title    string            `json:"title,omitempty"`
		Subtitle string            `json:"subtitle,omitempty"`
		ImageURL string            `json:"imageUrl,omitempty"`
		Width    Width             `json:"width,omitempty"`
		Children []json.RawMessage `json:"children"`
	}{"card", c.Title, c.Subtitle, c.ImageURL, c.Width, children})
}

// UnmarshalJSON decodes the TypeScript SDK's CardElement. Elements of types
// this package does not know are dropped.
func (c *Card) UnmarshalJSON(data []byte) error {
	var w struct {
		Type     string            `json:"type"`
		Title    string            `json:"title"`
		Subtitle string            `json:"subtitle"`
		ImageURL string            `json:"imageUrl"`
		Width    Width             `json:"width"`
		Children []json.RawMessage `json:"children"`
	}
	if err := json.Unmarshal(data, &w); err != nil {
		return err
	}
	if w.Type != "card" {
		return fmt.Errorf("card: decoding card: want type %q, got %q", "card", w.Type)
	}
	children, err := decodeAll[Child](w.Children)
	if err != nil {
		return err
	}
	*c = Card{Title: w.Title, Subtitle: w.Subtitle, ImageURL: w.ImageURL, Width: w.Width, Children: children}
	return nil
}

// MarshalJSON encodes m as the TypeScript SDK's ModalElement.
func (m Modal) MarshalJSON() ([]byte, error) {
	children, err := marshalAll(m.Children)
	if err != nil {
		return nil, err
	}
	return json.Marshal(struct {
		Type            string            `json:"type"`
		CallbackID      string            `json:"callbackId"`
		CallbackURL     string            `json:"callbackUrl,omitempty"`
		Title           string            `json:"title"`
		SubmitLabel     string            `json:"submitLabel,omitempty"`
		CloseLabel      string            `json:"closeLabel,omitempty"`
		NotifyOnClose   bool              `json:"notifyOnClose,omitempty"`
		PrivateMetadata string            `json:"privateMetadata,omitempty"`
		Children        []json.RawMessage `json:"children"`
	}{"modal", m.CallbackID, m.CallbackURL, m.Title, m.SubmitLabel, m.CloseLabel, m.NotifyOnClose, m.PrivateMetadata, children})
}

// UnmarshalJSON decodes the TypeScript SDK's ModalElement. Elements of types
// this package does not know are dropped.
func (m *Modal) UnmarshalJSON(data []byte) error {
	var w struct {
		Type            string            `json:"type"`
		CallbackID      string            `json:"callbackId"`
		CallbackURL     string            `json:"callbackUrl"`
		Title           string            `json:"title"`
		SubmitLabel     string            `json:"submitLabel"`
		CloseLabel      string            `json:"closeLabel"`
		NotifyOnClose   bool              `json:"notifyOnClose"`
		PrivateMetadata string            `json:"privateMetadata"`
		Children        []json.RawMessage `json:"children"`
	}
	if err := json.Unmarshal(data, &w); err != nil {
		return err
	}
	if w.Type != "modal" {
		return fmt.Errorf("card: decoding modal: want type %q, got %q", "modal", w.Type)
	}
	children, err := decodeAll[ModalChild](w.Children)
	if err != nil {
		return err
	}
	*m = Modal{
		CallbackID: w.CallbackID, CallbackURL: w.CallbackURL, Title: w.Title, SubmitLabel: w.SubmitLabel,
		CloseLabel: w.CloseLabel, NotifyOnClose: w.NotifyOnClose, PrivateMetadata: w.PrivateMetadata, Children: children,
	}
	return nil
}

// Wire forms of the elements. Field names and omissions follow the
// TypeScript SDK.
type (
	wireText struct {
		Type    string    `json:"type"`
		Content string    `json:"content"`
		Style   TextStyle `json:"style,omitempty"`
		Color   TextColor `json:"color,omitempty"`
	}
	wireImage struct {
		Type string `json:"type"`
		URL  string `json:"url"`
		Alt  string `json:"alt,omitempty"`
	}
	wireParent struct {
		Type     string            `json:"type"`
		Children []json.RawMessage `json:"children"`
	}
	wireLink struct {
		Type  string `json:"type"`
		Label string `json:"label"`
		URL   string `json:"url"`
	}
	wireField struct {
		Type  string `json:"type"`
		Label string `json:"label"`
		Value string `json:"value"`
	}
	wireButton struct {
		Type        string      `json:"type"`
		ID          string      `json:"id"`
		Label       string      `json:"label"`
		Value       string      `json:"value,omitempty"`
		Style       ButtonStyle `json:"style,omitempty"`
		Disabled    bool        `json:"disabled,omitempty"`
		Tooltip     string      `json:"tooltip,omitempty"`
		ActionType  string      `json:"actionType,omitempty"`
		CallbackURL string      `json:"callbackUrl,omitempty"`
		VisibleTo   []string    `json:"visibleTo,omitempty"`
	}
	wireLinkButton struct {
		Type      string      `json:"type"`
		ID        string      `json:"id,omitempty"`
		Label     string      `json:"label"`
		URL       string      `json:"url"`
		Style     ButtonStyle `json:"style,omitempty"`
		Tooltip   string      `json:"tooltip,omitempty"`
		VisibleTo []string    `json:"visibleTo,omitempty"`
	}
	wireTable struct {
		Type          string            `json:"type"`
		Headers       []string          `json:"headers"`
		Rows          [][]string        `json:"rows"`
		Align         []Alignment       `json:"align,omitempty"`
		Caption       string            `json:"caption,omitempty"`
		PageSize      int               `json:"pageSize,omitempty"`
		Widths        []int             `json:"widths,omitempty"`
		VerticalAlign VerticalAlignment `json:"verticalAlign,omitempty"`
		GridLines     *bool             `json:"gridLines,omitempty"`
		GridStyle     GridStyle         `json:"gridStyle,omitempty"`
	}
	wireChart struct {
		Type  string         `json:"type"`
		Title string         `json:"title"`
		Chart wireChartShape `json:"chart"`
	}
	wireChartShape struct {
		Type       ChartKind    `json:"type"`
		Segments   []wirePoint  `json:"segments,omitzero"`
		Categories []string     `json:"categories,omitzero"`
		Series     []wireSeries `json:"series,omitzero"`
		XLabel     string       `json:"xLabel,omitempty"`
		YLabel     string       `json:"yLabel,omitempty"`
	}
	wirePoint struct {
		Label string  `json:"label"`
		Value float64 `json:"value"`
	}
	wireSeries struct {
		Name string      `json:"name"`
		Data []wirePoint `json:"data"`
	}
	wireInput struct {
		Type             string   `json:"type"`
		ID               string   `json:"id"`
		Label            string   `json:"label"`
		Placeholder      string   `json:"placeholder,omitempty"`
		InitialValue     any      `json:"initialValue,omitempty"`
		Multiline        bool     `json:"multiline,omitempty"`
		Optional         bool     `json:"optional,omitempty"`
		MaxLength        int      `json:"maxLength,omitempty"`
		Min              *float64 `json:"min,omitempty"`
		Max              *float64 `json:"max,omitempty"`
		Decimal          bool     `json:"decimal,omitempty"`
		Options          []Option `json:"options,omitzero"`
		InitialOption    any      `json:"initialOption,omitempty"`
		InitialOptions   []string `json:"initialOptions,omitempty"`
		MinQueryLength   int      `json:"minQueryLength,omitempty"`
		MaxSelectedItems int      `json:"maxSelectedItems,omitempty"`
		DispatchAction   bool     `json:"dispatchAction,omitempty"`
	}
)

// MarshalJSON encodes o as {"label","value","description"}.
func (o Option) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Label       string `json:"label"`
		Value       string `json:"value"`
		Description string `json:"description,omitempty"`
	}{o.Label, o.Value, o.Description})
}

// UnmarshalJSON decodes {"label","value","description"}.
func (o *Option) UnmarshalJSON(data []byte) error {
	var w struct {
		Label       string `json:"label"`
		Value       string `json:"value"`
		Description string `json:"description"`
	}
	if err := json.Unmarshal(data, &w); err != nil {
		return err
	}
	*o = Option(w)
	return nil
}

func marshalAll[E element](elems []E) ([]json.RawMessage, error) {
	out := make([]json.RawMessage, 0, len(elems))
	for i, e := range elems {
		if any(e) == nil {
			return nil, fmt.Errorf("card: element %d is nil", i)
		}
		b, err := marshalElement(e)
		if err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, nil
}

func marshalElement(e element) (json.RawMessage, error) {
	t := e.kind()
	var w any
	switch e := e.(type) {
	case Text:
		w = wireText{t, e.Content, e.Style, e.Color}
	case Image:
		w = wireImage{t, e.URL, e.Alt}
	case Divider:
		w = struct {
			Type string `json:"type"`
		}{t}
	case Section:
		children, err := marshalAll(e)
		if err != nil {
			return nil, err
		}
		w = wireParent{t, children}
	case Actions:
		children, err := marshalAll(e)
		if err != nil {
			return nil, err
		}
		w = wireParent{t, children}
	case Fields:
		children := make([]json.RawMessage, 0, len(e))
		for _, f := range e {
			b, err := json.Marshal(wireField{"field", f.Label, f.Value})
			if err != nil {
				return nil, err
			}
			children = append(children, b)
		}
		w = wireParent{t, children}
	case Link:
		w = wireLink{t, e.Label, e.URL}
	case Button:
		actionType := ""
		if e.OpensModal {
			actionType = "modal"
		}
		w = wireButton{t, e.ID, e.Label, e.Value, e.Style, e.Disabled, e.Tooltip, actionType, e.CallbackURL, e.VisibleTo}
	case LinkButton:
		w = wireLinkButton{t, e.ID, e.Label, e.URL, e.Style, e.Tooltip, e.VisibleTo}
	case Table:
		w = wireTable{t, orEmpty(e.Headers), tableRows(e.Rows), e.Align, e.Caption, e.PageSize, e.Widths, e.VerticalAlign, gridLines(e.HideGridLines), e.GridStyle}
	case Chart:
		w = wireChart{t, e.Title, chartShape(e)}
	case TextInput:
		w = wireInput{Type: t, ID: e.ID, Label: e.Label, Placeholder: e.Placeholder, InitialValue: omitEmpty(e.InitialValue), Multiline: e.Multiline, Optional: e.Optional, MaxLength: e.MaxLength}
	case DateInput:
		w = wireInput{Type: t, ID: e.ID, Label: e.Label, Placeholder: e.Placeholder, InitialValue: omitEmpty(e.InitialValue), Optional: e.Optional}
	case NumberInput:
		var initial any
		if e.InitialValue != nil {
			initial = *e.InitialValue
		}
		w = wireInput{Type: t, ID: e.ID, Label: e.Label, Placeholder: e.Placeholder, InitialValue: initial, Min: e.Min, Max: e.Max, Decimal: e.Decimal, Optional: e.Optional}
	case Select:
		w = wireInput{Type: t, ID: e.ID, Label: e.Label, Placeholder: e.Placeholder, Options: orEmpty(e.Options), InitialOption: omitEmpty(e.InitialOption), Optional: e.Optional, DispatchAction: e.DispatchAction}
	case ExternalSelect:
		var initial any
		if e.InitialOption != nil {
			initial = *e.InitialOption
		}
		w = wireInput{Type: t, ID: e.ID, Label: e.Label, Placeholder: e.Placeholder, InitialOption: initial, MinQueryLength: e.MinQueryLength, Optional: e.Optional}
	case RadioSelect:
		w = wireInput{Type: t, ID: e.ID, Label: e.Label, Options: orEmpty(e.Options), InitialOption: omitEmpty(e.InitialOption), Optional: e.Optional, DispatchAction: e.DispatchAction}
	case Checkboxes:
		w = wireInput{Type: t, ID: e.ID, Label: e.Label, Options: orEmpty(e.Options), InitialOptions: e.InitialOptions, Optional: e.Optional, DispatchAction: e.DispatchAction}
	case MultiSelect:
		w = wireInput{Type: t, ID: e.ID, Label: e.Label, Placeholder: e.Placeholder, Options: orEmpty(e.Options), InitialOptions: e.InitialOptions, MaxSelectedItems: e.MaxSelectedItems, Optional: e.Optional, DispatchAction: e.DispatchAction}
	default:
		return nil, fmt.Errorf("card: cannot encode element %T", e)
	}
	return json.Marshal(w)
}

// decodeAll decodes elements and keeps those that fit slot E, dropping
// unknown element types as the TypeScript SDK does.
func decodeAll[E element](raws []json.RawMessage) ([]E, error) {
	out := make([]E, 0, len(raws))
	for _, raw := range raws {
		e, err := decodeElement(raw)
		if err != nil {
			return nil, err
		}
		if typed, ok := e.(E); ok {
			out = append(out, typed)
		}
	}
	return out, nil
}

func decodeElement(raw json.RawMessage) (element, error) {
	var tag struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(raw, &tag); err != nil {
		return nil, err
	}
	switch tag.Type {
	case "text":
		var w wireText
		err := json.Unmarshal(raw, &w)
		return Text{w.Content, w.Style, w.Color}, err
	case "image":
		var w wireImage
		err := json.Unmarshal(raw, &w)
		return Image{w.URL, w.Alt}, err
	case "divider":
		return Divider{}, nil
	case "section", "actions", "fields":
		var w wireParent
		if err := json.Unmarshal(raw, &w); err != nil {
			return nil, err
		}
		switch tag.Type {
		case "section":
			c, err := decodeAll[Child](w.Children)
			return Section(c), err
		case "actions":
			c, err := decodeAll[Action](w.Children)
			return Actions(c), err
		}
		fields := make(Fields, 0, len(w.Children))
		for _, c := range w.Children {
			var f wireField
			if err := json.Unmarshal(c, &f); err != nil {
				return nil, err
			}
			fields = append(fields, Field{f.Label, f.Value})
		}
		return fields, nil
	case "link":
		var w wireLink
		err := json.Unmarshal(raw, &w)
		return Link{w.Label, w.URL}, err
	case "button":
		var w wireButton
		err := json.Unmarshal(raw, &w)
		return Button{ID: w.ID, Label: w.Label, Value: w.Value, Style: w.Style, Disabled: w.Disabled, Tooltip: w.Tooltip,
			OpensModal: w.ActionType == "modal", CallbackURL: w.CallbackURL, VisibleTo: w.VisibleTo}, err
	case "link-button":
		var w wireLinkButton
		err := json.Unmarshal(raw, &w)
		return LinkButton{w.ID, w.Label, w.URL, w.Style, w.Tooltip, w.VisibleTo}, err
	case "table":
		var w wireTable
		err := json.Unmarshal(raw, &w)
		return Table{w.Headers, w.Rows, w.Align, w.Caption, w.PageSize, w.Widths, w.VerticalAlign, w.GridLines != nil && !*w.GridLines, w.GridStyle}, err
	case "chart":
		var w wireChart
		if err := json.Unmarshal(raw, &w); err != nil {
			return nil, err
		}
		return chartFromShape(w.Title, w.Chart), nil
	case "text_input", "date_input", "number_input", "select", "external_select", "radio_select", "checkboxes", "multi_select":
		return decodeInput(tag.Type, raw)
	}
	// An unknown element, whose fields may have any type. decodeAll drops it.
	return nil, nil
}

func decodeInput(kind string, raw json.RawMessage) (element, error) {
	var w struct {
		wireInput
		InitialValue  json.RawMessage `json:"initialValue"`
		InitialOption json.RawMessage `json:"initialOption"`
	}
	if err := json.Unmarshal(raw, &w); err != nil {
		return nil, err
	}
	switch kind {
	case "text_input":
		initial, err := decodeInitial[string](w.InitialValue)
		return TextInput{w.ID, w.Label, w.Placeholder, initial, w.Multiline, w.Optional, w.MaxLength}, err
	case "date_input":
		initial, err := decodeInitial[string](w.InitialValue)
		return DateInput{w.ID, w.Label, w.Placeholder, initial, w.Optional}, err
	case "number_input":
		initial, err := decodeInitial[*float64](w.InitialValue)
		return NumberInput{w.ID, w.Label, w.Placeholder, initial, w.Min, w.Max, w.Decimal, w.Optional}, err
	case "select":
		initial, err := decodeInitial[string](w.InitialOption)
		return Select{w.ID, w.Label, w.Placeholder, w.Options, initial, w.Optional, w.DispatchAction}, err
	case "external_select":
		initial, err := decodeInitial[*Option](w.InitialOption)
		return ExternalSelect{w.ID, w.Label, w.Placeholder, initial, w.MinQueryLength, w.Optional}, err
	case "radio_select":
		initial, err := decodeInitial[string](w.InitialOption)
		return RadioSelect{w.ID, w.Label, w.Options, initial, w.Optional, w.DispatchAction}, err
	case "checkboxes":
		return Checkboxes{w.ID, w.Label, w.Options, w.InitialOptions, w.Optional, w.DispatchAction}, nil
	case "multi_select":
		return MultiSelect{w.ID, w.Label, w.Placeholder, w.Options, w.InitialOptions, w.MaxSelectedItems, w.Optional, w.DispatchAction}, nil
	}
	return nil, fmt.Errorf("card: %q is not an input", kind)
}

// decodeInitial decodes an input's initial value, or returns zero when it is
// missing or null.
func decodeInitial[T any](raw json.RawMessage) (T, error) {
	var v T
	if len(raw) == 0 {
		return v, nil
	}
	err := json.Unmarshal(raw, &v)
	return v, err
}

func chartShape(c Chart) wireChartShape {
	if c.Kind == Pie {
		return wireChartShape{Type: Pie, Segments: wirePoints(c.Segments)}
	}
	s := wireChartShape{Type: c.Kind, Categories: orEmpty(c.Categories), Series: []wireSeries{}, XLabel: c.XLabel, YLabel: c.YLabel}
	for _, ser := range c.Series {
		s.Series = append(s.Series, wireSeries{ser.Name, wirePoints(ser.Data)})
	}
	return s
}

func wirePoints(ps []Point) []wirePoint {
	out := make([]wirePoint, len(ps))
	for i, p := range ps {
		out[i] = wirePoint(p)
	}
	return out
}

func chartFromShape(title string, s wireChartShape) Chart {
	c := Chart{Title: title, Kind: s.Type, Categories: s.Categories, XLabel: s.XLabel, YLabel: s.YLabel}
	for _, p := range s.Segments {
		c.Segments = append(c.Segments, Point(p))
	}
	for _, ws := range s.Series {
		ser := Series{Name: ws.Name}
		for _, p := range ws.Data {
			ser.Data = append(ser.Data, Point(p))
		}
		c.Series = append(c.Series, ser)
	}
	return c
}

// tableRows returns rows without nil ones. The TypeScript SDK takes no null
// where it wants an array.
func tableRows(rows [][]string) [][]string {
	out := make([][]string, len(rows))
	for i, r := range rows {
		out[i] = orEmpty(r)
	}
	return out
}

// orEmpty returns s, or an empty slice when s is nil.
func orEmpty[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

// gridLines is a table's gridLines field, which is true when absent.
func gridLines(hide bool) *bool {
	if !hide {
		return nil
	}
	return new(false)
}

// omitEmpty turns "" into nil so that omitempty drops it from an any field.
func omitEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}
