package messenger

import "errors"

// ErrEmptyMessage means a message has no text to send.
var ErrEmptyMessage = errors.New("messenger: message text is empty")
