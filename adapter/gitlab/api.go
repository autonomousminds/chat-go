package gitlab

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/internal/retry"
)

const (
	// maxResponseSize is the largest API response accepted.
	maxResponseSize = 16 << 20
	// maxPages bounds how many pages of a list one call reads.
	maxPages = 20
	// maxPerPage is the largest page GitLab returns.
	maxPerPage = 100
)

// Request calls the GitLab REST API with the adapter's token, for calls
// the chat SDK does not cover, and decodes the response into out when it
// is not nil. path is relative to the API URL, such as
// "/projects/42/pipelines?ref=main". A request refused because of a rate
// limit is repeated after the wait GitLab asks for, for up to two minutes.
func (a *Adapter) Request(ctx context.Context, method, path string, body, out any) error {
	_, err := a.request(ctx, method, path, body, out)
	return err
}

// request calls the API with a JSON body and returns the response headers.
func (a *Adapter) request(ctx context.Context, method, path string, body, out any) (http.Header, error) {
	var content []byte
	contentType := ""
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("gitlab: %s %s: %w", method, path, err)
		}
		content, contentType = data, "application/json"
	}
	return a.do(ctx, method, path, content, contentType, out)
}

// requestAll reads every page of a list, following X-Next-Page, up to
// maxPages pages.
func requestAll[T any](ctx context.Context, a *Adapter, path string) ([]T, error) {
	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	var all []T
	for page, n := "1", 0; page != "" && n < maxPages; n++ {
		var items []T
		h, err := a.request(ctx, "GET", path+sep+"per_page="+strconv.Itoa(maxPerPage)+"&page="+url.QueryEscape(page), nil, &items)
		if err != nil {
			return nil, err
		}
		all = append(all, items...)
		page = h.Get("X-Next-Page")
	}
	return all, nil
}

// upload uploads a file to a project and returns its Markdown reference.
//
// See https://docs.gitlab.com/api/project_markdown_uploads/
func (a *Adapter) upload(ctx context.Context, projectID int64, f chat.FileUpload) (string, error) {
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	header := textproto.MIMEHeader{
		"Content-Disposition": {multipart.FileContentDisposition("file", f.Filename)},
		"Content-Type":        {firstNonEmpty(f.MIMEType, "application/octet-stream")},
	}
	part, err := w.CreatePart(header)
	if err != nil {
		return "", err
	}
	if _, err := part.Write(f.Data); err != nil {
		return "", err
	}
	if err := w.Close(); err != nil {
		return "", err
	}
	var out struct {
		Markdown string `json:"markdown"`
	}
	if _, err := a.do(ctx, "POST", "/projects/"+strconv.FormatInt(projectID, 10)+"/uploads", buf.Bytes(), w.FormDataContentType(), &out); err != nil {
		return "", err
	}
	if out.Markdown == "" {
		return "", fmt.Errorf("gitlab: uploading %q: the response has no Markdown reference", f.Filename)
	}
	return out.Markdown, nil
}

// do sends a request with the adapter's token, decodes the response into
// out when it is not nil, and returns the response headers. A request
// refused because of a rate limit is repeated, as package retry describes.
func (a *Adapter) do(ctx context.Context, method, path string, body []byte, contentType string, out any) (h http.Header, err error) {
	err = retry.Do(ctx, func(ctx context.Context) error {
		h, err = a.send(ctx, method, path, body, contentType, out)
		return err
	})
	return h, err
}

// send makes one request.
func (a *Adapter) send(ctx context.Context, method, path string, body []byte, contentType string, out any) (http.Header, error) {
	op := method + " " + opPath(path)
	req, err := http.NewRequestWithContext(ctx, method, a.api+path, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("gitlab: %s: %w", op, err)
	}
	req.Header.Set("Authorization", "Bearer "+a.cfg.Token)
	req.Header.Set("Accept", "application/json")
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := a.http.Do(req)
	if err != nil {
		return nil, &chat.PlatformError{Adapter: "gitlab", Op: op, Err: err}
	}
	defer resp.Body.Close()
	if resp.Request != nil && resp.Request.Method != req.Method {
		// The client followed a redirect with a GET, so nothing was written.
		return nil, &chat.PlatformError{Adapter: "gitlab", Op: op, Err: errors.New("the request was redirected; check Config.APIURL")}
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseSize+1))
	if err != nil {
		return nil, &chat.PlatformError{Adapter: "gitlab", Op: op, StatusCode: resp.StatusCode, Err: err}
	}
	if resp.StatusCode >= 300 {
		apiErr := &APIError{Method: method, Path: opPath(path), StatusCode: resp.StatusCode, Message: errorMessage(data)}
		if resp.StatusCode == http.StatusTooManyRequests {
			var wait time.Duration
			if s, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil {
				wait = time.Duration(s) * time.Second
			}
			return resp.Header, &chat.RateLimitError{RetryAfter: wait, Err: apiErr}
		}
		return resp.Header, apiErr
	}
	if len(data) > maxResponseSize {
		return resp.Header, &chat.PlatformError{Adapter: "gitlab", Op: op, StatusCode: resp.StatusCode, Err: fmt.Errorf("the response is larger than %d bytes", maxResponseSize)}
	}
	if out != nil && len(data) > 0 && resp.StatusCode != http.StatusNoContent {
		if err := json.Unmarshal(data, out); err != nil {
			return resp.Header, &chat.PlatformError{Adapter: "gitlab", Op: op, StatusCode: resp.StatusCode, Err: err}
		}
	}
	return resp.Header, nil
}

// errorMessage reads GitLab's error body: {"message": "..."},
// {"message": {"field": ["..."]}} or {"error": "..."}.
func errorMessage(data []byte) string {
	var body struct {
		Message json.RawMessage `json:"message"`
		Error   string          `json:"error"`
	}
	if json.Unmarshal(data, &body) != nil {
		return ""
	}
	var s string
	if json.Unmarshal(body.Message, &s) == nil {
		return s
	}
	var fields map[string]any
	if json.Unmarshal(body.Message, &fields) == nil && len(fields) > 0 {
		names := make([]string, 0, len(fields))
		for k := range fields {
			names = append(names, k)
		}
		sort.Strings(names)
		parts := make([]string, len(names))
		for i, k := range names {
			v := fields[k]
			if list, ok := v.([]any); ok {
				items := make([]string, len(list))
				for j, item := range list {
					items[j] = fmt.Sprint(item)
				}
				parts[i] = k + " " + strings.Join(items, ", ")
			} else {
				parts[i] = k + " " + fmt.Sprint(v)
			}
		}
		return strings.Join(parts, "; ")
	}
	return body.Error
}

// opPath is a request's path for errors, without its query.
func opPath(path string) string {
	p, _, _ := strings.Cut(path, "?")
	return p
}
