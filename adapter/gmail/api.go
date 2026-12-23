package gmail

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/internal/apierr"
	"github.com/autonomousminds/chat-go/internal/retry"
)

// DefaultAPIURL is the Gmail API's base URL.
const DefaultAPIURL = "https://gmail.googleapis.com/gmail/v1"

// Limits on what the Client reads and sends.
const (
	// MaxMessageSize is the largest MIME message read or sent: 25 MiB.
	MaxMessageSize = 25 << 20
	// maxResponseSize caps a JSON response, which holds a message's MIME
	// source base64-encoded.
	maxResponseSize = 40 << 20
	// maxInlineRaw is the longest base64url-encoded email sent inside a JSON
	// request. Gmail has refused such requests over 1 MiB, so a longer one is
	// uploaded.
	maxInlineRaw = 512 << 10
	// maxErrorSize caps the error body read.
	maxErrorSize = 64 << 10
)

// Client calls the Gmail API for one mailbox. It is safe for concurrent
// use, and needs no Chat: an integration that owns its own pipeline can use
// it on its own.
//
// Every call returns one page; the caller decides whether to continue.
// Errors from the API are *APIError, and rate limits a *chat.RateLimitError
// wrapping one.
type Client struct {
	// Mailbox is the mailbox's email address, not "me". Required.
	Mailbox string
	// Token supplies OAuth access tokens. Required.
	Token TokenSource
	// HTTP makes the requests, without following redirects. Nil means a
	// client with a 30 second timeout.
	HTTP *http.Client
	// BaseURL is the API's base URL. Empty means DefaultAPIURL. Large emails
	// go to its upload address, with "/upload" before the final "/gmail/v1".
	BaseURL string
}

// Reference points to a message in a thread.
type Reference struct {
	ID       string   `json:"id"`
	ThreadID string   `json:"threadId"`
	LabelIDs []string `json:"labelIds,omitempty"`
}

// Message is a message with its MIME source.
type Message struct {
	Reference
	HistoryID string `json:"historyId,omitempty"`
	// InternalDate is when Gmail received the message, in Unix milliseconds.
	InternalDate string `json:"internalDate"`
	// Raw is the MIME source, base64url-encoded.
	Raw     string `json:"raw"`
	Snippet string `json:"snippet,omitempty"`
}

// Thread is a conversation's messages, oldest first, without their content.
type Thread struct {
	ID       string      `json:"id"`
	Messages []Reference `json:"messages"`
}

// Profile is the authenticated mailbox.
type Profile struct {
	EmailAddress string `json:"emailAddress"`
	HistoryID    string `json:"historyId"`
}

// Label is a Gmail label. Its ID, not its name, selects messages.
type Label struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// Type is "system" or "user".
	Type                  string `json:"type"`
	MessageListVisibility string `json:"messageListVisibility,omitempty"`
	LabelListVisibility   string `json:"labelListVisibility,omitempty"`
}

// Listing is one page of a message search.
type Listing struct {
	Messages           []Reference `json:"messages"`
	NextPageToken      string      `json:"nextPageToken,omitempty"`
	ResultSizeEstimate int         `json:"resultSizeEstimate,omitempty"`
}

// History is one page of mailbox changes since a cursor.
type History struct {
	History []HistoryRecord `json:"history"`
	// HistoryID is the mailbox's cursor after these changes.
	HistoryID     string `json:"historyId"`
	NextPageToken string `json:"nextPageToken,omitempty"`
}

// HistoryRecord is one mailbox change.
type HistoryRecord struct {
	ID              string          `json:"id"`
	Messages        []Reference     `json:"messages,omitempty"`
	MessagesAdded   []MessageChange `json:"messagesAdded,omitempty"`
	MessagesDeleted []MessageChange `json:"messagesDeleted,omitempty"`
	LabelsAdded     []LabelsChange  `json:"labelsAdded,omitempty"`
	LabelsRemoved   []LabelsChange  `json:"labelsRemoved,omitempty"`
}

// MessageChange is a message added to or deleted from the mailbox.
type MessageChange struct {
	Message Reference `json:"message"`
}

// LabelsChange is labels added to or removed from a message.
type LabelsChange struct {
	Message  Reference `json:"message"`
	LabelIDs []string  `json:"labelIds"`
}

