package gchat

import (
	"cmp"
	"context"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/internal/jwt"
	"github.com/autonomousminds/chat-go/internal/retry"
)

// OAuth scopes. The bot's own calls use botScopes; calls made for
// ImpersonateUser use userScopes; Workspace Events calls use eventsScopes.
var (
	botScopes = []string{
		"https://www.googleapis.com/auth/chat.bot",
		"https://www.googleapis.com/auth/chat.messages.readonly",
		"https://www.googleapis.com/auth/chat.messages.reactions.create",
		"https://www.googleapis.com/auth/chat.messages.reactions",
		"https://www.googleapis.com/auth/chat.spaces.create",
	}
	userScopes = []string{
		"https://www.googleapis.com/auth/chat.spaces",
		"https://www.googleapis.com/auth/chat.spaces.create",
		"https://www.googleapis.com/auth/chat.messages.readonly",
	}
	eventsScopes = []string{
		"https://www.googleapis.com/auth/chat.spaces.readonly",
		"https://www.googleapis.com/auth/chat.messages.readonly",
	}
)

const defaultTokenURL = "https://oauth2.googleapis.com/token"

// tokenSource gets and caches access tokens, from Config.Token or by
// signing a JWT bearer grant with the service account's key.
type tokenSource struct {
	custom func(ctx context.Context, scopes []string, subject string) (string, error)
	http   *http.Client
	now    func() time.Time

	email    string
	key      *rsa.PrivateKey
	keyID    string
	tokenURL string

	// lock guards tokens. It is a channel, not a mutex, so that a caller
	// waiting while another gets a token can give up when its context ends.
	lock   chan struct{}
	tokens map[string]accessToken // by scopes and subject
}

func newTokenSource(cfg Config, httpClient *http.Client, now func() time.Time) *tokenSource {
	return &tokenSource{custom: cfg.Token, http: httpClient, now: now, lock: make(chan struct{}, 1), tokens: map[string]accessToken{}}
}

type accessToken struct {
	value   string
	expires time.Time
}

// load reads a service account key file.
func (s *tokenSource) load(credentials []byte) error {
	var key struct {
		ClientEmail  string `json:"client_email"`
		PrivateKey   string `json:"private_key"`
		PrivateKeyID string `json:"private_key_id"`
		TokenURI     string `json:"token_uri"`
	}
	if err := json.Unmarshal(credentials, &key); err != nil {
		return fmt.Errorf("gchat: Credentials is not a service account key file: %w", err)
	}
	if key.ClientEmail == "" || key.PrivateKey == "" {
		return errors.New("gchat: Credentials lacks client_email or private_key")
	}
	pk, err := jwt.ParsePrivateKey(key.PrivateKey)
	if err != nil {
		return fmt.Errorf("gchat: Credentials: %w", err)
	}
	s.email, s.key, s.keyID = key.ClientEmail, pk, key.PrivateKeyID
	s.tokenURL = cmp.Or(key.TokenURI, defaultTokenURL)
	return nil
}

// tokenRefreshMargin renews a token this long before it expires.
const tokenRefreshMargin = 5 * time.Minute

// token returns an access token for scopes, acting for subject when it is
// not "".
func (s *tokenSource) token(ctx context.Context, scopes []string, subject string) (string, error) {
	if s.custom != nil {
		t, err := s.custom(ctx, scopes, subject)
		if err != nil {
			return "", fmt.Errorf("gchat: getting a token: %w", err)
		}
		return t, nil
	}
	if s.key == nil {
		return "", errors.New("gchat: no credentials")
	}
	return retry.Token(ctx, func(ctx context.Context) (string, error) { return s.cached(ctx, scopes, subject) })
}

// cached returns the token kept for scopes and subject, or fetches one when it
// is about to expire.
func (s *tokenSource) cached(ctx context.Context, scopes []string, subject string) (string, error) {
	cacheKey := strings.Join(scopes, " ") + "|" + subject
	select {
	case s.lock <- struct{}{}:
		defer func() { <-s.lock }()
	case <-ctx.Done():
		return "", ctx.Err()
	}
	old := s.tokens[cacheKey]
	if s.now().Before(old.expires.Add(-tokenRefreshMargin)) {
		return old.value, nil
	}
	t, err := s.fetch(ctx, scopes, subject)
	if err != nil && s.now().Before(old.expires) {
		return old.value, nil // it is still good, and the next call tries again
	}
	if err != nil {
		return "", err
	}
	s.tokens[cacheKey] = t
	return t.value, nil
}

