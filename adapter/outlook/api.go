package outlook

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
	"strings"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/internal/apierr"
	"github.com/autonomousminds/chat-go/internal/retry"
)

// maxResponse caps how much of an answer is read.
const maxResponse = 32 << 20

// client calls Microsoft Graph for one mailbox.
type client struct {
	base    string // such as https://graph.microsoft.com/v1.0
	mailbox string // its principal name or object ID
	token   func(ctx context.Context) (string, error)
	http    *http.Client
}

// APIError is an error Microsoft Graph returned.
type APIError struct {
	// Op is what was being done, such as "send message".
	Op         string
	StatusCode int
	// Code is Graph's error code, such as "ErrorItemNotFound".
	Code string
	// Message is Graph's explanation.
	Message string
}

func (e *APIError) Error() string {
	s := fmt.Sprintf("outlook: %s: HTTP %d", e.Op, e.StatusCode)
	if e.Code != "" {
		s += " (" + e.Code + ")"
	}
	if e.Message != "" {
		s += ": " + e.Message
	}
	return s
}

// As lets errors.As read e as a *chat.PlatformError.
func (e *APIError) As(target any) bool {
	return apierr.As(target, chat.PlatformError{Adapter: "outlook", Op: e.Op, Code: e.Code, StatusCode: e.StatusCode}, e.Message)
}

// NotFound reports whether what was asked for does not exist, or not any more.
func (e *APIError) NotFound() bool { return e.StatusCode == http.StatusNotFound }

// A bodyFormat is how Graph writes the bodies of emails in an answer.
type bodyFormat string

const (
	asText bodyFormat = "text"
	asHTML bodyFormat = "html"
)

// call makes a request, waiting out rate limits, and decodes the answer into
// out. path is relative to the mailbox and starts with "/", or is a full link
// from an earlier answer.
func (c *client) call(ctx context.Context, op, method, path string, format bodyFormat, body, out any) error {
	return retry.Do(ctx, func(ctx context.Context) error {
		res, err := c.open(ctx, op, method, path, format, body)
		if err != nil {
			return err
		}
		defer res.Body.Close()
		data, err := io.ReadAll(io.LimitReader(res.Body, maxResponse+1))
		if err != nil {
			return &chat.PlatformError{Adapter: "outlook", Op: op, StatusCode: res.StatusCode, Err: err}
		}
		if len(data) > maxResponse {
			return fmt.Errorf("outlook: %s: %w", op, ErrTooLarge)
		}
		if out == nil {
			return nil
		}
		if err := json.Unmarshal(data, out); err != nil {
			return &chat.PlatformError{Adapter: "outlook", Op: op, StatusCode: res.StatusCode, Err: fmt.Errorf("answer is not valid JSON: %w", err)}
		}
		return nil
	})
}

// open makes one request and returns its successful answer, whose body the
// caller closes.
func (c *client) open(ctx context.Context, op, method, path string, format bodyFormat, body any) (*http.Response, error) {
	target, err := c.url(path)
	if err != nil {
		return nil, err
	}
	token, err := c.token(ctx)
	if err != nil {
		return nil, fmt.Errorf("outlook: %s: getting an access token: %w", op, err)
	}
	var data []byte
	if body != nil {
		if data, err = json.Marshal(body); err != nil {
			return nil, fmt.Errorf("outlook: %s: %w", op, err)
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, target, bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("outlook: %s: %w", op, err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	// An ordinary ID changes when a message moves to another folder, as a
	// draft does when it is sent.
	req.Header.Add("Prefer", `IdType="ImmutableId"`)
	req.Header.Add("Prefer", `outlook.body-content-type="`+string(cmp.Or(format, asText))+`"`)
	res, err := c.http.Do(req)
	if err != nil {
		return nil, &chat.PlatformError{Adapter: "outlook", Op: op, Err: err}
	}
	if res.StatusCode < 200 || res.StatusCode > 299 {
		defer res.Body.Close()
		return nil, readError(op, res)
	}
	return res, nil
}

// url returns the address of path. The token must not go anywhere but to
// Graph, so a full link has to be one of Graph's.
func (c *client) url(path string) (string, error) {
	if strings.HasPrefix(path, "/") {
		return c.base + "/users/" + url.PathEscape(c.mailbox) + path, nil
	}
	if !strings.HasPrefix(path, c.base+"/") {
		return "", errors.New("outlook: refusing to follow a link that is not Microsoft Graph's")
	}
	return path, nil
}

// each calls add with every item of a list, page by page, and returns the link
// that the last page gives for later changes.
func each[T any](ctx context.Context, c *client, op, path string, add func(T)) (deltaLink string, err error) {
	seen := map[string]bool{}
	for {
		var page struct {
			Value     []T    `json:"value"`
			NextLink  string `json:"@odata.nextLink"`
			DeltaLink string `json:"@odata.deltaLink"`
		}
		if err := c.call(ctx, op, http.MethodGet, path, asText, nil, &page); err != nil {
			return "", err
		}
		for _, v := range page.Value {
			add(v)
		}
		if page.NextLink == "" {
			return page.DeltaLink, nil
		}
		if seen[page.NextLink] {
			return "", &chat.PlatformError{Adapter: "outlook", Op: op, Err: errors.New("paging repeated a page")}
		}
		seen[page.NextLink] = true
		path = page.NextLink
	}
}

// readError reads Graph's error from an answer.
func readError(op string, res *http.Response) error {
	var body struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, 64<<10))
	if err == nil {
		// Without a readable body the status says enough.
		_ = json.Unmarshal(data, &body)
	}
	e := &APIError{Op: op, StatusCode: res.StatusCode, Code: body.Error.Code, Message: body.Error.Message}
	if res.StatusCode == http.StatusTooManyRequests {
		return &chat.RateLimitError{RetryAfter: retry.After(res.Header.Get("Retry-After"), time.Now()), Err: e}
	}
	return e
}
