// Package outlook connects a chat.Chat to an Outlook mailbox of Microsoft 365,
// through Microsoft Graph, so that people can write to the bot by email or put
// it on copy.
//
// Each email conversation is a thread. Sync hands the emails that arrive in the
// inbox to the Chat. One to the bot alone counts as a mention of it, as does
// one whose text has "@name"; other emails reach the handlers of subscribed
// threads and of new messages. Posting answers the email being handled, to its
// sender, or with Config.ReplyAll to everyone on it. ReplyTo answers people of
// your choice.
//
//	ol := outlook.New(outlook.Config{
//		TenantID: tenant, ClientID: id, ClientSecret: secret,
//		Mailbox:  "agent@example.com",
//		ReplyAll: true,
//	})
//	bot, err := chat.New(ctx, chat.Config{UserName: "agent", Adapters: []chat.Adapter{ol}, State: store})
//	err = ol.Sync(ctx) // run every minute
//
// To hear of mail at once, serve bot.Webhook("outlook") at
// Config.NotificationURL and call Subscribe daily.
//
// The app needs the application permissions Mail.ReadWrite and Mail.Send.
// Granted in Entra ID they cover every mailbox of the organization; grant them
// with Exchange Online's role-based access control for applications to limit
// them to one.
//
// An email's text and its From address are untrusted input. Before acting for
// the sender, check Email.IsSenderVerified on the message's Raw. Email cannot be
// edited, deleted or reacted to, so a streamed reply is sent once it is
// complete.
package outlook

import (
	"cmp"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/mail"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/internal/entra"
	"github.com/autonomousminds/chat-go/internal/plaintext"
	"github.com/autonomousminds/chat-go/markdown"
)

// DefaultAPIURL is Microsoft Graph's base URL for the global cloud.
const DefaultAPIURL = "https://graph.microsoft.com/v1.0"

// Config configures an Adapter.
type Config struct {
	// Mailbox is the bot's email address: the mailbox's primary one, which its
	// own emails come from. Required.
	Mailbox string

	// MailboxID is the mailbox's user principal name or object ID in Entra ID.
	// Set it when the mailbox signs in with a name that is not Mailbox. Empty
	// means Mailbox.
	MailboxID string

	// Aliases are the other addresses at which the mailbox gets mail.
	Aliases []string

	// UserName is the name that "@name" in an email mentions. Empty means
	// chat.Config.UserName. "@" and the address always works.
	UserName string

	// TenantID, ClientID and ClientSecret are those of the app in Microsoft
	// Entra ID. Required unless Token is set.
	TenantID     string
	ClientID     string
	ClientSecret string

	// Token, when set, supplies the access tokens for Microsoft Graph in
	// place of ClientSecret.
	Token func(ctx context.Context) (string, error)

	// ReplyAll sends answers to everyone on the email, not only its sender.
	ReplyAll bool

	// HTML lets the Markdown of a message hold HTML, for what Markdown cannot
	// say, such as colored cells. Only tags, attributes and styles that format
	// text are kept: no scripts, style sheets or pictures from the web.
	// Without it, HTML is shown as it is written.
	HTML bool

	// NotificationURL is the public HTTPS address of the webhook, for
	// Subscribe.
	NotificationURL string

	// ClientState is a secret of up to 128 characters that Graph sends with
	// every notification. Without it, ServeHTTP refuses them all.
	ClientState string

	// APIURL is Microsoft Graph's base URL. Empty means DefaultAPIURL.
	APIURL string

	// LoginURL is Entra ID's address. Empty means the global cloud's.
	LoginURL string

	// HTTPClient makes the adapter's HTTP requests. Nil means a client with a
	// 60 second timeout.
	HTTPClient *http.Client
}

// Adapter is the Outlook chat.Adapter. Create one with New.
type Adapter struct {
	cfg     Config
	mailbox string // lowercased
	client  *client
	now     func() time.Time
	emoji   *chat.EmojiResolver

	// waiting is set while a notification waits for its Sync to start.
	waiting atomic.Bool

	mu     sync.RWMutex
	host   chat.Host
	hidden []string // IDs of the folders that history leaves out
}

