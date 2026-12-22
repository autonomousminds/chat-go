// Package twilio connects a chat.Chat to SMS, MMS, RCS and WhatsApp
// through Twilio's Programmable Messaging.
//
// The Adapter receives Twilio's message webhooks as an http.Handler,
// checking the X-Twilio-Signature of each, and sends through the Messages
// API. A thread is a conversation between one of the bot's senders (a phone
// number, a Messaging Service, an RCS agent or a WhatsApp number) and one
// user.
//
//	bot, err := chat.New(ctx, chat.Config{
//		UserName: "mybot",
//		Adapters: []chat.Adapter{twilio.New(twilio.Config{
//			AccountSID:  os.Getenv("TWILIO_ACCOUNT_SID"),
//			AuthToken:   os.Getenv("TWILIO_AUTH_TOKEN"),
//			PhoneNumber: os.Getenv("TWILIO_PHONE_NUMBER"),
//			WebhookURL:  "https://bot.example.com/webhooks/twilio",
//		})},
//		State: redis.New(client, redis.Options{}),
//	})
//	http.Handle("/webhooks/twilio", bot.Webhook("twilio"))
//
// Messages cannot be edited and have no reactions. Cards become RCS rich
// cards through Twilio's Content API when the sender can send RCS, and text
// otherwise.
package twilio

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"iter"
	"net/http"
	"strings"
	"sync"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/internal/poststream"
	"github.com/autonomousminds/chat-go/markdown"
)

// Config configures an Adapter.
type Config struct {
	// AccountSID is the Twilio account SID, "AC…". Required.
	AccountSID string

	// AuthToken is the account's auth token, which signs webhooks and
	// authenticates API calls. Required.
	AuthToken string

	// PhoneNumber is the number new conversations are sent from, in E.164
	// form ("+15550000001") or with a channel prefix ("whatsapp:+1…").
	PhoneNumber string

	// MessagingServiceSID, "MG…", sends through a Messaging Service, which
	// picks the sender. Used for new conversations when PhoneNumber is
	// empty.
	MessagingServiceSID string

	// RCSSenderID is the RCS agent ID. Used for new conversations when
	// PhoneNumber and MessagingServiceSID are empty, and for RCS typing
	// indicators on Messaging Service threads.
	RCSSenderID string

	// StatusCallbackURL, if set, receives Twilio's delivery status
	// callbacks for messages the bot sends.
	StatusCallbackURL string

	// WebhookURL is the public URL Twilio posts webhooks to, which Twilio
	// signs. Empty means the URL is rebuilt from the request, which is right
	// unless a proxy changes the scheme, host or path.
	WebhookURL string

	// VerifyRequest, if set, replaces signature verification, for apps that
	// verify requests themselves. It gets the request and its body and
	// returns an error to reject it.
	VerifyRequest func(r *http.Request, body []byte) error

	// UserName is the bot's name. Empty means "bot".
	UserName string

	// APIURL, MessagingAPIURL and ContentAPIURL replace
	// https://api.twilio.com, https://messaging.twilio.com and
	// https://content.twilio.com, for tests and proxies.
	APIURL          string
	MessagingAPIURL string
	ContentAPIURL   string

	// HTTPClient makes the adapter's HTTP requests. Nil means a client with
	// a 30 second timeout.
	HTTPClient *http.Client

	// Emoji translates emoji placeholders. Nil means the well-known emoji.
	Emoji *chat.EmojiResolver
}

// Adapter is the Twilio chat.Adapter. Create one with New.
type Adapter struct {
	cfg      Config
	api      string // the REST API base URL
	http     *http.Client
	emoji    *chat.EmojiResolver
	contents *contentCache

	mu       sync.RWMutex
	host     chat.Host
	userName string

	// now is the clock for synthetic message IDs; tests replace it.
	now func() time.Time
}

var (
	_ chat.Adapter              = (*Adapter)(nil)
	_ chat.TraitsReporter       = (*Adapter)(nil)
	_ chat.DMOpener             = (*Adapter)(nil)
	_ chat.DMChecker            = (*Adapter)(nil)
	_ chat.MessageFetcher       = (*Adapter)(nil)
	_ chat.UserFetcher          = (*Adapter)(nil)
	_ chat.AttachmentRehydrater = (*Adapter)(nil)
	_ chat.Streamer             = (*Adapter)(nil)
)

