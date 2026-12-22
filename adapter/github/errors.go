package github

import (
	"errors"
	"fmt"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/internal/apierr"
)

var (
	// ErrNoInstallation means a GitHub App without a fixed installation
	// was asked to act on a repository it has not received a webhook
	// from, so it does not know which installation to act as.
	ErrNoInstallation = errors.New("github: no App installation known for the repository")
	// ErrMessageID means a message ID is not a GitHub comment ID, or the
	// issue thread ID of an issue's opening message.
	ErrMessageID = errors.New("github: message ID is not a GitHub comment ID")

	errNoHost = errors.New("github: adapter is not initialized")
)

// APIError is an error response from the GitHub REST API.
type APIError struct {
	Method, Path     string
	StatusCode       int
	Message          string
	DocumentationURL string
}

func (e *APIError) Error() string {
	msg := fmt.Sprintf("github: %s %s: HTTP %d", e.Method, e.Path, e.StatusCode)
	if e.Message != "" {
		msg += ": " + e.Message
	}
	return msg
}

// As lets errors.As read e as a *chat.PlatformError.
func (e *APIError) As(target any) bool {
	return apierr.As(target, chat.PlatformError{Adapter: "github", Op: e.Method + " " + e.Path, StatusCode: e.StatusCode}, e.Message)
}
