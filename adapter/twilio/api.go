package twilio

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/internal/apierr"
	"github.com/autonomousminds/chat-go/internal/retry"
)

// maxResponseSize caps how much of an API response is read.
const maxResponseSize = 8 << 20

// APIError is an error response from a Twilio API.
//
// The adapter returns HTTP 429 as a *chat.RateLimitError wrapping the
// APIError, so errors.Is(err, chat.ErrRateLimited) reports true for it.
//
// See https://www.twilio.com/docs/api/errors
type APIError struct {
	// Op is what failed, such as "send message".
	Op string
	// StatusCode is the HTTP status.
	StatusCode int
	// Code is Twilio's error code, such as 21211, or 0 when the body had
	// none.
	Code int
	// Message is Twilio's error message, or the body when it was not JSON.
	Message string
	// MoreInfo links to the error's documentation.
	MoreInfo string
}

func (e *APIError) Error() string {
	s := fmt.Sprintf("twilio: %s: HTTP %d", e.Op, e.StatusCode)
	if e.Code != 0 {
		s += " (code " + strconv.Itoa(e.Code) + ")"
	}
	if e.Message != "" {
		s += ": " + e.Message
	}
	return s
}

// As lets errors.As read e as a *chat.PlatformError.
func (e *APIError) As(target any) bool {
	code := ""
	if e.Code != 0 {
		code = strconv.Itoa(e.Code)
	}
	return apierr.As(target, chat.PlatformError{Adapter: "twilio", Op: e.Op, Code: code, StatusCode: e.StatusCode}, e.Message)
}

// Message is a Twilio Message resource, the Raw of messages the bot sends
// and of fetched messages.
//
// See https://www.twilio.com/docs/messaging/api/message-resource
type Message struct {
	SID                 string `json:"sid"`
	AccountSID          string `json:"account_sid,omitempty"`
	Body                string `json:"body,omitempty"`
	From                string `json:"from,omitempty"`
	To                  string `json:"to,omitempty"`
	MessagingServiceSID string `json:"messaging_service_sid,omitempty"`
	// Direction is "inbound", "outbound-api", "outbound-call" or
	// "outbound-reply".
	Direction    string `json:"direction,omitempty"`
	Status       string `json:"status,omitempty"`
	NumMedia     string `json:"num_media,omitempty"`
	DateCreated  string `json:"date_created,omitempty"`
	DateSent     string `json:"date_sent,omitempty"`
	ErrorCode    *int   `json:"error_code,omitempty"`
	ErrorMessage string `json:"error_message,omitempty"`
	URI          string `json:"uri,omitempty"`
}

// sent returns when the message was sent, or created, or the zero time.
func (m *Message) sent() time.Time {
	for _, v := range []string{m.DateSent, m.DateCreated} {
		if t, err := time.Parse(time.RFC1123Z, v); err == nil {
			return t
		}
	}
	return time.Time{}
}

// sendMessage creates a Message resource from form fields, waiting out rate
// limits.
func (a *Adapter) sendMessage(ctx context.Context, form url.Values) (*Message, error) {
	var m Message
	err := retry.Do(ctx, func(ctx context.Context) error {
		return a.do(ctx, "send message", http.MethodPost, a.accountURL("/Messages.json"),
			strings.NewReader(form.Encode()), "application/x-www-form-urlencoded", &m)
	})
	if err != nil {
		return nil, err
	}
	return &m, nil
}

// listMessages iterates over the messages from one address to another,
// newest first, reading pageSize of them in a request. A Messaging Service
// SID is not an address: the messages are listed by the other side's address
// alone and kept when the service sent or received them.
func (a *Adapter) listMessages(ctx context.Context, from, to string, pageSize int) iter.Seq2[Message, error] {
	return func(yield func(Message, error) bool) {
		q := url.Values{"From": {from}, "To": {to}}
		service := ""
		switch {
		case isMessagingService(from):
			service = from
			q.Del("From")
		case isMessagingService(to):
			service = to
			q.Del("To")
		}
		if service != "" {
			pageSize *= serviceOverfetch // the customer's messages with other senders are dropped
		}
		q.Set("PageSize", strconv.Itoa(min(pageSize, maxPageSize)))
		next := a.accountURL("/Messages.json") + "?" + q.Encode()
		for next != "" {
			var page struct {
				Messages []Message `json:"messages"`
				// NextPageURI is a path on the API's host, or null.
				NextPageURI string `json:"next_page_uri"`
			}
			if err := a.do(ctx, "list messages", http.MethodGet, next, nil, "", &page); err != nil {
				yield(Message{}, err)
				return
			}
			for _, m := range page.Messages {
				if service != "" && m.MessagingServiceSID != service {
					continue
				}
				if !yield(m, nil) {
					return
				}
			}
			next = ""
			if strings.HasPrefix(page.NextPageURI, "/") {
				next = a.api + page.NextPageURI
			}
		}
	}
}