// Watch is a registered mailbox watch.
type Watch struct {
	// HistoryID is the mailbox's cursor when the watch was registered.
	HistoryID string `json:"historyId"`
	// Expiration is when the watch ends, in Unix milliseconds.
	Expiration string `json:"expiration"`
}

// Draft is a saved draft.
type Draft struct {
	ID      string    `json:"id"`
	Message Reference `json:"message"`
}

// ListOptions selects a page of a message search. Every filter is optional.
type ListOptions struct {
	// Query is Gmail's search syntax. It needs a scope such as
	// gmail.readonly; gmail.metadata does not allow it.
	Query            string
	LabelID          string
	IncludeSpamTrash bool
	// MaxResults is 1 to 500; zero means 100.
	MaxResults int
	PageToken  string
}

// HistoryOptions selects a page of mailbox changes.
type HistoryOptions struct {
	// StartHistoryID is the cursor to read changes after. Required.
	StartHistoryID string
	// Types filters the changes: "messageAdded", "messageDeleted",
	// "labelAdded" and "labelRemoved".
	Types   []string
	LabelID string
	// MaxResults is 1 to 500; zero means 100.
	MaxResults int
	PageToken  string
}

// Profile returns the authenticated mailbox's address and cursor.
func (c *Client) Profile(ctx context.Context) (*Profile, error) {
	var p Profile
	if err := c.do(ctx, "get profile", http.MethodGet, "profile", nil, &p); err != nil {
		return nil, err
	}
	if !validHistoryID(p.HistoryID) {
		return nil, fmt.Errorf("gmail: get profile: invalid history ID %q", p.HistoryID)
	}
	p.EmailAddress = strings.ToLower(p.EmailAddress)
	return &p, nil
}

// Labels returns the mailbox's labels.
func (c *Client) Labels(ctx context.Context) ([]Label, error) {
	var res struct {
		Labels []Label `json:"labels"`
	}
	err := c.do(ctx, "list labels", http.MethodGet, "labels", nil, &res)
	return res.Labels, err
}

// Message returns a message with its MIME source.
func (c *Client) Message(ctx context.Context, id string) (*Message, error) {
	if !validIdentifier(id) {
		return nil, fmt.Errorf("gmail: invalid message ID %q", id)
	}
	var m Message
	if err := c.do(ctx, "get message", http.MethodGet, "messages/"+id+"?format=raw", nil, &m); err != nil {
		return nil, err
	}
	return &m, nil
}

// MessageLabels returns a message's thread and labels, without its
// content.
func (c *Client) MessageLabels(ctx context.Context, id string) (*Reference, error) {
	if !validIdentifier(id) {
		return nil, fmt.Errorf("gmail: invalid message ID %q", id)
	}
	var r Reference
	if err := c.do(ctx, "get message labels", http.MethodGet, "messages/"+id+"?format=minimal", nil, &r); err != nil {
		return nil, err
	}
	return &r, nil
}

// Thread returns a thread's messages, oldest first, with their labels and
// without their content. Drafts, spam and trash are among them.
func (c *Client) Thread(ctx context.Context, id string) (*Thread, error) {
	if !validIdentifier(id) {
		return nil, fmt.Errorf("gmail: invalid thread ID %q", id)
	}
	var t Thread
	if err := c.do(ctx, "get thread", http.MethodGet, "threads/"+id+"?format=minimal&fields=id,messages(id,threadId,labelIds)", nil, &t); err != nil {
		return nil, err
	}
	return &t, nil
}

// ListMessages searches the mailbox's current messages.
func (c *Client) ListMessages(ctx context.Context, opts ListOptions) (*Listing, error) {
	q := url.Values{}
	n, err := pageSize(opts.MaxResults)
	if err != nil {
		return nil, err
	}
	q.Set("maxResults", n)
	if opts.LabelID != "" {
		q.Set("labelIds", opts.LabelID)
	}
	if opts.Query != "" {
		q.Set("q", opts.Query)
	}
	if opts.IncludeSpamTrash {
		q.Set("includeSpamTrash", "true")
	}
	if opts.PageToken != "" {
		q.Set("pageToken", opts.PageToken)
	}
	var l Listing
	if err := c.do(ctx, "list messages", http.MethodGet, "messages?"+q.Encode(), nil, &l); err != nil {
		return nil, err
	}
	return &l, nil
}

