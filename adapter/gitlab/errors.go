package gitlab

import (
	"errors"
	"fmt"
	"net/http"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/internal/apierr"
)

var (
	// ErrMessageID means a message ID is not a GitLab note ID.
	ErrMessageID = errors.New("gitlab: message ID is not a GitLab comment ID")
	// ErrEmptyComment means a message has no text, which GitLab refuses.
	ErrEmptyComment = errors.New("gitlab: empty comment")
	// ErrNoComment means a message held nothing but GitLab quick actions,
	// such as "/close": GitLab ran them, and there is no comment.
	ErrNoComment = errors.New("gitlab: the message held only quick actions, so there is no comment")
	// ErrUnknownBot means the bot's user ID is unknown, so its own
	// reactions cannot be found. Set Config.BotUserID.
	ErrUnknownBot = errors.New("gitlab: the bot's user ID is unknown")
)

// APIError is an error response from the GitLab REST API.
type APIError struct {
	Method, Path string
	StatusCode   int
	Message      string
}

func (e *APIError) Error() string {
	msg := fmt.Sprintf("gitlab: %s %s: HTTP %d", e.Method, e.Path, e.StatusCode)
	if e.Message != "" {
		msg += ": " + e.Message
	}
	return msg
}

// As lets errors.As read e as a *chat.PlatformError.
func (e *APIError) As(target any) bool {
	return apierr.As(target, chat.PlatformError{Adapter: "gitlab", Op: e.Method + " " + e.Path, StatusCode: e.StatusCode}, e.Message)
}

func isNotFound(err error) bool {
	var api *APIError
	return errors.As(err, &api) && api.StatusCode == http.StatusNotFound
}
