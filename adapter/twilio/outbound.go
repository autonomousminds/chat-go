package twilio

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/internal/utf16"
	"github.com/autonomousminds/chat-go/markdown"
)

// PostMessage sends m. Text longer than 1600 characters is sent as several
// messages, split at paragraph or line breaks where possible, with any
// media on the first; the last message is returned. A card from a sender
// that can send RCS becomes a rich card, and text otherwise. Attachments
// are sent as MMS media by their public URLs; Twilio cannot upload files.
// The SentMessage's Raw is the *Message resource.
func (a *Adapter) PostMessage(ctx context.Context, threadID string, m chat.PostableMessage) (*chat.SentMessage, error) {
	if m.Native != nil {
		return nil, chat.NotSupported("twilio", "Native messages")
	}
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return nil, err
	}
	if m.Card != nil && canSendRCS(t.Sender) {
		if content := RenderRichCard(m.Card); content != nil {
			// Only finding the template falls back to text. Once sending
			// starts, an error is returned: a failed response does not prove
			// the message was not delivered, and resending could duplicate it.
			sid, err := a.contentSID(ctx, content)
			if err == nil {
				return a.sendContent(ctx, t, sid, "")
			}
			if host, hostErr := a.hostOf(); hostErr == nil {
				host.Logger().WarnContext(ctx, "twilio: RCS template unavailable, sending the card as text", "error", err)
			}
		}
	}
	if len(m.Files) > 0 {
		return nil, fmt.Errorf("twilio: files must be sent as attachments with public URLs: %w", chat.ErrNotSupported)
	}
	form := a.senderForm(t)
	for _, att := range m.Attachments {
		if att.URL == "" {
			return nil, fmt.Errorf("twilio: attachment %q has no public URL: %w", att.Name, chat.ErrNotSupported)
		}
		form.Add("MediaUrl", att.URL)
	}
	text := a.renderText(m)
	if text == "" && len(m.Attachments) == 0 {
		return nil, errEmptyMessage
	}
	var sent *chat.SentMessage
	for i, piece := range utf16.Split(text, MaxTextLength) {
		if i > 0 {
			form = a.senderForm(t)
		}
		if piece != "" {
			form.Set("Body", piece)
		}
		if sent, err = a.send(ctx, t, form); err != nil {
			return nil, err
		}
	}
	return sent, nil
}

// Template is a Twilio Content API template to send by its SID, such as an
// approved WhatsApp template, the only message WhatsApp delivers outside
// the 24-hour window after the user's last message.
//
// See https://www.twilio.com/docs/content
type Template struct {
	// ContentSID is the template's SID, "HX…".
	ContentSID string
	// Variables fill the template's placeholders, keyed by placeholder.
	Variables map[string]string
}

// SendTemplate sends a Content API template. Quick-reply taps on it reach
// action handlers with the raw button payload as the action ID, or arrive
// as messages when they carry text.
func (a *Adapter) SendTemplate(ctx context.Context, threadID string, tmpl Template) (*chat.SentMessage, error) {
	sid := strings.TrimSpace(tmpl.ContentSID)
	if !strings.HasPrefix(sid, "HX") {
		return nil, fmt.Errorf("twilio: invalid content SID %q: content SIDs start with HX", tmpl.ContentSID)
	}
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return nil, err
	}
	var vars string
	if len(tmpl.Variables) > 0 {
		data, err := json.Marshal(tmpl.Variables)
		if err != nil {
			return nil, err
		}
		vars = string(data)
	}
	return a.sendContent(ctx, t, sid, vars)
}

func (a *Adapter) sendContent(ctx context.Context, t ThreadID, contentSID, variables string) (*chat.SentMessage, error) {
	form := a.senderForm(t)
	form.Set("ContentSid", contentSID)
	if variables != "" {
		form.Set("ContentVariables", variables)
	}
	return a.send(ctx, t, form)
}

func (a *Adapter) send(ctx context.Context, t ThreadID, form url.Values) (*chat.SentMessage, error) {
	msg, err := a.sendMessage(ctx, form)
	if err != nil {
		return nil, err
	}
	return &chat.SentMessage{ID: msg.SID, ThreadID: t.String(), Raw: msg}, nil
}