// History returns the mailbox's changes after a cursor. A cursor too old
// for Gmail's history is an *APIError with status 404: the caller must
// synchronize in full.
func (c *Client) History(ctx context.Context, opts HistoryOptions) (*History, error) {
	if !validHistoryID(opts.StartHistoryID) {
		return nil, fmt.Errorf("gmail: invalid history ID %q", opts.StartHistoryID)
	}
	n, err := pageSize(opts.MaxResults)
	if err != nil {
		return nil, err
	}
	q := url.Values{"startHistoryId": {opts.StartHistoryID}, "maxResults": {n}}
	if opts.PageToken != "" {
		q.Set("pageToken", opts.PageToken)
	}
	if opts.LabelID != "" {
		q.Set("labelId", opts.LabelID)
	}
	for _, t := range opts.Types {
		if !slices.Contains([]string{"messageAdded", "messageDeleted", "labelAdded", "labelRemoved"}, t) {
			return nil, fmt.Errorf("gmail: unknown history type %q", t)
		}
		q.Add("historyTypes", t)
	}
	var h History
	if err := c.do(ctx, "list history", http.MethodGet, "history?"+q.Encode(), nil, &h); err != nil {
		return nil, err
	}
	if !validHistoryID(h.HistoryID) {
		return nil, fmt.Errorf("gmail: list history: invalid history ID %q", h.HistoryID)
	}
	return &h, nil
}

// Watch registers or renews push notifications to a Pub/Sub topic,
// "projects/{project}/topics/{topic}", for messages with labelID, or the
// whole mailbox when labelID is empty. Google asks for renewal daily and
// requires it at least every seven days.
func (c *Client) Watch(ctx context.Context, topicName, labelID string) (*Watch, error) {
	if !topicPattern.MatchString(topicName) {
		return nil, fmt.Errorf("gmail: invalid topic name %q", topicName)
	}
	body := map[string]any{"topicName": topicName}
	if labelID != "" {
		body["labelIds"], body["labelFilterBehavior"] = []string{labelID}, "include"
	}
	var w Watch
	if err := c.do(ctx, "watch mailbox", http.MethodPost, "watch", body, &w); err != nil {
		return nil, err
	}
	if !validHistoryID(w.HistoryID) {
		return nil, fmt.Errorf("gmail: watch mailbox: invalid history ID %q", w.HistoryID)
	}
	return &w, nil
}

// Stop ends the mailbox's push notifications, for every label.
func (c *Client) Stop(ctx context.Context) error {
	return c.do(ctx, "stop mailbox", http.MethodPost, "stop", struct{}{}, nil)
}

// Send composes and sends an email from the mailbox. It does not retry: a
// timeout can leave the outcome unknown.
func (c *Client) Send(ctx context.Context, out Outgoing) (*Reference, error) {
	raw, threadID, err := c.compose(out)
	if err != nil {
		return nil, err
	}
	return c.SendRaw(ctx, raw, threadID)
}

// SendRaw sends a base64url-encoded MIME message, in threadID when it is
// not empty. A reply must carry matching Subject, In-Reply-To and
// References headers to join the thread.
func (c *Client) SendRaw(ctx context.Context, raw, threadID string) (*Reference, error) {
	body, err := prepared(raw, threadID, false)
	if err != nil {
		return nil, err
	}
	var r Reference
	if err := c.do(ctx, "send message", http.MethodPost, "messages/send", body, &r); err != nil {
		return nil, err
	}
	return &r, nil
}

// CreateDraft composes an email and saves it as a draft.
func (c *Client) CreateDraft(ctx context.Context, out Outgoing) (*Draft, error) {
	raw, threadID, err := c.compose(out)
	if err != nil {
		return nil, err
	}
	body, err := prepared(raw, threadID, true)
	if err != nil {
		return nil, err
	}
	var d Draft
	if err := c.do(ctx, "create draft", http.MethodPost, "drafts", body, &d); err != nil {
		return nil, err
	}
	return &d, nil
}