// New returns a Twilio adapter. Errors in cfg are reported by Initialize.
func New(cfg Config) *Adapter {
	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	emoji := cfg.Emoji
	if emoji == nil {
		emoji = chat.NewEmojiResolver(nil)
	}
	return &Adapter{
		cfg:      cfg,
		api:      baseURL(cfg.APIURL, "https://api.twilio.com"),
		http:     httpClient,
		emoji:    emoji,
		contents: newContentCache(),
		userName: cfg.UserName,
		now:      time.Now,
	}
}

// Name returns "twilio".
func (a *Adapter) Name() string { return "twilio" }

// UserName returns the bot's name.
func (a *Adapter) UserName() string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.userName
}

// BotUserID returns the configured phone number, or "" when the bot sends
// through a Messaging Service or RCS agent only.
func (a *Adapter) BotUserID() string { return a.cfg.PhoneNumber }

// Traits reports that the Chat must record each thread's history, which
// lets typing indicators find the user's latest message.
func (a *Adapter) Traits() chat.Traits {
	return chat.Traits{PersistThreadHistory: true}
}

// Initialize checks the configuration and connects the adapter to host.
func (a *Adapter) Initialize(_ context.Context, host chat.Host) error {
	if a.cfg.AccountSID == "" || a.cfg.AuthToken == "" {
		return errors.New("twilio: Config.AccountSID and Config.AuthToken are required")
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.host = host
	if a.userName == "" {
		a.userName = "bot"
	}
	return nil
}

// ChannelID returns threadID: a conversation is its own channel.
func (a *Adapter) ChannelID(threadID string) (string, error) {
	if _, err := DecodeThreadID(threadID); err != nil {
		return "", err
	}
	return threadID, nil
}

// IsDM reports true for every Twilio thread: each is one user.
func (a *Adapter) IsDM(threadID string) bool { return strings.HasPrefix(threadID, "twilio:") }

// RenderMarkdown renders Markdown as message text: standard Markdown, with
// tables as monospace blocks. PostMessage uses WhatsApp's markup instead on
// WhatsApp threads.
func (a *Adapter) RenderMarkdown(root *markdown.Root) string { return RenderMarkdown(root) }

// OpenDM returns the thread ID of a conversation with a user, an E.164
// phone number or a "whatsapp:" or "rcs:" address, from the configured
// PhoneNumber, else MessagingServiceSID, else RCSSenderID. An "rcs:" address
// is reached from the MessagingServiceSID or RCSSenderID first, as inbound RCS
// is. Between a phone number and a "whatsapp:" address the conversation is on
// WhatsApp.
func (a *Adapter) OpenDM(_ context.Context, userID string) (string, error) {
	rcsSender := ""
	if a.cfg.RCSSenderID != "" {
		rcsSender = rcsAddress(a.cfg.RCSSenderID)
	}
	sender := cmp.Or(a.cfg.PhoneNumber, a.cfg.MessagingServiceSID, rcsSender)
	if IsRCSAddress(userID) {
		sender = cmp.Or(a.cfg.MessagingServiceSID, rcsSender, a.cfg.PhoneNumber)
	}
	if sender == "" {
		return "", errors.New("twilio: OpenDM needs Config.PhoneNumber, MessagingServiceSID or RCSSenderID")
	}
	if userID == "" {
		return "", fmt.Errorf("twilio: empty user ID: %w", chat.ErrInvalidThreadID)
	}
	// Twilio refuses a message between two channels, and an inbound WhatsApp
	// message has the prefix on both addresses.
	switch {
	case IsWhatsAppAddress(userID) && strings.HasPrefix(sender, "+"):
		sender = whatsappPrefix + sender
	case IsWhatsAppAddress(sender) && strings.HasPrefix(userID, "+"):
		userID = whatsappPrefix + userID
	}
	return ThreadID{Sender: sender, Recipient: userID}.String(), nil
}

// FetchThread describes the conversation from its ID.
func (a *Adapter) FetchThread(_ context.Context, threadID string) (*chat.ThreadInfo, error) {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return nil, err
	}
	return &chat.ThreadInfo{
		ID:          threadID,
		ChannelID:   threadID,
		ChannelName: t.Sender,
		Visibility:  chat.VisibilityPrivate,
		IsDM:        true,
		Metadata:    map[string]any{"sender": t.Sender, "recipient": t.Recipient},
	}, nil
}

