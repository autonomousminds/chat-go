// Package gmail connects a chat.Chat to a Gmail mailbox, and offers the
// Gmail API, MIME and Pub/Sub primitives on their own.
//
// The Adapter hands off the emails a person labels with Config.LabelID: a
// Pub/Sub push tells it the mailbox changed, and Sync reads the history
// since its saved cursor, picks the newest selected email of each
// conversation and hands it to the Chat as a mention. Posting sends an
// email in the conversation, to its Reply-To or sender, or with
// Config.ReplyAll to everyone on it.
//
//	gm := gmail.New(gmail.Config{
//		Mailbox:      "agent@example.com",
//		LabelID:      "Label_123",
//		OAuth:        gmail.OAuthConfig{ClientID: id, ClientSecret: secret, RefreshToken: refresh},
//		Subscription: "projects/acme/subscriptions/gmail-webhook",
//		TopicName:    "projects/acme/topics/gmail-events",
//		PubSubAudience:            "https://bot.example.com/webhooks/gmail",
//		PubSubServiceAccountEmail: "gmail-push@acme.iam.gserviceaccount.com",
//	})
//	bot, err := chat.New(ctx, chat.Config{UserName: "agent", Adapters: []chat.Adapter{gm}, State: store})
//	http.Handle("/webhooks/gmail", bot.Webhook("gmail"))
//	_, err = gm.Watch(ctx) // renew daily
//	err = gm.Sync(ctx)     // run periodically, so a lost notification is caught up
//
// Email cannot be edited, deleted or reacted to, and a sent email cannot
// be called back, so a streamed reply is sent once complete. A Gmail
// thread can hold private and group email alike: keep private content out
// of later group replies. The text of an email and its From header are
// untrusted input, not authorization.
//
// Client, ParseMessage, ExtractContinuation and Compose work without a
// Chat, for integrations that own their own pipeline. Parsing uses
// golang.org/x/text for the charsets email arrives in, and
// golang.org/x/net/html to read HTML-only email.
package gmail

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/internal/jwt"
	"github.com/autonomousminds/chat-go/internal/plaintext"
	"github.com/autonomousminds/chat-go/markdown"
)

// Config configures an Adapter.
type Config struct {
	// Mailbox is the mailbox's email address, not "me". Required.
	Mailbox string

	// LabelID is the ID, not the name, of the label that hands an email to
	// the bot. Client.Labels lists them. Required.
	LabelID string

	// Token supplies access tokens. When nil, OAuth must be set.
	Token TokenSource

	// OAuth refreshes access tokens when Token is nil.
	OAuth OAuthConfig

	// Subscription is the Pub/Sub push subscription,
	// "projects/{project}/subscriptions/{name}". Required.
	Subscription string

	// TopicName is the Pub/Sub topic Watch registers,
	// "projects/{project}/topics/{name}".
	TopicName string

	// PubSubAudience is the audience of the push subscription's ID tokens,
	// usually the webhook URL. Required unless VerifyRequest is set.
	PubSubAudience string

	// PubSubServiceAccountEmail is the push subscription's service
	// account, which signs its ID tokens. Required unless VerifyRequest is
	// set.
	PubSubServiceAccountEmail string

	// VerifyRequest, when set, authenticates webhook requests in place of
	// Pub/Sub's ID token, for a trusted service that forwards them. It
	// gets the request and its body, and returns nil to accept it. The
	// body must still be a Pub/Sub push from Subscription.
	VerifyRequest func(r *http.Request, body []byte) error

	// ReplyAll sends replies to the original To and Cc as well.
	ReplyAll bool

	// APIURL is the Gmail API's base URL. Empty means DefaultAPIURL.
	APIURL string

	// HTTPClient makes the adapter's HTTP requests. Nil means a client with
	// a 30 second timeout.
	HTTPClient *http.Client
}

// googleOIDCKeysURL publishes the keys that sign Google ID tokens.
const googleOIDCKeysURL = "https://www.googleapis.com/oauth2/v3/certs"

