package teams

import (
	"cmp"
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/internal/entra"
	"github.com/autonomousminds/chat-go/internal/jwt"
)

// tokenSource gets the app's access tokens for outbound calls, from Config.Token
// or from Entra ID.
type tokenSource struct {
	cfg   Config
	entra *entra.Source
}

func newTokenSource(cfg Config, cloud Cloud, httpClient *http.Client, now func() time.Time) *tokenSource {
	return &tokenSource{cfg: cfg, entra: entra.New(entra.Config{
		Adapter:      "teams",
		LoginURL:     cloud.LoginEndpoint,
		TenantID:     cmp.Or(cfg.AppTenantID, cloud.LoginTenant),
		ClientID:     cfg.AppID,
		ClientSecret: cfg.AppPassword,
		HTTP:         httpClient,
		Now:          now,
	})}
}

// token returns an access token for scope.
func (s *tokenSource) token(ctx context.Context, scope string) (string, error) {
	if s.cfg.Token == nil {
		return s.entra.Token(ctx, scope)
	}
	t, err := s.cfg.Token(ctx, scope, s.cfg.AppTenantID)
	if err != nil {
		return "", fmt.Errorf("teams: getting a token for %s: %w", scope, err)
	}
	return t, nil
}

// tokenVerifier checks the JSON Web Tokens Bot Framework signs inbound
// activities with.
type tokenVerifier struct {
	appID string
	cloud Cloud
	keys  *jwt.KeySet
	now   func() time.Time
}

func newTokenVerifier(appID string, cloud Cloud, httpClient *http.Client, now func() time.Time) *tokenVerifier {
	// The key set's URL sits next to the OpenID metadata, as the Teams SDK
	// finds it.
	keysURL := strings.TrimSuffix(cloud.OpenIDMetadataURL, "/openidconfiguration") + "/keys"
	return &tokenVerifier{
		appID: appID,
		cloud: cloud,
		keys:  &jwt.KeySet{URL: keysURL, Adapter: "teams", HTTP: httpClient, Now: now},
		now:   now,
	}
}

// verify checks the bearer token of an inbound activity: its RS256
// signature against Bot Framework's keys, that the key is endorsed for the
// activity's channel, its issuer, its audience (the app), its lifetime, and
// that it was issued for the activity's service URL. A bad token gives an
// error wrapping chat.ErrUnauthorized; not being able to fetch the keys does
// not.
//
// See https://learn.microsoft.com/azure/bot-service/rest-api/bot-framework-rest-connector-authentication#connector-to-bot
func (v *tokenVerifier) verify(ctx context.Context, authorization, serviceURL, channelID string) error {
	raw, ok := strings.CutPrefix(authorization, "Bearer ")
	if !ok || raw == "" {
		return fmt.Errorf("%w: no bearer token", chat.ErrUnauthorized)
	}
	var claims struct {
		Iss        string       `json:"iss"`
		Aud        jwt.Audience `json:"aud"`
		Exp        int64        `json:"exp"`
		Nbf        int64        `json:"nbf"`
		ServiceURL string       `json:"serviceurl"`
	}
	key, err := jwt.Verify(ctx, raw, v.keys, &claims)
	if err != nil {
		return err
	}
	switch {
	case channelID != "" && !slices.Contains(key.Endorsements, channelID):
		return fmt.Errorf("%w: signing key is not endorsed for channel %q", chat.ErrUnauthorized, channelID)
	case claims.Iss != v.cloud.TokenIssuer:
		return fmt.Errorf("%w: token issuer %q", chat.ErrUnauthorized, claims.Iss)
	case !slices.ContainsFunc(claims.Aud, v.isAudience):
		return fmt.Errorf("%w: token audience %q", chat.ErrUnauthorized, claims.Aud)
	case serviceURL != "" && normalizeServiceURL(claims.ServiceURL) != normalizeServiceURL(serviceURL):
		return fmt.Errorf("%w: token issued for service URL %q, not %q", chat.ErrUnauthorized, claims.ServiceURL, serviceURL)
	}
	return jwt.CheckLifetime(v.now(), claims.Exp, claims.Nbf)
}

func (v *tokenVerifier) isAudience(aud string) bool {
	return aud == v.appID || aud == "api://botid-"+v.appID || aud == "api://"+v.appID
}

// normalizeServiceURL compares service URLs without case or a trailing
// slash.
func normalizeServiceURL(s string) string {
	return strings.ToLower(strings.TrimRight(s, "/"))
}
