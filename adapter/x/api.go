package x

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

// APIError is an error response from the X API.
type APIError struct {
	// Op is the request, such as "POST /2/tweets".
	Op string
	// StatusCode is the HTTP status. It is 200 when X answered with errors
	// and no data.
	StatusCode int
	// Type, Title and Detail are X's description of the first problem.
	// Type is a URL such as
	// "https://api.twitter.com/2/problems/resource-not-found".
	Type, Title, Detail string
}

func (e *APIError) Error() string {
	s := fmt.Sprintf("x: %s: HTTP %d", e.Op, e.StatusCode)
	if msg := cmp.Or(e.Detail, e.Title); msg != "" {
		s += ": " + msg
	}
	return s
}

// As lets errors.As read e as a *chat.PlatformError.
func (e *APIError) As(target any) bool {
	return apierr.As(target, chat.PlatformError{Adapter: "x", Op: e.Op, Code: e.Title, StatusCode: e.StatusCode}, e.Detail)
}

// NotFound reports whether the post, DM or user does not exist. X reports
// a missing post or user with HTTP 200 and a resource-not-found problem.
func (e *APIError) NotFound() bool {
	return e.StatusCode == http.StatusNotFound || strings.HasSuffix(e.Type, "/resource-not-found")
}

// AuthFailed reports whether X refused the access token.
func (e *APIError) AuthFailed() bool { return e.StatusCode == http.StatusUnauthorized }

// Post is an X post, as the API and webhooks send it.
type Post struct {
	ID             string `json:"id"`
	Text           string `json:"text"`
	AuthorID       string `json:"author_id,omitempty"`
	ConversationID string `json:"conversation_id,omitempty"`
	CreatedAt      string `json:"created_at,omitempty"`
	InReplyToUser  string `json:"in_reply_to_user_id,omitempty"`
	Lang           string `json:"lang,omitempty"`
	// NoteTweet holds the whole text of a post over 280 characters, whose
	// Text is cut short.
	NoteTweet *NoteTweet `json:"note_tweet,omitempty"`
	// ReferencedPosts are the posts this one reposts, quotes or answers.
	ReferencedPosts []ReferencedPost `json:"referenced_tweets,omitempty"`
}

// NoteTweet is the long form of a post.
type NoteTweet struct {
	Text string `json:"text"`
}

// ReferencedPost names a post another refers to. Type is "retweeted",
// "quoted" or "replied_to".
type ReferencedPost struct {
	Type string `json:"type"`
	ID   string `json:"id"`
}

// fullText returns the post's whole text as its author wrote it: X escapes
// "&", "<" and ">" in the text it sends.
func (p *Post) fullText() string {
	text := p.Text
	if p.NoteTweet != nil && p.NoteTweet.Text != "" {
		text = p.NoteTweet.Text
	}
	return unescapeText.Replace(text)
}

var (
	escapeText   = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")
	unescapeText = strings.NewReplacer("&amp;", "&", "&lt;", "<", "&gt;", ">")
)

// User is an X user.
type User struct {
	ID              string `json:"id"`
	Name            string `json:"name,omitempty"`
	Username        string `json:"username,omitempty"`
	ProfileImageURL string `json:"profile_image_url,omitempty"`
}

// DMEvent is a direct message. Webhooks set CreatedTimestamp, in Unix
// milliseconds; the API's DM lookups set CreatedAt instead.
type DMEvent struct {
	ID               string `json:"id"`
	Text             string `json:"text,omitempty"`
	SenderID         string `json:"sender_id,omitempty"`
	RecipientID      string `json:"recipient_id,omitempty"`
	ConversationID   string `json:"dm_conversation_id,omitempty"`
	CreatedAt        string `json:"created_at,omitempty"`
	CreatedTimestamp string `json:"created_timestamp,omitempty"`
}

// sentAt returns when the DM was sent, or the zero time.
func (e *DMEvent) sentAt() time.Time {
	if ms, err := strconv.ParseInt(e.CreatedTimestamp, 10, 64); err == nil {
		return time.UnixMilli(ms)
	}
	t, _ := time.Parse(time.RFC3339, e.CreatedAt) // zero when absent
	return t
}

// RawMessage is the Raw of every chat.Message from the adapter: a post and
// its author, or a DM and its sender. Its JSON is the TypeScript SDK's.
type RawMessage struct {
	Kind    Kind     `json:"kind"`
	Post    *Post    `json:"post,omitempty"`
	Author  *User    `json:"author,omitempty"`
	DMEvent *DMEvent `json:"dmEvent,omitempty"`
	Sender  *User    `json:"sender,omitempty"`
}

// response is the X API's answer envelope.
type response[T any] struct {
	Data     *T        `json:"data"`
	Errors   []problem `json:"errors"`
	Includes struct {
		Users []User `json:"users"`
	} `json:"includes"`
	Meta struct {
		NextToken     string `json:"next_token"`
		PreviousToken string `json:"previous_token"`
	} `json:"meta"`
}

type problem struct {
	Type    string `json:"type"`
	Title   string `json:"title"`
	Detail  string `json:"detail"`
	Message string `json:"message"`
}