// maxStreamText caps the text a streamed reply buffers: 1 MiB.
const maxStreamText = 1 << 20

// Adapter is the Gmail chat.Adapter. Create one with New.
type Adapter struct {
	cfg     Config
	mailbox string // lowercased
	client  *Client
	keys    jwt.KeySource
	now     func() time.Time
	emoji   *chat.EmojiResolver

	mu   sync.RWMutex
	host chat.Host
}

var (
	_ chat.Adapter              = (*Adapter)(nil)
	_ chat.TraitsReporter       = (*Adapter)(nil)
	_ chat.Streamer             = (*Adapter)(nil)
	_ chat.Replier              = (*Adapter)(nil)
	_ chat.MessageFetcher       = (*Adapter)(nil)
	_ chat.DMOpener             = (*Adapter)(nil)
	_ chat.DMChecker            = (*Adapter)(nil)
	_ chat.AttachmentRehydrater = (*Adapter)(nil)
)

// New returns a Gmail adapter. Errors in cfg are reported by Initialize.
func New(cfg Config) *Adapter {
	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	token := cfg.Token
	if token == nil {
		oauth := cfg.OAuth
		if oauth.HTTP == nil {
			oauth.HTTP = httpClient
		}
		token = RefreshTokenSource(oauth)
	}
	return &Adapter{
		cfg:     cfg,
		mailbox: strings.ToLower(cfg.Mailbox),
		client:  &Client{Mailbox: cfg.Mailbox, Token: token, HTTP: httpClient, BaseURL: cfg.APIURL},
		keys:    &jwt.KeySet{URL: googleOIDCKeysURL, Format: jwt.JWKS, Adapter: "gmail", HTTP: httpClient, MaxAge: time.Hour},
		now:     time.Now,
		emoji:   chat.NewEmojiResolver(nil),
	}
}

// Client returns the adapter's Gmail API client, for drafts, labels and
// other calls the Chat does not make.
func (a *Adapter) Client() *Client { return a.client }

// Name returns "gmail".
func (a *Adapter) Name() string { return "gmail" }

// UserName returns the mailbox's address, which stands for the bot.
func (a *Adapter) UserName() string { return a.mailbox }

// BotUserID returns the mailbox's address.
func (a *Adapter) BotUserID() string { return a.mailbox }

// Traits reports that each Gmail thread is handled one message at a time.
func (a *Adapter) Traits() chat.Traits { return chat.Traits{LockScope: chat.LockThread} }

