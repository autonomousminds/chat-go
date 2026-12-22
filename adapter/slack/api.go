package slack

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/internal/retry"
)

// DefaultAPIURL is the base URL of the Slack Web API.
const DefaultAPIURL = "https://slack.com/api/"

// A Client calls the Slack Web API. The adapter makes one from its Config;
// Adapter.Client returns it for calls the adapter does not wrap.
//
// A Client is safe for concurrent use.
type Client struct {
	httpClient *http.Client
	fileClient *http.Client // for uploads and downloads, which may take long
	apiURL     string
	token      func(context.Context) (string, error)

	// shareWaits are the pauses before each files.info call while Slack
	// finishes sharing an upload, which it may do after
	// files.completeUploadExternal returns.
	shareWaits []time.Duration
}

// Args are the arguments of a Web API call. Strings, numbers and booleans
// are sent as they are; any other value is sent as JSON. Nil values are
// left out.
type Args map[string]any

// Response is the envelope of every Web API response. Embed it in the
// struct a call decodes into.
type Response struct {
	OK               bool   `json:"ok"`
	Error            string `json:"error,omitempty"`
	Needed           string `json:"needed,omitempty"`
	Provided         string `json:"provided,omitempty"`
	ResponseMetadata struct {
		NextCursor string   `json:"next_cursor,omitempty"`
		Messages   []string `json:"messages,omitempty"`
		Warnings   []string `json:"warnings,omitempty"`
	} `json:"response_metadata"`
}

// Call calls the Web API method with args and decodes the response into
// out, which must embed Response; nil discards it. The token comes from
// the context (see WithToken) or from the adapter's Config.
//
// A response with ok false returns a *chat.PlatformError whose Code is
// Slack's error, such as "channel_not_found". A call refused because of a
// rate limit is made again after the wait Slack asks for; when that would
// take more than a couple of minutes, or outlast ctx, Call returns a
// *chat.RateLimitError.
func (c *Client) Call(ctx context.Context, method string, args Args, out any) error {
	token, err := c.tokenFor(ctx)
	if err != nil {
		return err
	}
	return c.call(ctx, method, withWorkspaceArgs(ctx, args), out, token)
}

// withWorkspaceArgs adds to args what Slack needs to know about the
// workspace of the event being handled: team_id, since an org-wide token
// names no workspace, and for the event's own channel, when another
// organisation hosts it, client_context_team_id. Arguments the caller set stay.
func withWorkspaceArgs(ctx context.Context, args Args) Args {
	w, ok := workspaceFrom(ctx)
	if !ok || w.installationID == "" {
		return args
	}
	extra := Args{}
	if w.enterprise && w.teamID != "" {
		extra["team_id"] = w.teamID
	}
	if w.contextTeamID != "" && w.contextChannel != "" && args["channel"] == w.contextChannel {
		extra["client_context_team_id"] = w.contextTeamID
	}
	if len(extra) == 0 {
		return args
	}
	maps.Copy(extra, args)
	return extra
}

// call is Call with an explicit token; an empty token sends no
// Authorization header, for methods such as oauth.v2.access that
// authenticate with the app's client secret.
func (c *Client) call(ctx context.Context, method string, args Args, out any, token string) error {
	return retry.Do(ctx, func(ctx context.Context) error {
		return c.callOnce(ctx, method, args, out, token)
	})
}

func (c *Client) callOnce(ctx context.Context, method string, args Args, out any, token string) error {
	form, err := encodeArgs(args)
	if err != nil {
		return &chat.PlatformError{Adapter: "slack", Op: method, Err: err}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.apiURL+method, strings.NewReader(form))
	if err != nil {
		return err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return &chat.PlatformError{Adapter: "slack", Op: method, Err: err}
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseSize))
	if err != nil {
		return &chat.PlatformError{Adapter: "slack", Op: method, StatusCode: resp.StatusCode, Err: err}
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		return &chat.RateLimitError{
			RetryAfter: retry.After(resp.Header.Get("Retry-After"), time.Now()),
			Err:        &chat.PlatformError{Adapter: "slack", Op: method, Code: "ratelimited", StatusCode: resp.StatusCode},
		}
	}
	var env Response
	if err := json.Unmarshal(body, &env); err != nil {
		return &chat.PlatformError{Adapter: "slack", Op: method, StatusCode: resp.StatusCode, Err: err}
	}
	if resp.StatusCode != http.StatusOK || !env.OK {
		code := env.Error
		if code == "" {
			code = "unknown_error"
		}
		perr := &chat.PlatformError{Adapter: "slack", Op: method, Code: code, StatusCode: resp.StatusCode}
		if code == "ratelimited" {
			return &chat.RateLimitError{RetryAfter: retry.After(resp.Header.Get("Retry-After"), time.Now()), Err: perr}
		}
		return perr
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(body, out); err != nil {
		return &chat.PlatformError{Adapter: "slack", Op: method, Err: err}
	}
	return nil
}