// maxResponseSize bounds an API response.
const maxResponseSize = 8 << 20

// call sends a JSON request to the X API and decodes its envelope. A
// response with errors and no data is an *APIError; one with data as well
// is a partial success, returned as it is.
func call[T any](ctx context.Context, a *Adapter, method, path string, body any) (*response[T], error) {
	var payload []byte
	contentType := ""
	if body != nil {
		var err error
		if payload, err = json.Marshal(body); err != nil {
			return nil, fmt.Errorf("x: %s %s: %w", method, opPath(path), err)
		}
		contentType = "application/json"
	}
	data, err := a.do(ctx, method, path, payload, contentType)
	if err != nil {
		return nil, err
	}
	var out response[T]
	if len(bytes.TrimSpace(data)) > 0 {
		if err := json.Unmarshal(data, &out); err != nil {
			return nil, &chat.PlatformError{Adapter: "x", Op: method + " " + opPath(path), StatusCode: http.StatusOK, Err: fmt.Errorf("decoding response: %w", err)}
		}
	}
	if out.Data == nil && len(out.Errors) > 0 {
		return nil, newAPIError(method+" "+opPath(path), http.StatusOK, out.Errors)
	}
	return &out, nil
}

// requireData returns the response's data, or an error naming what was
// asked for when it has none.
func requireData[T any](r *response[T], what string) (*T, error) {
	if r.Data == nil {
		return nil, fmt.Errorf("x: X returned no data for %s", what)
	}
	return r.Data, nil
}

// do sends a request with the bot's access token and returns the body of a
// successful response. When X refuses a managed token, which happens when
// it is revoked or expires early, the token is renewed and the request
// sent once more.
func (a *Adapter) do(ctx context.Context, method, path string, body []byte, contentType string) ([]byte, error) {
	token, err := a.accessToken(ctx)
	if err != nil {
		return nil, err
	}
	data, err := a.send(ctx, method, path, body, contentType, token)
	var apiErr *APIError
	if a.tokens != nil && errors.As(err, &apiErr) && apiErr.AuthFailed() {
		a.tokens.Invalidate(token)
		if token, err = a.accessToken(ctx); err != nil {
			return nil, err
		}
		data, err = a.send(ctx, method, path, body, contentType, token)
	}
	return data, err
}

// send makes a request with token. One refused because of a rate limit is
// sent again after the wait X asks for, unless that is minutes away.
func (a *Adapter) send(ctx context.Context, method, path string, body []byte, contentType, token string) (data []byte, err error) {
	err = retry.Do(ctx, func(ctx context.Context) error {
		data, err = a.sendOnce(ctx, method, path, body, contentType, token)
		return err
	})
	return data, err
}

func (a *Adapter) sendOnce(ctx context.Context, method, path string, body []byte, contentType, token string) ([]byte, error) {
	op := method + " " + opPath(path)
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, a.apiURL+path, reader)
	if err != nil {
		return nil, fmt.Errorf("x: %s: %w", op, err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	res, err := a.http.Do(req)
	if err != nil {
		return nil, &chat.PlatformError{Adapter: "x", Op: op, Err: err}
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, maxResponseSize))
	if err != nil {
		return nil, &chat.PlatformError{Adapter: "x", Op: op, StatusCode: res.StatusCode, Err: fmt.Errorf("reading response: %w", err)}
	}
	if res.StatusCode < 300 {
		return data, nil
	}
	var envelope struct {
		Errors []problem `json:"errors"`
		problem
	}
	_ = json.Unmarshal(data, &envelope) // the status is the error; the body only describes it
	problems := envelope.Errors
	if len(problems) == 0 {
		problems = []problem{envelope.problem}
	}
	apiErr := newAPIError(op, res.StatusCode, problems)
	if res.StatusCode == http.StatusTooManyRequests {
		return nil, &chat.RateLimitError{RetryAfter: retryAfter(res.Header, time.Now()), Err: apiErr}
	}
	return nil, apiErr
}

func newAPIError(op string, status int, problems []problem) *APIError {
	e := &APIError{Op: op, StatusCode: status}
	if len(problems) > 0 {
		e.Type = problems[0].Type
		e.Title = problems[0].Title
		e.Detail = cmp.Or(problems[0].Detail, problems[0].Message)
	}
	return e
}

// retryAfter reads X's x-rate-limit-reset header, the Unix time in seconds
// when the limit resets.
func retryAfter(h http.Header, now time.Time) time.Duration {
	reset, err := strconv.ParseInt(h.Get("x-rate-limit-reset"), 10, 64)
	if err != nil {
		return 0
	}
	return max(0, time.Unix(reset, 0).Sub(now).Round(time.Second))
}

// me returns the token account's user.
func (a *Adapter) me(ctx context.Context) (*User, error) {
	r, err := call[User](ctx, a, http.MethodGet, "/2/users/me?user.fields=username", nil)
	if err != nil {
		return nil, err
	}
	return requireData(r, "the bot's account")
}

// opPath is path without its query, for error messages.
func opPath(path string) string {
	p, _, _ := strings.Cut(path, "?")
	return p
}

func escape(id string) string { return url.PathEscape(id) }