// Initialize checks the configuration and connects the adapter to host.
func (a *Adapter) Initialize(_ context.Context, host chat.Host) error {
	if err := a.validate(); err != nil {
		return err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.host = host
	return nil
}

func (a *Adapter) validate() error {
	c := a.cfg
	switch {
	case c.Mailbox == "me":
		return errors.New(`gmail: Config.Mailbox must be the mailbox's address, not "me", so notifications and state are scoped to it`)
	case !validEmail(c.Mailbox):
		return fmt.Errorf("gmail: Config.Mailbox %q is not an email address", c.Mailbox)
	case !validIdentifier(c.LabelID):
		return fmt.Errorf("gmail: Config.LabelID %q is not a label ID", c.LabelID)
	case !subscriptionPattern.MatchString(c.Subscription):
		return fmt.Errorf("gmail: Config.Subscription %q is not projects/{project}/subscriptions/{name}", c.Subscription)
	case c.Token == nil && (c.OAuth.ClientID == "" || c.OAuth.ClientSecret == "" || c.OAuth.RefreshToken == ""):
		return errors.New("gmail: Config.Token or Config.OAuth's client ID, client secret and refresh token are required")
	case c.VerifyRequest == nil && c.PubSubAudience == "":
		return errors.New("gmail: Config.PubSubAudience is required unless VerifyRequest is set")
	case c.VerifyRequest == nil && !validEmail(c.PubSubServiceAccountEmail):
		return errors.New("gmail: Config.PubSubServiceAccountEmail is required unless VerifyRequest is set")
	}
	return nil
}

var subscriptionPattern = regexp.MustCompile(`^projects/[^/\s]+/subscriptions/[^/\s]+$`)

// ChannelID returns the mailbox's channel, "gmail:{mailbox}", which holds
// all its threads.
func (a *Adapter) ChannelID(threadID string) (string, error) {
	if _, err := a.DecodeThreadID(threadID); err != nil {
		return "", err
	}
	return a.channel(), nil
}

// IsDM reports whether threadID is a route to a recipient, from OpenDM,
// rather than a Gmail thread.
func (a *Adapter) IsDM(threadID string) bool {
	t, err := a.DecodeThreadID(threadID)
	return err == nil && t.Recipient != ""
}

// OpenDM returns a route to the email address userID. Opening it sends
// nothing; each post to it starts a new email with the subject "Private
// message", in a new Gmail thread whose ID the SentMessage carries. The
// route has no history: replies arrive in their Gmail threads, and only
// when labelled.
func (a *Adapter) OpenDM(_ context.Context, userID string) (string, error) {
	if !validEmail(userID) {
		return "", fmt.Errorf("gmail: %q is not a single email address: %w", userID, chat.ErrInvalidThreadID)
	}
	return a.encode(ThreadID{Recipient: userID}), nil
}

// RenderMarkdown renders Markdown as Markdown text: email is sent as plain
// text, and Markdown reads well as it is, without the escapes that only a
// Markdown reader would hide.
func (a *Adapter) RenderMarkdown(root *markdown.Root) string {
	return plaintext.MarkdownWithTables(root)
}

// FetchThread describes a Gmail thread or recipient route. Email may reach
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
	th, err := a.client.Thread(ctx, t.ThreadID)
	if err != nil {
		return nil, err
	}
	info.Metadata = map[string]any{"mailbox": a.mailbox, "threadId": th.ID}
	return info, nil
}

// FetchMessages returns a page of a Gmail thread's messages, loading each
// one. A recipient route has none. Limit is at most 100, 50 by default.
func (a *Adapter) FetchMessages(ctx context.Context, threadID string, opts chat.FetchOptions) (*chat.MessagePage, error) {
	t, err := a.DecodeThreadID(threadID)
	if err != nil {
		return nil, err
	}
	if t.Recipient != "" {
		return &chat.MessagePage{}, nil
	}
	limit := opts.Limit
	switch {
	case limit == 0:
		limit = 50
	case limit < 1 || limit > 100:
		return nil, fmt.Errorf("gmail: limit %d is not between 1 and 100", limit)
	}
	th, err := a.client.Thread(ctx, t.ThreadID)
	if err != nil {
		return nil, err
	}
	var cursor string
	if opts.Cursor != "" {
		if cursor, err = a.decodeMessageID(opts.Cursor); err != nil {
			return nil, err
		}
	}
	// The cursor's message stays, even in the trash: it only marks a place.
	refs := slices.DeleteFunc(th.Messages, func(r Reference) bool { return r.ID != cursor && r.hasLabel(hiddenLabels) })
	forward := opts.Direction == chat.Forward
	pos := len(refs)
	if forward {
		pos = 0
	}
	if cursor != "" {
		i := indexOf(refs, cursor)
		if i < 0 {
			return nil, errors.New("gmail: the cursor's message is no longer in the thread; restart paging")
		}
		pos = i
		if forward {
			pos = i + 1
		}
	}
	start, end := max(0, pos-limit), pos
	if forward {
		start, end = pos, min(len(refs), pos+limit)
	}
	page := &chat.MessagePage{}
	for _, ref := range refs[start:end] {
		m, err := a.loadMessage(ctx, ref.ID)
		if err != nil {
			return nil, err
		}
		page.Messages = append(page.Messages, m)
	}
	more := start > 0
	if forward {
		more = end < len(refs)
	}
	if more && len(page.Messages) > 0 {
		anchor := page.Messages[0]
		if forward {
			anchor = page.Messages[len(page.Messages)-1]
		}
		page.NextCursor = anchor.ID
	}
	return page, nil
}

