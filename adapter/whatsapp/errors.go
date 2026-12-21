package whatsapp

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"

	chat "github.com/autonomousminds/chat-go"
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
type APIError struct {
	// Op is what failed, such as "send message".
	Op string
	// StatusCode is the HTTP status.
	StatusCode int
	// Code is Meta's numeric error code, such as 131047, or 0 when the body
	// had none.
	Code int
	// Message is Meta's error message.
	Message string
	// Type is Meta's error type, such as "OAuthException".
	Type string
	// Details is Meta's error_data.details.
	Details string
	// Subcode is Meta's deprecated error_subcode.
	Subcode int
	// TraceID is Meta's fbtrace_id, for support requests.
	TraceID string
	// Body is the response body, cut to 500 bytes when it was not JSON.
	Body string
}

func (e *APIError) Error() string {
	msg := e.Message
	if msg == "" {
		msg = e.Body
	}
	s := fmt.Sprintf("whatsapp: %s: HTTP %d", e.Op, e.StatusCode)
	if e.Code != 0 {
		s += fmt.Sprintf(" (code %d)", e.Code)
	}
	if msg != "" {
		s += ": " + msg
	}
	return s
}

// RateLimited reports whether Meta refused the request for being over a
// rate limit.
func (e *APIError) RateLimited() bool {
	switch e.Code {
	case 4, 17, 32, 613, 80007, 130429, 131048, 131056:
		return true
	}
	return e.StatusCode == 429
}

// AuthFailed reports whether the access token was refused.
func (e *APIError) AuthFailed() bool {
	return e.StatusCode == 401 || e.Code == 190
}

// PermissionDenied reports whether the app lacks a permission.
func (e *APIError) PermissionDenied() bool {
	return e.StatusCode == 403 || e.Code == 3 || e.Code == 10 || (e.Code >= 200 && e.Code <= 299)
}

// maxErrorBody is how much of a body that is not JSON an APIError keeps.
const maxErrorBody = 500

// newAPIError reads Meta's error envelope from body.
func newAPIError(op string, status int, body []byte) error {
	e := &APIError{Op: op, StatusCode: status}
	var envelope struct {
		Error *struct {
			Code      json.RawMessage `json:"code"`
			Subcode   json.RawMessage `json:"error_subcode"`
			Message   string          `json:"message"`
			Type      string          `json:"type"`
			TraceID   string          `json:"fbtrace_id"`
			ErrorData struct {
				Details string `json:"details"`
			} `json:"error_data"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &envelope); err == nil && envelope.Error != nil {
		g := envelope.Error
		e.Code, e.Subcode = integer(g.Code), integer(g.Subcode)
		e.Message, e.Type, e.TraceID, e.Details = g.Message, g.Type, g.TraceID, g.ErrorData.Details
		e.Body = string(body)
	} else {
		e.Body = string(body[:min(len(body), maxErrorBody)])
	}
	if e.RateLimited() {
		return &chat.RateLimitError{Err: e}
	}
	return e
}

// integer reads a JSON number, or a string of digits, which proxies in
// front of the Cloud API sometimes send instead.
func integer(raw json.RawMessage) int {
	var n int
	if json.Unmarshal(raw, &n) == nil {
		return n
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		if n, err := strconv.Atoi(s); err == nil {
			return n
		}
	}
	return 0
}
