package slack

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/internal/insist"
	"github.com/autonomousminds/chat-go/internal/secret"
)

// An Installation is the app's install in one workspace or, for an
// org-wide install, one Enterprise Grid organization.
type Installation struct {
	BotToken            string `json:"botToken"`
	BotUserID           string `json:"botUserId,omitempty"`
	TeamName            string `json:"teamName,omitempty"`
	EnterpriseID        string `json:"enterpriseId,omitempty"`
	IsEnterpriseInstall bool   `json:"isEnterpriseInstall,omitempty"`
}

// An InstallationStore finds installations, for apps in many workspaces.
// Implement it to keep tokens in your own database.
type InstallationStore interface {
	// Installation returns the installation for a team ID or, when
	// enterprise is true, an Enterprise Grid ID. It returns nil and no
	// error when there is none.
	Installation(ctx context.Context, id string, enterprise bool) (*Installation, error)
}

// SetInstallation saves an installation in the Chat's state store, keyed
// by team ID (or enterprise ID for an org-wide install), encrypting its
// token when Config.EncryptionKey is set.
func (a *Adapter) SetInstallation(ctx context.Context, id string, inst Installation) error {
	host, err := a.hostOf()
	if err != nil {
		return err
	}
	var value any = inst
	if a.key != nil {
		sealed, err := secret.Seal(inst.BotToken, a.key)
		if err != nil {
			return err
		}
		value = struct {
			Installation
			BotToken secret.Sealed `json:"botToken"`
		}{inst, sealed}
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	// The platform gives the token only once.
	retrying := func(err error) {
		host.Logger().WarnContext(ctx, "slack: trying to save an installation again", "error", err)
	}
	_, err = insist.On(ctx, retrying, func() (struct{}, error) {
		return struct{}{}, host.State().Set(ctx, a.installationKey(id), raw, 0)
	})
	return err
}

// DeleteInstallation removes an installation from the Chat's state store.
func (a *Adapter) DeleteInstallation(ctx context.Context, id string) error {
	host, err := a.hostOf()
	if err != nil {
		return err
	}
	return host.State().Delete(ctx, a.installationKey(id))
}

// Installation implements InstallationStore with the Chat's state store.
func (a *Adapter) Installation(ctx context.Context, id string, _ bool) (*Installation, error) {
	host, err := a.hostOf()
	if err != nil {
		return nil, err
	}
	raw, err := host.State().Get(ctx, a.installationKey(id))
	if err != nil || raw == nil {
		return nil, err
	}
	var stored struct {
		Installation
		BotToken json.RawMessage `json:"botToken"`
	}
	if err := json.Unmarshal(raw, &stored); err != nil {
		return nil, fmt.Errorf("slack: decoding installation %s: %w", id, err)
	}
	inst := stored.Installation
	if secret.IsSealed(stored.BotToken) {
		if a.key == nil {
			return nil, fmt.Errorf("slack: installation %s has an encrypted token and no EncryptionKey is set", id)
		}
		var sealed secret.Sealed
		if err := json.Unmarshal(stored.BotToken, &sealed); err != nil {
			return nil, err
		}
		if inst.BotToken, err = secret.Open(sealed, a.key); err != nil {
			return nil, fmt.Errorf("slack: installation %s: %w", id, err)
		}
		return &inst, nil
	}
	if err := json.Unmarshal(stored.BotToken, &inst.BotToken); err != nil {
		return nil, fmt.Errorf("slack: decoding installation %s: %w", id, err)
	}
	return &inst, nil
}

// OAuthResult is what HandleOAuthCallback installed.
type OAuthResult struct {
	// ID is the team ID, or the enterprise ID of an org-wide install: the
	// key the installation was saved under.
	ID           string
	Installation Installation
}

// HandleOAuthCallback completes Slack's OAuth flow: it exchanges the code
// in r's query for a bot token and saves the installation with
// SetInstallation. redirectURI must match the one the flow started with, if
// any; empty means r's redirect_uri query parameter.
//
// It does not check the state parameter. The caller must compare it with the
// one it gave the person who started the flow, or someone else could have
// their workspace installed in that person's name. The example shows how.
func (a *Adapter) HandleOAuthCallback(ctx context.Context, r *http.Request, redirectURI string) (*OAuthResult, error) {
	if a.cfg.ClientID == "" || a.cfg.ClientSecret == "" {
		return nil, errors.New("slack: ClientID and ClientSecret are required for OAuth")
	}
	q := r.URL.Query()
	code := q.Get("code")
	if code == "" {
		return nil, errors.New("slack: OAuth callback has no code")
	}
	if redirectURI == "" {
		redirectURI = q.Get("redirect_uri")
	}
	args := Args{"client_id": a.cfg.ClientID, "client_secret": a.cfg.ClientSecret, "code": code}
	if redirectURI != "" {
		args["redirect_uri"] = redirectURI
	}
	var resp struct {
		Response
		AccessToken         string `json:"access_token"`
		BotUserID           string `json:"bot_user_id"`
		IsEnterpriseInstall bool   `json:"is_enterprise_install"`
		Team                *struct{ ID, Name string }
		Enterprise          *struct{ ID, Name string }
	}
	// oauth.v2.access authenticates with the client secret, not a token.
	if err := a.client.call(ctx, "oauth.v2.access", args, &resp, ""); err != nil {
		return nil, err
	}
	inst := Installation{BotToken: resp.AccessToken, BotUserID: resp.BotUserID, IsEnterpriseInstall: resp.IsEnterpriseInstall}
	var id string
	if resp.Enterprise != nil {
		inst.EnterpriseID = resp.Enterprise.ID
		inst.TeamName = resp.Enterprise.Name
	}
	if resp.IsEnterpriseInstall {
		id = inst.EnterpriseID
	} else if resp.Team != nil {
		id = resp.Team.ID
		inst.TeamName = resp.Team.Name
	}
	if inst.BotToken == "" || id == "" {
		return nil, errors.New("slack: OAuth response has no access token or team")
	}
	if err := a.SetInstallation(ctx, id, inst); err != nil {
		return nil, err
	}
	return &OAuthResult{ID: id, Installation: inst}, nil
}

func (a *Adapter) installationKey(id string) string {
	prefix := a.cfg.InstallationKeyPrefix
	if prefix == "" {
		prefix = "slack:installation"
	}
	return prefix + ":" + id
}

// uninstalled delivers the app being removed from a workspace or, for an
// org-wide install, an organisation. The app deletes what it stored, with
// DeleteInstallation or in its own InstallationStore.
func (a *Adapter) uninstalled(ctx context.Context, host chat.Host, env *eventEnvelope) {
	teamID, enterpriseID, enterprise := env.installation()
	id := installationID(teamID, enterpriseID, enterprise)
	if id == "" {
		host.Logger().WarnContext(ctx, "slack: app_uninstalled names no workspace", "event", env.EventID)
		return
	}
	ctx = context.WithValue(ctx, workspaceKey{}, workspace{teamID: teamID, enterpriseID: enterpriseID, enterprise: enterprise})
	host.ProcessEvent(ctx, &chat.InstallationEvent{
		Adapter: a, Action: chat.Uninstalled, ID: env.EventID, ConversationID: id, TenantID: enterpriseID, Raw: env.raw,
	})
}

// installations returns the store that finds installations.
func (a *Adapter) installations() InstallationStore {
	if a.cfg.Installations != nil {
		return a.cfg.Installations
	}
	return a
}

// workspace is the Slack workspace a request came from, kept in its
// context so that every call in its handlers uses the right token.
type workspace struct {
	installationID string // team or enterprise ID the token was found under; "" with a BotToken
	teamID         string
	enterpriseID   string
	enterprise     bool // the installation is org-wide
	botUserID      string

	// contextTeamID is the workspace through which the app sees
	// contextChannel, the event's channel, when Slack named one.
	contextTeamID  string
	contextChannel string
}

type workspaceKey struct{}

func withWorkspace(ctx context.Context, w workspace, token string) context.Context {
	return WithToken(context.WithValue(ctx, workspaceKey{}, w), token)
}

// TeamFrom returns the team ID of the Slack workspace that the context's
// event came from, or that ForWorkspace acts for. It is the workspace of the
// app's installation, so for a message from a user of another workspace in a
// shared channel it is still the app's own. An event under an org-wide
// installation may name no team; EnterpriseFrom gives its organisation.
func TeamFrom(ctx context.Context) (string, bool) {
	w, ok := workspaceFrom(ctx)
	return w.teamID, ok && w.teamID != ""
}

// EnterpriseFrom returns the Enterprise Grid organisation ID of the
// context's event, or of ForEnterprise.
func EnterpriseFrom(ctx context.Context) (string, bool) {
	w, ok := workspaceFrom(ctx)
	return w.enterpriseID, ok && w.enterpriseID != ""
}

func workspaceFrom(ctx context.Context) (workspace, bool) {
	w, ok := ctx.Value(workspaceKey{}).(workspace)
	return w, ok
}

// ForWorkspace returns a context whose Slack calls act for the workspace
// with team ID teamID: they use its installation's token, and data the
// adapter caches, such as user names, is kept apart from other workspaces'.
// Use it to act outside an event, such as posting a scheduled message. It
// returns ErrNoInstallation when the app is not installed there. In an app
// with a single BotToken the token stays that one and only TeamFrom changes.
func (a *Adapter) ForWorkspace(ctx context.Context, teamID string) (context.Context, error) {
	return a.forInstallation(ctx, teamID, "", false)
}

// ForEnterprise is ForWorkspace for an org-wide installation in an
// Enterprise Grid organisation, by its enterprise ID.
func (a *Adapter) ForEnterprise(ctx context.Context, enterpriseID string) (context.Context, error) {
	return a.forInstallation(ctx, "", enterpriseID, true)
}

func (a *Adapter) forInstallation(ctx context.Context, teamID, enterpriseID string, enterprise bool) (context.Context, error) {
	wctx, ok, err := a.resolveWorkspace(ctx, teamID, enterpriseID, enterprise)
	if err != nil {
		return ctx, err
	}
	if !ok {
		return ctx, fmt.Errorf("slack: %s%s: %w", teamID, enterpriseID, ErrNoInstallation)
	}
	return wctx, nil
}

// resolveWorkspace finds the token for a request from teamID or, for an
// org-wide install, enterpriseID, and returns a context that carries it and
// the workspace's IDs. A single-workspace app keeps its BotToken, and the
// context carries the IDs alone. It reports false when the app has no
// installation for the workspace.
func (a *Adapter) resolveWorkspace(ctx context.Context, teamID, enterpriseID string, enterpriseInstall bool) (context.Context, bool, error) {
	if a.cfg.BotToken != "" {
		return context.WithValue(ctx, workspaceKey{}, workspace{teamID: teamID, enterpriseID: enterpriseID, enterprise: enterpriseInstall}), true, nil
	}
	id := installationID(teamID, enterpriseID, enterpriseInstall)
	if id == "" {
		return ctx, false, nil
	}
	inst, err := a.installations().Installation(ctx, id, enterpriseInstall)
	if err != nil {
		return ctx, false, fmt.Errorf("slack: finding installation %s: %w", id, err)
	}
	if inst == nil {
		return ctx, false, nil
	}
	w := workspace{installationID: id, teamID: teamID, enterpriseID: enterpriseID, enterprise: enterpriseInstall, botUserID: inst.BotUserID}
	return withWorkspace(ctx, w, inst.BotToken), true, nil
}

// installationID is the ID an installation is saved under.
func installationID(teamID, enterpriseID string, enterprise bool) string {
	if enterprise && enterpriseID != "" {
		return enterpriseID
	}
	return teamID
}
