package linear

import (
	"cmp"
	"errors"
	"regexp"
	"strings"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/internal/apierr"
)

var (
	// ErrNotInThread means a comment or agent session is not part of the
	// thread it was addressed through, or does not exist.
	ErrNotInThread = errors.New("linear: comment does not belong to this thread")
	// ErrAppendOnly means an agent session activity was to be edited or
	// deleted; Linear keeps them as they were sent.
	ErrAppendOnly = errors.New("linear: agent session activities cannot be edited or deleted")
	// ErrNoInstallation means the app has no installation for the
	// organization, or, in multi-tenant mode, a call was made without one:
	// outside a webhook, use ForOrganization.
	ErrNoInstallation = errors.New("linear: no installation for this organization")
	// ErrEmptyComment means a message has no text, which Linear refuses.
	ErrEmptyComment = errors.New("linear: empty comment")
)

// APIError is an error from the Linear API: a GraphQL error, or an HTTP
// error without one.
type APIError struct {
	// StatusCode is the HTTP status.
	StatusCode int
	// Type is the error's extensions.type, such as "invalid input".
	Type string
	// Code is the error's extensions.code, such as "RATELIMITED".
	Code string
	// Message is the error message.
	Message string

	op string // the PlatformError.Op, "" for "graphql"
}

func (e *APIError) Error() string {
	var b strings.Builder
	b.WriteString("linear: ")
	if e.Type != "" {
		b.WriteString(e.Type + ": ")
	}
	b.WriteString(e.Message)
	return b.String()
}

// As lets errors.As read e as a *chat.PlatformError.
func (e *APIError) As(target any) bool {
	return apierr.As(target, chat.PlatformError{Adapter: "linear", Op: cmp.Or(e.op, "graphql"), Code: cmp.Or(e.Code, e.Type), StatusCode: e.StatusCode}, e.Message)
}

// unansweredError means that Linear's own answer to a request is missing or
// unreadable, so Linear may or may not have acted on it.
type unansweredError struct{ err error }

func (e *unansweredError) Error() string { return e.err.Error() }

func (e *unansweredError) Unwrap() error { return e.err }

var notFoundPattern = regexp.MustCompile(`(?i)entity not found|could not find referenced`)

// isNotFound reports whether err is Linear's error for an ID that names
// nothing.
func isNotFound(err error) bool {
	var api *APIError
	return errors.As(err, &api) && notFoundPattern.MatchString(api.Message)
}
