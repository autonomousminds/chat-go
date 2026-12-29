package outlook

import (
	"bytes"
	"context"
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
	"github.com/autonomousminds/chat-go/internal/pause"
)

const (
	// maxDirectFile is the size from which a file needs an upload session.
	maxDirectFile = 3 << 20
	// maxFile is the largest file an upload session takes.
	maxFile = 150 << 20
	// uploadChunk is how much of a file goes in one request. Graph takes up
	// to 4 MB, in multiples of 320 KiB.
	uploadChunk = 10 * 320 << 10
	// newSubject is the subject of an email that starts a conversation.
	newSubject = "New message"
)

// PostMessage sends m as an email. In a conversation it answers the email being
// handled, or else the newest one from someone else, quoting it; with
// Config.ReplyAll it goes to everyone on that email. On a recipient route it
// starts a new conversation. Markdown is sent as HTML. Files are attached, and
// images are shown below the text; attachments by URL are not supported.
func (a *Adapter) PostMessage(ctx context.Context, threadID string, m chat.PostableMessage) (*chat.SentMessage, error) {
	t, err := a.DecodeThreadID(threadID)
	if err != nil {
		return nil, err
	}
	if err := supported(m); err != nil {
		return nil, err
	}
	if t.Recipient != "" {
		return a.sendNew(ctx, t.Recipient, m)
	}
	e, err := a.answered(ctx, t.ConversationID, func(*Email) bool { return true })
	if err != nil {
		return nil, err
	}
	return a.sendReply(ctx, e, a.recipients(e, a.cfg.ReplyAll), m)
}

// Reply answers the email messageID as PostMessage does. A reply to an email
// that the mailbox sent goes to the people that email went to.
func (a *Adapter) Reply(ctx context.Context, threadID, messageID string, m chat.PostableMessage) (*chat.SentMessage, error) {
	if err := supported(m); err != nil {
		return nil, err
	}
	e, err := a.loadIn(ctx, threadID, messageID)
	if err != nil {
		return nil, err
	}
	return a.sendReply(ctx, e, a.recipients(e, a.cfg.ReplyAll), m)
}

// ReplyTo answers the email messageID as Reply does, but to the people in to,
// whoever is on that email. They all get the text it quotes, also those who
// were not on it. The mailbox itself is left out, and nobody is named twice.
func (a *Adapter) ReplyTo(ctx context.Context, threadID, messageID string, to Recipients, m chat.PostableMessage) (*chat.SentMessage, error) {
	if err := supported(m); err != nil {
		return nil, err
	}
	convert := func(list []Address) ([]Recipient, error) {
		var out []Recipient
		for _, address := range list {
			if !validEmail(address.Address) {
				return nil, fmt.Errorf("outlook: %q is not a single email address", address.Address)
			}
			out = append(out, Recipient{address})
		}
		return out, nil
	}
	direct, err := convert(to.To)
	if err != nil {
		return nil, err
	}
	copied, err := convert(to.Cc)
	if err != nil {
		return nil, err
	}
	r := a.withoutOwn(direct, copied)
	if len(r.To)+len(r.Cc) == 0 {
		return nil, fmt.Errorf("outlook: a reply to message %s needs a recipient other than the mailbox", messageID)
	}
	e, err := a.loadIn(ctx, threadID, messageID)
	if err != nil {
		return nil, err
	}
	return a.sendReply(ctx, e, r, m)
}

// Recipients are the people an email goes to.
type Recipients struct {
	To, Cc []Address
}

// PostEphemeral sends m in the conversation to the address userID alone. It is
// an email like any other: it stays, and can be forwarded. The email it answers
// and quotes is one that this address wrote or received.
func (a *Adapter) PostEphemeral(ctx context.Context, threadID, userID string, m chat.PostableMessage) (*chat.SentMessage, error) {
	if !validEmail(userID) {
		return nil, fmt.Errorf("outlook: %q is not a single email address", userID)
	}
	t, err := a.DecodeThreadID(threadID)
	if err != nil {
		return nil, err
	}
	if err := supported(m); err != nil {
		return nil, err
	}
	if t.Recipient != "" {
		return a.sendNew(ctx, userID, m)
	}
	e, err := a.answered(ctx, t.ConversationID, func(e *Email) bool { return e.isOn(userID) })
	if err != nil {
		return nil, err
	}
	return a.sendReply(ctx, e, recipients{To: []Recipient{{Address{Address: userID}}}, Cc: []Recipient{}}, m)
}

