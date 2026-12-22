package card

// Modal is a form shown in a dialog. Its submission reaches the handlers
// registered for CallbackID.
type Modal struct {
	CallbackID string
	Title      string
	// SubmitLabel and CloseLabel name the dialog's buttons; empty means the
	// platform's default.
	SubmitLabel string
	CloseLabel  string
	// NotifyOnClose asks for a close event when the user dismisses the dialog.
	NotifyOnClose bool
	// PrivateMetadata is returned with the submission, untouched.
	PrivateMetadata string
	// CallbackURL, when set, is sent the submission as a JSON POST request
	// once the bot's handlers have accepted it.
	CallbackURL string
	Children    []ModalChild
}

// TextInput is a text box.
type TextInput struct {
	ID           string
	Label        string
	Placeholder  string
	InitialValue string
	Multiline    bool
	Optional     bool
	// MaxLength is the most characters allowed; zero means no limit.
	MaxLength int
}

// DateInput is a date picker. Values are "YYYY-MM-DD".
type DateInput struct {
	ID           string
	Label        string
	Placeholder  string
	InitialValue string
	Optional     bool
}

// NumberInput is a number box.
type NumberInput struct {
	ID           string
	Label        string
	Placeholder  string
	InitialValue *float64
	Min, Max     *float64
	// Decimal allows non-integer values.
	Decimal  bool
	Optional bool
}

// Option is a choice in a Select, RadioSelect, Checkboxes or MultiSelect.
type Option struct {
	Label       string
	Value       string
	Description string
}

// Select is a drop-down list. In an Actions row it sends an action event
// when a value is picked.
type Select struct {
	ID            string
	Label         string
	Placeholder   string
	Options       []Option
	InitialOption string
	Optional      bool
	// DispatchAction sends an action event on change inside a modal too.
	DispatchAction bool
}

// ExternalSelect is a drop-down list whose options the bot loads as the
// user types, through its options-load handler.
type ExternalSelect struct {
	ID             string
	Label          string
	Placeholder    string
	InitialOption  *Option
	MinQueryLength int
	Optional       bool
}

// RadioSelect is a set of radio buttons.
type RadioSelect struct {
	ID             string
	Label          string
	Options        []Option
	InitialOption  string
	Optional       bool
	DispatchAction bool
}

// Checkboxes is a set of checkboxes.
type Checkboxes struct {
	ID             string
	Label          string
	Options        []Option
	InitialOptions []string
	Optional       bool
	DispatchAction bool
}

// MultiSelect is a drop-down list that allows several choices.
type MultiSelect struct {
	ID             string
	Label          string
	Placeholder    string
	Options        []Option
	InitialOptions []string
	// MaxSelectedItems is the most choices allowed; zero means no limit.
	// Slack enforces it. Adaptive Cards have no such limit, so on Teams a
	// handler that relies on it checks the count itself.
	MaxSelectedItems int
	Optional         bool
	DispatchAction   bool
}

func (TextInput) modalChild()      {}
func (DateInput) modalChild()      {}
func (NumberInput) modalChild()    {}
func (Select) modalChild()         {}
func (ExternalSelect) modalChild() {}
func (RadioSelect) modalChild()    {}
func (Checkboxes) modalChild()     {}
func (MultiSelect) modalChild()    {}
func (Text) modalChild()           {}
func (Fields) modalChild()         {}

func (TextInput) kind() string      { return "text_input" }
func (DateInput) kind() string      { return "date_input" }
func (NumberInput) kind() string    { return "number_input" }
func (Select) kind() string         { return "select" }
func (ExternalSelect) kind() string { return "external_select" }
func (RadioSelect) kind() string    { return "radio_select" }
func (Checkboxes) kind() string     { return "checkboxes" }
func (MultiSelect) kind() string    { return "multi_select" }
