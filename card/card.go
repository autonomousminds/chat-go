// Package card describes rich messages and modal dialogs once, for every
// platform.
//
// A Card is a tree of elements: text, images, fields, tables, charts and rows
// of buttons. Each adapter renders it in its platform's native form (Slack
// Block Kit, Teams Adaptive Cards, Google Chat cards, Discord embeds) and
// falls back to text where the platform has no cards. A Modal is a form the
// platform shows in a dialog.
//
// Elements are plain structs, built with composite literals. They are used
// by value: adapters do not look for pointers to them.
//
//	c := &card.Card{
//		Title: "Deploy finished",
//		Children: []card.Child{
//			card.Text{Content: "Build 1234 is live."},
//			card.Fields{
//				{Label: "Duration", Value: "2m 31s"},
//				{Label: "Commit", Value: "a1b2c3d"},
//			},
//			card.Actions{
//				card.Button{ID: "rollback", Label: "Roll back", Style: card.Danger},
//				card.LinkButton{Label: "Open", URL: "https://example.com/1234"},
//			},
//		},
//	}
//
// Cards marshal to the TypeScript Chat SDK's JSON, so the two SDKs can hand
// cards to each other.
package card

// Card is a rich message.
type Card struct {
	Title    string
	Subtitle string
	ImageURL string
	Width    Width
	Children []Child
}

// Width is how wide a card is drawn, on platforms that let it vary.
type Width string

// Card widths.
const (
	WidthDefault Width = ""
	WidthFull    Width = "full"
)

// A Child is an element that can sit directly in a Card or Section: Text,
// Image, Divider, Actions, Section, Fields, Link, Table, Chart or TextInput.
type Child interface {
	cardChild()
	element
}

// An Action is an element of an Actions row: Button, LinkButton, Select,
// RadioSelect, Checkboxes or MultiSelect. The choices of the inputs in a
// card reach the handler of a button pressed on it, in ActionEvent.Values
// and MultiValues, on platforms that support inputs in messages.
type Action interface {
	action()
	element
}

// A ModalChild is an element that can sit in a Modal: TextInput, DateInput,
// NumberInput, Select, ExternalSelect, RadioSelect, Checkboxes, MultiSelect,
// Text or Fields.
type ModalChild interface {
	modalChild()
	element
}

// element is implemented by every element; kind is its TypeScript type tag.
type element interface{ kind() string }

// Text is a block of text. Its content may hold Markdown.
type Text struct {
	Content string
	Style   TextStyle
	Color   TextColor
}

// TextStyle is the weight of a Text.
type TextStyle string

// Text styles.
const (
	Plain TextStyle = ""
	Bold  TextStyle = "bold"
	Muted TextStyle = "muted"
)

// TextColor is the colour of a Text, on platforms that support it.
type TextColor string

// Text colours.
const (
	ColorDefault   TextColor = ""
	ColorAccent    TextColor = "accent"
	ColorGood      TextColor = "good"
	ColorWarning   TextColor = "warning"
	ColorAttention TextColor = "attention"
)

// Image is an image.
type Image struct {
	URL string
	Alt string
}

// Divider is a horizontal rule.
type Divider struct{}

// Section groups elements.
type Section []Child

// Link is a hyperlink.
type Link struct {
	Label string
	URL   string
}

// Field is a label and value pair, laid out in columns by Fields.
type Field struct {
	Label string
	Value string
}

// Fields is a set of fields laid out in columns.
type Fields []Field

// Actions is a row of interactive elements.
type Actions []Action

// ButtonStyle is a button's colour.
type ButtonStyle string

// Button styles.
const (
	Default ButtonStyle = ""
	Primary ButtonStyle = "primary"
	Danger  ButtonStyle = "danger"
)

