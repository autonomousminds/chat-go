package twilio

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strings"
	"sync"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/internal/cardmap"
	"github.com/autonomousminds/chat-go/internal/plaintext"
	"github.com/autonomousminds/chat-go/internal/utf16"
	"github.com/autonomousminds/chat-go/internal/wamarkup"
	"github.com/autonomousminds/chat-go/markdown"
)

// Limits of the media of one message.
const (
	maxMedia = 10
	// maxCaption is the longest text WhatsApp shows under an image, in
	// UTF-16 code units.
	maxCaption = 1024
)

// PostMessage sends m. Text longer than MaxTextLength is sent as several
// messages, split at paragraph breaks, line breaks or spaces where possible.
// A card from a sender that can send RCS becomes a rich card, after a
// message with its text when that is too long to go with it. To WhatsApp, and
// from other senders, a card is sent as text.
//
// Attachments are sent as media by their public URLs; Twilio cannot upload
// files. They go with the text, up to ten in a message, except on WhatsApp,
// where a message holds one and only an image can have a caption: there,
// other media follows the text in messages of its own.
//
// The last message sent is returned, its Raw the *Message resource. When
// one of several fails, the last one that was sent is returned with the
// error, or nil when none was.
func (a *Adapter) PostMessage(ctx context.Context, threadID string, m chat.PostableMessage) (*chat.SentMessage, error) {
	if _, ok := m.Body.(chat.NativeBody); ok {
		return nil, chat.NotSupported("twilio", "Native messages")
	}
	if len(m.Files) > 0 {
		return nil, fmt.Errorf("twilio: files must be sent as attachments with public URLs: %w", chat.ErrNotSupported)
	}
	for _, att := range m.Attachments {
		if att.URL == "" {
			return nil, fmt.Errorf("twilio: attachment %q has no public URL: %w", att.Name, chat.ErrNotSupported)
		}
	}
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return nil, err
	}
	if b, ok := m.Body.(chat.CardBody); ok && canSendRCS(t.Sender) && !t.isWhatsApp() {
		if content, intro := richCard(cardmap.Text(b.Card, a.replaceEmoji)); content != nil {
			// Only finding the template falls back to text. Once sending
			// starts, an error is returned: a failed response does not prove
			// the message was not delivered, and resending could duplicate it.
			sid, err := a.contentSID(ctx, content)
			if err == nil {
				return a.sendRichCard(ctx, t, content, sid, intro, m.Attachments)
			}
			if host, hostErr := a.hostOf(); hostErr == nil {
				host.Logger().WarnContext(ctx, "twilio: RCS template unavailable, sending the card as text", "error", err)
			}
		}
	}
	forms := a.messageForms(t, a.renderText(t, m), m.Attachments)
	if len(forms) == 0 {
		return nil, errEmptyMessage
	}
	return a.sendAll(ctx, t, forms)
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

// sendRichCard sends the template sid, made from content, after intro and
// any media: a message with a template can carry neither.
func (a *Adapter) sendRichCard(ctx context.Context, t ThreadID, content *Content, sid, intro string, atts []chat.Attachment) (*chat.SentMessage, error) {
	before := a.messageForms(t, intro, atts)
	first, err := a.sendAll(ctx, t, before)
	if err != nil {
		return first, err
	}
	sent, err := a.sendContent(ctx, t, sid, "")
	var apiErr *APIError
	if errors.As(err, &apiErr) && apiErr.Code == codeInvalidContentSID {
		// The template was deleted since it was found: Twilio refused the
		// message, so making the template again cannot send it twice.
		a.contents.forget(sid)
		if sid, err = a.contentSID(ctx, content); err == nil {
			sent, err = a.sendContent(ctx, t, sid, "")
		}
	}
	if err != nil {
		if first != nil {
			first.Delivered = new(deliveredMarkdown(t, before))
		}
		return first, err
	}
	return sent, nil
}

// sendAll sends messages in order. It returns the last one sent, with an
// error when a later one failed.
func (a *Adapter) sendAll(ctx context.Context, t ThreadID, forms []url.Values) (*chat.SentMessage, error) {
	var last *chat.SentMessage
	for i, form := range forms {
		sent, err := a.send(ctx, t, form)
		if err != nil {
			if len(forms) > 1 {
				err = fmt.Errorf("twilio: message %d of %d: %w", i+1, len(forms), err)
			}
			if last != nil {
				last.Delivered = new(deliveredMarkdown(t, forms[:i]))
			}
			return last, err
		}
		last = sent
	}
	return last, nil
}

