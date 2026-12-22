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
	"github.com/autonomousminds/chat-go/internal/retry"
)

// maxResponseSize caps how much of an API response is read.
const maxResponseSize = 16 << 20

// request calls the REST API as installation inst (0 outside an App
// installation) and decodes the response into out, when out is not nil.
// path is relative to the API URL, or an absolute URL on it, as pagination
// links are. It returns the response headers. A request refused because of a
// rate limit is repeated, as package retry describes.
//
// An App's installation token can stop working before it expires, when it
// is revoked or the App's permissions change. GitHub does nothing for a
// request it answers with 401, so that is sent once more with a new token.
//
// See https://docs.github.com/en/rest
func (a *Adapter) request(ctx context.Context, inst int64, method, path string, body, out any) (h http.Header, err error) {
	err = retry.Do(ctx, func(ctx context.Context) error {
		h, err = a.authorized(ctx, inst, method, path, body, out)
		return err
	})
	return h, err
}

// authorized makes one API request as installation inst, or a second when
// its token was refused.
func (a *Adapter) authorized(ctx context.Context, inst int64, method, path string, body, out any) (http.Header, error) {
	token, err := a.token(ctx, inst, "")
	if err != nil {
		return nil, err
	}
	h, err := a.send(ctx, method, path, "Bearer "+token, body, out)
	if a.key == nil || !hasStatus(err, http.StatusUnauthorized) {
		return h, err
	}
	if token, err = a.token(ctx, inst, token); err != nil {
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
			return nil, fmt.Errorf("github: %s %s: %w", method, opPath(path), err)
		}
		reader = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, target, reader)
	if err != nil {
		return nil, fmt.Errorf("github: %s %s: %w", method, opPath(path), err)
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
	if resp.Request != nil && resp.Request.Method != method {
		// net/http follows a 301 or 302 with a GET, so nothing was done.
		return resp.Header, &chat.PlatformError{
			Adapter: "github", Op: method + " " + opPath(path), StatusCode: resp.StatusCode,
			Err: fmt.Errorf("redirected to %s, which only a %s followed", resp.Request.URL.Path, resp.Request.Method),
		}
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
		Message          string          `json:"message"`
		Errors           json.RawMessage `json:"errors"`
		DocumentationURL string          `json:"documentation_url"`
	}
	// An error from a proxy may not be JSON; its status says enough.
	_ = json.Unmarshal(data, &body)
	if len(body.Errors) > 0 && string(body.Errors) != "null" {
		// "Validation Failed" alone does not say what is wrong.
		body.Message += ": " + string(body.Errors)
	}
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
	// A secondary limit without Retry-After asks for a minute's wait: its
	// X-RateLimit-Reset is the primary limit's.
	wait := time.Minute
	if s, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && s >= 0 {
		wait = time.Duration(s) * time.Second
	} else if reset, err := strconv.ParseInt(resp.Header.Get("X-Ratelimit-Reset"), 10, 64); err == nil && resp.Header.Get("X-Ratelimit-Remaining") == "0" {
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

// hasStatus reports whether err is an API error with an HTTP status.
func hasStatus(err error, status int) bool {
	var api *APIError
	return errors.As(err, &api) && api.StatusCode == status
}

// repoPath is the API path of a repository, with each segment escaped.
func repoPath(owner, repo string) string {
	return "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(repo)
}
