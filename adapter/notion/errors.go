package notion

import (
	"errors"
	"fmt"
	"net/http"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/internal/apierr"
)

var (
	// ErrInvalidID means a string is not a Notion UUID.
	ErrInvalidID = errors.New("notion: not a Notion ID")
	// ErrNotInThread means a comment, discussion or block is not part of
	// the thread or page it was addressed through, or does not exist.
	ErrNotInThread = errors.New("notion: comment does not belong to this thread")
	// ErrUnknownDiscussion means the page a discussion is on cannot be
	// confirmed. Notion has no discussion lookup and does not list inline
	// discussions, so the adapter learns a discussion's page from its
	// webhooks and its own posts.
	ErrUnknownDiscussion = errors.New("notion: cannot confirm which page the discussion is on")
)

// APIError is an error response from the Notion API.
type APIError struct {
	Method, Path string
	StatusCode   int
	// Code is Notion's error code, such as "object_not_found".
	Code    string
	Message string
}

func (e *APIError) Error() string {
	msg := fmt.Sprintf("notion: %s %s: HTTP %d", e.Method, e.Path, e.StatusCode)
	if e.Code != "" {
		msg += " " + e.Code
	}
	if e.Message != "" {
		msg += ": " + e.Message
	}
	if e.StatusCode == http.StatusNotFound && (e.Method == http.MethodPatch || e.Method == http.MethodDelete) {
		msg += " (Notion only lets a connection change the comments it wrote)"
	}
	return msg
}

// As lets errors.As read e as a *chat.PlatformError.
func (e *APIError) As(target any) bool {
	return apierr.As(target, chat.PlatformError{Adapter: "notion", Op: e.Method + " " + e.Path, Code: e.Code, StatusCode: e.StatusCode}, e.Message)
}

// isNotFound reports whether err is a 404 for a lookup.
func isNotFound(err error) bool {
	var api *APIError
	return errors.As(err, &api) && api.StatusCode == http.StatusNotFound && api.Method == http.MethodGet
}
