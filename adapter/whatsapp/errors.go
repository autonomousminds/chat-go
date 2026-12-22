package whatsapp

import (
	"errors"

	"github.com/autonomousminds/chat-go/internal/graph"
)

// ErrNoMessageID means the Cloud API accepted a message without returning
// its ID.
var ErrNoMessageID = errors.New("whatsapp: the API returned no message ID")

// ErrEmptyMessage means a message has neither text nor media to send.
var ErrEmptyMessage = errors.New("whatsapp: message is empty")

// ErrNumberRetired is returned by OpenDM for a phone number whose user has
// changed to another: WhatsApp may have given it to someone new. Reach the
// user by their new number or their business-scoped user ID.
var ErrNumberRetired = errors.New("whatsapp: the user of this phone number has changed to another number")

// APIError is an error response from the Meta Graph API.
//
// The adapter returns throttling, by HTTP status or by Meta's error code,
// as a *chat.RateLimitError wrapping the APIError, so
// errors.Is(err, chat.ErrRateLimited) reports true for it.
//
// See https://developers.facebook.com/documentation/business-messaging/whatsapp/support/error-codes/
type APIError = graph.Error
