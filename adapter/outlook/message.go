package outlook

import (
	"cmp"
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
	"github.com/autonomousminds/chat-go/internal/plaintext"
)

// Email is an email as Microsoft Graph describes it, with its bodies as plain
// text. It is the Raw of the messages this package makes.
type Email struct {
	ID                string    `json:"id"`
	ConversationID    string    `json:"conversationId"`
	InternetMessageID string    `json:"internetMessageId,omitempty"`
	Subject           string    `json:"subject,omitempty"`
	Received          time.Time `json:"receivedDateTime"`
	IsDraft           bool      `json:"isDraft,omitempty"`
	WebLink           string    `json:"webLink,omitempty"`

	From    *Recipient  `json:"from,omitempty"`
	To      []Recipient `json:"toRecipients,omitempty"`
	Cc      []Recipient `json:"ccRecipients,omitempty"`
	ReplyTo []Recipient `json:"replyTo,omitempty"`

	// Body is the whole email, with the earlier ones it quotes.
	Body Body `json:"body"`
	// UniqueBody is what this email adds to its conversation.
	UniqueBody Body `json:"uniqueBody"`

	Headers     []Header `json:"internetMessageHeaders,omitempty"`
	Attachments []File   `json:"attachments,omitempty"`
}

// Recipient is a person or mailbox on an email.
type Recipient struct {
	EmailAddress Address `json:"emailAddress"`
}

// Address is an email address and the name shown for it.
type Address struct {
	Name    string `json:"name,omitempty"`
	Address string `json:"address"`
}

// Body is the text of an email.
type Body struct {
	ContentType string `json:"contentType"`
	Content     string `json:"content"`
}

// Header is one header of an email.
type Header struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// File describes an attachment of an email.
type File struct {
	// Kind is Graph's type: "#microsoft.graph.fileAttachment",
	// "#microsoft.graph.itemAttachment" for an email or event, or
	// "#microsoft.graph.referenceAttachment" for a link to a file.
	Kind     string `json:"@odata.type,omitempty"`
	ID       string `json:"id"`
	Name     string `json:"name"`
	MIMEType string `json:"contentType,omitempty"`
	Size     int64  `json:"size,omitempty"`
	// IsInline reports whether the file is shown in the text, as a pasted
	// screenshot and a logo in a signature both are.
	IsInline bool `json:"isInline,omitempty"`
	// Item is what an itemAttachment holds.
	Item *Item `json:"item,omitempty"`
}

// Item is an Outlook item attached to an email.
type Item struct {
	// Kind is Graph's type, such as "#microsoft.graph.message",
	// "#microsoft.graph.event" or "#microsoft.graph.contact".
	Kind string `json:"@odata.type"`
}

// Header returns the first value of the named header, or "".
func (e *Email) Header(name string) string {
	for _, h := range e.Headers {
		if strings.EqualFold(h.Name, name) {
			return h.Value
		}
	}
	return ""
}

// Text returns what the email adds to its conversation, or all of it when
// that is nothing, as for one that is forwarded without a comment.
func (e *Email) Text() string {
	return cmp.Or(cleanText(e.UniqueBody.Content), cleanText(e.Body.Content))
}

// isOn reports whether address wrote the email or is one of its recipients.
func (e *Email) isOn(address string) bool {
	all := slices.Concat(e.To, e.Cc)
	if e.From != nil {
		all = append(all, *e.From)
	}
	return slices.ContainsFunc(all, func(r Recipient) bool { return strings.EqualFold(r.EmailAddress.Address, address) })
}

// IsAutomatic reports whether the email says that no person wrote it: an
// out-of-office reply, a delivery report or a mailing. Answering one can start
// an endless exchange.
func (e *Email) IsAutomatic() bool {
	auto := strings.ToLower(strings.TrimSpace(e.Header("Auto-Submitted")))
	precedence := strings.ToLower(strings.TrimSpace(e.Header("Precedence")))
	return auto != "" && auto != "no" && !strings.HasPrefix(auto, "no;") ||
		slices.Contains([]string{"bulk", "junk", "auto_reply"}, precedence) ||
		e.Header("X-Autoreply") != ""
}

