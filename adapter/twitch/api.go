package twitch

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
	"github.com/autonomousminds/chat-go/internal/tokenstore"
)

// APIError is an error response from the Helix API.
type APIError struct {
	// Op is the request, such as "POST /chat/messages".
	Op         string
	StatusCode int
	// Message is Twitch's description of the problem.
	Message string
}

func (e *APIError) Error() string {
	s := fmt.Sprintf("twitch: %s: HTTP %d", e.Op, e.StatusCode)
	if e.Message != "" {
		s += ": " + e.Message
	}
	return s
}

// As lets errors.As read e as a *chat.PlatformError.
func (e *APIError) As(target any) bool {
	return apierr.As(target, chat.PlatformError{Adapter: "twitch", Op: e.Op, StatusCode: e.StatusCode}, e.Message)
}

// User is a Twitch user, as Get Users returns it.
type User struct {
	ID              string `json:"id"`
	Login           string `json:"login"`
	DisplayName     string `json:"display_name"`
	Type            string `json:"type,omitempty"`
	BroadcasterType string `json:"broadcaster_type,omitempty"`
	Description     string `json:"description,omitempty"`
	ProfileImageURL string `json:"profile_image_url,omitempty"`
	OfflineImageURL string `json:"offline_image_url,omitempty"`
	CreatedAt       string `json:"created_at,omitempty"`
}

// FetchUser looks up a Twitch user by ID. It returns nil and no error when
// there is no such user.
func (a *Adapter) FetchUser(ctx context.Context, userID string) (*chat.UserInfo, error) {
	users, err := helix[User](ctx, a, appToken, http.MethodGet, "/users", map[string]string{"id": userID}, nil)
	if err != nil {
		return nil, err
	}
	if len(users.Data) == 0 {
		return nil, nil
	}
	u := users.Data[0]
	return &chat.UserInfo{
		UserID:    u.ID,
		UserName:  u.Login,
		FullName:  cmp.Or(u.DisplayName, u.Login),
		AvatarURL: u.ProfileImageURL,
		IsBot:     a.isBot(u.ID),
	}, nil
}

// tokenKind picks the token a Helix call is made with.
type tokenKind int

const (
	appToken tokenKind = iota
	userToken
)

// list is Helix's response envelope.
type list[T any] struct {
	Data       []T `json:"data"`
	Pagination struct {
		Cursor string `json:"cursor"`
	} `json:"pagination"`
}

// maxResponseSize bounds an API response.
const maxResponseSize = 8 << 20

// helix calls the Helix API and decodes its list envelope; a 204 is an
// empty list. When Twitch refuses a token that can be renewed, it is
// renewed and the call made once more.
func helix[T any](ctx context.Context, a *Adapter, kind tokenKind, method, path string, query map[string]string, body any) (*list[T], error) {
	var payload []byte
	if body != nil {
		var err error
		if payload, err = json.Marshal(body); err != nil {
			return nil, fmt.Errorf("twitch: %s %s: %w", method, path, err)
		}
	}
	target := a.apiURL + path
	if len(query) > 0 {
		q := url.Values{}
		for k, v := range query {
			q.Set(k, v)
		}
		target += "?" + q.Encode()
	}
	token, err := a.token(ctx, kind)
	if err != nil {
		return nil, err
	}
	data, err := a.send(ctx, method, path, target, payload, token)
	var apiErr *APIError
	if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusUnauthorized && a.invalidate(kind, token) {
		if token, err = a.token(ctx, kind); err != nil {
			return nil, err
		}
		data, err = a.send(ctx, method, path, target, payload, token)
	}
	if err != nil {
		return nil, err
	}
	var out list[T]
	if len(bytes.TrimSpace(data)) > 0 {
		if err := json.Unmarshal(data, &out); err != nil {
			return nil, &chat.PlatformError{Adapter: "twitch", Op: method + " " + path, StatusCode: http.StatusOK, Err: fmt.Errorf("decoding response: %w", err)}
		}
	}
	return &out, nil
}

// send makes a request with token. One refused because of a rate limit is
// sent again after the wait Twitch asks for, unless that is minutes away.
func (a *Adapter) send(ctx context.Context, method, path, target string, body []byte, token string) (data []byte, err error) {
	err = retry.Do(ctx, func(ctx context.Context) error {
		data, err = a.sendOnce(ctx, method, path, target, body, token)
		return err
	})
	return data, err
}

func (a *Adapter) sendOnce(ctx context.Context, method, path, target string, body []byte, token string) ([]byte, error) {
	op := method + " " + path
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, target, reader)
	if err != nil {
		return nil, fmt.Errorf("twitch: %s: %w", op, err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Client-Id", a.cfg.ClientID)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := a.http.Do(req)
	if err != nil {
		return nil, &chat.PlatformError{Adapter: "twitch", Op: op, Err: err}
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, maxResponseSize))
	if err != nil {
		return nil, &chat.PlatformError{Adapter: "twitch", Op: op, StatusCode: res.StatusCode, Err: fmt.Errorf("reading response: %w", err)}
	}
	if res.StatusCode < 300 {
		return data, nil
	}
	var e struct {
		Error   string `json:"error"`
		Message string `json:"message"`
	}
	_ = json.Unmarshal(data, &e) // the status is the error; the body only describes it
	apiErr := &APIError{Op: op, StatusCode: res.StatusCode, Message: cmp.Or(e.Message, e.Error)}
	if res.StatusCode == http.StatusTooManyRequests {
		return nil, &chat.RateLimitError{RetryAfter: retryAfter(res.Header, time.Now()), Err: apiErr}
	}
	return nil, apiErr
}

