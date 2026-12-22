// Package graph calls Meta's Graph API for the WhatsApp, Messenger and
// Instagram adapters: JSON requests, Meta's error envelope, and downloads
// from Meta's media hosts.
package graph

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/internal/apierr"
	"github.com/autonomousminds/chat-go/internal/retry"
)

// Client calls the Graph API for one adapter.
type Client struct {
	// Adapter names the adapter in errors, such as "messenger".
	Adapter string
	// BaseURL is the API's URL with its version, such as
	// https://graph.facebook.com/v25.0.
	BaseURL string
	// Token is the access token, sent as a bearer token.
	Token string
	// HTTP makes the requests.
	HTTP *http.Client
}

// ErrUntrustedURL means a download, or a redirect of one, pointed at a host
// that is not one of Meta's media hosts.
var ErrUntrustedURL = errors.New("graph: refusing to download from an untrusted URL")

// ErrTooLarge means a download is larger than the limit it was given.
var ErrTooLarge = errors.New("graph: file too large")

// mediaHosts serve the files of Meta's messaging platforms.
var mediaHosts = []string{"fbcdn.net", "fbsbx.com", "cdninstagram.com"}

// maxResponseSize caps how much of an API response is read.
const maxResponseSize = 8 << 20

// maxErrorBody is how much of a body that is not JSON an Error keeps.
const maxErrorBody = 500

// PostJSON sends body as JSON to path and decodes the response into out.
func (c *Client) PostJSON(ctx context.Context, op, path string, body, out any) error {
	data, err := json.Marshal(body)
	if err != nil {
		return fmt.Errorf("%s: %s: %w", c.Adapter, op, err)
	}
	return c.Do(ctx, op, http.MethodPost, path, bytes.NewReader(data), "application/json", out)
}

// Upload posts a file, the multipart body data, to path and decodes the
// response into out, waiting out rate limits.
func (c *Client) Upload(ctx context.Context, op, path, contentType string, data []byte, out any) error {
	return retry.Do(ctx, func(ctx context.Context) error {
		return c.Do(ctx, op, http.MethodPost, path, bytes.NewReader(data), contentType, out)
	})
}

// Do makes a request to path, which starts with "/", and decodes its JSON
// response into out. An error response becomes an *Error, or a
// *chat.RateLimitError wrapping one.
func (c *Client) Do(ctx context.Context, op, method, path string, body io.Reader, contentType string, out any) error {
	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, body)
	if err != nil {
		return fmt.Errorf("%s: %s: %w", c.Adapter, op, err)
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return &chat.PlatformError{Adapter: c.Adapter, Op: op, Err: err}
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseSize))
	if err != nil {
		return &chat.PlatformError{Adapter: c.Adapter, Op: op, StatusCode: resp.StatusCode, Err: err}
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		err := NewError(c.Adapter, op, resp.StatusCode, data)
		if rl, ok := errors.AsType[*chat.RateLimitError](err); ok {
			rl.RetryAfter = retry.After(resp.Header.Get("Retry-After"), time.Now())
		}
		return err
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return &chat.PlatformError{Adapter: c.Adapter, Op: op, StatusCode: resp.StatusCode, Err: fmt.Errorf("response is not valid JSON: %w", err)}
	}
	return nil
}