// FetchMessage loads one message of a Gmail thread.
func (a *Adapter) FetchMessage(ctx context.Context, threadID, messageID string) (*chat.Message, error) {
	e, err := a.fetchEmail(ctx, threadID, messageID)
	if err != nil {
		return nil, err
	}
	return a.parseMessage(e), nil
}

func (a *Adapter) fetchEmail(ctx context.Context, threadID, messageID string) (*Email, error) {
	t, err := a.DecodeThreadID(threadID)
	if err != nil {
		return nil, err
	}
	if t.Recipient != "" {
		return nil, fmt.Errorf("gmail: read messages through their Gmail thread, not a recipient route: %w", chat.ErrInvalidThreadID)
	}
	id, err := a.decodeMessageID(messageID)
	if err != nil {
		return nil, err
	}
	e, err := a.load(ctx, id)
	if err != nil {
		return nil, err
	}
	if e.Message.ThreadID != t.ThreadID {
		return nil, fmt.Errorf("gmail: message %s is in another thread", id)
	}
	return e, nil
}

func (a *Adapter) loadMessage(ctx context.Context, id string) (*chat.Message, error) {
	e, err := a.load(ctx, id)
	if err != nil {
		return nil, err
	}
	return a.parseMessage(e), nil
}

// load fetches and parses a message.
func (a *Adapter) load(ctx context.Context, id string) (*Email, error) {
	m, err := a.client.Message(ctx, id)
	if err != nil {
		return nil, err
	}
	return ParseMessage(m)
}

// parseMessage converts an email to a chat.Message. Its text is the plain
// text body, not Markdown.
func (a *Adapter) parseMessage(e *Email) *chat.Message {
	author := chat.Author{UserID: "unknown", UserName: "unknown", FullName: "unknown", IsBot: chat.NotBot}
	if e.From != nil {
		author.UserID, author.UserName, author.Email = e.From.Address, e.From.Address, e.From.Address
		author.FullName = e.From.Address
		if e.From.Name != "" {
			author.FullName = e.From.Name
		}
	}
	author.IsMe = slices.Contains(e.Message.LabelIDs, "SENT")
	var sent time.Time
	if ms, err := strconv.ParseInt(e.Message.InternalDate, 10, 64); err == nil {
		sent = time.UnixMilli(ms)
	}
	m := &chat.Message{
		ID:        a.encodeMessageID(e.Message.ID),
		ThreadID:  a.encode(ThreadID{ThreadID: e.Message.ThreadID}),
		Text:      e.Text,
		Formatted: markdown.Doc(markdown.P(markdown.T(e.Text))),
		Raw:       e,
		Author:    author,
		Metadata:  chat.MessageMetadata{DateSent: sent},
	}
	for i, f := range e.Attachments {
		att := chat.Attachment{
			Type:          attachmentType(f.MIMEType),
			Name:          f.Filename,
			MIMEType:      f.MIMEType,
			Size:          int64(len(f.Data)),
			FetchMetadata: map[string]string{"mailbox": a.mailbox, "messageId": e.Message.ID, "index": strconv.Itoa(i)},
		}
		data := f.Data
		att.Fetch = func(context.Context) (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(data)), nil }
		m.Attachments = append(m.Attachments, att)
	}
	return m
}

// RehydrateAttachment restores the download of an attachment read back
// from the state store, by loading its email again.
func (a *Adapter) RehydrateAttachment(att chat.Attachment) chat.Attachment {
	meta := att.FetchMetadata
	if meta["messageId"] == "" {
		return att
	}
	att.Fetch = func(ctx context.Context) (io.ReadCloser, error) {
		if meta["mailbox"] != a.mailbox {
			return nil, ErrOtherMailbox
		}
		i, err := strconv.Atoi(meta["index"])
		if err != nil || i < 0 {
			return nil, fmt.Errorf("gmail: attachment index %q", meta["index"])
		}
		e, err := a.load(ctx, meta["messageId"])
		if err != nil {
			return nil, err
		}
		if i >= len(e.Attachments) || e.Attachments[i].Filename != att.Name {
			// A version that counted other parts as attachments saved the
			// index. Another file must not pass for this one.
			i = slices.IndexFunc(e.Attachments, func(f File) bool { return f.Filename == att.Name })
		}
		if i < 0 {
			return nil, fmt.Errorf("gmail: message %s has no attachment %q", meta["messageId"], att.Name)
		}
		return io.NopCloser(bytes.NewReader(e.Attachments[i].Data)), nil
	}
	return att
}

