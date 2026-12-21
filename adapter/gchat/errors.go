package gchat

import "errors"

// ErrCannotOpenDM means OpenDM found no direct message between the app and
// the user and cannot set one up: that needs domain-wide delegation and the
// user's email.
var ErrCannotOpenDM = errors.New("gchat: cannot open a direct message with the user")

// errNoSpaceName means Google Chat set up a direct message space and did
// not say which.
var errNoSpaceName = errors.New("gchat: response has no space name")