// FetchUser describes a user by their address; Twilio knows nothing more.
func (a *Adapter) FetchUser(_ context.Context, userID string) (*chat.UserInfo, error) {
	return &chat.UserInfo{UserID: userID, UserName: userID, FullName: userID}, nil
}

// Stream implements chat.Streamer. It sends a streamed reply once it is
// complete, as one or more messages: sent messages cannot be edited as text
// arrives. When the stream fails or the turn is stopped, the text that had
// arrived is sent and the SentMessage is returned with the error.
func (a *Adapter) Stream(ctx context.Context, threadID string, chunks iter.Seq2[chat.StreamChunk, error], _ chat.StreamOptions) (*chat.SentMessage, error) {
	return poststream.Post(ctx, threadID, chunks, a.PostMessage)
}

// EditMessage returns an error wrapping chat.ErrNotSupported: sent
// messages cannot be edited.
func (a *Adapter) EditMessage(context.Context, string, string, chat.PostableMessage) (*chat.SentMessage, error) {
	return nil, chat.NotSupported("twilio", "editing messages")
}

// AddReaction returns an error wrapping chat.ErrNotSupported.
func (a *Adapter) AddReaction(context.Context, string, string, chat.Emoji) error {
	return chat.NotSupported("twilio", "reactions")
}

// RemoveReaction returns an error wrapping chat.ErrNotSupported.
func (a *Adapter) RemoveReaction(context.Context, string, string, chat.Emoji) error {
	return chat.NotSupported("twilio", "reactions")
}

// ThreadID identifies a conversation: the bot's sender and the user. Its
// string form is "twilio:{sender}:{recipient}", each part escaped as
// JavaScript's encodeURIComponent does, as in the TypeScript SDK.
type ThreadID struct {
	// Sender is the bot's side: a phone number, "whatsapp:…" or "rcs:…"
	// address, or Messaging Service SID ("MG…").
	Sender string
	// Recipient is the user's address.
	Recipient string
}

// String encodes the thread ID.
func (t ThreadID) String() string {
	return "twilio:" + encodeURIComponent(t.Sender) + ":" + encodeURIComponent(t.Recipient)
}

// isWhatsApp reports whether the conversation is on WhatsApp.
func (t ThreadID) isWhatsApp() bool {
	return IsWhatsAppAddress(t.Sender) || IsWhatsAppAddress(t.Recipient)
}

// DecodeThreadID decodes a thread ID made by ThreadID.String.
func DecodeThreadID(id string) (ThreadID, error) {
	parts := strings.Split(id, ":")
	if len(parts) != 3 || parts[0] != "twilio" || parts[1] == "" || parts[2] == "" {
		return ThreadID{}, fmt.Errorf("twilio: %q: %w", id, chat.ErrInvalidThreadID)
	}
	sender, err1 := decodeURIComponent(parts[1])
	recipient, err2 := decodeURIComponent(parts[2])
	if err := errors.Join(err1, err2); err != nil {
		return ThreadID{}, fmt.Errorf("twilio: %q: %w: %w", id, chat.ErrInvalidThreadID, err)
	}
	return ThreadID{Sender: sender, Recipient: recipient}, nil
}

// Address prefixes of Twilio's channels.
const (
	rcsPrefix      = "rcs:"
	whatsappPrefix = "whatsapp:"
)

// IsRCSAddress reports whether address is an RCS address, "rcs:…".
func IsRCSAddress(address string) bool { return strings.HasPrefix(address, rcsPrefix) }

// IsWhatsAppAddress reports whether address is a WhatsApp address,
// "whatsapp:…".
func IsWhatsAppAddress(address string) bool { return strings.HasPrefix(address, whatsappPrefix) }