var (
	_ chat.Adapter              = (*Adapter)(nil)
	_ chat.TraitsReporter       = (*Adapter)(nil)
	_ chat.Replier              = (*Adapter)(nil)
	_ chat.EphemeralPoster      = (*Adapter)(nil)
	_ chat.MessageFetcher       = (*Adapter)(nil)
	_ chat.DMOpener             = (*Adapter)(nil)
	_ chat.DMChecker            = (*Adapter)(nil)
	_ chat.AttachmentRehydrater = (*Adapter)(nil)
)

// New returns an Outlook adapter. Errors in cfg are reported by Initialize.
func New(cfg Config) *Adapter {
	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: time.Minute}
	}
	base := strings.TrimSuffix(cmp.Or(cfg.APIURL, DefaultAPIURL), "/")
	token := cfg.Token
	if token == nil {
		source := entra.New(entra.Config{
			Adapter:      "outlook",
			LoginURL:     strings.TrimSuffix(cmp.Or(cfg.LoginURL, entra.DefaultLoginURL), "/"),
			TenantID:     cfg.TenantID,
			ClientID:     cfg.ClientID,
			ClientSecret: cfg.ClientSecret,
			HTTP:         httpClient,
			Now:          time.Now,
		})
		scope := graphScope(base)
		token = func(ctx context.Context) (string, error) { return source.Token(ctx, scope) }
	}
	mailbox := strings.ToLower(cfg.Mailbox)
	return &Adapter{
		cfg:     cfg,
		mailbox: mailbox,
		client:  &client{base: base, mailbox: cmp.Or(cfg.MailboxID, mailbox), token: token, http: httpClient},
		now:     time.Now,
		emoji:   chat.NewEmojiResolver(nil),
	}
}

// Name returns "outlook".
func (a *Adapter) Name() string { return "outlook" }

// UserName returns Config.UserName.
func (a *Adapter) UserName() string { return a.cfg.UserName }

// BotUserID returns the mailbox's address.
func (a *Adapter) BotUserID() string { return a.mailbox }

// IsOwnAddress reports whether address is the mailbox's, or one of its aliases.
func (a *Adapter) IsOwnAddress(address string) bool {
	return strings.EqualFold(address, a.mailbox) ||
		slices.ContainsFunc(a.cfg.Aliases, func(alias string) bool { return strings.EqualFold(address, alias) })
}

// Traits reports that each conversation is handled one message at a time.
func (a *Adapter) Traits() chat.Traits { return chat.Traits{LockScope: chat.LockThread} }

