package gchat

import "errors"

// errNoSpaceName means Google Chat set up a direct message space and did
// not say which.
var errNoSpaceName = errors.New("gchat: response has no space name")