// canSendRCS reports whether a sender can send RCS: a Messaging Service
// (which may hold an RCS sender) or an RCS agent.
func canSendRCS(sender string) bool { return isMessagingService(sender) || IsRCSAddress(sender) }

func isMessagingService(sender string) bool { return strings.HasPrefix(sender, "MG") }

// rcsAddress adds the "rcs:" prefix to an RCS agent ID.
func rcsAddress(senderID string) string {
	if IsRCSAddress(senderID) {
		return senderID
	}
	return rcsPrefix + senderID
}

// Channel is the messaging channel of a webhook: "rcs", "sms", "whatsapp"
// or "" when it can't be told.
type Channel string

// The channels.
const (
	ChannelRCS      Channel = "rcs"
	ChannelSMS      Channel = "sms"
	ChannelWhatsApp Channel = "whatsapp"
)

// channelOf infers the channel of a webhook from its ChannelMetadata type,
// or else from the address prefixes.
func channelOf(metadataType string, addresses ...string) Channel {
	switch strings.ToLower(metadataType) {
	case "rcs":
		return ChannelRCS
	case "sms", "mms":
		return ChannelSMS
	case "whatsapp":
		return ChannelWhatsApp
	}
	for _, addr := range addresses {
		switch {
		case IsRCSAddress(addr):
			return ChannelRCS
		case IsWhatsAppAddress(addr):
			return ChannelWhatsApp
		}
	}
	for _, addr := range addresses {
		if addr = strings.TrimPrefix(addr, "+"); addr != "" && addr[0] >= '0' && addr[0] <= '9' {
			return ChannelSMS
		}
	}
	return ""
}

// inboundSender returns the bot's side of the thread an inbound message
// belongs to. RCS messages arrive addressed to a phone number but are
// answered through the Messaging Service or RCS agent, so their thread is
// keyed by that sender.
func (a *Adapter) inboundSender(to, messagingServiceSID, metadataType string) string {
	if canSendRCS(to) || channelOf(metadataType, to) != ChannelRCS {
		return to
	}
	switch {
	case isMessagingService(messagingServiceSID):
		return messagingServiceSID
	case a.cfg.MessagingServiceSID != "":
		return a.cfg.MessagingServiceSID
	case a.cfg.RCSSenderID != "":
		return rcsAddress(a.cfg.RCSSenderID)
	}
	return to
}

func (a *Adapter) hostOf() (chat.Host, error) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	if a.host == nil {
		return nil, errNotInitialized
	}
	return a.host, nil
}

var errNotInitialized = errors.New("twilio: adapter is not initialized")

// encodeURIComponent escapes s as JavaScript's encodeURIComponent does.
func encodeURIComponent(s string) string {
	const hex = "0123456789ABCDEF"
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9' || strings.IndexByte("-_.!~*'()", c) >= 0 {
			b.WriteByte(c)
			continue
		}
		b.WriteByte('%')
		b.WriteByte(hex[c>>4])
		b.WriteByte(hex[c&15])
	}
	return b.String()
}

// decodeURIComponent undoes encodeURIComponent.
func decodeURIComponent(s string) (string, error) {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] != '%' {
			b.WriteByte(s[i])
			continue
		}
		if i+2 >= len(s) {
			return "", fmt.Errorf("bad escape in %q", s)
		}
		hi, ok1 := unhex(s[i+1])
		lo, ok2 := unhex(s[i+2])
		if !ok1 || !ok2 {
			return "", fmt.Errorf("bad escape in %q", s)
		}
		b.WriteByte(hi<<4 | lo)
		i += 2
	}
	return b.String(), nil
}

func unhex(c byte) (byte, bool) {
	switch {
	case '0' <= c && c <= '9':
		return c - '0', true
	case 'a' <= c && c <= 'f':
		return c - 'a' + 10, true
	case 'A' <= c && c <= 'F':
		return c - 'A' + 10, true
	}
	return 0, false
}

func baseURL(configured, fallback string) string {
	if configured == "" {
		return fallback
	}
	return strings.TrimSuffix(configured, "/")
}