// IsSenderVerified reports whether Exchange found that the email comes from
// the domain in its From address: it was sent inside the organization, or
// passed DMARC, or has a valid DKIM signature of that domain. Anyone can write
// any From address, so check this before trusting it with anything.
func (e *Email) IsSenderVerified() bool {
	if e.From == nil {
		return false
	}
	// Exchange removes this header from mail that comes from outside.
	if strings.EqualFold(strings.TrimSpace(e.Header("X-MS-Exchange-Organization-AuthAs")), "Internal") {
		return true
	}
	_, domain, ok := strings.Cut(strings.ToLower(e.From.EmailAddress.Address), "@")
	if !ok || domain == "" {
		return false
	}
	// Exchange writes its own on top. The sender may have added others.
	results := headerComment.ReplaceAllString(strings.ToLower(e.Header("Authentication-Results")), " ")
	for check := range strings.SplitSeq(results, ";") {
		fields := strings.Fields(check)
		switch {
		case slices.Contains(fields, "dmarc=pass"), slices.Contains(fields, "dmarc=bestguesspass"):
			if slices.Contains(fields, "header.from="+domain) {
				return true
			}
		case slices.Contains(fields, "dkim=pass"):
			for _, f := range fields {
				if d, ok := strings.CutPrefix(f, "header.d="); ok && d != "" && (domain == d || strings.HasSuffix(domain, "."+d)) {
					return true
				}
			}
		}
	}
	return false
}

var headerComment = regexp.MustCompile(`\([^()]*\)`)

// emailFields are the properties an Email is read from.
const emailFields = "id,conversationId,internetMessageId,subject,receivedDateTime,isDraft,webLink,from,toRecipients,ccRecipients,replyTo,body,uniqueBody,internetMessageHeaders"

// load fetches an email and the list of its attachments.
func (a *Adapter) load(ctx context.Context, id string) (*Email, error) {
	path := "/messages/" + url.PathEscape(id)
	e := &Email{}
	if err := a.client.call(ctx, "get message", http.MethodGet, path+"?$select="+emailFields, asText, nil, e); err != nil {
		return nil, err
	}
	// hasAttachments is false for an email that has only inline ones, so it
	// does not save the call.
	_, err := each(ctx, a.client, "list attachments", path+"/attachments?$select=id,name,contentType,size,isInline", func(f File) {
		e.Attachments = append(e.Attachments, f)
	})
	if err != nil {
		return nil, err
	}
	for i, f := range e.Attachments {
		if f.Kind != itemAttachment {
			continue
		}
		// The list does not say whether it is an email, an event or a contact.
		item := path + "/attachments/" + url.PathEscape(f.ID) + "?$expand=microsoft.graph.itemAttachment/item"
		err := a.client.call(ctx, "get attached item", http.MethodGet, item, asText, nil, &e.Attachments[i])
		if apiErr, ok := errors.AsType[*APIError](err); errors.Is(err, ErrTooLarge) || ok && apiErr.StatusCode < 500 {
			continue // the email can be read without knowing
		}
		if err != nil {
			return nil, err
		}
	}
	return e, nil
}

// parse converts an email to a chat.Message. Its text is what the email adds
// to the conversation, as plain text and not Markdown.
func (a *Adapter) parse(e *Email) *chat.Message {
	author := chat.Author{UserID: "unknown", UserName: "unknown", FullName: "unknown"}
	if e.From != nil && e.From.EmailAddress.Address != "" {
		from := e.From.EmailAddress
		address := strings.ToLower(from.Address)
		author = chat.Author{UserID: address, UserName: address, Email: address, FullName: cmp.Or(from.Name, address)}
		author.IsMe = a.IsOwnAddress(address)
	}
	if e.IsAutomatic() {
		author.IsBot = chat.Bot
	}
	text := e.Text()
	m := &chat.Message{
		ID:        e.ID,
		ThreadID:  a.encode(ThreadID{ConversationID: e.ConversationID}),
		Text:      text,
		Formatted: plaintext.Parse(strings.Split(text, "\n\n")...),
		Raw:       e,
		Author:    author,
		Metadata:  chat.MessageMetadata{DateSent: e.Received},
	}
	// An email to the bot alone is meant for it. With others on it, only
	// its text can tell.
	if a.isOnlyRecipient(e) {
		m.IsMention, m.MentionChecked = true, true
	}
	for _, f := range e.Attachments {
		m.Attachments = append(m.Attachments, a.attachment(e.ID, f))
	}
	return m
}