// Download fetches rawURL, which must be on the Graph API's own origin or
// an HTTPS URL on one of Meta's media hosts, as must every redirect. With
// withToken, the access token goes with each request. A body over limit
// bytes fails with ErrTooLarge. The caller closes the body.
func (c *Client) Download(ctx context.Context, op, rawURL string, withToken bool, limit int64) (io.ReadCloser, error) {
	if !c.Trusted(rawURL) {
		return nil, ErrUntrustedURL
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	if withToken {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	// Every redirect is checked before the token goes with it.
	client := *c.HTTP
	client.CheckRedirect = func(next *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return fmt.Errorf("%s: %s: too many redirects", c.Adapter, op)
		}
		if !c.Trusted(next.URL.String()) {
			return ErrUntrustedURL
		}
		if withToken {
			next.Header.Set("Authorization", "Bearer "+c.Token)
		}
		return nil
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, &chat.PlatformError{Adapter: c.Adapter, Op: op, Err: err}
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, &chat.PlatformError{Adapter: c.Adapter, Op: op, StatusCode: resp.StatusCode}
	}
	if resp.ContentLength > limit {
		resp.Body.Close()
		return nil, fmt.Errorf("%w: %d bytes", ErrTooLarge, resp.ContentLength)
	}
	return &limitedBody{r: io.LimitReader(resp.Body, limit+1), c: resp.Body, limit: limit}, nil
}

// Trusted reports whether raw is on the Graph API's own origin or is an
// HTTPS URL on one of Meta's media hosts.
func (c *Client) Trusted(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	if g, err := url.Parse(c.BaseURL); err == nil && u.Scheme == g.Scheme && u.Host == g.Host {
		return true
	}
	if u.Scheme != "https" || u.Port() != "" {
		return false
	}
	host := strings.ToLower(u.Hostname())
	for _, h := range mediaHosts {
		if host == h || strings.HasSuffix(host, "."+h) {
			return true
		}
	}
	return false
}

// limitedBody fails a read past its limit instead of returning a cut file.
type limitedBody struct {
	r        io.Reader
	c        io.Closer
	n, limit int64
}

func (b *limitedBody) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	b.n += int64(n)
	if b.n > b.limit {
		return 0, fmt.Errorf("%w: over %d bytes", ErrTooLarge, b.limit)
	}
	return n, err
}

func (b *limitedBody) Close() error { return b.c.Close() }

// Error is an error response from the Graph API.
//
// Throttling, by HTTP status or by Meta's error code, is returned as a
// *chat.RateLimitError wrapping the Error, so errors.Is(err,
// chat.ErrRateLimited) reports true for it.
//
// See https://developers.facebook.com/docs/graph-api/guides/error-handling
type Error struct {
	// Adapter names the adapter, such as "whatsapp".
	Adapter string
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
	// Subcode is Meta's error_subcode.
	Subcode int
	// TraceID is Meta's fbtrace_id, for support requests.
	TraceID string
	// Body is the response body, cut to 500 bytes when it was not JSON.
	Body string
}

func (e *Error) Error() string {
	msg := e.Message
	if msg == "" {
		msg = e.Body
	}
	s := fmt.Sprintf("%s: %s: HTTP %d", e.Adapter, e.Op, e.StatusCode)
	if e.Code != 0 {
		s += fmt.Sprintf(" (code %d)", e.Code)
	}
	if msg != "" {
		s += ": " + msg
	}
	return s
}

// As lets errors.As read e as a *chat.PlatformError.
func (e *Error) As(target any) bool {
	code := ""
	if e.Code != 0 {
		code = strconv.Itoa(e.Code)
	}
	return apierr.As(target, chat.PlatformError{Adapter: e.Adapter, Op: e.Op, Code: code, StatusCode: e.StatusCode}, cmp.Or(e.Message, e.Body))
}

// RateLimited reports whether Meta refused the request for being over a
// rate limit.
func (e *Error) RateLimited() bool {
	switch e.Code {
	case 4, 17, 32, 613, 130429, 131048, 131056:
		return true
	}
	// 80000 to 80014 are the limits of Meta's business use cases, such as
	// Pages, Instagram, Messenger and WhatsApp.
	if e.Code >= 80000 && e.Code <= 80014 {
		return true
	}
	return e.StatusCode == http.StatusTooManyRequests
}

// AuthFailed reports whether the access token was refused.
func (e *Error) AuthFailed() bool {
	return e.StatusCode == http.StatusUnauthorized || e.Code == 190
}

// PermissionDenied reports whether the app lacks a permission.
func (e *Error) PermissionDenied() bool {
	return e.StatusCode == http.StatusForbidden || e.Code == 3 || e.Code == 10 || (e.Code >= 200 && e.Code <= 299)
}

// NewError reads Meta's error envelope from body. A rate limit is returned
// as a *chat.RateLimitError wrapping the *Error.
func NewError(adapter, op string, status int, body []byte) error {
	e := &Error{Adapter: adapter, Op: op, StatusCode: status}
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
// front of the Graph API sometimes send instead.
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
