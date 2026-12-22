package chat

import (
	"errors"
	"fmt"
	"time"
)

// Errors the SDK returns. Compare with errors.Is; adapters wrap them with
// detail.
var (
	// ErrNotSupported means the platform or adapter cannot do what was asked,
	// such as scheduling a message on a platform with no scheduler.
	ErrNotSupported = errors.New("chat: not supported by this adapter")

	// ErrLocked means another handler holds the thread's lock and the
	// concurrency strategy is to drop the message.
	ErrLocked = errors.New("chat: thread is locked by another handler")

	// ErrUnknownAdapter means a thread ID or webhook named an adapter the Chat
	// was not configured with.
	ErrUnknownAdapter = errors.New("chat: unknown adapter")

	// ErrInvalidThreadID means a thread ID could not be decoded.
	ErrInvalidThreadID = errors.New("chat: invalid thread ID")

	// ErrUnauthorized means a webhook request failed signature verification.
	ErrUnauthorized = errors.New("chat: webhook signature verification failed")

	// ErrShutdown means an event arrived after Chat.Shutdown was called and
	// was not handled. It is also the cause of a handler context cancelled
	// because Shutdown stopped waiting.
	ErrShutdown = errors.New("chat: shutting down")

	// ErrPlanNotPosted means a Plan was changed before it was posted.
	ErrPlanNotPosted = errors.New("chat: plan is not posted")

	// ErrUnknownTask means a Plan has no task with the ID given.
	ErrUnknownTask = errors.New("chat: no such task in the plan")
)

// RateLimitError means the platform refused a request because too many were
// made. errors.Is(err, ErrRateLimited) reports true for it.
type RateLimitError struct {
	// RetryAfter is how long the platform asked callers to wait, or zero when
	// it did not say.
	RetryAfter time.Duration
	// Err is the platform's error, if any.
	Err error
}

// ErrRateLimited is matched by every RateLimitError.
var ErrRateLimited = errors.New("chat: rate limited")

func (e *RateLimitError) Error() string {
	msg := "chat: rate limited"
	if e.RetryAfter > 0 {
		msg += fmt.Sprintf(" (retry after %s)", e.RetryAfter)
	}
	if e.Err != nil {
		msg += ": " + e.Err.Error()
	}
	return msg
}

// Unwrap returns the platform's error.
func (e *RateLimitError) Unwrap() error { return e.Err }

// Is reports whether target is ErrRateLimited.
func (e *RateLimitError) Is(target error) bool { return target == ErrRateLimited }

// PlatformError is an error response from a platform's API. The errors of
// every adapter can be read as one with errors.As, also where the adapter has a
// type of its own that says more, such as github.APIError.
type PlatformError struct {
	// Adapter is the adapter's name, such as "slack".
	Adapter string
	// Op is the API operation, such as "chat.postMessage".
	Op string
	// Code is the platform's error code, such as "channel_not_found".
	Code string
	// StatusCode is the HTTP status, when the error came from an HTTP
	// response.
	StatusCode int
	// Err is the underlying error, if any.
	Err error
}

func (e *PlatformError) Error() string {
	msg := e.Adapter + ": " + e.Op
	if e.Code != "" {
		msg += ": " + e.Code
	}
	if e.StatusCode != 0 {
		msg += fmt.Sprintf(" (HTTP %d)", e.StatusCode)
	}
	if e.Err != nil {
		msg += ": " + e.Err.Error()
	}
	return msg
}

// Unwrap returns the underlying error.
func (e *PlatformError) Unwrap() error { return e.Err }

// NotSupported returns an error that wraps ErrNotSupported and names the
// adapter and the feature.
func NotSupported(adapter, feature string) error {
	return fmt.Errorf("%s: %s: %w", adapter, feature, ErrNotSupported)
}
