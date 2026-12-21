package whatsapp

import (
	"errors"

	"github.com/autonomousminds/chat-go/internal/graph"
)

// ErrNoMessageID means the Cloud API accepted a message without returning
// its ID.
var ErrNoMessageID = errors.New("whatsapp: the API returned no message ID")

// APIError is an error response from the Meta Graph API.
//
// The adapter returns throttling, by HTTP status or by Meta's error code,
// as a *chat.RateLimitError wrapping the APIError, so
// errors.Is(err, chat.ErrRateLimited) reports true for it.
//
// See https://developers.facebook.com/documentation/business-messaging/whatsapp/support/error-codes/
type APIError = graph.Error