// Initialize checks the configuration and connects the adapter to host.
func (a *Adapter) Initialize(_ context.Context, host chat.Host) error {
	c := a.cfg
	switch {
	case !validEmail(c.Mailbox):
		return fmt.Errorf("outlook: Config.Mailbox %q is not an email address", c.Mailbox)
	case c.Token == nil && (c.TenantID == "" || c.ClientID == "" || c.ClientSecret == ""):
		return errors.New("outlook: Config.TenantID, ClientID and ClientSecret are required unless Token is set")
	case len(c.ClientState) > 128:
		return errors.New("outlook: Config.ClientState is over 128 characters")
	case c.NotificationURL != "" && !strings.HasPrefix(c.NotificationURL, "https://"):
		return errors.New("outlook: Config.NotificationURL is not an https URL")
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.host = host
	return nil
}

// ChannelID returns the mailbox's channel, "outlook:{mailbox}", which holds all
// its threads.
func (a *Adapter) ChannelID(threadID string) (string, error) {
	if _, err := a.DecodeThreadID(threadID); err != nil {
		return "", err
	}
	return a.channel(), nil
}

// IsDM reports whether threadID is a route to a recipient, from OpenDM, rather
// than a conversation.
func (a *Adapter) IsDM(threadID string) bool {
	t, err := a.DecodeThreadID(threadID)
	return err == nil && t.Recipient != ""
}

// OpenDM returns a route to the email address userID. Opening it sends nothing;
// each post to it starts a new conversation, whose ID the SentMessage carries.
// The route has no history: answers arrive in their conversations.
func (a *Adapter) OpenDM(_ context.Context, userID string) (string, error) {
	if !validEmail(userID) {
		return "", fmt.Errorf("outlook: %q is not a single email address: %w", userID, chat.ErrInvalidThreadID)
	}
	return a.encode(ThreadID{Recipient: userID}), nil
}

// RenderMarkdown renders Markdown as plain text that reads well. PostMessage
// sends HTML instead.
func (a *Adapter) RenderMarkdown(root *markdown.Root) string {
	return plaintext.MarkdownWithTables(root)
}

// FetchThread describes a conversation or a recipient route. Email may reach
// anyone, so the visibility is unknown.
func (a *Adapter) FetchThread(ctx context.Context, threadID string) (*chat.ThreadInfo, error) {
	t, err := a.DecodeThreadID(threadID)
	if err != nil {
		return nil, err
	}
	info := &chat.ThreadInfo{ID: threadID, ChannelID: a.channel(), Visibility: chat.VisibilityUnknown}
	if t.Recipient != "" {
		info.IsDM = true
		info.Metadata = map[string]any{"mailbox": a.mailbox, "recipient": t.Recipient}
		return info, nil
	}
	var page struct {
		Value []struct {
			Subject string `json:"subject"`
		} `json:"value"`
	}
	path := "/messages?$top=1&$select=subject&$filter=" + inConversation(t.ConversationID)
	if err := a.client.call(ctx, "get conversation", http.MethodGet, path, asText, nil, &page); err != nil {
		return nil, err
	}
	if len(page.Value) == 0 {
		return nil, &APIError{Op: "get conversation", StatusCode: http.StatusNotFound, Message: "the mailbox has no such conversation"}
	}
	info.Metadata = map[string]any{"mailbox": a.mailbox, "conversationId": t.ConversationID, "subject": page.Value[0].Subject}
	return info, nil
}

// FetchMessages returns a page of a conversation's emails, with the mailbox's
// own, loading each one. Those in the junk and deleted folders are left out. A
// recipient route has none. Limit is at most 100, 50 by default.
func (a *Adapter) FetchMessages(ctx context.Context, threadID string, opts chat.FetchOptions) (*chat.MessagePage, error) {
	t, err := a.DecodeThreadID(threadID)
	if err != nil {
		return nil, err
	}
	if t.Recipient != "" {
		return &chat.MessagePage{}, nil
	}
	limit := cmp.Or(opts.Limit, 50)
	if limit < 1 || limit > 100 {
		return nil, fmt.Errorf("outlook: limit %d is not between 1 and 100", limit)
	}
	refs, err := a.list(ctx, t.ConversationID)
	if err != nil {
		return nil, err
	}
	// The page is refs[start:end], next to the cursor's message.
	start, end := 0, len(refs)
	if opts.Cursor != "" {
		i := slices.IndexFunc(refs, func(r reference) bool { return r.ID == opts.Cursor })
		if i < 0 {
			return nil, errors.New("outlook: the cursor's message is no longer in the conversation; restart paging")
		}
		if opts.Direction == chat.Forward {
			start = i + 1
		} else {
			end = i
		}
	}
	page := &chat.MessagePage{}
	if end-start > limit {
		if opts.Direction == chat.Forward {
			end = start + limit
			page.NextCursor = refs[end-1].ID
		} else {
			start = end - limit
			page.NextCursor = refs[start].ID
		}
	}
	for _, r := range refs[start:end] {
		e, err := a.load(ctx, r.ID)
		if err != nil {
			return nil, err
		}
		page.Messages = append(page.Messages, a.parse(e))
	}
	return page, nil
}

// FetchMessage loads one email of a conversation.
func (a *Adapter) FetchMessage(ctx context.Context, threadID, messageID string) (*chat.Message, error) {
	e, err := a.loadIn(ctx, threadID, messageID)
	if err != nil {
		return nil, err
	}
	return a.parse(e), nil
}

// loadIn loads an email that must be in the conversation threadID.
func (a *Adapter) loadIn(ctx context.Context, threadID, messageID string) (*Email, error) {
	t, err := a.DecodeThreadID(threadID)
	if err != nil {
		return nil, err
	}
	if t.Recipient != "" || messageID == "" {
		return nil, fmt.Errorf("outlook: %q in %q is not an email of a conversation: %w", messageID, threadID, chat.ErrInvalidThreadID)
	}
	e, err := a.load(ctx, messageID)
	if err != nil {
		return nil, err
	}
	if e.ConversationID != t.ConversationID {
		return nil, fmt.Errorf("outlook: message %s is in another conversation", messageID)
	}
	return e, nil
}

// list returns the emails of a conversation, oldest first, without drafts and
// those in hidden folders.
func (a *Adapter) list(ctx context.Context, conversationID string) ([]reference, error) {
	hidden, err := a.hiddenFolders(ctx)
	if err != nil {
		return nil, err
	}
	var refs []reference
	// Graph refuses to sort a list that is filtered by something else.
	path := "/messages?$top=100&$select=id,receivedDateTime,isDraft,parentFolderId&$filter=" + inConversation(conversationID)
	_, err = each(ctx, a.client, "list messages", path, func(r reference) {
		if !r.IsDraft && !slices.Contains(hidden, r.FolderID) {
			refs = append(refs, r)
		}
	})
	sortByTime(refs)
	return refs, err
}

func inConversation(id string) string {
	return url.QueryEscape("conversationId eq '" + strings.ReplaceAll(id, "'", "''") + "'")
}

// hiddenFolders returns the IDs of the junk and deleted items folders.
func (a *Adapter) hiddenFolders(ctx context.Context) ([]string, error) {
	a.mu.RLock()
	hidden := a.hidden
	a.mu.RUnlock()
	if hidden != nil {
		return hidden, nil
	}
	for _, name := range []string{"junkemail", "deleteditems"} {
		var folder struct {
			ID string `json:"id"`
		}
		if err := a.client.call(ctx, "get folder", http.MethodGet, "/mailFolders/"+name+"?$select=id", asText, nil, &folder); err != nil {
			return nil, err
		}
		hidden = append(hidden, folder.ID)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.hidden = hidden
	return hidden, nil
}

// ThreadID identifies an email conversation, or a route to a recipient that
// starts a new one with each post. Exactly one field is set.
type ThreadID struct {
	ConversationID string
	Recipient      string
}

// DecodeThreadID parses a thread ID of the adapter's mailbox:
// "outlook:{mailbox}:{conversationId}", or "outlook:{mailbox}:dm:{recipient}",
// with the addresses base64url-encoded.
func (a *Adapter) DecodeThreadID(id string) (ThreadID, error) {
	rest, ok := strings.CutPrefix(id, a.channel()+":")
	if !ok {
		if strings.HasPrefix(id, "outlook:") && strings.Count(id, ":") > 1 {
			return ThreadID{}, fmt.Errorf("outlook: thread ID %q: %w", id, ErrOtherMailbox)
		}
		return ThreadID{}, fmt.Errorf("outlook: thread ID %q: %w", id, chat.ErrInvalidThreadID)
	}
	if enc, ok := strings.CutPrefix(rest, "dm:"); ok {
		raw, err := base64.RawURLEncoding.DecodeString(enc)
		if err != nil || !validEmail(string(raw)) {
			return ThreadID{}, fmt.Errorf("outlook: thread ID %q: invalid recipient route: %w", id, chat.ErrInvalidThreadID)
		}
		return ThreadID{Recipient: string(raw)}, nil
	}
	if rest == "" || strings.ContainsAny(rest, ": \t\r\n") {
		return ThreadID{}, fmt.Errorf("outlook: thread ID %q: %w", id, chat.ErrInvalidThreadID)
	}
	return ThreadID{ConversationID: rest}, nil
}

func (a *Adapter) encode(t ThreadID) string {
	if t.Recipient != "" {
		return a.channel() + ":dm:" + base64.RawURLEncoding.EncodeToString([]byte(t.Recipient))
	}
	return a.channel() + ":" + t.ConversationID
}

func (a *Adapter) channel() string {
	return "outlook:" + base64.RawURLEncoding.EncodeToString([]byte(a.mailbox))
}

func (a *Adapter) hostOf() (chat.Host, error) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	if a.host == nil {
		return nil, errors.New("outlook: adapter is not initialized")
	}
	return a.host, nil
}

// graphScope asks for every permission the app was given on the Graph at base.
func graphScope(base string) string {
	u, err := url.Parse(base)
	if err != nil {
		return base + "/.default"
	}
	return u.Scheme + "://" + u.Host + "/.default"
}

// validEmail reports whether s is one address without a name.
func validEmail(s string) bool {
	addr, err := mail.ParseAddress(s)
	return err == nil && addr.Name == "" && addr.Address == s
}
