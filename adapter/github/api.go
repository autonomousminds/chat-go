package github

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	chat "github.com/autonomousminds/chat-go"
)

// maxResponseSize caps how much of an API response is read.
const maxResponseSize = 16 << 20

// request calls the REST API as installation inst (0 outside an App
// installation) and decodes the response into out, when out is not nil.
// path is relative to the API URL, or an absolute URL on it, as pagination
// links are. It returns the response headers.
//
// See https://docs.github.com/en/rest
func (a *Adapter) request(ctx context.Context, inst int64, method, path string, body, out any) (http.Header, error) {
	token, err := a.token(ctx, inst)
	if err != nil {
		return nil, err
	}
	return a.send(ctx, method, path, "Bearer "+token, body, out)
}

// send makes an API request with the given Authorization header.
func (a *Adapter) send(ctx context.Context, method, path, auth string, body, out any) (http.Header, error) {
	target := path
	if !strings.HasPrefix(path, a.api+"/") {
		if strings.Contains(path, "://") {
			// A pagination link must stay on the API, which gets the token.
			return nil, fmt.Errorf("github: refusing to follow a link off the API: %s", path)
		}
		target = a.api + path
	}
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("github: %s %s: %w", method, path, err)
		}
		reader = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, target, reader)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "chat-go")
	req.Header.Set("Authorization", auth)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := a.http.Do(req)
	if err != nil {
		return nil, &chat.PlatformError{Adapter: "github", Op: method + " " + opPath(path), Err: err}
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseSize))
	if err != nil {
		return nil, &chat.PlatformError{Adapter: "github", Op: method + " " + opPath(path), StatusCode: resp.StatusCode, Err: err}
	}
	if resp.StatusCode >= 300 {
		return resp.Header, a.apiError(method, path, resp, data)
	}
	if out != nil && len(data) > 0 && resp.StatusCode != http.StatusNoContent {
		if err := json.Unmarshal(data, out); err != nil {
			return resp.Header, &chat.PlatformError{Adapter: "github", Op: method + " " + opPath(path), StatusCode: resp.StatusCode, Err: err}
		}
	}
	return resp.Header, nil
}

// apiError decodes an error response. A primary or secondary rate limit
// becomes a chat.RateLimitError.
//
// See https://docs.github.com/en/rest/using-the-rest-api/rate-limits-for-the-rest-api
func (a *Adapter) apiError(method, path string, resp *http.Response, data []byte) error {
	var body struct {
		Message          string `json:"message"`
		DocumentationURL string `json:"documentation_url"`
	}
	_ = json.Unmarshal(data, &body)
	apiErr := &APIError{
		Method:           method,
		Path:             opPath(path),
		StatusCode:       resp.StatusCode,
		Message:          body.Message,
		DocumentationURL: body.DocumentationURL,
	}
	limited := resp.StatusCode == http.StatusTooManyRequests ||
		resp.StatusCode == http.StatusForbidden &&
			(resp.Header.Get("X-Ratelimit-Remaining") == "0" ||
				resp.Header.Get("Retry-After") != "" ||
				strings.Contains(strings.ToLower(body.Message), "rate limit"))
	if !limited {
		return apiErr
	}
	var wait time.Duration
	if s, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil {
		wait = time.Duration(s) * time.Second
	} else if reset, err := strconv.ParseInt(resp.Header.Get("X-Ratelimit-Reset"), 10, 64); err == nil {
		wait = max(time.Unix(reset, 0).Sub(a.now()), 0)
	}
	return &chat.RateLimitError{RetryAfter: wait, Err: apiErr}
}

// opPath is a request's path for errors, without the API URL or query.
func opPath(path string) string {
	if u, err := url.Parse(path); err == nil {
		return u.Path
	}
	return path
}

// nextLink is the URL of the next page, from a response's Link header.
func nextLink(h http.Header) string {
	return linkRel(h, "next")
}

var linkPattern = regexp.MustCompile(`<([^>]+)>;\s*rel="([^"]+)"`)

func linkRel(h http.Header, rel string) string {
	for _, m := range linkPattern.FindAllStringSubmatch(h.Get("Link"), -1) {
		if m[2] == rel {
			return m[1]
		}
	}
	return ""
}

// lastPage is the page number of a response's rel="last" link, or 0.
func lastPage(h http.Header) int {
	u, err := url.Parse(linkRel(h, "last"))
	if err != nil {
		return 0
	}
	n, _ := strconv.Atoi(u.Query().Get("page"))
	return n
}

func isNotFound(err error) bool {
	var api *APIError
	return errors.As(err, &api) && api.StatusCode == http.StatusNotFound
}

// repoPath is the API path of a repository, with each segment escaped.
func repoPath(owner, repo string) string {
	return "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(repo)
}