// WithToken returns a context whose Slack calls use token. The adapter sets
// the token for each event from a workspace that installed the app (see
// Installation). To act for a workspace outside an event, prefer
// Adapter.ForWorkspace, which finds the token by team ID; data cached under
// a bare token is kept apart by the token alone.
func WithToken(ctx context.Context, token string) context.Context {
	return context.WithValue(ctx, tokenKey{}, token)
}

// TokenFrom returns the token WithToken stored in ctx.
func TokenFrom(ctx context.Context) (string, bool) {
	t, ok := ctx.Value(tokenKey{}).(string)
	return t, ok && t != ""
}

type tokenKey struct{}

// uploadFile is a file to share with uploadFiles.
type uploadFile struct {
	name, title, altText string
	data                 []byte
}

// uploadFiles shares files in channelID (and thread threadTS, if set)
// using Slack's external upload flow, with message (initial_comment or
// blocks, if any) as the text of the same message. It returns the file IDs
// and the ts of the message that shares them, or "" when Slack has not
// reported the share within a few seconds.
func (c *Client) uploadFiles(ctx context.Context, files []uploadFile, channelID, threadTS string, message Args) ([]string, string, error) {
	if len(files) == 0 {
		return nil, "", nil
	}
	token, err := c.tokenFor(ctx)
	if err != nil {
		return nil, "", err
	}
	type uploaded struct {
		ID    string `json:"id"`
		Title string `json:"title"`
	}
	shared := make([]uploaded, 0, len(files))
	for _, f := range files {
		var up struct {
			Response
			UploadURL string `json:"upload_url"`
			FileID    string `json:"file_id"`
		}
		args := Args{"filename": f.name, "length": len(f.data)}
		if f.altText != "" {
			args["alt_txt"] = f.altText
		}
		if err := c.Call(ctx, "files.getUploadURLExternal", args, &up); err != nil {
			return nil, "", err
		}
		if up.UploadURL == "" || up.FileID == "" {
			return nil, "", &chat.PlatformError{Adapter: "slack", Op: "files.getUploadURLExternal", Err: errors.New("no upload URL in response")}
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, up.UploadURL, bytes.NewReader(f.data))
		if err != nil {
			return nil, "", err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/octet-stream")
		resp, err := c.fileClient.Do(req)
		if err != nil {
			return nil, "", &chat.PlatformError{Adapter: "slack", Op: "files.upload", Err: err}
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxResponseSize))
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nil, "", &chat.PlatformError{Adapter: "slack", Op: "files.upload", StatusCode: resp.StatusCode}
		}
		title := f.title
		if title == "" {
			title = f.name
		}
		shared = append(shared, uploaded{up.FileID, title})
	}
	args := Args{"files": shared, "channel_id": channelID}
	if threadTS != "" {
		args["thread_ts"] = threadTS
	}
	maps.Copy(args, message)
	var done struct {
		Response
		Files []sharedFile `json:"files"`
	}
	if err := c.Call(ctx, "files.completeUploadExternal", args, &done); err != nil {
		return nil, "", err
	}
	ids := make([]string, len(shared))
	for i, s := range shared {
		ids[i] = s.ID
	}
	if len(done.Files) > 0 {
		if ts := done.Files[0].shareTS(channelID); ts != "" {
			return ids, ts, nil
		}
	}
	return ids, c.awaitShare(ctx, ids[0], channelID), nil
}

// sharedFile is a file as files.completeUploadExternal and files.info
// describe it, with the messages that share it.
type sharedFile struct {
	ID     string `json:"id"`
	Shares struct {
		Public  map[string][]fileShare `json:"public"`
		Private map[string][]fileShare `json:"private"`
	} `json:"shares"`
}

type fileShare struct {
	TS string `json:"ts"`
}

// shareTS returns the ts of the newest message sharing the file in
// channelID, or "".
func (f *sharedFile) shareTS(channelID string) string {
	for _, shares := range []map[string][]fileShare{f.Shares.Public, f.Shares.Private} {
		if list := shares[channelID]; len(list) > 0 {
			return list[0].TS
		}
	}
	return ""
}

