package linear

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
	"github.com/autonomousminds/chat-go/internal/insist"
	"github.com/autonomousminds/chat-go/internal/retry"
	"github.com/autonomousminds/chat-go/internal/secret"
)

// An Installation is the app's OAuth install in one Linear organization.
type Installation struct {
	OrganizationID string
	// BotUserID is the app user's ID in the organization.
	BotUserID    string
	AccessToken  string
	RefreshToken string
	// ExpiresAt is when AccessToken expires; zero when it does not.
	ExpiresAt time.Time
}

// OrganizationFrom returns the ID of the Linear organization that the
// context's webhook came from, or that ForOrganization acts for.
func OrganizationFrom(ctx context.Context) (string, bool) {
	t, ok := tenantFrom(ctx)
	return t.organizationID, ok && t.organizationID != ""
}

// ForOrganization returns a context whose Linear calls act for the
// organization with ID orgID, with its installation's token, renewed when
// it is about to expire. Use it in multi-tenant mode to act outside a
// webhook, such as from a scheduled job. It returns ErrNoInstallation when
// the app is not installed there. With other credentials, the context only
// records the organization.
func (a *Adapter) ForOrganization(ctx context.Context, orgID string) (context.Context, error) {
	if !a.multiTenant() {
		id := a.identityOf(ctx)
		id.organizationID = cmp.Or(orgID, id.organizationID)
		return withTenant(ctx, tenant{identity: id}), nil
	}
	inst, err := a.Installation(ctx, orgID)
	if err != nil {
		return ctx, err
	}
	if inst == nil {
		return ctx, fmt.Errorf("linear: organization %s: %w", orgID, ErrNoInstallation)
	}
	if inst, err = a.refresh(ctx, inst); err != nil {
		return ctx, err
	}
	return withTenant(ctx, tenant{
		identity:  identity{botUserID: inst.BotUserID, organizationID: orgID},
		token:     inst.AccessToken,
		expiresAt: inst.ExpiresAt,
	}), nil
}

// OAuthResult is what HandleOAuthCallback installed.
type OAuthResult struct {
	OrganizationID string
	Installation   Installation
}

// HandleOAuthCallback completes Linear's OAuth flow for a multi-tenant app:
// it exchanges the code in r's query for tokens, learns the app user and
// organization, and saves the installation with SetInstallation.
// redirectURI must be the one the flow started with. It does not check the
// state parameter: compare it with the one the flow started with first.
func (a *Adapter) HandleOAuthCallback(ctx context.Context, r *http.Request, redirectURI string) (*OAuthResult, error) {
	if !a.multiTenant() {
		return nil, errors.New("linear: ClientID and ClientSecret are required for OAuth")
	}
	if redirectURI == "" {
		return nil, errors.New("linear: HandleOAuthCallback needs the redirect URI")
	}
	q := r.URL.Query()
	if e := q.Get("error"); e != "" {
		if d := q.Get("error_description"); d != "" {
			e += " - " + d
		}
		return nil, fmt.Errorf("linear: OAuth failed: %s", e)
	}
	code := q.Get("code")
	if code == "" {
		return nil, errors.New("linear: OAuth callback has no code")
	}
	tok, err := a.fetchToken(ctx, url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {redirectURI},
		"client_id":     {a.cfg.ClientID},
		"client_secret": {a.cfg.ClientSecret},
	})
	if err != nil {
		return nil, fmt.Errorf("linear: exchanging the OAuth code: %w", err)
	}
	id, err := a.viewer(withTenant(ctx, tenant{token: tok.AccessToken}))
	if err != nil {
		return nil, err
	}
	inst := Installation{
		OrganizationID: id.organizationID,
		BotUserID:      id.botUserID,
		AccessToken:    tok.AccessToken,
		RefreshToken:   tok.RefreshToken,
		ExpiresAt:      tok.expiry(a.now()),
	}
	if err := a.SetInstallation(ctx, inst); err != nil {
		return nil, err
	}
	return &OAuthResult{OrganizationID: inst.OrganizationID, Installation: inst}, nil
}

// SetInstallation saves an installation in the Chat's state store, under
// its organization, encrypting its tokens when Config.EncryptionKey is set.
func (a *Adapter) SetInstallation(ctx context.Context, inst Installation) error {
	host, err := a.hostOrErr()
	if err != nil {
		return err
	}
	if inst.OrganizationID == "" {
		return errors.New("linear: installation has no organization ID")
	}
	s := storedInstallation{BotUserID: inst.BotUserID, OrganizationID: inst.OrganizationID}
	if !inst.ExpiresAt.IsZero() {
		ms := inst.ExpiresAt.UnixMilli()
		s.ExpiresAt = &ms
	}
	if s.AccessToken, err = a.seal(inst.AccessToken); err != nil {
		return err
	}
	if inst.RefreshToken != "" {
		if s.RefreshToken, err = a.seal(inst.RefreshToken); err != nil {
			return err
		}
	}
	raw, err := json.Marshal(s)
	if err != nil {
		return err
	}
	// The platform gives the token only once.
	retrying := func(err error) {
		host.Logger().WarnContext(ctx, "linear: trying to save an installation again", "error", err)
	}
	_, err = insist.On(ctx, retrying, func() (struct{}, error) {
		return struct{}{}, host.State().Set(ctx, installationKey(inst.OrganizationID), raw, 0)
	})
	return err
}