// supported returns an error for what an email cannot carry, before anything is
// sent.
func supported(m chat.PostableMessage) error {
	if len(m.Attachments) > 0 {
		return chat.NotSupported("outlook", "attachments by URL; send Files with their data")
	}
	if _, ok := m.Body.(chat.NativeBody); ok {
		return chat.NotSupported("outlook", "native messages")
	}
	for _, f := range m.Files {
		if len(f.Data) > maxFile {
			return fmt.Errorf("%w: %s has %d bytes", ErrTooLarge, f.Filename, len(f.Data))
		}
	}
	return nil
}

// answered returns the email that a post in a conversation answers: the one
// being handled, or the newest that the mailbox did not send. It must be one
// that may accepts.
func (a *Adapter) answered(ctx context.Context, conversationID string, may func(*Email) bool) (*Email, error) {
	threadID := a.encode(ThreadID{ConversationID: conversationID})
	if m := chat.MessageFrom(ctx); m != nil && m.ThreadID == threadID {
		e, ok := m.Raw.(*Email)
		if !ok { // a message that was queued comes back without its email
			var err error
			if e, err = a.loadIn(ctx, threadID, m.ID); err != nil {
				return nil, err
			}
		}
		if may(e) {
			return e, nil
		}
	}
	refs, err := a.list(ctx, conversationID)
	if err != nil {
		return nil, err
	}
	for _, r := range slices.Backward(refs) {
		e, err := a.load(ctx, r.ID)
		if err != nil {
			return nil, err
		}
		if !a.parse(e).Author.IsMe && may(e) {
			return e, nil
		}
	}
	return nil, ErrNoIncomingMessage
}

// recipients are who an email goes to. The lists are never nil, as null would
// not empty those of a draft.
type recipients struct {
	To []Recipient `json:"toRecipients"`
	Cc []Recipient `json:"ccRecipients"`
}

// recipients returns who an answer to e goes to: its Reply-To or sender, and
// with all everyone else on it, each once and without the mailbox.
func (a *Adapter) recipients(e *Email, all bool) recipients {
	to := e.ReplyTo
	if len(to) == 0 && e.From != nil {
		to = []Recipient{*e.From}
	}
	own := func(r Recipient) bool { return a.IsOwnAddress(r.EmailAddress.Address) }
	cc := []Recipient{}
	if all || !slices.ContainsFunc(to, func(r Recipient) bool { return !own(r) }) {
		to, cc = slices.Concat(to, e.To), e.Cc
	}
	return a.withoutOwn(to, cc)
}

// withoutOwn returns to and cc with each person once and without the mailbox.
func (a *Adapter) withoutOwn(to, cc []Recipient) recipients {
	seen := map[string]bool{}
	unique := func(list []Recipient) []Recipient {
		out := []Recipient{}
		for _, r := range list {
			address := strings.ToLower(r.EmailAddress.Address)
			if address != "" && !a.IsOwnAddress(address) && !seen[address] {
				seen[address] = true
				out = append(out, r)
			}
		}
		return out
	}
	return recipients{To: unique(to), Cc: unique(cc)}
}

// draft is what this package writes of an email.
type draft struct {
	recipients

	Subject string `json:"subject,omitempty"`
	Body    Body   `json:"body"`
}

func (a *Adapter) sendNew(ctx context.Context, address string, m chat.PostableMessage) (*chat.SentMessage, error) {
	content := a.render(m)
	d := draft{
		recipients: recipients{To: []Recipient{{Address{Address: address}}}, Cc: []Recipient{}},
		Subject:    newSubject,
		Body:       Body{ContentType: "html", Content: "<html><body>" + content.html + "</body></html>"},
	}
	e := &Email{}
	if err := a.client.call(ctx, "create message", http.MethodPost, "/messages", asHTML, d, e); err != nil {
		return nil, err
	}
	return a.sendDraft(ctx, e, content, nil)
}

// sendReply sends m as an answer to e. Graph's draft has the subject, the
// headers that keep the conversation together, and the quoted email.
func (a *Adapter) sendReply(ctx context.Context, e *Email, to recipients, m chat.PostableMessage) (*chat.SentMessage, error) {
	if len(to.To)+len(to.Cc) == 0 {
		return nil, fmt.Errorf("outlook: message %s: %w", e.ID, ErrNoIncomingMessage)
	}
	content := a.render(m)
	d := &Email{}
	if err := a.client.call(ctx, "create reply", http.MethodPost, "/messages/"+url.PathEscape(e.ID)+"/createReply", asHTML, nil, d); err != nil {
		return nil, err
	}
	return a.sendDraft(ctx, d, content, &draft{
		recipients: to,
		Body:       Body{ContentType: "html", Content: intoBody(d.Body.Content, content.html)},
	})
}