// senderForm starts the form of a message in the thread: its recipient, its
// sender as From or, for a Messaging Service, MessagingServiceSid, and the
// status callback.
func (a *Adapter) senderForm(t ThreadID) url.Values {
	form := url.Values{"To": {t.Recipient}}
	if isMessagingService(t.Sender) {
		form.Set("MessagingServiceSid", t.Sender)
	} else {
		form.Set("From", t.Sender)
	}
	if a.cfg.StatusCallbackURL != "" {
		form.Set("StatusCallback", a.cfg.StatusCallbackURL)
	}
	return form
}

// renderText renders m as message text; a card without text becomes
// "Message from bot", since an SMS cannot be empty.
func (a *Adapter) renderText(m chat.PostableMessage) string {
	var text string
	switch {
	case m.Card != nil:
		text = smsText(m.Card)
	case m.Text != "":
		text = m.Text
	case m.Markdown != "":
		text = RenderMarkdown(markdown.Parse(m.Markdown))
	case m.AST != nil:
		text = RenderMarkdown(m.AST)
	}
	return chat.ReplaceEmojiPlaceholders(text, a.emoji.Unicode)
}

// DeleteMessage deletes a message from the account's logs. It does not
// recall a delivered SMS.
func (a *Adapter) DeleteMessage(ctx context.Context, _, messageID string) error {
	return a.do(ctx, "delete message", http.MethodDelete, a.accountURL("/Messages/"+url.PathEscape(messageID)+".json"), nil, "", nil)
}

// StartTyping shows a typing indicator on WhatsApp and RCS threads and does
// nothing on SMS. On WhatsApp it is tied to a message from the user: the
// one being answered, or else the user's latest in the recorded history.
//
// See https://www.twilio.com/docs/messaging/api/typing-indicator
func (a *Adapter) StartTyping(ctx context.Context, threadID string, opts chat.TypingOptions) error {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return err
	}
	if IsWhatsAppAddress(t.Sender) || IsWhatsAppAddress(t.Recipient) {
		id, err := a.inboundMessageID(ctx, threadID, opts)
		if err != nil || id == "" {
			return err
		}
		return a.typing(ctx, map[string]string{"channel": "WHATSAPP", "messageId": id})
	}
	from, err := a.rcsTypingSender(ctx, t, threadID, opts)
	if err != nil || from == "" {
		return err
	}
	to := t.Recipient
	if strings.HasPrefix(to, "+") {
		to = rcsPrefix + to
	}
	if !IsRCSAddress(to) {
		return nil
	}
	return a.typing(ctx, map[string]string{"channel": "RCS", "event": "START", "from": from, "to": to})
}

func (a *Adapter) typing(ctx context.Context, indicator map[string]string) error {
	data, _ := json.Marshal(indicator) // strings always marshal
	var res struct {
		Success *bool `json:"success"`
	}
	u := baseURL(a.cfg.MessagingAPIURL, baseURL(a.cfg.APIURL, "https://messaging.twilio.com")) + "/v3/Indicators/Typing.json"
	if err := a.do(ctx, "typing indicator", http.MethodPost, u, bytes.NewReader(data), "application/json", &res); err != nil {
		return err
	}
	if res.Success != nil && !*res.Success {
		return &APIError{Op: "typing indicator", StatusCode: http.StatusOK, Message: "the API returned success=false"}
	}
	return nil
}

// rcsTypingSender returns the RCS address to show typing from, or "" when
// the thread is not RCS. A Messaging Service thread is RCS only when the
// user has written in it: inbound RCS is keyed by the service, while an
// OpenDM conversation may be SMS.
func (a *Adapter) rcsTypingSender(ctx context.Context, t ThreadID, threadID string, opts chat.TypingOptions) (string, error) {
	if IsRCSAddress(t.Sender) {
		return t.Sender, nil
	}
	if a.cfg.RCSSenderID == "" || !isMessagingService(t.Sender) {
		return "", nil
	}
	id, err := a.inboundMessageID(ctx, threadID, opts)
	if err != nil || id == "" {
		return "", err
	}
	return rcsAddress(a.cfg.RCSSenderID), nil
}

// inboundMessageID returns the ID of the user's message being answered, or
// else of the user's latest message in the recorded history, or "".
// Button taps without a Message SID get synthetic "action:" IDs, which
// Twilio would refuse.
func (a *Adapter) inboundMessageID(ctx context.Context, threadID string, opts chat.TypingOptions) (string, error) {
	if opts.MessageID != "" && !strings.HasPrefix(opts.MessageID, "action:") {
		return opts.MessageID, nil
	}
	host, err := a.hostOf()
	if err != nil {
		return "", err
	}
	msgs, err := chat.ThreadHistory(ctx, host.State(), threadID, 0)
	if err != nil {
		return "", err
	}
	for i := len(msgs) - 1; i >= 0; i-- {
		if !msgs[i].Author.IsMe {
			return msgs[i].ID, nil
		}
	}
	return "", nil
}