// Installation returns the saved installation for an organization, or nil
// and no error when there is none.
func (a *Adapter) Installation(ctx context.Context, orgID string) (*Installation, error) {
	host, err := a.hostOrErr()
	if err != nil {
		return nil, err
	}
	raw, err := host.State().Get(ctx, installationKey(orgID))
	if err != nil || raw == nil {
		return nil, err
	}
	var s storedInstallation
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil, fmt.Errorf("linear: decoding installation %s: %w", orgID, err)
	}
	inst := &Installation{OrganizationID: s.OrganizationID, BotUserID: s.BotUserID}
	if s.ExpiresAt != nil {
		inst.ExpiresAt = time.UnixMilli(*s.ExpiresAt)
	}
	if inst.AccessToken, err = a.open(s.AccessToken); err != nil {
		return nil, fmt.Errorf("linear: installation %s: %w", orgID, err)
	}
	if inst.RefreshToken, err = a.open(s.RefreshToken); err != nil {
		return nil, fmt.Errorf("linear: installation %s: %w", orgID, err)
	}
	return inst, nil
}

// DeleteInstallation removes an organization's installation from the
// Chat's state store. The webhook calls it when the app is revoked.
func (a *Adapter) DeleteInstallation(ctx context.Context, orgID string) error {
	host, err := a.hostOrErr()
	if err != nil {
		return err
	}
	return host.State().Delete(ctx, installationKey(orgID))
}

// storedInstallation is an Installation as the TypeScript SDK stores it.
// The tokens are JSON strings, or sealed objects when encrypted.
type storedInstallation struct {
	AccessToken    json.RawMessage `json:"accessToken"`
	BotUserID      string          `json:"botUserId"`
	ExpiresAt      *int64          `json:"expiresAt"` // Unix milliseconds
	OrganizationID string          `json:"organizationId"`
	RefreshToken   json.RawMessage `json:"refreshToken,omitempty"`
}

func installationKey(orgID string) string { return "linear:installation:" + orgID }

// seal encodes a token for the state store, encrypted when there is a key.
func (a *Adapter) seal(token string) (json.RawMessage, error) {
	if a.key == nil {
		return json.Marshal(token)
	}
	sealed, err := secret.Seal(token, a.key)
	if err != nil {
		return nil, err
	}
	return json.Marshal(sealed)
}

// open decodes a token from the state store. Plain tokens are read even
// with a key, so that encryption can be turned on without reinstalling.
func (a *Adapter) open(raw json.RawMessage) (string, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return "", nil
	}
	if !secret.IsSealed(raw) {
		var token string
		err := json.Unmarshal(raw, &token)
		return token, err
	}
	if a.key == nil {
		return "", errors.New("token is encrypted and no EncryptionKey is set")
	}
	var sealed secret.Sealed
	if err := json.Unmarshal(raw, &sealed); err != nil {
		return "", err
	}
	return secret.Open(sealed, a.key)
}

// refreshMargin is how long before it expires an installation's token is
// renewed.
const refreshMargin = 5 * time.Minute

// expiring reports whether a token that expires at t, or never when t is
// zero, is about to.
func (a *Adapter) expiring(t time.Time) bool {
	return !t.IsZero() && !t.After(a.now().Add(refreshMargin))
}

// refresh renews inst's access token when it is about to expire, and saves
// the renewed installation.
func (a *Adapter) refresh(ctx context.Context, inst *Installation) (*Installation, error) {
	if inst.RefreshToken == "" || !a.expiring(inst.ExpiresAt) {
		return inst, nil
	}
	return retry.Token(ctx, func(ctx context.Context) (*Installation, error) { return a.renew(ctx, inst.OrganizationID) })
}