// token returns the token for a call of the kind. A request for one that was
// refused because of a rate limit is made again, as send does.
func (a *Adapter) token(ctx context.Context, kind tokenKind) (token string, err error) {
	err = retry.Do(ctx, func(ctx context.Context) error {
		token, err = a.tokenOnce(ctx, kind)
		return err
	})
	return token, err
}

func (a *Adapter) tokenOnce(ctx context.Context, kind tokenKind) (string, error) {
	if kind == appToken {
		token, err := a.appTokens.AccessToken(ctx)
		if err != nil {
			return "", wrapTokenError(err)
		}
		return token, nil
	}
	switch {
	case a.cfg.UserToken != nil:
		token, err := a.cfg.UserToken(ctx)
		if err != nil {
			return "", fmt.Errorf("twitch: getting a user access token: %w", err)
		}
		return token, nil
	case a.userTokens != nil:
		token, err := a.userTokens.AccessToken(ctx)
		if err != nil {
			return "", wrapTokenError(err)
		}
		return token, nil
	case a.cfg.UserAccessToken != "":
		return a.cfg.UserAccessToken, nil
	}
	return "", ErrNoUserToken
}

// invalidate drops a refused token, and reports whether another can be
// had. A static user token cannot be renewed.
func (a *Adapter) invalidate(kind tokenKind, token string) bool {
	switch {
	case kind == appToken:
		a.appTokens.Invalidate(token)
	case a.cfg.UserToken != nil:
	case a.userTokens != nil:
		a.userTokens.Invalidate(token)
	default:
		return false
	}
	return true
}

func wrapTokenError(err error) error {
	if errors.Is(err, ErrTokenFailed) {
		return err
	}
	return fmt.Errorf("twitch: managed token: %w", err)
}

// requestToken asks Twitch's OAuth service for a token.
func (a *Adapter) requestToken(ctx context.Context, what string, form map[string]string, defaultLifetime time.Duration) (tokenstore.Token, error) {
	values := url.Values{"client_id": {a.cfg.ClientID}, "client_secret": {a.cfg.ClientSecret}}
	for k, v := range form {
		values.Set(k, v)
	}
	fail := func(err error) (tokenstore.Token, error) {
		return tokenstore.Token{}, fmt.Errorf("%w: %s: %w", ErrTokenFailed, what, err)
	}
	const op = "POST /oauth2/token"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.authURL+"/token", strings.NewReader(values.Encode()))
	if err != nil {
		return fail(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	now := time.Now()
	res, err := a.http.Do(req)
	if err != nil {
		return fail(&chat.PlatformError{Adapter: "twitch", Op: op, Err: err})
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, maxResponseSize))
	if err != nil {
		return fail(&chat.PlatformError{Adapter: "twitch", Op: op, StatusCode: res.StatusCode, Err: fmt.Errorf("reading response: %w", err)})
	}
	if res.StatusCode >= 300 {
		var e struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal(data, &e) // the status is the error; the body only describes it
		apiErr := &APIError{Op: op, StatusCode: res.StatusCode, Message: e.Message}
		switch res.StatusCode {
		case http.StatusTooManyRequests:
			return fail(&chat.RateLimitError{RetryAfter: retryAfter(res.Header, now), Err: apiErr})
		case http.StatusBadRequest, http.StatusUnauthorized:
			return fail(fmt.Errorf("%w: %w", apiErr, tokenstore.ErrRejected))
		}
		return fail(fmt.Errorf("%w (check the client ID and client secret)", apiErr))
	}
	var tok struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int64  `json:"expires_in"`
	}
	if err := json.Unmarshal(data, &tok); err != nil {
		return fail(&chat.PlatformError{Adapter: "twitch", Op: op, StatusCode: res.StatusCode, Err: fmt.Errorf("decoding response: %w", err)})
	}
	if tok.AccessToken == "" {
		return fail(errors.New("the response has no access token"))
	}
	lifetime := defaultLifetime
	if tok.ExpiresIn > 0 {
		lifetime = time.Duration(tok.ExpiresIn) * time.Second
	}
	return tokenstore.Token{AccessToken: tok.AccessToken, RefreshToken: tok.RefreshToken, ExpiresAt: now.Add(lifetime)}, nil
}

// retryAfter reads Twitch's Ratelimit-Reset header, the Unix time in
// seconds when the bucket refills, or else Retry-After.
func retryAfter(h http.Header, now time.Time) time.Duration {
	if reset, err := strconv.ParseInt(h.Get("Ratelimit-Reset"), 10, 64); err == nil {
		return max(0, time.Unix(reset, 0).Sub(now).Round(time.Second))
	}
	return retry.After(h.Get("Retry-After"), now)
}