// FetchMessage fetches a message by its SID, with its media.
func (a *Adapter) FetchMessage(ctx context.Context, threadID, messageID string) (*chat.Message, error) {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return nil, err
	}
	var msg Message
	if err := a.do(ctx, "fetch message", http.MethodGet, a.accountURL("/Messages/"+url.PathEscape(messageID)+".json"), nil, "", &msg); err != nil {
		return nil, err
	}
	return a.parseResource(&msg, t, a.resourceMedia(ctx, &msg))
}

// FetchMessages returns up to opts.Limit (default 50) of the newest
// messages between the thread's sender and user, oldest first. Paging is
// not supported: NextCursor is always empty.
func (a *Adapter) FetchMessages(ctx context.Context, threadID string, opts chat.FetchOptions) (*chat.MessagePage, error) {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return nil, err
	}
	limit := opts.Limit
	if limit <= 0 {
		limit = 50
	}
	outbound, err := a.listMessages(ctx, t.Sender, t.Recipient, limit)
	if err != nil {
		return nil, err
	}
	inbound, err := a.listMessages(ctx, t.Recipient, t.Sender, limit)
	if err != nil {
		return nil, err
	}
	all := append(outbound, inbound...)
	slices.SortStableFunc(all, func(x, y Message) int { return x.sent().Compare(y.sent()) })
	all = all[max(0, len(all)-limit):]

	// Media takes a request per message; a few run at once.
	attachments := make([][]chat.Attachment, len(all))
	var wg sync.WaitGroup
	sem := make(chan struct{}, 5)
	for i := range all {
		if !hasMedia(&all[i]) {
			continue
		}
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer func() { <-sem; wg.Done() }()
			attachments[i] = a.resourceMedia(ctx, &all[i])
		}()
	}
	wg.Wait()

	page := &chat.MessagePage{}
	for i := range all {
		m, err := a.parseResource(&all[i], t, attachments[i])
		if err != nil {
			return nil, err
		}
		page.Messages = append(page.Messages, m)
	}
	return page, nil
}

// resourceMedia returns the media of a stored message. A message resource
// only counts its media, so this costs another request; when it fails the
// failure is logged and the message is kept without attachments, since its
// text is still of use.
func (a *Adapter) resourceMedia(ctx context.Context, msg *Message) []chat.Attachment {
	if !hasMedia(msg) {
		return nil
	}
	list, err := a.mediaURLs(ctx, msg.SID)
	if err != nil {
		if host, hostErr := a.hostOf(); hostErr == nil {
			host.Logger().WarnContext(ctx, "twilio: listing media", "messageSid", msg.SID, "error", err)
		}
		return nil
	}
	out := make([]chat.Attachment, len(list))
	for i, m := range list {
		out[i] = a.mediaAttachment(m)
	}
	return out
}

// parseResource turns a stored message into a chat message of thread t.
func (a *Adapter) parseResource(msg *Message, t ThreadID, attachments []chat.Attachment) (*chat.Message, error) {
	isMe := strings.HasPrefix(msg.Direction, "outbound")
	author := firstNonEmpty(msg.From, msg.MessagingServiceSID)
	if isMe {
		author = t.Sender
	} else if author == "" {
		author = t.Recipient
	}
	if author == "" {
		return nil, errors.New("twilio: message " + msg.SID + " has no sender")
	}
	formatted := ParseMessage(msg.Body)
	botness := chat.NotBot
	if isMe {
		botness = chat.Bot
	}
	return &chat.Message{
		ID:          msg.SID,
		ThreadID:    t.String(),
		Text:        markdown.PlainText(formatted),
		Formatted:   formatted,
		Raw:         msg,
		Author:      chat.Author{UserID: author, UserName: author, FullName: author, IsBot: botness, IsMe: isMe},
		Metadata:    chat.MessageMetadata{DateSent: msg.sent()},
		Attachments: attachments,
	}, nil
}

func hasMedia(m *Message) bool { return m.NumMedia != "" && m.NumMedia != "0" }
