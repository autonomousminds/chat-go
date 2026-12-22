package discord

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"strconv"
	"strings"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/internal/apierr"
	"github.com/autonomousminds/chat-go/internal/retry"
)

// maxResponseSize caps how much of an API response is read.
const maxResponseSize = 8 << 20

// APIError is an error response from the Discord API.
//
// The adapter returns HTTP 429 as a *chat.RateLimitError wrapping the
// APIError, so errors.Is(err, chat.ErrRateLimited) reports true for it.
//
// See https://discord.com/developers/docs/topics/opcodes-and-status-codes#json
type APIError struct {
	// Op is the call that failed, such as "POST /channels/{id}/messages".
	Op string
	// StatusCode is the HTTP status.
	StatusCode int
	// Code is Discord's JSON error code, such as 10008 for an unknown
	// message, or zero.
	Code int
	// Message is Discord's error message, or the body when it was not JSON.
	Message string
}

func (e *APIError) Error() string {
	s := fmt.Sprintf("discord: %s: HTTP %d", e.Op, e.StatusCode)
	if e.Code != 0 {
		s += fmt.Sprintf(" (code %d)", e.Code)
	}
	if e.Message != "" {
		s += ": " + e.Message
	}
	return s
}

// As lets errors.As read e as a *chat.PlatformError.
func (e *APIError) As(target any) bool {
	code := ""
	if e.Code != 0 {
		code = strconv.Itoa(e.Code)
	}
	return apierr.As(target, chat.PlatformError{Adapter: "discord", Op: e.Op, Code: code, StatusCode: e.StatusCode}, e.Message)
}

// hasCode reports whether err is an APIError with Discord error code code.
func hasCode(err error, code int) bool {
	var e *APIError
	return errors.As(err, &e) && e.Code == code
}

// hasStatus reports whether err is an APIError with HTTP status status.
func hasStatus(err error, status int) bool {
	var e *APIError
	return errors.As(err, &e) && e.StatusCode == status
}

// call makes a JSON API call as the bot and decodes the response into out,
// when out is not nil. op names the call in errors.
func (a *Adapter) call(ctx context.Context, op, method, path string, body, out any) error {
	return a.callJSON(ctx, apiRequest{op: op, method: method, path: path, asBot: true}, body, out)
}

// callInteraction makes a call on an interaction's webhook, which the
// interaction token authorises instead of the bot token.
func (a *Adapter) callInteraction(ctx context.Context, op, method, path string, body, out any) error {
	return a.callJSON(ctx, apiRequest{op: op, method: method, path: path}, body, out)
}

// apiRequest is a request to Discord's API.
type apiRequest struct {
	op           string // names the endpoint, for errors
	method, path string
	asBot        bool // whether to send the bot token
	body         []byte
	contentType  string // of body
}

// callJSON makes the request r with body as its JSON.
func (a *Adapter) callJSON(ctx context.Context, r apiRequest, body, out any) error {
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("discord: %s: %w", r.op, err)
		}
		r.body, r.contentType = b, "application/json"
	}
	return a.do(ctx, r, out)
}

// upload is a file sent with a message.
type upload struct {
	name, mimeType string
	data           []byte
}

// callWithFiles makes the request r with payload and files as
// multipart/form-data, as Discord takes messages with attachments.
//
// See https://discord.com/developers/docs/reference#uploading-files
func (a *Adapter) callWithFiles(ctx context.Context, r apiRequest, payload any, files []upload, out any) error {
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	part, err := w.CreatePart(textproto.MIMEHeader{
		"Content-Disposition": {`form-data; name="payload_json"`},
		"Content-Type":        {"application/json"},
	})
	if err != nil {
		return err
	}
	if err := json.NewEncoder(part).Encode(payload); err != nil {
		return fmt.Errorf("discord: %s: %w", r.op, err)
	}
	for i, f := range files {
		h := textproto.MIMEHeader{}
		h.Set("Content-Disposition", multipart.FileContentDisposition(fmt.Sprintf("files[%d]", i), f.name))
		h.Set("Content-Type", cmp.Or(f.mimeType, "application/octet-stream"))
		part, err := w.CreatePart(h)
		if err != nil {
			return err
		}
		if _, err := part.Write(f.data); err != nil {
			return err
		}
	}
	if err := w.Close(); err != nil {
		return err
	}
	r.body, r.contentType = buf.Bytes(), w.FormDataContentType()
	return a.do(ctx, r, out)
}

// do sends a request to the API and decodes a JSON response into out. A
// request refused because of a rate limit is sent again after the wait
// Discord asks for.
func (a *Adapter) do(ctx context.Context, r apiRequest, out any) error {
	return retry.Do(ctx, func(ctx context.Context) error {
		return a.doOnce(ctx, r, out)
	})
}

func (a *Adapter) doOnce(ctx context.Context, r apiRequest, out any) error {
	req, err := http.NewRequestWithContext(ctx, r.method, a.api+r.path, bytes.NewReader(r.body))
	if err != nil {
		return fmt.Errorf("discord: %s: %w", r.op, withoutURL(err))
	}
	if r.asBot {
		req.Header.Set("Authorization", "Bot "+a.cfg.BotToken)
	}
	if r.contentType != "" {
		req.Header.Set("Content-Type", r.contentType)
	}
	req.Header.Set("User-Agent", "DiscordBot (https://github.com/autonomousminds/chat-go, 1)")
	resp, err := a.http.Do(req)
	if err != nil {
		return &chat.PlatformError{Adapter: "discord", Op: r.op, Err: withoutURL(err)}
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseSize))
	if err != nil {
		return &chat.PlatformError{Adapter: "discord", Op: r.op, StatusCode: resp.StatusCode, Err: err}
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return responseError(r.op, resp, data)
	}
	if out == nil || len(data) == 0 {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return &chat.PlatformError{Adapter: "discord", Op: r.op, Err: fmt.Errorf("response is not valid JSON: %w", err)}
	}
	return nil
}

// withoutURL drops the request URL from err: an interaction webhook's URL
// holds its token, and errors end up in logs. op names the endpoint
// instead.
func withoutURL(err error) error {
	if ue, ok := errors.AsType[*url.Error](err); ok {
		return ue.Err
	}
	return err
}

func responseError(op string, resp *http.Response, data []byte) error {
	e := &APIError{Op: op, StatusCode: resp.StatusCode}
	var body struct {
		Code       int     `json:"code"`
		Message    string  `json:"message"`
		RetryAfter float64 `json:"retry_after"`
	}
	if json.Unmarshal(data, &body) == nil && (body.Message != "" || body.Code != 0) {
		e.Code, e.Message = body.Code, body.Message
	} else {
		e.Message = strings.TrimSpace(string(data[:min(len(data), 500)]))
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		after := time.Duration(body.RetryAfter * float64(time.Second))
		if after == 0 {
			after = retry.After(resp.Header.Get("Retry-After"), time.Now())
		}
		return &chat.RateLimitError{RetryAfter: after, Err: e}
	}
	return e
}
