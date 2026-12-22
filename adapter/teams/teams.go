// Package teams connects a chat.Chat to Microsoft Teams through the Bot
// Framework.
//
// The Adapter receives Bot Framework activities as an http.Handler, checks
// the JSON Web Token Microsoft signs each one with, and posts through the
// Bot Connector API with a token for the bot's Microsoft Entra app.
//
//	bot, err := chat.New(ctx, chat.Config{
//		UserName: "mybot",
//		Adapters: []chat.Adapter{teams.New(teams.Config{
//			AppID:       os.Getenv("TEAMS_APP_ID"),
//			AppPassword: os.Getenv("TEAMS_APP_PASSWORD"),
//			AppTenantID: os.Getenv("TEAMS_APP_TENANT_ID"),
//		})},
//		State: redis.New(client, redis.Options{}),
//	})
//	http.Handle("/api/messages", bot.Webhook("teams"))
package teams

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/markdown"
)

// Config configures an Adapter.
type Config struct {
	// AppID is the bot's Microsoft app (client) ID. Required.
	AppID string

	// AppPassword is the app's client secret, used to get tokens for
	// outbound calls unless Token is set.
	AppPassword string

	// AppTenantID is the app's tenant, for single-tenant apps. Empty means a
	// multi-tenant app, whose tokens come from the Bot Framework tenant.
	AppTenantID string

	// Token, if set, returns an access token for scope, issued by tenantID
	// or the app's tenant when it is empty. It replaces AppPassword, for apps
	// that authenticate with a managed identity or federated credentials.
	Token func(ctx context.Context, scope, tenantID string) (string, error)

	// VerifyRequest, if set, replaces Bot Framework token verification, for
	// apps behind a proxy that verifies requests itself. It gets the request
	// and its body and returns an error to reject it.
	VerifyRequest func(r *http.Request, body []byte) error

	// UserName is the bot's name. Empty means "bot".
	UserName string

	// APIURL, if set, sends every outbound call to this Bot Connector URL
	// instead of the service URL of each conversation, for a gateway or an
	// emulator.
	APIURL string

	// Cloud holds the Microsoft endpoints. The zero value means PublicCloud.
	Cloud Cloud

	// DialogOpenTimeout is how long a dialog button waits for its handler
	// to call OpenModal. Zero means 5 seconds.
	DialogOpenTimeout time.Duration

	// HTTPClient makes the adapter's HTTP requests. Nil means a client with
	// a 30 second timeout.
	HTTPClient *http.Client

	// Emoji translates reactions and emoji placeholders. Nil means the
	// well-known emoji.
	Emoji *chat.EmojiResolver
}

// Cloud holds the Microsoft endpoints of one cloud.
type Cloud struct {
	// LoginEndpoint is the Microsoft Entra login host.
	LoginEndpoint string
	// LoginTenant issues the tokens of multi-tenant apps.
	LoginTenant string
	// BotScope is the scope of Bot Connector tokens.
	BotScope string
	// OpenIDMetadataURL describes the keys Bot Framework signs with.
	OpenIDMetadataURL string
	// TokenIssuer is the issuer of inbound Bot Framework tokens.
	TokenIssuer string
	// ServiceURL is the global Bot Connector endpoint, for a proactive
	// message to a user whose own service URL is not known. Empty means
	// there is none, and the service URL must be given.
	//
	// See https://learn.microsoft.com/en-us/microsoftteams/platform/bots/how-to/conversations/send-proactive-messages
	ServiceURL string
}

