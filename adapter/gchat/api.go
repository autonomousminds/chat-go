package gchat

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/internal/apierr"
	"github.com/autonomousminds/chat-go/internal/retry"
)

// maxResponseSize caps how much of an API response is read.
const maxResponseSize = 8 << 20

// APIError is an error response from a Google API.
//
// The adapter returns HTTP 429 as a *chat.RateLimitError wrapping the
// APIError, so errors.Is(err, chat.ErrRateLimited) reports true for it.
//
// See https://cloud.google.com/apis/design/errors
type APIError struct {
	// Op is the call that failed, such as "spaces.messages.create".
	Op string
	// StatusCode is the HTTP status.
	StatusCode int
	// Status is Google's status code, such as "PERMISSION_DENIED".
	Status string
	// Message is Google's error message, or the body when it was not JSON.
	Message string
}

func (e *APIError) Error() string {
	s := fmt.Sprintf("gchat: %s: HTTP %d", e.Op, e.StatusCode)
	if e.Status != "" {
		s += " " + e.Status
	}
	if e.Message != "" {
		s += ": " + e.Message
	}
	return s
}

// As lets errors.As read e as a *chat.PlatformError.
func (e *APIError) As(target any) bool {
	return apierr.As(target, chat.PlatformError{Adapter: "gchat", Op: e.Op, Code: e.Status, StatusCode: e.StatusCode}, e.Message)
}

// identity is who a call is made as.
type identity int

const (
	asBot    identity = iota // the app, with botScopes
	asUser                   // ImpersonateUser, with userScopes, else the app
	asEvents                 // ImpersonateUser, with eventsScopes
)

// request is a call to one of Google's JSON APIs.
type request struct {
	op          string // the API method's name, for errors
	method, url string
	query       url.Values
	body        any // sent as JSON, unless nil
}

// call makes a request and decodes the response into out, when out is not
// nil.
func (a *Adapter) call(ctx context.Context, as identity, r request, out any) error {
	return a.callWith(ctx, func(ctx context.Context) (string, error) { return a.accessToken(ctx, as) }, r, out)
}

// callWith is call with the access token that token returns. It waits out
// rate limits, and asks for the token again after each wait.
func (a *Adapter) callWith(ctx context.Context, token func(context.Context) (string, error), r request, out any) error {
	var data []byte
	err := retry.Do(ctx, func(ctx context.Context) error {
		t, err := token(ctx)
		if err != nil {
			return err
		}
		data, err = a.request(ctx, t, r)
		return err
	})
	if err != nil {
		return err
	}
	if out == nil || len(data) == 0 {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return &chat.PlatformError{Adapter: "gchat", Op: r.op, Err: fmt.Errorf("response is not valid JSON: %w", err)}
	}
	return nil
}

// request makes a request once and returns its response body, or an error for
// a response that is not a success.
func (a *Adapter) request(ctx context.Context, token string, r request) ([]byte, error) {
	target := r.url
	if len(r.query) > 0 {
		target += "?" + r.query.Encode()
	}
	var reader io.Reader
	if r.body != nil {
		b, err := json.Marshal(r.body)
		if err != nil {
			return nil, fmt.Errorf("gchat: %s: %w", r.op, err)
		}
		reader = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, r.method, target, reader)
	if err != nil {
		return nil, fmt.Errorf("gchat: %s: %w", r.op, err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if r.body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := a.http.Do(req)
	if err != nil {
		return nil, &chat.PlatformError{Adapter: "gchat", Op: r.op, Err: err}
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseSize))
	if err != nil {
		return nil, &chat.PlatformError{Adapter: "gchat", Op: r.op, StatusCode: resp.StatusCode, Err: err}
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, responseError(r.op, resp, data)
	}
	return data, nil
}

func (a *Adapter) accessToken(ctx context.Context, as identity) (string, error) {
	switch {
	case as == asEvents:
		return a.tokens.token(ctx, eventsScopes, a.cfg.ImpersonateUser)
	case as == asUser && a.cfg.ImpersonateUser != "":
		return a.tokens.token(ctx, userScopes, a.cfg.ImpersonateUser)
	}
	return a.tokens.token(ctx, botScopes, "")
}

func responseError(op string, resp *http.Response, data []byte) error {
	e := &APIError{Op: op, StatusCode: resp.StatusCode}
	var body struct {
		Error struct {
			Message string `json:"message"`
			Status  string `json:"status"`
		} `json:"error"`
	}
	if json.Unmarshal(data, &body) == nil && body.Error.Message != "" {
		e.Status, e.Message = body.Error.Status, body.Error.Message
	} else {
		e.Message = strings.TrimSpace(string(data[:min(len(data), 500)]))
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		return &chat.RateLimitError{RetryAfter: retry.After(resp.Header.Get("Retry-After"), time.Now()), Err: e}
	}
	return e
}

// isNotFound reports whether err is an HTTP 404 from the API.
func isNotFound(err error) bool {
	var e *APIError
	return errors.As(err, &e) && e.StatusCode == http.StatusNotFound
}

// resourcePath returns the API path of a resource name, escaping nothing:
// resource names are checked before they get here.
func resourcePath(name string) string { return "/v1/" + name }