const (
	// maxPageSize is the most messages asked for in one request. Twilio allows
	// 1,000, but so many long ones could exceed maxResponseSize.
	maxPageSize = 500
	// serviceOverfetch is how many messages per wanted one listMessages asks
	// for when it must filter them by Messaging Service.
	serviceOverfetch = 4
)

// mediaURLs returns the download URLs of a message's media. A media
// resource's URI ends in ".json", which returns its metadata; without the
// extension it returns the file.
func (a *Adapter) mediaURLs(ctx context.Context, messageSID string) ([]media, error) {
	var page struct {
		MediaList []struct {
			URI         string `json:"uri"`
			ContentType string `json:"content_type"`
		} `json:"media_list"`
	}
	if err := a.do(ctx, "list media", http.MethodGet, a.accountURL("/Messages/"+url.PathEscape(messageSID)+"/Media.json"), nil, "", &page); err != nil {
		return nil, err
	}
	var out []media
	for _, m := range page.MediaList {
		if m.URI != "" {
			out = append(out, media{URL: a.api + strings.TrimSuffix(m.URI, ".json"), ContentType: m.ContentType})
		}
	}
	return out, nil
}

// download fetches a media file. Only URLs on the API's own origin get the
// account's credentials.
func (a *Adapter) download(ctx context.Context, mediaURL string) (io.ReadCloser, error) {
	if !sameOrigin(mediaURL, a.api) {
		return nil, fmt.Errorf("twilio: refusing to send credentials to media URL %q outside %s", mediaURL, a.api)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, mediaURL, nil)
	if err != nil {
		return nil, err
	}
	req.SetBasicAuth(a.cfg.AccountSID, a.cfg.AuthToken)
	// Twilio redirects to its CDN; net/http drops the credentials on the way.
	resp, err := a.http.Do(req)
	if err != nil {
		return nil, &chat.PlatformError{Adapter: "twilio", Op: "download media", Err: err}
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, &chat.PlatformError{Adapter: "twilio", Op: "download media", StatusCode: resp.StatusCode}
	}
	return resp.Body, nil
}

func (a *Adapter) accountURL(path string) string {
	return a.api + "/2010-04-01/Accounts/" + url.PathEscape(a.cfg.AccountSID) + path
}

// do makes an API request with the account's credentials and decodes its
// JSON response into out, which may be nil.
func (a *Adapter) do(ctx context.Context, op, method, fullURL string, body io.Reader, contentType string, out any) error {
	req, err := http.NewRequestWithContext(ctx, method, fullURL, body)
	if err != nil {
		return fmt.Errorf("twilio: %s: %w", op, err)
	}
	req.SetBasicAuth(a.cfg.AccountSID, a.cfg.AuthToken)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := a.http.Do(req)
	if err != nil {
		return &chat.PlatformError{Adapter: "twilio", Op: op, Err: err}
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseSize))
	if err != nil {
		return &chat.PlatformError{Adapter: "twilio", Op: op, StatusCode: resp.StatusCode, Err: err}
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return responseError(op, resp, data)
	}
	if out == nil || len(data) == 0 {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return &chat.PlatformError{Adapter: "twilio", Op: op, StatusCode: resp.StatusCode, Err: fmt.Errorf("response is not valid JSON: %w", err)}
	}
	return nil
}

func responseError(op string, resp *http.Response, data []byte) error {
	e := &APIError{Op: op, StatusCode: resp.StatusCode}
	var body struct {
		Code     int    `json:"code"`
		Message  string `json:"message"`
		MoreInfo string `json:"more_info"`
	}
	if json.Unmarshal(data, &body) == nil {
		e.Code, e.Message, e.MoreInfo = body.Code, body.Message, body.MoreInfo
	} else {
		e.Message = strings.TrimSpace(string(data[:min(len(data), 500)]))
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		return &chat.RateLimitError{RetryAfter: retry.After(resp.Header.Get("Retry-After"), time.Now()), Err: e}
	}
	return e
}

// codeInvalidContentSID is Twilio's error code for a ContentSid that names
// no template.
const codeInvalidContentSID = 21655

// errEmptyMessage means a message had neither text nor media.
var errEmptyMessage = errors.New("twilio: message text cannot be empty")

func sameOrigin(a, b string) bool {
	ua, err1 := url.Parse(a)
	ub, err2 := url.Parse(b)
	return err1 == nil && err2 == nil && ua.Scheme == ub.Scheme && strings.EqualFold(ua.Host, ub.Host)
}

func itoa(n int) string { return strconv.Itoa(n) }