// sendDraft completes the draft e with changes and the files, and sends it. A
// draft that was not sent is deleted.
func (a *Adapter) sendDraft(ctx context.Context, e *Email, content content, changes *draft) (_ *chat.SentMessage, err error) {
	if e.ID == "" {
		return nil, &chat.PlatformError{Adapter: "outlook", Op: "create message", Err: errors.New("the answer has no message ID")}
	}
	path := "/messages/" + url.PathEscape(e.ID)
	unsent := true
	defer func() {
		if err != nil && unsent {
			err = errors.Join(err, a.discard(ctx, path))
		}
	}()
	if changes != nil {
		if err := a.client.call(ctx, "write reply", http.MethodPatch, path, asHTML, changes, nil); err != nil {
			return nil, err
		}
	}
	for _, f := range content.files {
		if err := a.attach(ctx, path, f); err != nil {
			return nil, err
		}
	}
	err = pause.Finish(ctx, func(ctx context.Context) error {
		unsent = false
		return a.client.call(ctx, "send message", http.MethodPost, path+"/send", asHTML, nil, nil)
	})
	if err != nil {
		// After a refusal it is still a draft. After anything else it may
		// have been sent, and has the same ID then.
		if apiErr, ok := errors.AsType[*APIError](err); ok && apiErr.StatusCode < 500 {
			unsent = true
		}
		return nil, err
	}
	return &chat.SentMessage{ID: e.ID, ThreadID: a.encode(ThreadID{ConversationID: e.ConversationID}), Raw: e}, nil
}

// discard deletes a draft, also when ctx is done.
func (a *Adapter) discard(ctx context.Context, path string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	err := a.client.call(ctx, "delete draft", http.MethodDelete, path, asHTML, nil, nil)
	if apiErr, ok := errors.AsType[*APIError](err); ok && apiErr.NotFound() {
		return nil
	}
	return err
}

// file is a file to send. ContentID is set when the text shows it.
type file struct {
	chat.FileUpload

	contentID string
}

// attach adds a file to a draft.
func (a *Adapter) attach(ctx context.Context, path string, f file) error {
	if len(f.Data) >= maxDirectFile {
		return a.upload(ctx, path, f)
	}
	body := map[string]any{
		"@odata.type":  fileAttachment,
		"name":         f.Filename,
		"contentBytes": f.Data,
	}
	if f.MIMEType != "" {
		body["contentType"] = f.MIMEType
	}
	if f.contentID != "" {
		body["contentId"], body["isInline"] = f.contentID, true
	}
	return a.client.call(ctx, "attach file", http.MethodPost, path+"/attachments", asHTML, body, nil)
}

// upload adds a large file to a draft in pieces.
func (a *Adapter) upload(ctx context.Context, path string, f file) error {
	item := map[string]any{"attachmentType": "file", "name": f.Filename, "size": len(f.Data)}
	if f.MIMEType != "" {
		item["contentType"] = f.MIMEType
	}
	var session struct {
		UploadURL string `json:"uploadUrl"`
	}
	err := a.client.call(ctx, "start upload", http.MethodPost, path+"/attachments/createUploadSession", asHTML, map[string]any{"AttachmentItem": item}, &session)
	if err != nil {
		return err
	}
	for start := 0; start < len(f.Data); start += uploadChunk {
		end := min(start+uploadChunk, len(f.Data))
		if err := a.uploadPart(ctx, session.UploadURL, f.Data[start:end], fmt.Sprintf("bytes %d-%d/%d", start, end-1, len(f.Data))); err != nil {
			return err
		}
	}
	return nil
}

// uploadPart sends one piece of a file. The address carries its own
// authorization, and Graph refuses a request that has another.
func (a *Adapter) uploadPart(ctx context.Context, address string, data []byte, contentRange string) error {
	const op = "upload file"
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, address, bytes.NewReader(data))
	if err != nil {
		return &chat.PlatformError{Adapter: "outlook", Op: op, Err: err}
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("Content-Range", contentRange)
	res, err := a.client.http.Do(req)
	if err != nil {
		if urlErr, ok := errors.AsType[*url.Error](err); ok {
			err = urlErr.Err // without the address, which anyone could upload with
		}
		return &chat.PlatformError{Adapter: "outlook", Op: op, Err: err}
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode > 299 {
		return readError(op, res)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 64<<10)) // to reuse the connection
	return nil
}

// intoBody puts html at the start of the body of page.
func intoBody(page, html string) string {
	if at := bodyTag.FindStringIndex(page); at != nil {
		return page[:at[1]] + html + page[at[1]:]
	}
	return html + page
}

var bodyTag = regexp.MustCompile(`(?i)<body(\s[^>]*)?>`)