// renew returns the organization's installation with a token that is not about
// to expire.
func (a *Adapter) renew(ctx context.Context, orgID string) (*Installation, error) {
	a.refreshMu.Lock()
	defer a.refreshMu.Unlock()
	// Another request may have renewed or deleted it while this one waited.
	inst, err := a.Installation(ctx, orgID)
	if err != nil {
		return nil, err
	}
	if inst == nil {
		return nil, fmt.Errorf("linear: organization %s: %w", orgID, ErrNoInstallation)
	}
	if inst.RefreshToken == "" || !a.expiring(inst.ExpiresAt) {
		return inst, nil
	}
	tok, err := a.fetchToken(ctx, url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {inst.RefreshToken},
		"client_id":     {a.cfg.ClientID},
		"client_secret": {a.cfg.ClientSecret},
	})
	if err != nil && a.now().Before(inst.ExpiresAt) {
		return inst, nil // its token is still good, and the next call tries again
	}
	if err != nil {
		return nil, fmt.Errorf("linear: renewing the token of organization %s: %w", orgID, err)
	}
	renewed := *inst
	renewed.AccessToken = tok.AccessToken
	renewed.ExpiresAt = tok.expiry(a.now())
	if tok.RefreshToken != "" {
		renewed.RefreshToken = tok.RefreshToken
	}
	// Linear has replaced the refresh token, so the new one is saved even when
	// the request that needed it has gone.
	if err := a.SetInstallation(context.WithoutCancel(ctx), renewed); err != nil {
		return nil, err
	}
	return &renewed, nil
}

// clientCredentialsExpiryMargin is how long before it expires the client
// credentials token is renewed.
const clientCredentialsExpiryMargin = time.Hour

// clientCredentialsToken returns the app's client credentials token,
// fetching a new one when there is none, it expires within the hour, or
// renew is set.
//
// See https://linear.app/developers/oauth-2-0-authentication#client-credentials-tokens.
func (a *Adapter) clientCredentialsToken(ctx context.Context, renew bool) (string, error) {
	return retry.Token(ctx, func(ctx context.Context) (string, error) { return a.tryClientCredentials(ctx, renew) })
}

// tryClientCredentials is clientCredentialsToken without repeating a request
// that failed.
func (a *Adapter) tryClientCredentials(ctx context.Context, renew bool) (string, error) {
	a.ccMu.Lock()
	defer a.ccMu.Unlock()
	if !renew && a.ccToken != "" && (a.ccExpiry.IsZero() || a.now().Before(a.ccExpiry)) {
		return a.ccToken, nil
	}
	cc := a.cfg.ClientCredentials
	scopes := cc.Scopes
	if scopes == nil {
		scopes = []string{"read", "write", "comments:create", "issues:create"}
		if a.mode == ModeAgentSessions {
			scopes = append(scopes, "app:mentionable")
		}
	}
	tok, err := a.fetchToken(ctx, url.Values{
		"grant_type":    {"client_credentials"},
		"client_id":     {cc.ClientID},
		"client_secret": {cc.ClientSecret},
		"scope":         {strings.Join(scopes, ",")},
	})
	if err != nil && !renew && a.ccToken != "" && a.now().Before(a.ccExpiry.Add(clientCredentialsExpiryMargin)) {
		return a.ccToken, nil // it is still good, and the next call tries again
	}
	if err != nil {
		return "", fmt.Errorf("linear: getting a client credentials token: %w", err)
	}
	a.ccToken, a.ccExpiry = tok.AccessToken, time.Time{}
	if tok.ExpiresIn > 0 {
		a.ccExpiry = a.now().Add(time.Duration(tok.ExpiresIn)*time.Second - clientCredentialsExpiryMargin)
	}
	return a.ccToken, nil
}

// tokenResponse is Linear's OAuth token response.
type tokenResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	// ExpiresIn is in seconds; 0 when the token does not expire.
	ExpiresIn int64 `json:"expires_in"`
}

func (t tokenResponse) expiry(now time.Time) time.Time {
	if t.ExpiresIn <= 0 {
		return time.Time{}
	}
	return now.Add(time.Duration(t.ExpiresIn) * time.Second)
}

// fetchToken posts form to the OAuth token endpoint.
func (a *Adapter) fetchToken(ctx context.Context, form url.Values) (*tokenResponse, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := a.http.Do(req)
	if err != nil {
		return nil, &chat.PlatformError{Adapter: "linear", Op: "token", Err: err}
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseSize))
	if err != nil {
		return nil, &chat.PlatformError{Adapter: "linear", Op: "token", StatusCode: resp.StatusCode, Err: err}
	}
	if resp.StatusCode != http.StatusOK {
		return nil, &APIError{StatusCode: resp.StatusCode, Message: strings.TrimSpace(string(body)), op: "token"}
	}
	var tok tokenResponse
	if err := json.Unmarshal(body, &tok); err != nil {
		return nil, &chat.PlatformError{Adapter: "linear", Op: "token", StatusCode: resp.StatusCode, Err: fmt.Errorf("decoding response: %w", err)}
	}
	if tok.AccessToken == "" {
		return nil, errors.New("token response has no access token")
	}
	return &tok, nil
}

// multiTenant reports whether the app is installed per organization.
func (a *Adapter) multiTenant() bool { return a.cfg.ClientID != "" && a.cfg.ClientSecret != "" }