// awaitShare polls files.info until fileID is shared in channelID and
// returns the sharing message's ts. It returns "" if that takes too long or
// fails, as it does without the files:read scope: the file is shared
// already, and an error would have the caller share it again.
func (c *Client) awaitShare(ctx context.Context, fileID, channelID string) string {
	for _, wait := range c.shareWaits {
		select {
		case <-ctx.Done():
			return ""
		case <-time.After(wait):
		}
		var info struct {
			Response
			File sharedFile `json:"file"`
		}
		if err := c.Call(ctx, "files.info", Args{"file": fileID}, &info); err != nil {
			return ""
		}
		if ts := info.File.shareTS(channelID); ts != "" {
			return ts
		}
	}
	return ""
}

// fetchFile opens a file Slack hosts for reading; the caller closes it. It
// sends the token only to Slack's own file hosts.
//
// To a token that may not read the file, Slack answers 200 with its sign-in
// page, which is an error here. Only a file that is itself HTML (isHTML) may
// arrive as HTML, and then not through a redirect to another host.
func (c *Client) fetchFile(ctx context.Context, fileURL string, isHTML bool) (io.ReadCloser, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fileURL, nil)
	if err != nil {
		return nil, err
	}
	if c.isAuthURL(fileURL) {
		token, err := c.tokenFor(ctx)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := c.fileClient.Do(req)
	if err != nil {
		return nil, &chat.PlatformError{Adapter: "slack", Op: "files.fetch", Err: err}
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, &chat.PlatformError{Adapter: "slack", Op: "files.fetch", StatusCode: resp.StatusCode}
	}
	mediaType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if mediaType == "text/html" && (!isHTML || resp.Request.URL.Host != req.URL.Host) {
		resp.Body.Close()
		return nil, &chat.PlatformError{Adapter: "slack", Op: "files.fetch", StatusCode: resp.StatusCode, Err: errSignInPage}
	}
	return resp.Body, nil
}

var errSignInPage = errors.New("got a sign-in page instead of the file; the app may lack the files:read scope")

// postResponseURL posts payload to an interaction's response_url, which
// must be one of Slack's hosts.
func (c *Client) postResponseURL(ctx context.Context, responseURL string, payload any) error {
	if !isTrustedResponseURL(responseURL) {
		return &chat.PlatformError{Adapter: "slack", Op: "response_url", Err: fmt.Errorf("untrusted response URL %q", responseURL)}
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, responseURL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return &chat.PlatformError{Adapter: "slack", Op: "response_url", Err: err}
	}
	defer resp.Body.Close()
	answer, _ := io.ReadAll(io.LimitReader(resp.Body, maxResponseSize)) // the status tells enough
	// Slack answers "ok" or, also with status 200, like a Web API method.
	env := Response{OK: true}
	if resp.StatusCode != http.StatusOK || json.Unmarshal(answer, &env) == nil && !env.OK {
		return &chat.PlatformError{Adapter: "slack", Op: "response_url", Code: env.Error, StatusCode: resp.StatusCode}
	}
	return nil
}

func (c *Client) tokenFor(ctx context.Context) (string, error) {
	if t, ok := TokenFrom(ctx); ok {
		return t, nil
	}
	if c.token == nil {
		return "", ErrNoToken
	}
	return c.token(ctx)
}

// isAuthURL reports whether u is on one of Slack's file hosts, or on the
// configured API host, where the bot token may be sent.
func (c *Client) isAuthURL(u string) bool {
	origin := originOf(u)
	if origin == "" {
		return false
	}
	switch origin {
	case "https://files.slack.com", "https://files.slack-gov.com",
		"https://slack-files.com", "https://slack-files-gov.com",
		"https://slack.com", "https://slack-gov.com":
		return true
	}
	return origin == originOf(c.apiURL)
}

func originOf(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

func isTrustedResponseURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Port() != "" {
		return false
	}
	switch strings.ToLower(u.Hostname()) {
	case "hooks.slack.com", "hooks.slack-gov.com":
		return true
	}
	return false
}

// encodeArgs encodes args as a form, the encoding every Web API method
// accepts.
func encodeArgs(args Args) (string, error) {
	form := url.Values{}
	for k, v := range args {
		switch v := v.(type) {
		case nil:
			continue
		case string:
			form.Set(k, v)
		case bool:
			form.Set(k, strconv.FormatBool(v))
		case int:
			form.Set(k, strconv.Itoa(v))
		case int64:
			form.Set(k, strconv.FormatInt(v, 10))
		case float64:
			form.Set(k, strconv.FormatFloat(v, 'f', -1, 64))
		case json.RawMessage:
			form.Set(k, string(v))
		default:
			b, err := json.Marshal(v)
			if err != nil {
				return "", fmt.Errorf("encoding argument %s: %w", k, err)
			}
			form.Set(k, string(b))
		}
	}
	return form.Encode(), nil
}

// maxResponseSize bounds how much of a response body is read.
const maxResponseSize = 32 << 20