func attachmentType(mimeType string) chat.AttachmentType {
	switch {
	case strings.HasPrefix(mimeType, "image/"):
		return chat.AttachmentImage
	case strings.HasPrefix(mimeType, "audio/"):
		return chat.AttachmentAudio
	case strings.HasPrefix(mimeType, "video/"):
		return chat.AttachmentVideo
	}
	return chat.AttachmentFile
}

// ThreadID identifies a Gmail thread, or a route to a recipient that
// starts a new email with each post. Exactly one field is set.
type ThreadID struct {
	ThreadID  string
	Recipient string
}

// DecodeThreadID parses a thread ID of the adapter's mailbox:
// "gmail:{mailbox}:{threadID}", or "gmail:{mailbox}:dm:{recipient}", with
// the addresses base64url-encoded.
func (a *Adapter) DecodeThreadID(id string) (ThreadID, error) {
	rest, ok := strings.CutPrefix(id, a.channel()+":")
	if !ok {
		if strings.HasPrefix(id, "gmail:") {
			return ThreadID{}, fmt.Errorf("gmail: thread ID %q: %w", id, ErrOtherMailbox)
		}
		return ThreadID{}, fmt.Errorf("gmail: thread ID %q: %w", id, chat.ErrInvalidThreadID)
	}
	if enc, ok := strings.CutPrefix(rest, "dm:"); ok {
		raw, err := base64.RawURLEncoding.DecodeString(enc)
		t := ThreadID{Recipient: string(raw)}
		if err != nil || !validEmail(t.Recipient) || a.encode(t) != id {
			return ThreadID{}, fmt.Errorf("gmail: thread ID %q: invalid recipient route: %w", id, chat.ErrInvalidThreadID)
		}
		return t, nil
	}
	if !validIdentifier(rest) {
		return ThreadID{}, fmt.Errorf("gmail: thread ID %q: %w", id, chat.ErrInvalidThreadID)
	}
	return ThreadID{ThreadID: rest}, nil
}

// ThreadIDString encodes t for the adapter's mailbox.
func (a *Adapter) ThreadIDString(t ThreadID) string { return a.encode(t) }

func (a *Adapter) encode(t ThreadID) string {
	if t.Recipient != "" {
		return a.channel() + ":dm:" + base64.RawURLEncoding.EncodeToString([]byte(t.Recipient))
	}
	return a.channel() + ":" + t.ThreadID
}

// channel is "gmail:" and the mailbox, base64url-encoded.
func (a *Adapter) channel() string {
	return "gmail:" + base64.RawURLEncoding.EncodeToString([]byte(a.mailbox))
}

func (a *Adapter) encodeMessageID(id string) string { return a.channel() + ":" + id }

func (a *Adapter) decodeMessageID(id string) (string, error) {
	t, err := a.DecodeThreadID(id)
	if err != nil {
		return "", err
	}
	if t.Recipient != "" {
		return "", fmt.Errorf("gmail: %q is a recipient route, not a message ID: %w", id, chat.ErrInvalidThreadID)
	}
	return t.ThreadID, nil
}

func (a *Adapter) hostOf() (chat.Host, error) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	if a.host == nil {
		return nil, errors.New("gmail: adapter is not initialized")
	}
	return a.host, nil
}

func indexOf(refs []Reference, id string) int {
	for i, r := range refs {
		if r.ID == id {
			return i
		}
	}
	return -1
}