// The Microsoft clouds.
var (
	PublicCloud = Cloud{
		LoginEndpoint:     "https://login.microsoftonline.com",
		LoginTenant:       "botframework.com",
		BotScope:          "https://api.botframework.com/.default",
		OpenIDMetadataURL: "https://login.botframework.com/v1/.well-known/openidconfiguration",
		TokenIssuer:       "https://api.botframework.com",
		ServiceURL:        "https://smba.trafficmanager.net/teams",
	}
	// GCCCloud is Microsoft 365 Government Community Cloud, which signs in
	// on the public cloud but has its own Bot Connector.
	GCCCloud = Cloud{
		LoginEndpoint:     "https://login.microsoftonline.com",
		LoginTenant:       "botframework.com",
		BotScope:          "https://api.botframework.com/.default",
		OpenIDMetadataURL: "https://login.botframework.com/v1/.well-known/openidconfiguration",
		TokenIssuer:       "https://api.botframework.com",
		ServiceURL:        "https://smba.infra.gcc.teams.microsoft.com/teams",
	}
	// USGovCloud is GCC High.
	USGovCloud = Cloud{
		LoginEndpoint:     "https://login.microsoftonline.us",
		LoginTenant:       "MicrosoftServices.onmicrosoft.us",
		BotScope:          "https://api.botframework.us/.default",
		OpenIDMetadataURL: "https://login.botframework.azure.us/v1/.well-known/openidconfiguration",
		TokenIssuer:       "https://api.botframework.us",
		ServiceURL:        "https://smba.infra.gov.teams.microsoft.us/teams",
	}
	// USGovDoDCloud is the US Department of Defense cloud.
	USGovDoDCloud = Cloud{
		LoginEndpoint:     "https://login.microsoftonline.us",
		LoginTenant:       "MicrosoftServices.onmicrosoft.us",
		BotScope:          "https://api.botframework.us/.default",
		OpenIDMetadataURL: "https://login.botframework.azure.us/v1/.well-known/openidconfiguration",
		TokenIssuer:       "https://api.botframework.us",
		ServiceURL:        "https://smba.infra.dod.teams.microsoft.us/teams",
	}
	ChinaCloud = Cloud{
		LoginEndpoint:     "https://login.partner.microsoftonline.cn",
		LoginTenant:       "microsoftservices.partner.onmschina.cn",
		BotScope:          "https://api.botframework.azure.cn/.default",
		OpenIDMetadataURL: "https://login.botframework.azure.cn/v1/.well-known/openidconfiguration",
		TokenIssuer:       "https://api.botframework.azure.cn",
	}
)

// Adapter is the Teams chat.Adapter. Create one with New.
type Adapter struct {
	cfg      Config
	cloud    Cloud
	http     *http.Client
	emoji    *chat.EmojiResolver
	tokens   *tokenSource
	verifier *tokenVerifier

	mu       sync.RWMutex
	host     chat.Host
	userName string

	// dialogs holds the dialog buttons waiting for their handler to call
	// OpenModal, by trigger ID.
	dialogs sync.Map // string -> chan openedDialog

	searches searchThrottle

	// now is the clock for token checks and stream pacing, and sleep waits
	// for a stream's next request; tests replace them.
	now   func() time.Time
	sleep func(ctx context.Context, d time.Duration) error
}

var (
	_ chat.Adapter       = (*Adapter)(nil)
	_ chat.Streamer      = (*Adapter)(nil)
	_ chat.DMOpener      = (*Adapter)(nil)
	_ chat.DMChecker     = (*Adapter)(nil)
	_ chat.ModalOpener   = (*Adapter)(nil)
	_ chat.ChannelPoster = (*Adapter)(nil)

	_ chat.AttachmentRehydrater = (*Adapter)(nil)
)

// New returns a Teams adapter. Errors in cfg are reported by Initialize.
func New(cfg Config) *Adapter {
	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	cloud := cfg.Cloud
	if cloud == (Cloud{}) {
		cloud = PublicCloud
	}
	a := &Adapter{
		cfg:      cfg,
		cloud:    cloud,
		http:     httpClient,
		emoji:    cfg.Emoji,
		userName: cfg.UserName,
		now:      time.Now,
		sleep:    sleep,
	}
	if a.emoji == nil {
		a.emoji = chat.NewEmojiResolver(nil)
	}
	a.tokens = newTokenSource(cfg, cloud, httpClient, func() time.Time { return a.now() })
	a.verifier = newTokenVerifier(cfg.AppID, cloud, httpClient, func() time.Time { return a.now() })
	return a
}

// Name returns "teams".
func (a *Adapter) Name() string { return "teams" }

// UserName returns the bot's name.
func (a *Adapter) UserName() string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.userName
}

// BotUserID returns the bot's Teams user ID, "28:" and its app ID.
func (a *Adapter) BotUserID() string { return botIDPrefix + a.cfg.AppID }

