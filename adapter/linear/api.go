package linear

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/internal/retry"
)

// maxResponseSize caps how much of an API response is read.
const maxResponseSize = 16 << 20

// GraphQL runs a query or mutation against the Linear API with the
// adapter's credentials, for calls the chat SDK does not cover, and
// decodes the response's data into out when it is not nil. In multi-tenant
// mode ctx must come from a webhook handler or ForOrganization.
//
// See https://linear.app/developers/graphql.
func (a *Adapter) GraphQL(ctx context.Context, query string, variables map[string]any, out any) error {
	return retry.Do(ctx, func(ctx context.Context) error {
		return a.authorized(ctx, query, variables, out)
	})
}

// authorized sends one request, or a second when its token was refused.
func (a *Adapter) authorized(ctx context.Context, query string, variables map[string]any, out any) error {
	cred, err := a.credentials(ctx)
	if err != nil {
		return err
	}
	err = a.graphQL(ctx, cred, query, variables, out)
	var api *APIError
	if cred.renewable && errors.As(err, &api) && api.StatusCode == http.StatusUnauthorized {
		// A client credentials token can be revoked before it expires.
		if _, err := a.clientCredentialsToken(ctx, true); err != nil {
			return err
		}
		if cred, err = a.credentials(ctx); err != nil {
			return err
		}
		err = a.graphQL(ctx, cred, query, variables, out)
	}
	return err
}