// deliveredMarkdown returns the text of messages sent in thread t, as the
// person sees it.
func deliveredMarkdown(t ThreadID, forms []url.Values) string {
	bodies := make([]string, len(forms))
	for i, form := range forms {
		bodies[i] = form.Get("Body")
	}
	if t.isWhatsApp() {
		return wamarkup.Literal(bodies...)
	}
	return plaintext.ToMarkdown(bodies...)
}

func (a *Adapter) send(ctx context.Context, t ThreadID, form url.Values) (*chat.SentMessage, error) {
	msg, err := a.sendMessage(ctx, form)
	if err != nil {
		return nil, err
	}
	return &chat.SentMessage{ID: msg.SID, ThreadID: t.String(), Raw: msg}, nil
}

// messageForms returns the messages that carry text and media in thread t,
// or none when there is neither.
func (a *Adapter) messageForms(t ThreadID, text string, atts []chat.Attachment) []url.Values {
	var forms []url.Values
	if strings.TrimSpace(text) != "" {
		for _, piece := range splitBody(t, text) {
			form := a.senderForm(t)
			form.Set("Body", piece)
			forms = append(forms, form)
		}
	}
	perMessage, together := maxMedia, len(forms) > 0
	if t.isWhatsApp() {
		perMessage = 1
		together = together && len(atts) > 0 && isImage(atts[0]) && utf16.Len(text) <= maxCaption
	}
	for i, batch := range slices.Collect(slices.Chunk(atts, perMessage)) {
		form := a.senderForm(t)
		if i == 0 && together {
			form = forms[0]
		} else {
			forms = append(forms, form)
		}
		for _, att := range batch {
			form.Add("MediaUrl", att.URL)
		}
	}
	return forms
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
func (a *Adapter) renderText(t ThreadID, m chat.PostableMessage) string {
	var text string
	switch b := m.Body.(type) {
	case chat.CardBody:
		text = smsText(cardmap.Text(b.Card, a.replaceEmoji))
	case chat.TextBody:
		text = string(b)
	case chat.MarkdownBody:
		// Converted first, as a table is drawn to the width of its text.
		text = renderBody(t, markdown.Parse(a.replaceEmoji(string(b))), a.replaceEmoji)
	case chat.ASTBody:
		text = renderBody(t, b.Root, a.replaceEmoji)
	case chat.NativeBody: // PostMessage refuses it
	}
	return a.replaceEmoji(text)
}

func (a *Adapter) replaceEmoji(s string) string {
	return chat.ReplaceEmojiPlaceholders(s, a.emoji.Unicode)
}

// DeleteMessage deletes a message from the account's logs. It does not
// recall a delivered SMS.
func (a *Adapter) DeleteMessage(ctx context.Context, threadID, messageID string) error {
	if _, err := DecodeThreadID(threadID); err != nil {
		return err
	}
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
	if t.isWhatsApp() {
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
// Messages and button taps that came without a SID have made-up IDs, which
// Twilio would refuse.
func (a *Adapter) inboundMessageID(ctx context.Context, threadID string, opts chat.TypingOptions) (string, error) {
	if isMessageSID(opts.MessageID) {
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
	for _, m := range slices.Backward(msgs) {
		if !m.Author.IsMe && isMessageSID(m.ID) {
			return m.ID, nil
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

// FetchMessages returns a page of up to opts.Limit (default 50) messages
// between the thread's sender and user, oldest first. Twilio lists only the
// newest first, so each page but the newest reads the messages after it
// again, up to 500 in a request.
func (a *Adapter) FetchMessages(ctx context.Context, threadID string, opts chat.FetchOptions) (*chat.MessagePage, error) {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return nil, err
	}
	all, next, err := a.readConversation(ctx, t, opts)
	if err != nil {
		return nil, err
	}

	// Media takes a request per message; a few run at once.
	attachments := make([][]chat.Attachment, len(all))
	var wg sync.WaitGroup
	sem := make(chan struct{}, 5)
	for i := range all {
		if !hasMedia(&all[i]) {
			continue
		}
		sem <- struct{}{}
		wg.Go(func() {
			defer func() { <-sem }()
			attachments[i] = a.resourceMedia(ctx, &all[i])
		})
	}
	wg.Wait()

	page := &chat.MessagePage{NextCursor: next}
	for i := range all {
		m, err := a.parseResource(&all[i], t, attachments[i])
		if err != nil {
			return nil, err
		}
		page.Messages = append(page.Messages, m)
	}
	return page, nil
}

// readConversation returns a page of a thread's messages, oldest first, and
// the cursor of the next one: the SID of the message this page ended at.
func (a *Adapter) readConversation(ctx context.Context, t ThreadID, opts chat.FetchOptions) ([]Message, string, error) {
	limit := opts.Limit
	if limit <= 0 {
		limit = 50
	}
	pageSize := maxPageSize
	if opts.Direction == chat.Backward && opts.Cursor == "" {
		pageSize = limit + 1 // one more tells whether there is a next page
	}
	var page []Message // newest first
	reached, more := opts.Cursor == "", false
	for m, err := range a.conversation(ctx, t, pageSize) {
		if err != nil {
			return nil, "", err
		}
		atCursor := opts.Cursor != "" && m.SID == opts.Cursor
		reached = reached || atCursor
		if opts.Direction == chat.Forward {
			// The page is the oldest of the messages after the cursor.
			if atCursor {
				break
			}
			page = append(page, m)
			continue
		}
		if !reached || atCursor {
			continue
		}
		if more = len(page) == limit; more {
			break
		}
		page = append(page, m)
	}
	if !reached {
		return nil, "", fmt.Errorf("twilio: message %q of the cursor is not in the conversation", opts.Cursor)
	}
	if opts.Direction == chat.Forward && len(page) > limit {
		// A copy, so that the messages returned don't keep the others alive.
		page, more = slices.Clone(page[len(page)-limit:]), true
	}
	slices.Reverse(page)
	next := ""
	if more {
		next = page[0].SID
		if opts.Direction == chat.Forward {
			next = page[len(page)-1].SID
		}
	}
	// Twilio lists by the time of sending. A message not sent yet has only
	// the time it was created, and may stand elsewhere in the list.
	slices.SortStableFunc(page, func(x, y Message) int { return x.sent().Compare(y.sent()) })
	return page, next, nil
}

// conversation iterates over the messages between a thread's sender and
// user, newest first. Twilio gives times in whole seconds: which of a
// received and a sent message of the same second came first is unknown, and
// the received one counts as the older, as the question before its answer.
func (a *Adapter) conversation(ctx context.Context, t ThreadID, pageSize int) iter.Seq2[Message, error] {
	return func(yield func(Message, error) bool) {
		nextOut, stopOut := iter.Pull2(a.listMessages(ctx, t.Sender, t.Recipient, pageSize))
		defer stopOut()
		nextIn, stopIn := iter.Pull2(a.listMessages(ctx, t.Recipient, t.Sender, pageSize))
		defer stopIn()

		out, outErr, moreOut := nextOut()
		in, inErr, moreIn := nextIn()
		for moreOut || moreIn {
			if err := cmp.Or(outErr, inErr); err != nil {
				yield(Message{}, err)
				return
			}
			if moreIn && (!moreOut || in.sent().After(out.sent())) {
				if !yield(in, nil) {
					return
				}
				in, inErr, moreIn = nextIn()
			} else {
				if !yield(out, nil) {
					return
				}
				out, outErr, moreOut = nextOut()
			}
		}
	}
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
	author := cmp.Or(msg.From, msg.MessagingServiceSID)
	if isMe {
		author = t.Sender
	} else if author == "" {
		author = t.Recipient
	}
	if author == "" {
		return nil, errors.New("twilio: message " + msg.SID + " has no sender")
	}
	botness := chat.NotBot
	if isMe {
		botness = chat.Bot
	}
	return &chat.Message{
		ID:          msg.SID,
		ThreadID:    t.String(),
		Text:        plainBody(t, msg.Body),
		Formatted:   parseBody(t, msg.Body),
		Raw:         msg,
		Author:      chat.Author{UserID: author, UserName: author, FullName: author, IsBot: botness, IsMe: isMe},
		Metadata:    chat.MessageMetadata{DateSent: msg.sent()},
		Attachments: attachments,
	}, nil
}

func hasMedia(m *Message) bool { return m.NumMedia != "" && m.NumMedia != "0" }

// isMessageSID reports whether id is one Twilio gave a message.
func isMessageSID(id string) bool {
	return strings.HasPrefix(id, "SM") || strings.HasPrefix(id, "MM")
}

// isImage reports whether WhatsApp shows an attachment as an image, by its
// MIME type or else the extension of its URL. It takes only JPEG and PNG: a
// WebP becomes a sticker, which has no caption.
func isImage(att chat.Attachment) bool {
	if att.MIMEType != "" {
		t, _, _ := strings.Cut(strings.ToLower(att.MIMEType), ";")
		return t == "image/jpeg" || t == "image/png"
	}
	ext := ""
	if u, err := url.Parse(att.URL); err == nil {
		ext = strings.ToLower(path.Ext(u.Path))
	}
	switch ext {
	case ".jpg", ".jpeg", ".png":
		return att.Type == "" || att.Type == chat.AttachmentImage
	case ".webp", ".gif":
		return false
	}
	return att.Type == chat.AttachmentImage
}