// isOnlyRecipient reports whether the email went to the mailbox and nobody
// else.
func (a *Adapter) isOnlyRecipient(e *Email) bool {
	all := slices.Concat(e.To, e.Cc)
	return len(all) > 0 && !slices.ContainsFunc(all, func(r Recipient) bool {
		return !a.IsOwnAddress(r.EmailAddress.Address)
	})
}

// Kinds of attachments, as in File.Kind.
const (
	fileAttachment      = "#microsoft.graph.fileAttachment"
	itemAttachment      = "#microsoft.graph.itemAttachment"
	referenceAttachment = "#microsoft.graph.referenceAttachment"
)

// itemFormats are the formats that Graph gives attached items in.
var itemFormats = map[string]struct{ mimeType, extension string }{
	"#microsoft.graph.message":      {"message/rfc822", ".eml"},
	"#microsoft.graph.eventMessage": {"message/rfc822", ".eml"},
	"#microsoft.graph.event":        {"text/calendar", ".ics"},
	"#microsoft.graph.contact":      {"text/vcard", ".vcf"},
}

func (a *Adapter) attachment(messageID string, f File) chat.Attachment {
	att := chat.Attachment{Name: f.Name, MIMEType: f.MIMEType, Size: f.Size}
	switch f.Kind {
	case itemAttachment: // downloaded in the usual format of such an item
		if f.Item == nil {
			break
		}
		format, ok := itemFormats[f.Item.Kind]
		if !ok {
			break
		}
		att.MIMEType = format.mimeType
		if !strings.HasSuffix(strings.ToLower(att.Name), format.extension) {
			att.Name += format.extension
		}
	case referenceAttachment:
		att.Type = chat.AttachmentFile
		return att // the file is somewhere else, and the app may not read it
	}
	att.Type = attachmentType(att.MIMEType)
	att.FetchMetadata = map[string]string{"mailbox": a.mailbox, "messageId": messageID, "attachmentId": f.ID}
	if f.IsInline {
		att.FetchMetadata["inline"] = "true"
	}
	return a.RehydrateAttachment(att)
}

// RehydrateAttachment restores the download of an attachment read back from
// the state store.
func (a *Adapter) RehydrateAttachment(att chat.Attachment) chat.Attachment {
	meta := att.FetchMetadata
	if meta["messageId"] == "" || meta["attachmentId"] == "" {
		return att
	}
	att.Fetch = func(ctx context.Context) (io.ReadCloser, error) {
		if meta["mailbox"] != a.mailbox {
			return nil, ErrOtherMailbox
		}
		path := fmt.Sprintf("/messages/%s/attachments/%s/$value", url.PathEscape(meta["messageId"]), url.PathEscape(meta["attachmentId"]))
		res, err := a.client.open(ctx, "download attachment", http.MethodGet, path, asText, nil)
		if err != nil {
			return nil, err
		}
		return res.Body, nil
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

// cleanText tidies the text that Exchange makes of an HTML email.
func cleanText(s string) string {
	s = strings.NewReplacer("\r\n", "\n", "\u00a0", " ", "\u200b", "").Replace(s)
	s = inlineImage.ReplaceAllString(s, "")
	s = blankLines.ReplaceAllString(s, "\n\n")
	return strings.TrimSpace(s)
}

var (
	inlineImage = regexp.MustCompile(`\[cid:[^\]\s]*\]`)
	blankLines  = regexp.MustCompile(`\n[ \t]*\n\s*\n`)
)
