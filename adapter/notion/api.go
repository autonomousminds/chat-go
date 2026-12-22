package notion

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
	"strings"
	"sync"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/internal/retry"
	"github.com/autonomousminds/chat-go/internal/utf16"
)

const (
	// maxResponseSize caps how much of an API response is read.
	maxResponseSize = 16 << 20
	// statusOverloaded is Notion's status for a service that is overloaded.
	statusOverloaded = 529
	// maxErrorBody caps how much of an unreadable error response is kept.
	maxErrorBody = 500
)

// Request calls the Notion REST API with the adapter's token, for calls
// the chat SDK does not cover, and decodes the response into out when it
// is not nil. path is relative to the API URL, such as "/pages/{id}". It
// waits for the adapter's request budget and retries rate-limited calls.
func (a *Adapter) Request(ctx context.Context, method, path string, body, out any) error {
	return a.request(ctx, method, path, body, out)
}

// request sends a JSON request.
func (a *Adapter) request(ctx context.Context, method, path string, body, out any) error {
	var data []byte
	if body != nil {
		var err error
		if data, err = json.Marshal(body); err != nil {
			return fmt.Errorf("notion: %s %s: %w", method, path, err)
		}
	}
	return a.do(ctx, method, path, out, func() (io.Reader, string) {
		if data == nil {
			return nil, ""
		}
		return bytes.NewReader(data), "application/json"
	})
}

// sendFile uploads a file's contents to a file upload, as multipart form
// data.
func (a *Adapter) sendFile(ctx context.Context, uploadID string, f chat.FileUpload, out any) error {
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	part, err := w.CreatePart(fileHeader(f))
	if err == nil {
		_, err = part.Write(f.Data)
	}
	if err == nil {
		err = w.Close()
	}
	if err != nil {
		return fmt.Errorf("notion: encoding %s: %w", f.Filename, err)
	}
	return a.do(ctx, http.MethodPost, "/file_uploads/"+uploadID+"/send", out, func() (io.Reader, string) {
		return bytes.NewReader(buf.Bytes()), w.FormDataContentType()
	})
}

// do sends a request made by body, repeating it after a rate limit.
func (a *Adapter) do(ctx context.Context, method, path string, out any, body func() (io.Reader, string)) error {
	return retry.Do(ctx, func(ctx context.Context) error {
		reader, contentType := body()
		return a.send(ctx, method, path, out, reader, contentType)
	})
}

// send makes one request within the adapter's budget.
func (a *Adapter) send(ctx context.Context, method, path string, out any, body io.Reader, contentType string) error {
	if err := a.limiter.wait(ctx); err != nil {
		return err
	}
	token, err := a.token(ctx)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, method, a.api+path, body)
	if err != nil {
		return fmt.Errorf("notion: %s %s: %w", method, path, err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Notion-Version", a.version)
	req.Header.Set("User-Agent", "chat-go")
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := a.http.Do(req)
	if err != nil {
		return &chat.PlatformError{Adapter: "notion", Op: method + " " + path, Err: err}
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseSize))
	switch {
	case err != nil:
		return &chat.PlatformError{Adapter: "notion", Op: method + " " + path, StatusCode: resp.StatusCode, Err: fmt.Errorf("reading response: %w", err)}
	case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == statusOverloaded:
		wait := retry.After(resp.Header.Get("Retry-After"), a.now())
		return &chat.RateLimitError{RetryAfter: wait, Err: apiError(method, path, resp.StatusCode, data)}
	case resp.StatusCode >= 300:
		return apiError(method, path, resp.StatusCode, data)
	case out == nil || len(bytes.TrimSpace(data)) == 0:
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return &chat.PlatformError{Adapter: "notion", Op: method + " " + path, StatusCode: resp.StatusCode, Err: fmt.Errorf("decoding response: %w", err)}
	}
	return nil
}

// token returns the access token for a call.
func (a *Adapter) token(ctx context.Context) (string, error) {
	if a.cfg.TokenSource == nil {
		return a.cfg.Token, nil
	}
	token, err := a.cfg.TokenSource(ctx)
	if err != nil {
		return "", fmt.Errorf("notion: getting a token: %w", err)
	}
	if token == "" {
		return "", errors.New("notion: TokenSource returned an empty token")
	}
	return token, nil
}

func apiError(method, path string, status int, body []byte) *APIError {
	e := &APIError{Method: method, Path: path, StatusCode: status}
	var parsed struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	if json.Unmarshal(body, &parsed) == nil && parsed.Message != "" {
		e.Code, e.Message = parsed.Code, parsed.Message
	} else {
		e.Message = utf16.Truncate(strings.TrimSpace(string(body)), maxErrorBody)
	}
	return e
}

func fileHeader(f chat.FileUpload) map[string][]string {
	mime := cmp.Or(f.MIMEType, "application/octet-stream")
	return map[string][]string{
		"Content-Disposition": {multipartDisposition(f.Filename)},
		"Content-Type":        {mime},
	}
}

var quoteEscaper = strings.NewReplacer("\\", "\\\\", `"`, "\\\"", "\r", "", "\n", "")

func multipartDisposition(filename string) string {
	return `form-data; name="file"; filename="` + quoteEscaper.Replace(filename) + `"`
}

// limiter is a token bucket shared by every API call.
type limiter struct {
	a     *Adapter
	rate  float64 // tokens a second
	size  float64 // the most tokens held: a second's worth, at least one
	mu    sync.Mutex
	level float64
	last  time.Time
}

func newLimiter(rate float64, a *Adapter) *limiter {
	size := max(rate, 1)
	return &limiter{a: a, rate: rate, size: size, level: size}
}

// wait takes a token, waiting for one when the bucket is empty.
func (l *limiter) wait(ctx context.Context) error {
	for {
		l.mu.Lock()
		now := l.a.now()
		if !l.last.IsZero() {
			l.level = min(l.size, l.level+now.Sub(l.last).Seconds()*l.rate)
		}
		l.last = now
		if l.level >= 1 {
			l.level--
			l.mu.Unlock()
			return nil
		}
		wait := time.Duration((1 - l.level) / l.rate * float64(time.Second))
		l.mu.Unlock()
		if err := l.a.sleep(ctx, max(wait, 10*time.Millisecond)); err != nil {
			return err
		}
	}
}
