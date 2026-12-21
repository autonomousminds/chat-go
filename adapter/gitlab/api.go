package gitlab

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	chat "github.com/autonomousminds/chat-go"
)

const (
	// maxResponseSize caps how much of an API response is read.
	maxResponseSize = 16 << 20
	// maxPages bounds how many pages requestAll reads.
	maxPages   = 20
	maxPerPage = 100
)

// Request calls the GitLab REST API with the adapter's token, for calls
// the chat SDK does not cover, and decodes the response into out when it
// is not nil. path is relative to the API URL, such as
// "/projects/42/pipelines?ref=main".
func (a *Adapter) Request(ctx context.Context, method, path string, body, out any) error {
	_, err := a.request(ctx, method, path, body, out)
	return err
}

// request calls the API with a JSON body and returns the response headers.
func (a *Adapter) request(ctx context.Context, method, path string, body, out any) (http.Header, error) {
	var reader io.Reader
	contentType := ""
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("gitlab: %s %s: %w", method, path, err)
		}
		reader, contentType = bytes.NewReader(data), "application/json"
	}
	return a.do(ctx, method, path, reader, contentType, out)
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
	part, err := w.CreateFormFile("file", f.Filename)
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
	if _, err := a.do(ctx, "POST", "/projects/"+strconv.FormatInt(projectID, 10)+"/uploads", &buf, w.FormDataContentType(), &out); err != nil {
		return "", err
	}
	return out.Markdown, nil
}

func (a *Adapter) do(ctx context.Context, method, path string, body io.Reader, contentType string, out any) (http.Header, error) {
	req, err := http.NewRequestWithContext(ctx, method, a.api+path, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+a.cfg.Token)
	req.Header.Set("Accept", "application/json")
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	op := method + " " + opPath(path)
	resp, err := a.http.Do(req)
	if err != nil {
		return nil, &chat.PlatformError{Adapter: "gitlab", Op: op, Err: err}
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseSize))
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