// Button is a button that sends an action event to the bot when pressed.
type Button struct {
	// ID is the action ID handlers match on.
	ID    string
	Label string
	// Value is passed to the action handler.
	Value    string
	Style    ButtonStyle
	Disabled bool
	Tooltip  string
	// OpensModal marks a button whose handler opens a modal, so platforms that
	// need to know in advance (Teams) can prepare.
	OpensModal bool
	// CallbackURL, when set, is sent the first press of the button as a JSON
	// POST request, besides the bot's handlers: the action's ID, value and
	// inputs, the user, thread and message, and the ID of a receipt to check
	// with Chat.CallbackReceipt. It works for a week after the card is
	// posted.
	CallbackURL string
	// VisibleTo limits the button to these user IDs, where the platform
	// supports it.
	VisibleTo []string
}

// LinkButton is a button that opens a URL.
type LinkButton struct {
	ID        string
	Label     string
	URL       string
	Style     ButtonStyle
	Tooltip   string
	VisibleTo []string
}

// Table is a table of text.
type Table struct {
	Headers []string
	Rows    [][]string
	// Align holds each column's alignment; missing entries are left-aligned.
	Align         []Alignment
	Caption       string
	PageSize      int
	Widths        []int
	VerticalAlign VerticalAlignment
	// HideGridLines draws the table without grid lines, on platforms that
	// draw them (Teams).
	HideGridLines bool
	GridStyle     GridStyle
}

// Alignment is a table column's horizontal alignment.
type Alignment string

// Column alignments.
const (
	AlignLeft   Alignment = "left"
	AlignCenter Alignment = "center"
	AlignRight  Alignment = "right"
)

// VerticalAlignment is the vertical alignment of a table's cells.
type VerticalAlignment string

// Vertical alignments.
const (
	AlignTop    VerticalAlignment = "top"
	AlignMiddle VerticalAlignment = "center"
	AlignBottom VerticalAlignment = "bottom"
)

// GridStyle colours a table's grid, on platforms that support it.
type GridStyle string

// Grid styles.
const (
	GridDefault   GridStyle = "default"
	GridEmphasis  GridStyle = "emphasis"
	GridAccent    GridStyle = "accent"
	GridGood      GridStyle = "good"
	GridAttention GridStyle = "attention"
	GridWarning   GridStyle = "warning"
)

// Chart is a chart, drawn natively where the platform can and as a table of
// its data elsewhere.
type Chart struct {
	Title string
	// Kind is the chart type.
	Kind ChartKind
	// Segments are the slices of a pie chart.
	Segments []Point
	// Categories are the x-axis labels of an area, bar or line chart.
	Categories []string
	// Series are the data series of an area, bar or line chart.
	Series []Series
	XLabel string
	YLabel string
}

// ChartKind is the type of a Chart.
type ChartKind string

// Chart kinds.
const (
	Pie  ChartKind = "pie"
	Bar  ChartKind = "bar"
	Line ChartKind = "line"
	Area ChartKind = "area"
)

// Point is a labelled value.
type Point struct {
	Label string
	Value float64
}

// Series is a named list of points.
type Series struct {
	Name string
	Data []Point
}

func (Text) cardChild()      {}
func (Image) cardChild()     {}
func (Divider) cardChild()   {}
func (Section) cardChild()   {}
func (Link) cardChild()      {}
func (Fields) cardChild()    {}
func (Actions) cardChild()   {}
func (Table) cardChild()     {}
func (Chart) cardChild()     {}
func (TextInput) cardChild() {}

func (Button) action()      {}
func (LinkButton) action()  {}
func (Select) action()      {}
func (RadioSelect) action() {}
func (Checkboxes) action()  {}
func (MultiSelect) action() {}

func (Text) kind() string       { return "text" }
func (Image) kind() string      { return "image" }
func (Divider) kind() string    { return "divider" }
func (Section) kind() string    { return "section" }
func (Link) kind() string       { return "link" }
func (Fields) kind() string     { return "fields" }
func (Actions) kind() string    { return "actions" }
func (Table) kind() string      { return "table" }
func (Chart) kind() string      { return "chart" }
func (Button) kind() string     { return "button" }
func (LinkButton) kind() string { return "link-button" }