func (c *Client) compose(out Outgoing) (raw, threadID string, err error) {
	from, err := normalizeMailbox(c.Mailbox)
	if err != nil {
		return "", "", err
	}
	if out.Continuation != nil {
		if out.Continuation.Mailbox != from {
			return "", "", errors.New("gmail: the continuation belongs to another mailbox")
		}
		threadID = out.Continuation.ThreadID
	}
	out.From = from
	raw, err = Compose(out)
	return raw, threadID, err
}

// do calls the API. A nil body sends no body. A call refused because of a
// rate limit is repeated, as package retry describes.
func (c *Client) do(ctx context.Context, op, method, path string, body, out any) error {
	return retry.Do(ctx, func(ctx context.Context) error {
		return c.send(ctx, op, method, path, body, out)
	})
}

// send makes one call.
func (c *Client) send(ctx context.Context, op, method, path string, body, out any) error {
	mailbox, err := normalizeMailbox(c.Mailbox)
	if err != nil {
		return err
	}
	if c.Token == nil {
		return errors.New("gmail: Client.Token is required")
	}
	token, err := c.Token.Token(ctx)
	if err != nil {
		return fmt.Errorf("gmail: %s: getting an access token: %w", op, err)
	}
	base := strings.TrimSuffix(cmp.Or(c.BaseURL, DefaultAPIURL), "/")
	var data []byte
	contentType := "application/json"
	if u, ok := body.(upload); ok {
		base, path = uploadURL(base), path+"?uploadType=multipart"
		data, contentType, err = u.encode()
	} else if body != nil {
		data, err = json.Marshal(body)
	}
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, method, base+"/users/"+url.PathEscape(mailbox)+"/"+path, bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if body != nil {
		req.Header.Set("Content-Type", contentType)
	}
	res, err := httpClient(c.HTTP).Do(req)
	if err != nil {
		return &chat.PlatformError{Adapter: "gmail", Op: op, Err: err}
	}
	defer res.Body.Close()
	return readJSON(res, op, out)
}

// APIError is an error the Gmail API or Google's token endpoint returned.
type APIError struct {
	// Op is what was being done, such as "send message".
	Op         string
	StatusCode int
	// Reason is Google's reason, such as "rateLimitExceeded" or
	// "invalid_grant", when it gave one.
	Reason string
	// RetryAfter is how long Google asked callers to wait, when it said.
	RetryAfter time.Duration
}

func (e *APIError) Error() string {
	s := fmt.Sprintf("gmail: %s: HTTP %d", e.Op, e.StatusCode)
	if e.Reason != "" {
		s += " (" + e.Reason + ")"
	}
	return s
}

// As lets errors.As read e as a *chat.PlatformError.
func (e *APIError) As(target any) bool {
	return apierr.As(target, chat.PlatformError{Adapter: "gmail", Op: e.Op, Code: e.Reason, StatusCode: e.StatusCode}, "")
}

// RateLimited reports whether Google refused the request for being over a
// rate or daily limit.
func (e *APIError) RateLimited() bool {
	return e.StatusCode == http.StatusTooManyRequests ||
		e.StatusCode == http.StatusForbidden && slices.Contains([]string{"rateLimitExceeded", "userRateLimitExceeded", "dailyLimitExceeded"}, e.Reason)
}

// AuthFailed reports whether the credentials were refused. A revoked
// refresh token needs the mailbox owner's consent again.
func (e *APIError) AuthFailed() bool {
	return e.StatusCode == http.StatusUnauthorized ||
		e.StatusCode == http.StatusBadRequest && slices.Contains([]string{"invalid_grant", "invalid_client", "deleted_client"}, e.Reason)
}

// NotFound reports whether the resource does not exist, or a history
// cursor has expired.
func (e *APIError) NotFound() bool { return e.StatusCode == http.StatusNotFound }

