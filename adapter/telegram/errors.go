package telegram

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/internal/apierr"
)

// Errors the adapter returns. Compare with errors.Is.
var (
	// ErrCallbackDataTooLong means a button's action ID and value encode to
	// more than the 64 bytes Telegram allows as callback data.
	ErrCallbackDataTooLong = errors.New("telegram: button callback data is over 64 bytes")
	// ErrEmptyMessage means a message has no text and no files.
	ErrEmptyMessage = errors.New("telegram: message text cannot be empty")
	// ErrMediaGroup means files cannot be sent together as one album:
	// there are fewer than 2 or more than 10, they mix documents or audio
	// with other kinds, files are mixed with attachments, or the message
	// also has buttons.
	ErrMediaGroup = errors.New("telegram: files cannot be sent as one album")
	// ErrFileTooLarge means a file to download is over the 20 MB
	// that Telegram lets bots download.
	ErrFileTooLarge = errors.New("telegram: file is over the download limit")
	// ErrMessageID means a message ID is not "{chatID}:{messageID}" or
	// belongs to another chat than its thread.
	ErrMessageID = errors.New("telegram: invalid message ID")
)

// APIError is an error response from the Bot API.
//
// The adapter returns HTTP 429 as a *chat.RateLimitError wrapping the
// APIError, so errors.Is(err, chat.ErrRateLimited) reports true for it.
//
// See https://core.telegram.org/bots/api#making-requests
type APIError struct {
	// Method is the Bot API method, such as "sendMessage".
	Method string
	// StatusCode is the HTTP status.
	StatusCode int
	// Code is Telegram's error_code, usually the same as StatusCode.
	Code int
	// Description is Telegram's explanation, such as "Bad Request: chat not
	// found".
	Description string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("telegram: %s: %d %s", e.Method, e.Code, e.Description)
}

// As lets errors.As read e as a *chat.PlatformError.
func (e *APIError) As(target any) bool {
	code := ""
	if e.Code != 0 {
		code = strconv.Itoa(e.Code)
	}
	return apierr.As(target, chat.PlatformError{Adapter: "telegram", Op: e.Method, Code: code, StatusCode: e.StatusCode}, e.Description)
}

// parseError reports whether err is Telegram refusing a message's
// MarkdownV2 ("can't parse entities").
func parseError(err error) bool {
	var e *APIError
	if !errors.As(err, &e) || !badRequest(e) {
		return false
	}
	d := strings.ToLower(e.Description)
	return strings.Contains(d, "can't parse entities") || strings.Contains(d, "can't parse caption entities")
}

// notModified reports whether err is Telegram refusing an edit that would
// change nothing.
func notModified(err error) bool {
	e, ok := errors.AsType[*APIError](err)
	return ok && badRequest(e) && strings.Contains(strings.ToLower(e.Description), "message is not modified")
}

// noText reports whether err is Telegram refusing to edit the text of a
// message that has a caption instead.
func noText(err error) bool {
	e, ok := errors.AsType[*APIError](err)
	return ok && badRequest(e) && strings.Contains(strings.ToLower(e.Description), "there is no text in the message to edit")
}

// fileTooBig reports whether err is Telegram refusing to serve a file for its
// size.
func fileTooBig(err error) bool {
	e, ok := errors.AsType[*APIError](err)
	return ok && badRequest(e) && strings.Contains(strings.ToLower(e.Description), "file is too big")
}

// richUnavailable reports whether err means the Bot API, or the gateway in
// front of it, has no rich messages, so the adapter stops trying them.
func richUnavailable(err error, method string) bool {
	var e *APIError
	if !errors.As(err, &e) {
		return false
	}
	if e.Code == 404 && strings.HasPrefix(method, "sendRichMessage") {
		return true
	}
	if !badRequest(e) {
		return false
	}
	d := strings.ToLower(e.Description)
	// A Bot API without rich messages knows editMessageText but ignores
	// rich_message, so an edit with only that has no text.
	richOnlyEdit := method == "editMessageText" && strings.Contains(d, "text is empty")
	return richOnlyEdit || (strings.Contains(d, "method") && strings.Contains(d, "not found")) ||
		(strings.Contains(d, "rich message") && strings.Contains(d, "unsupported"))
}

// richFallback reports whether a rich message that failed with err can be
// sent again as a regular one: rich messages are unavailable, Telegram
// could not parse the Markdown, or a gateway refused reply_parameters.
func richFallback(err error, method string) bool {
	if richUnavailable(err, method) {
		return true
	}
	var e *APIError
	if !errors.As(err, &e) || !badRequest(e) {
		return false
	}
	d := strings.ToLower(e.Description)
	return strings.Contains(d, "can't parse") || strings.Contains(d, "reply_parameters")
}

// badRequest reports whether e refuses the request itself, as opposed to
// authentication, permission, a missing resource or a rate limit.
func badRequest(e *APIError) bool {
	switch e.Code {
	case 401, 403, 404, 429:
		return false
	}
	return e.Code >= 400 && e.Code < 500
}
