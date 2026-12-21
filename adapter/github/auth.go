package github

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strconv"
	"time"

	"github.com/autonomousminds/chat-go/internal/jwt"
)

// token returns the credential for a request as installation inst: the
// personal access token, the token from Config.InstallationToken, or an
// App installation token, which is cached until shortly before it
// expires.
func (a *Adapter) token(ctx context.Context, inst int64) (string, error) {
	switch {
	case a.cfg.Token != "":
		return a.cfg.Token, nil
	case a.cfg.InstallationToken != nil:
		token, err := a.cfg.InstallationToken(ctx)
		if err != nil {
			return "", fmt.Errorf("github: installation token: %w", err)
		}
		if token == "" {
			return "", fmt.Errorf("github: InstallationToken returned an empty token")
		}
		return token, nil
	}
	if a.cfg.InstallationID != 0 {
		inst = a.cfg.InstallationID
	}
	if inst == 0 {
		return "", ErrNoInstallation
	}
	return a.installationToken(ctx, inst)
}

// installationTokenMargin is how long before it expires an installation
// token is replaced.
const installationTokenMargin = 5 * time.Minute

type installationToken struct {
	token   string
	expires time.Time
}

// installationToken returns an access token for an App installation.
//
// See https://docs.github.com/en/apps/creating-github-apps/authenticating-with-a-github-app/authenticating-as-a-github-app-installation
func (a *Adapter) installationToken(ctx context.Context, inst int64) (string, error) {
	a.tokensMu.Lock()
	defer a.tokensMu.Unlock()
	if t, ok := a.tokens[inst]; ok && a.now().Before(t.expires.Add(-installationTokenMargin)) {
		return t.token, nil
	}
	appJWT, err := a.appJWT()
	if err != nil {
		return "", err
	}
	var resp struct {
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	path := "/app/installations/" + strconv.FormatInt(inst, 10) + "/access_tokens"
	if _, err := a.send(ctx, "POST", path, "Bearer "+appJWT, nil, &resp); err != nil {
		return "", err
	}
	if resp.Token == "" {
		return "", fmt.Errorf("github: installation %d: no token in the response", inst)
	}
	a.tokens[inst] = installationToken{resp.Token, resp.ExpiresAt}
	return resp.Token, nil
}

// appJWT returns a token that authenticates as the App itself, valid for
// ten minutes (GitHub's limit), backdated a minute for clock drift.
//
// See https://docs.github.com/en/apps/creating-github-apps/authenticating-with-a-github-app/generating-a-json-web-token-jwt-for-a-github-app
func (a *Adapter) appJWT() (string, error) {
	now := a.now()
	return jwt.Sign(a.key, "", map[string]any{
		"iat": now.Add(-time.Minute).Unix(),
		"exp": now.Add(9 * time.Minute).Unix(),
		"iss": a.cfg.AppID,
	})
}

// detectBotUserID learns the bot's user ID, so that the bot can tell its
// own comments: from GET /user, which a personal access token answers, or
// else from the App's bot account, "{slug}[bot]". With Config.
// InstallationToken neither works, and the ID is learnt from the first
// comment the bot posts.
func (a *Adapter) detectBotUserID(ctx context.Context, inst int64) error {
	if a.botUserID.Load() != 0 || a.cfg.InstallationToken != nil {
		return nil
	}
	a.detectMu.Lock()
	defer a.detectMu.Unlock()
	if a.botUserID.Load() != 0 {
		return nil
	}
	var user User
	_, userErr := a.request(ctx, inst, "GET", "/user", nil, &user)
	if userErr == nil && user.ID != 0 {
		a.botUserID.Store(user.ID)
		return nil
	}
	if a.key == nil {
		return fmt.Errorf("github: detecting the bot's user ID: %w", userErr)
	}
	appJWT, err := a.appJWT()
	if err != nil {
		return err
	}
	var app struct {
		Slug string `json:"slug"`
	}
	if _, err := a.send(ctx, "GET", "/app", "Bearer "+appJWT, nil, &app); err != nil {
		return fmt.Errorf("github: detecting the bot's user ID: %w", err)
	}
	if _, err := a.request(ctx, inst, "GET", "/users/"+url.PathEscape(app.Slug+"[bot]"), nil, &user); err != nil {
		return fmt.Errorf("github: detecting the bot's user ID: %w", err)
	}
	a.botUserID.Store(user.ID)
	return nil
}

// learnBotUserID records the author of a comment the bot just posted as
// the bot, when its ID is not known yet.
func (a *Adapter) learnBotUserID(u *User) {
	if u != nil && u.ID != 0 {
		a.botUserID.CompareAndSwap(0, u.ID)
	}
}

// multiTenant reports whether the adapter is a GitHub App that learns each
// repository's installation from its webhooks.
func (a *Adapter) multiTenant() bool {
	return a.cfg.Token == "" && a.cfg.InstallationToken == nil && a.cfg.InstallationID == 0
}

func installationKey(owner, repo string) string { return "github:install:" + owner + "/" + repo }

// storeInstallation records which installation serves a repository, in
// multi-tenant mode.
func (a *Adapter) storeInstallation(ctx context.Context, owner, repo string, inst int64) error {
	if !a.multiTenant() {
		return nil
	}
	host, err := a.hostOrErr()
	if err != nil {
		return err
	}
	return host.State().Set(ctx, installationKey(owner, repo), json.RawMessage(strconv.FormatInt(inst, 10)), 0)
}

// Installation returns the App installation that serves a thread's
// repository: the configured one, the one learnt from the repository's
// webhooks, or 0 when there is none (with a personal access token, or for
// a repository that has sent no webhook).
func (a *Adapter) Installation(ctx context.Context, threadID string) (int64, error) {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return 0, err
	}
	return a.installation(ctx, t.Owner, t.Repo)
}

func (a *Adapter) installation(ctx context.Context, owner, repo string) (int64, error) {
	if !a.multiTenant() {
		return a.cfg.InstallationID, nil
	}
	host, err := a.hostOrErr()
	if err != nil {
		return 0, err
	}
	raw, err := host.State().Get(ctx, installationKey(owner, repo))
	if err != nil || raw == nil {
		return 0, err
	}
	var inst int64
	if err := json.Unmarshal(raw, &inst); err != nil {
		return 0, fmt.Errorf("github: installation of %s/%s: %w", owner, repo, err)
	}
	return inst, nil
}