// readJSON decodes a response into out, or returns the API's error.
func readJSON(res *http.Response, op string, out any) error {
	if res.StatusCode >= 300 {
		e := &APIError{Op: op, StatusCode: res.StatusCode, RetryAfter: retry.After(res.Header.Get("Retry-After"), time.Now())}
		data, _ := io.ReadAll(io.LimitReader(res.Body, maxErrorSize)) // the status is the error; the body only adds a reason
		e.Reason = errorReason(data)
		if e.RateLimited() {
			return &chat.RateLimitError{RetryAfter: e.RetryAfter, Err: e}
		}
		return e
	}
	if out == nil || res.StatusCode == http.StatusNoContent {
		return nil
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, maxResponseSize+1))
	if err != nil {
		return &chat.PlatformError{Adapter: "gmail", Op: op, StatusCode: res.StatusCode, Err: fmt.Errorf("reading response: %w", err)}
	}
	if len(data) > maxResponseSize {
		return fmt.Errorf("%w: %s: the response is over 40 MiB", ErrTooLarge, op)
	}
	if err := json.Unmarshal(data, out); err != nil {
		return &chat.PlatformError{Adapter: "gmail", Op: op, StatusCode: res.StatusCode, Err: fmt.Errorf("invalid JSON: %w", err)}
	}
	return nil
}

