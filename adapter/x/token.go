package x

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/internal/tokenstore"
)

// defaultTokenLifetime is used when X does not say how long a token
// lasts.
const defaultTokenLifetime = 2 * time.Hour

// accessToken returns the token for the next API call.
func (a *Adapter) accessToken(ctx context.Context) (string, error) {
	switch {
	case a.cfg.Token != nil:
		token, err := a.cfg.Token(ctx)
		if err != nil {
			return "", fmt.Errorf("x: getting an access token: %w", err)
		}
		return token, nil
	case a.tokens != nil:
		token, err := a.tokens.AccessToken(ctx)
		if err != nil && !errors.Is(err, ErrRefreshFailed) {
			err = fmt.Errorf("x: managed token: %w", err)
		}
		return token, err
	}
	return a.cfg.AccessToken, nil
}

// newTokenStore returns the store of the managed token: shared by every
// instance through the Chat's state store, renewed before it expires.
func (a *Adapter) newTokenStore() *tokenstore.Store {
	return &tokenstore.Store{
		Key: "x:oauth:" + a.cfg.ClientID,
		State: func() (chat.StateStore, error) {
			host, err := a.hostOf()
			if err != nil {
				return nil, err
			}
			return host.State(), nil
		},
		Go: func(ctx context.Context, task func(context.Context) error) {
			if host, err := a.hostOf(); err == nil {
				host.Go(ctx, task)
			}
		},
		Refresh: func(ctx context.Context, current tokenstore.Token) (tokenstore.Token, error) {
			return a.refresh(ctx, current.RefreshToken)
		},
		Initial:       tokenstore.Token{RefreshToken: a.cfg.RefreshToken},
		EncryptionKey: a.key,
	}
}

// tokenOp is the call that renews a token.
const tokenOp = "POST /2/oauth2/token"

// refresh trades a refresh token for a new access token and, as X rotates
// them, a new refresh token.
func (a *Adapter) refresh(ctx context.Context, refreshToken string) (tokenstore.Token, error) {
	form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refreshToken}}
	if a.cfg.ClientSecret == "" {
		form.Set("client_id", a.cfg.ClientID)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.apiURL+"/2/oauth2/token", strings.NewReader(form.Encode()))
	if err != nil {
		return tokenstore.Token{}, fmt.Errorf("%w: %w", ErrRefreshFailed, err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if a.cfg.ClientSecret != "" {
		req.SetBasicAuth(url.QueryEscape(a.cfg.ClientID), url.QueryEscape(a.cfg.ClientSecret))
	}
	now := time.Now()
	res, err := a.http.Do(req)
	if err != nil {
		return tokenstore.Token{}, fmt.Errorf("%w: %w", ErrRefreshFailed, &chat.PlatformError{Adapter: "x", Op: tokenOp, Err: err})
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, maxResponseSize))
	if err != nil {
		return tokenstore.Token{}, fmt.Errorf("%w: %w", ErrRefreshFailed, &chat.PlatformError{Adapter: "x", Op: tokenOp, StatusCode: res.StatusCode, Err: err})
	}
	if res.StatusCode >= 300 {
		var e struct {
			Error       string `json:"error"`
			Description string `json:"error_description"`
		}
		_ = json.Unmarshal(data, &e) // the status is the error; the body only describes it
		err := fmt.Errorf("%w: %w", ErrRefreshFailed, &APIError{Op: tokenOp, StatusCode: res.StatusCode, Title: e.Error, Detail: e.Description})
		if res.StatusCode == http.StatusBadRequest || res.StatusCode == http.StatusUnauthorized {
			err = fmt.Errorf("%w: %w (it may have been revoked or already rotated)", err, tokenstore.ErrRejected)
		}
		return tokenstore.Token{}, err
	}
	var tok struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int64  `json:"expires_in"`
	}
	if err := json.Unmarshal(data, &tok); err != nil {
		return tokenstore.Token{}, fmt.Errorf("%w: %w", ErrRefreshFailed, &chat.PlatformError{Adapter: "x", Op: tokenOp, StatusCode: res.StatusCode, Err: fmt.Errorf("decoding response: %w", err)})
	}
	if tok.AccessToken == "" {
		return tokenstore.Token{}, fmt.Errorf("%w: the response has no access token", ErrRefreshFailed)
	}
	lifetime := defaultTokenLifetime
	if tok.ExpiresIn > 0 {
		lifetime = time.Duration(tok.ExpiresIn) * time.Second
	}
	return tokenstore.Token{
		AccessToken:  tok.AccessToken,
		RefreshToken: cmp.Or(tok.RefreshToken, refreshToken),
		ExpiresAt:    now.Add(lifetime),
	}, nil
}
