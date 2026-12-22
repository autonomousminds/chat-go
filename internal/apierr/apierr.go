// Package apierr lets the adapters' own API errors be read as the error type
// they share.
package apierr

import (
	"errors"

	chat "github.com/autonomousminds/chat-go"
)

// As implements the As method that errors.As looks for: when target is a
// **chat.PlatformError it is set to e, with message as its Err, and As
// reports true.
func As(target any, e chat.PlatformError, message string) bool {
	t, ok := target.(**chat.PlatformError)
	if !ok {
		return false
	}
	if message != "" {
		e.Err = errors.New(message)
	}
	*t = &e
	return true
}
