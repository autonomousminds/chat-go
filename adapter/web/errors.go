package web

import (
	"errors"
	"fmt"
)

// ErrNoRequest is returned when the adapter is asked to post, edit or
// stream outside the request that delivered the message: on the web, the
// reply is that request's response. Pass the handler's ctx through, and
// finish before the handler returns.
var ErrNoRequest = errors.New("web: no request is open to reply in; pass the handler's ctx and reply before the handler returns")

// OtherThreadError is returned when a handler posts to a thread other than
// the one whose request it is serving.
type OtherThreadError struct {
	// Request is the thread of the request being served.
	Request string
	// Target is the thread the handler posted to.
	Target string
}

func (e *OtherThreadError) Error() string {
	return fmt.Sprintf("web: cannot write to thread %q while serving a request for thread %q", e.Target, e.Request)
}