// Initialize checks the configuration and connects the adapter to host.
func (a *Adapter) Initialize(_ context.Context, host chat.Host) error {
	if a.cfg.AppID == "" {
		return errors.New("teams: Config.AppID is required")
	}
	if a.cfg.AppPassword == "" && a.cfg.Token == nil {
		return errors.New("teams: Config.AppPassword or Config.Token is required")
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.host = host
	if a.userName == "" {
		a.userName = "bot"
	}
	return nil
}

// ChannelID returns the thread's conversation without the message it
// replies to: the channel of a channel thread, or the chat itself.
func (a *Adapter) ChannelID(threadID string) (string, error) {
	id, err := DecodeThreadID(threadID)
	if err != nil {
		return "", err
	}
	id.ConversationID = baseConversationID(id.ConversationID)
	return id.String(), nil
}

// IsDM reports whether the thread is a one-to-one chat with the bot.
func (a *Adapter) IsDM(threadID string) bool {
	id, err := DecodeThreadID(threadID)
	return err == nil && id.isPersonal()
}

// RenderMarkdown renders Markdown as Teams shows it.
func (a *Adapter) RenderMarkdown(root *markdown.Root) string { return renderMarkdown(root) }

// ThreadID identifies a Teams conversation, and in a channel the thread a
// message starts. Its string form is
// "teams:{base64url conversation ID}:{base64url service URL}", with
// ":{conversation type}" added when the type can't be told from the ID.
type ThreadID struct {
	// ConversationID is the Bot Framework conversation ID. A channel
	// thread's ends in ";messageid=" and the ID of its first message.
	ConversationID string
	// ServiceURL is the Bot Connector endpoint the conversation lives on.
	ServiceURL string
	// ConversationType is "personal", "groupChat", "channel" or empty.
	ConversationType string
}

// Conversation types.
const (
	Personal  = "personal"
	GroupChat = "groupChat"
	Channel   = "channel"
)

// String encodes the thread ID.
func (t ThreadID) String() string {
	s := "teams:" + base64.RawURLEncoding.EncodeToString([]byte(t.ConversationID)) +
		":" + base64.RawURLEncoding.EncodeToString([]byte(t.ServiceURL))
	// The type is kept only when the conversation ID would suggest another.
	legacyDM := !strings.HasPrefix(t.ConversationID, "19:")
	legacyChannel := strings.HasSuffix(baseConversationID(t.ConversationID), "@thread.tacv2")
	dm := t.ConversationType == Personal
	if t.ConversationType != "" && (dm != legacyDM || !dm && (t.ConversationType == Channel) != legacyChannel) {
		s += ":" + t.ConversationType
	}
	return s
}

// DecodeThreadID parses a thread ID made by ThreadID.String.
func DecodeThreadID(threadID string) (ThreadID, error) {
	parts := strings.Split(threadID, ":")
	if (len(parts) != 3 && len(parts) != 4) || parts[0] != "teams" {
		return ThreadID{}, fmt.Errorf("%w: %q", chat.ErrInvalidThreadID, threadID)
	}
	conv, err1 := decodeBase64URL(parts[1])
	svc, err2 := decodeBase64URL(parts[2])
	if err := errors.Join(err1, err2); err != nil {
		return ThreadID{}, fmt.Errorf("%w: %q: %v", chat.ErrInvalidThreadID, threadID, err)
	}
	id := ThreadID{ConversationID: conv, ServiceURL: svc}
	if len(parts) == 4 {
		switch parts[3] {
		case Personal, GroupChat, Channel:
			id.ConversationType = parts[3]
		default:
			return ThreadID{}, fmt.Errorf("%w: conversation type %q", chat.ErrInvalidThreadID, parts[3])
		}
	}
	return id, nil
}

// isPersonal reports whether the conversation is a one-to-one chat. Without
// a type, Teams' personal conversation IDs are the ones not starting "19:".
func (t ThreadID) isPersonal() bool {
	if t.ConversationType != "" {
		return t.ConversationType == Personal
	}
	return !strings.HasPrefix(t.ConversationID, "19:")
}

// isChannel reports whether the conversation is a team channel.
func (t ThreadID) isChannel() bool {
	if t.ConversationType != "" {
		return t.ConversationType == Channel
	}
	return strings.HasSuffix(baseConversationID(t.ConversationID), "@thread.tacv2")
}

// baseConversationID strips the ";messageid=…" of a channel thread.
func baseConversationID(id string) string {
	base, _, _ := strings.Cut(id, ";messageid=")
	return base
}

// decodeBase64URL accepts base64url with or without padding, as Node's
// Buffer does.
func decodeBase64URL(s string) (string, error) {
	b, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(s, "="))
	return string(b), err
}

// botIDPrefix starts the Teams user ID of every bot.
const botIDPrefix = "28:"

func (a *Adapter) hostOf() (chat.Host, error) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	if a.host == nil {
		return nil, errors.New("teams: adapter is not initialized")
	}
	return a.host, nil
}

// isBot reports whether an account ID is this bot: "28:{app ID}" or the
// bare app ID, compared without case, since GUID casing varies.
func (a *Adapter) isBot(accountID string) bool {
	appID := strings.ToLower(a.cfg.AppID)
	id := strings.ToLower(accountID)
	return appID != "" && (id == appID || strings.HasSuffix(id, ":"+appID))
}

// sleep waits for d, or until ctx is done.
func sleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