// errorReason reads the reason from a Google error body: an OAuth error
// string, or the first reason of an API error.
func errorReason(body []byte) string {
	var oauth struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(body, &oauth) == nil && oauth.Error != "" {
		return oauth.Error
	}
	var api struct {
		Error struct {
			Errors []struct {
				Reason string `json:"reason"`
			} `json:"errors"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &api) == nil && len(api.Error.Errors) > 0 {
		return api.Error.Errors[0].Reason
	}
	return ""
}

// A TokenSource supplies OAuth access tokens with Gmail scopes.
type TokenSource interface {
	Token(ctx context.Context) (string, error)
}

// StaticToken is a TokenSource that always returns the same access token,
// for tokens another system refreshes.
type StaticToken string

// Token returns t.
func (t StaticToken) Token(context.Context) (string, error) {
	if t == "" {
		return "", errors.New("gmail: the access token is empty")
	}
	return string(t), nil
}

// TokenFunc is a TokenSource that calls a function.
type TokenFunc func(ctx context.Context) (string, error)

// Token calls f.
func (f TokenFunc) Token(ctx context.Context) (string, error) { return f(ctx) }

// OAuthConfig is an OAuth client and a mailbox owner's refresh token.
type OAuthConfig struct {
	ClientID     string
	ClientSecret string
	RefreshToken string
	// TokenURL is Google's token endpoint. Empty means
	// https://oauth2.googleapis.com/token.
	TokenURL string
	// HTTP makes the requests, without following redirects. Nil means a
	// client with a 30 second timeout.
	HTTP *http.Client
}

// RefreshTokenSource returns a TokenSource that exchanges the refresh
// token for access tokens, refreshing a minute before each expires.
// Callers that ask while a refresh runs share it. It does not run the
// consent flow: a revoked refresh token is an *APIError whose AuthFailed
// reports true.
func RefreshTokenSource(cfg OAuthConfig) TokenSource {
	return &refresher{cfg: cfg, turn: make(chan struct{}, 1)}
}

type refresher struct {
	cfg OAuthConfig

	// turn holds a value while a caller uses the fields below. It is a
	// channel rather than a mutex so that waiting ends with the context.
	turn    chan struct{}
	token   string
	expires time.Time
}

func (r *refresher) Token(ctx context.Context) (string, error) {
	return retry.Token(ctx, r.cached)
}

// cached returns the token kept, or a new one when it has expired.
func (r *refresher) cached(ctx context.Context) (string, error) {
	select {
	case r.turn <- struct{}{}:
	case <-ctx.Done():
		return "", ctx.Err()
	}
	defer func() { <-r.turn }()
	if r.token != "" && time.Now().Before(r.expires) {
		return r.token, nil
	}
	if r.cfg.ClientID == "" || r.cfg.ClientSecret == "" || r.cfg.RefreshToken == "" {
		return "", errors.New("gmail: the OAuth client ID, client secret and refresh token are required")
	}
	tokenURL := r.cfg.TokenURL
	if tokenURL == "" {
		tokenURL = "https://oauth2.googleapis.com/token"
	}
	form := url.Values{
		"client_id":     {r.cfg.ClientID},
		"client_secret": {r.cfg.ClientSecret},
		"refresh_token": {r.cfg.RefreshToken},
		"grant_type":    {"refresh_token"},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	res, err := httpClient(r.cfg.HTTP).Do(req)
	if err != nil {
		return "", &chat.PlatformError{Adapter: "gmail", Op: "refresh token", Err: err}
	}
	defer res.Body.Close()
	var t struct {
		AccessToken string  `json:"access_token"`
		ExpiresIn   float64 `json:"expires_in"`
	}
	if err := readJSON(res, "refresh token", &t); err != nil {
		return "", err
	}
	if t.AccessToken == "" || t.ExpiresIn <= 0 {
		return "", errors.New("gmail: refresh token: the response has no access token")
	}
	r.token = t.AccessToken
	r.expires = time.Now().Add(time.Duration(max(0, t.ExpiresIn-60) * float64(time.Second)))
	return r.token, nil
}

var (
	identifierPattern = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,256}$`)
	historyIDPattern  = regexp.MustCompile(`^[0-9]{1,64}$`)
	topicPattern      = regexp.MustCompile(`^projects/[^/\s]+/topics/[^/\s]+$`)
	rawPattern        = regexp.MustCompile(`^[a-zA-Z0-9_-]+={0,2}$`)
)

func validIdentifier(s string) bool { return identifierPattern.MatchString(s) }
func validHistoryID(s string) bool  { return historyIDPattern.MatchString(s) }

func pageSize(n int) (string, error) {
	switch {
	case n == 0:
		return "100", nil
	case n < 1 || n > 500:
		return "", fmt.Errorf("gmail: MaxResults %d is not between 1 and 500", n)
	}
	return strconv.Itoa(n), nil
}

// prepared is the body of a request that sends a raw message in a thread, or
// saves it there as a draft.
func prepared(raw, threadID string, draft bool) (any, error) {
	if !rawPattern.MatchString(raw) {
		return nil, errors.New("gmail: the raw message is not base64url")
	}
	if base64.RawURLEncoding.DecodedLen(len(strings.TrimRight(raw, "="))) > MaxMessageSize {
		return nil, fmt.Errorf("%w: over the 25 MB sending limit", ErrTooLarge)
	}
	message := map[string]string{}
	if threadID != "" {
		if !validIdentifier(threadID) {
			return nil, fmt.Errorf("gmail: invalid thread ID %q", threadID)
		}
		message["threadId"] = threadID
	}
	var body any = message
	if draft {
		body = map[string]any{"message": message}
	}
	if len(raw) <= maxInlineRaw {
		message["raw"] = raw
		return body, nil
	}
	src, err := decodeRaw(raw)
	if err != nil {
		return nil, err
	}
	return upload{metadata: body, email: src}, nil
}

// upload is the body of a request that carries an email's MIME source beside
// its JSON instead of inside it.
//
// See https://developers.google.com/workspace/gmail/api/guides/uploads#multipart
type upload struct {
	metadata any
	email    []byte
}

func (u upload) encode() (data []byte, contentType string, err error) {
	metadata, err := json.Marshal(u.metadata)
	if err != nil {
		return nil, "", err
	}
	var b bytes.Buffer
	w := multipart.NewWriter(&b)
	for _, part := range []struct {
		contentType string
		data        []byte
	}{{"application/json; charset=UTF-8", metadata}, {"message/rfc822", u.email}} {
		pw, err := w.CreatePart(textproto.MIMEHeader{"Content-Type": {part.contentType}})
		if err != nil {
			return nil, "", err
		}
		if _, err := pw.Write(part.data); err != nil {
			return nil, "", err
		}
	}
	if err := w.Close(); err != nil {
		return nil, "", err
	}
	return b.Bytes(), "multipart/related; boundary=" + w.Boundary(), nil
}

// uploadURL returns the address that takes uploads for the API at base.
func uploadURL(base string) string {
	const service = "/gmail/v1"
	if root, ok := strings.CutSuffix(base, service); ok {
		return root + "/upload" + service
	}
	return base + "/upload"
}

// httpClient returns a client like c, or the default one, that does not
// follow redirects: Google's APIs do not redirect, and following one would
// send an email or a client secret elsewhere.
func httpClient(c *http.Client) *http.Client {
	client := http.Client{Timeout: 30 * time.Second}
	if c != nil {
		client = *c
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &client
}