// fetch gets a new access token for scopes, acting for subject when it is not
// "".
func (s *tokenSource) fetch(ctx context.Context, scopes []string, subject string) (accessToken, error) {
	now := s.now()
	claims := map[string]any{
		"iss":   s.email,
		"scope": strings.Join(scopes, " "),
		"aud":   s.tokenURL,
		"iat":   now.Unix(),
		"exp":   now.Add(time.Hour).Unix(),
	}
	if subject != "" {
		claims["sub"] = subject
	}
	assertion, err := jwt.Sign(s.key, s.keyID, claims)
	if err != nil {
		return accessToken{}, fmt.Errorf("gchat: signing the token request: %w", err)
	}
	form := url.Values{"grant_type": {"urn:ietf:params:oauth:grant-type:jwt-bearer"}, "assertion": {assertion}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return accessToken{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := s.http.Do(req)
	if err != nil {
		return accessToken{}, &chat.PlatformError{Adapter: "gchat", Op: "token", Err: err}
	}
	defer resp.Body.Close()
	var body struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
		Error       string `json:"error"`
		Description string `json:"error_description"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&body); err != nil {
		return accessToken{}, &chat.PlatformError{Adapter: "gchat", Op: "token", StatusCode: resp.StatusCode, Err: err}
	}
	if resp.StatusCode != http.StatusOK || body.AccessToken == "" {
		return accessToken{}, &chat.PlatformError{Adapter: "gchat", Op: "token", Code: body.Error, StatusCode: resp.StatusCode, Err: errors.New(body.Description)}
	}
	return accessToken{value: body.AccessToken, expires: now.Add(time.Duration(body.ExpiresIn) * time.Second)}, nil
}

// Webhook token verification.
//
// Google Chat signs a webhook in one of two ways, by the app's
// "Authentication audience" setting: an OpenID Connect ID token from
// Google, with the endpoint URL as audience and the Chat (or add-on)
// service account as email; or a token the Chat service account signs
// itself, with the project number as audience. Pub/Sub signs pushes with
// an ID token for the subscription's service account.
//
// See https://developers.google.com/workspace/chat/verify-requests-from-chat
// and https://cloud.google.com/pubsub/docs/authenticate-push-subscriptions
const (
	chatServiceAccount = "chat@system.gserviceaccount.com"
	googleOIDCKeysURL  = "https://www.googleapis.com/oauth2/v3/certs"
	chatKeysURL        = "https://www.googleapis.com/service_accounts/v1/metadata/x509/" + chatServiceAccount
)

// addOnServiceAccount matches the service accounts that sign Workspace
// add-on webhooks. Every add-on project has one, so a match alone proves
// nothing: the configured account is compared exactly.
var addOnServiceAccount = regexp.MustCompile(`^service-\d+@gcp-sa-gsuiteaddons\.iam\.gserviceaccount\.com$`)

// idTokenClaims are the claims of a Google ID token.
type idTokenClaims struct {
	Iss           string       `json:"iss"`
	Aud           jwt.Audience `json:"aud"`
	Exp           int64        `json:"exp"`
	Nbf           int64        `json:"nbf"`
	Email         string       `json:"email"`
	EmailVerified bool         `json:"email_verified"`
}

// verifyWebhook verifies a direct webhook's bearer token: as an ID token
// for EndpointURL, then as a Chat token for ProjectNumber. An invalid token
// wraps chat.ErrUnauthorized; not being able to tell does not.
func (a *Adapter) verifyWebhook(ctx context.Context, r *http.Request) error {
	raw, err := bearerToken(r)
	if err != nil {
		return err
	}
	var errs []error
	if a.cfg.EndpointURL != "" {
		claims, err := a.verifyIDToken(ctx, raw, a.cfg.EndpointURL)
		if err == nil {
			if err = a.checkChatSender(claims); err == nil {
				return nil
			}
		}
		errs = append(errs, err)
	}
	if a.cfg.ProjectNumber != "" {
		var claims idTokenClaims
		_, err := jwt.Verify(ctx, raw, a.chatKeys, &claims)
		if err == nil {
			switch {
			case claims.Iss != chatServiceAccount:
				err = fmt.Errorf("%w: token issuer %q", chat.ErrUnauthorized, claims.Iss)
			case !slices.Contains(claims.Aud, a.cfg.ProjectNumber):
				err = fmt.Errorf("%w: token audience %q", chat.ErrUnauthorized, claims.Aud)
			default:
				err = jwt.CheckLifetime(a.now(), claims.Exp, claims.Nbf)
			}
		}
		if err == nil {
			return nil
		}
		errs = append(errs, err)
	}
	for _, err := range errs {
		if !errors.Is(err, chat.ErrUnauthorized) {
			return err // the keys that may have signed it are out of reach
		}
	}
	return errors.Join(errs...)
}

// verifyPush verifies a Pub/Sub push's ID token: its audience and that the
// subscription's service account sent it.
func (a *Adapter) verifyPush(ctx context.Context, r *http.Request) error {
	raw, err := bearerToken(r)
	if err != nil {
		return err
	}
	claims, err := a.verifyIDToken(ctx, raw, a.cfg.PubSubAudience)
	if err != nil {
		return err
	}
	switch {
	case !claims.EmailVerified || claims.Email == "":
		return fmt.Errorf("%w: push token has no verified email", chat.ErrUnauthorized)
	case a.cfg.PubSubServiceAccountEmail == "":
		return fmt.Errorf("%w: push from %s refused: PubSubServiceAccountEmail is not set", chat.ErrUnauthorized, claims.Email)
	case claims.Email != a.cfg.PubSubServiceAccountEmail:
		return fmt.Errorf("%w: push from %s, not %s", chat.ErrUnauthorized, claims.Email, a.cfg.PubSubServiceAccountEmail)
	}
	return nil
}

// verifyIDToken verifies a Google ID token for audience.
func (a *Adapter) verifyIDToken(ctx context.Context, raw, audience string) (*idTokenClaims, error) {
	var claims idTokenClaims
	if _, err := jwt.Verify(ctx, raw, a.oidcKeys, &claims); err != nil {
		return nil, err
	}
	switch {
	case claims.Iss != "accounts.google.com" && claims.Iss != "https://accounts.google.com":
		return nil, fmt.Errorf("%w: token issuer %q", chat.ErrUnauthorized, claims.Iss)
	case !slices.Contains(claims.Aud, audience):
		return nil, fmt.Errorf("%w: token audience %q", chat.ErrUnauthorized, claims.Aud)
	}
	if err := jwt.CheckLifetime(a.now(), claims.Exp, claims.Nbf); err != nil {
		return nil, err
	}
	return &claims, nil
}

// checkChatSender checks that an endpoint-URL token was issued to Google
// Chat, or to this app's own Workspace add-on account: anyone can have
// Google mint an ID token for a public URL.
func (a *Adapter) checkChatSender(c *idTokenClaims) error {
	switch {
	case !c.EmailVerified || c.Email == "":
		return fmt.Errorf("%w: token has no verified email", chat.ErrUnauthorized)
	case c.Email == chatServiceAccount:
		return nil
	case !addOnServiceAccount.MatchString(c.Email):
		return fmt.Errorf("%w: token from %s, not Google Chat", chat.ErrUnauthorized, c.Email)
	case a.cfg.WorkspaceAddOnServiceAccountEmail == "":
		return fmt.Errorf("%w: add-on token from %s refused: WorkspaceAddOnServiceAccountEmail is not set", chat.ErrUnauthorized, c.Email)
	case c.Email != a.cfg.WorkspaceAddOnServiceAccountEmail:
		return fmt.Errorf("%w: add-on token from %s, not %s", chat.ErrUnauthorized, c.Email, a.cfg.WorkspaceAddOnServiceAccountEmail)
	}
	return nil
}

func bearerToken(r *http.Request) (string, error) {
	raw, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || raw == "" {
		return "", fmt.Errorf("%w: no bearer token", chat.ErrUnauthorized)
	}
	return raw, nil
}