// graphQL sends one request with cred.
func (a *Adapter) graphQL(ctx context.Context, cred credential, query string, variables map[string]any, out any) error {
	body, err := json.Marshal(struct {
		Query     string         `json:"query"`
		Variables map[string]any `json:"variables,omitempty"`
	}{query, variables})
	if err != nil {
		return fmt.Errorf("linear: encoding request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.apiURL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "chat-go")
	req.Header.Set("Authorization", cred.header())
	resp, err := a.http.Do(req)
	if err != nil {
		return &unansweredError{&chat.PlatformError{Adapter: "linear", Op: "graphql", Err: err}}
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseSize))
	if err != nil {
		return &unansweredError{&chat.PlatformError{Adapter: "linear", Op: "graphql", StatusCode: resp.StatusCode, Err: fmt.Errorf("reading response: %w", err)}}
	}
	var result struct {
		Data   json.RawMessage `json:"data"`
		Errors []struct {
			Message    string `json:"message"`
			Extensions struct {
				Type                   string `json:"type"`
				Code                   string `json:"code"`
				UserPresentableMessage string `json:"userPresentableMessage"`
			} `json:"extensions"`
		} `json:"errors"`
	}
	jsonErr := json.Unmarshal(data, &result)
	if len(result.Errors) > 0 {
		e := result.Errors[0]
		api := &APIError{StatusCode: resp.StatusCode, Type: e.Extensions.Type, Code: e.Extensions.Code, Message: cmp.Or(e.Message, e.Extensions.UserPresentableMessage)}
		return rateLimited(resp, api)
	}
	if resp.StatusCode != http.StatusOK || jsonErr != nil {
		api := &APIError{StatusCode: resp.StatusCode, Message: http.StatusText(resp.StatusCode)}
		if resp.StatusCode == http.StatusOK {
			api.Message = "invalid response: " + jsonErr.Error()
		}
		if resp.StatusCode == http.StatusOK || resp.StatusCode >= 500 {
			return &unansweredError{api}
		}
		return rateLimited(resp, api)
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(result.Data, out); err != nil {
		return &unansweredError{&chat.PlatformError{Adapter: "linear", Op: "graphql", StatusCode: resp.StatusCode, Err: fmt.Errorf("decoding response: %w", err)}}
	}
	return nil
}

// rateLimited returns api, wrapped in a chat.RateLimitError when it is
// Linear's rate limit.
//
// See https://linear.app/developers/rate-limiting.
func rateLimited(resp *http.Response, api *APIError) error {
	if api.Code != "RATELIMITED" && api.Type != "ratelimited" && resp.StatusCode != http.StatusTooManyRequests {
		return api
	}
	if s, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && s >= 0 {
		return &chat.RateLimitError{RetryAfter: time.Duration(s) * time.Second, Err: api}
	}
	// Any of the limits may be the one that was reached.
	var wait time.Duration
	for _, h := range []string{"X-RateLimit-Requests-Reset", "X-RateLimit-Complexity-Reset", "X-RateLimit-Endpoint-Requests-Reset"} {
		if ms, err := strconv.ParseInt(resp.Header.Get(h), 10, 64); err == nil {
			wait = max(wait, time.Until(time.UnixMilli(ms)))
		}
	}
	return &chat.RateLimitError{RetryAfter: wait, Err: api}
}

// credential is how one API call authenticates.
type credential struct {
	token  string
	apiKey bool
	// renewable is set for the client credentials token.
	renewable bool
}

func (c credential) header() string {
	if c.apiKey {
		return c.token
	}
	return "Bearer " + c.token
}

// identity is a bot user and its organization.
type identity struct {
	botUserID      string
	organizationID string
}

// tenant is the installation a request acts for, kept in its context.
type tenant struct {
	identity
	token string
	// expiresAt is when token expires; zero when it does not.
	expiresAt time.Time
}

type tenantKey struct{}

func withTenant(ctx context.Context, t tenant) context.Context {
	return context.WithValue(ctx, tenantKey{}, t)
}

func tenantFrom(ctx context.Context) (tenant, bool) {
	t, ok := ctx.Value(tenantKey{}).(tenant)
	return t, ok
}

// credentials returns the credential for a call made with ctx.
func (a *Adapter) credentials(ctx context.Context) (credential, error) {
	if t, ok := tenantFrom(ctx); ok && t.token != "" {
		if a.expiring(t.expiresAt) {
			// The work has outlived the token it started with.
			ctx, err := a.ForOrganization(ctx, t.organizationID)
			if err != nil {
				return credential{}, err
			}
			t, _ = tenantFrom(ctx)
		}
		return credential{token: t.token}, nil
	}
	switch {
	case a.cfg.APIKey != "":
		return credential{token: a.cfg.APIKey, apiKey: true}, nil
	case a.cfg.AccessToken != "":
		return credential{token: a.cfg.AccessToken}, nil
	case a.cfg.TokenSource != nil:
		token, err := a.cfg.TokenSource(ctx)
		if err != nil {
			return credential{}, fmt.Errorf("linear: getting a token: %w", err)
		}
		return credential{token: token}, nil
	case a.cfg.ClientCredentials != nil:
		token, err := a.clientCredentialsToken(ctx, false)
		return credential{token: token, renewable: true}, err
	}
	return credential{}, fmt.Errorf("%w; outside a webhook, use ForOrganization", ErrNoInstallation)
}

// identityOf returns the bot user and organization a call made with ctx
// acts as.
func (a *Adapter) identityOf(ctx context.Context) identity {
	if t, ok := tenantFrom(ctx); ok {
		return t.identity
	}
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.self
}

// learnIdentity learns the bot user and organization of the configured
// credentials.
func (a *Adapter) learnIdentity(ctx context.Context) error {
	id, err := a.viewer(ctx)
	if err != nil {
		return err
	}
	a.mu.Lock()
	a.self = id
	a.mu.Unlock()
	return nil
}

// viewer returns the user and organization of ctx's credentials.
func (a *Adapter) viewer(ctx context.Context) (identity, error) {
	var resp struct {
		Viewer struct {
			ID           string `json:"id"`
			Organization struct {
				ID string `json:"id"`
			} `json:"organization"`
		} `json:"viewer"`
	}
	if err := a.GraphQL(ctx, `query ChatViewer { viewer { id organization { id } } }`, nil, &resp); err != nil {
		return identity{}, err
	}
	if resp.Viewer.ID == "" {
		return identity{}, errors.New("linear: the API returned no viewer")
	}
	return identity{botUserID: resp.Viewer.ID, organizationID: resp.Viewer.Organization.ID}, nil
}
