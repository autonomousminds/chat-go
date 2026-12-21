package gmail

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net/mail"
	"net/textproto"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/text/encoding/htmlindex"
)

// Limits on parsing and composing MIME.
const (
	maxHeaderSize = 64 << 10
	maxNesting    = 30
	maxHeaderLen  = 998
	maxRecipients = 100
	maxReferences = 100
)

// Email is a parsed message: its addresses, threading headers, text and
// files. Treat its content and sender as untrusted: a From header is not
// proof of who sent it.
type Email struct {
	// Message is the API message it was parsed from.
	Message *Message `json:"message"`

	From    *Address  `json:"from,omitempty"`
	ReplyTo []Address `json:"replyTo,omitempty"`
	To      []Address `json:"to,omitempty"`
	Cc      []Address `json:"cc,omitempty"`
	Subject string    `json:"subject,omitempty"`
	// MessageID is the Message-ID header, such as "<abc@example.com>".
	MessageID string `json:"messageId,omitempty"`
	// References is the References header as sent.
	References string    `json:"references,omitempty"`
	Date       time.Time `json:"date,omitzero"`

	// Text is the plain text body, or the HTML body converted to text when
	// there is no plain text.
	Text        string `json:"text"`
	HTML        string `json:"html,omitempty"`
	Attachments []File `json:"attachments,omitempty"`
}

// Address is an email address with an optional display name.
type Address struct {
	Address string `json:"address"`
	Name    string `json:"name,omitempty"`
}

// File is an email attachment.
type File struct {
	Filename string `json:"filename"`
	MIMEType string `json:"mimeType"`
	Data     []byte `json:"data"`
}

// Continuation is what a reply in a conversation needs: the native IDs,
// the recipients, the subject and the RFC 5322 reply headers. It is
// serializable, and its JSON matches the TypeScript SDK's.
type Continuation struct {
	Mailbox    string    `json:"mailbox"`
	ThreadID   string    `json:"threadId"`
	MessageID  string    `json:"messageId"`
	Subject    string    `json:"subject"`
	InReplyTo  string    `json:"inReplyTo"`
	References []string  `json:"references"`
	To         []Address `json:"to"`
	Cc         []Address `json:"cc,omitempty"`
}

// Outgoing is an email to compose.
type Outgoing struct {
	// From is the sender. Client.Send and Client.CreateDraft set it to the
	// mailbox.
	From string
	// To and Cc default to the continuation's recipients.
	To []Address
	Cc []Address
	// Subject is used when there is no continuation, whose subject wins.
	Subject string
	// Continuation makes the email a reply in a conversation.
	Continuation *Continuation
	// Text is the plain text body. Required, even when HTML is set.
	Text string
	// HTML is an optional HTML alternative.
	HTML        string
	Attachments []File
}

// ParseMessage parses a message's MIME source. It returns an error
// wrapping ErrTooLarge for a source over MaxMessageSize, and ErrFormat for
// one that cannot be parsed.
func ParseMessage(m *Message) (*Email, error) {
	src, err := decodeRaw(m.Raw)
	if err != nil {
		return nil, err
	}
	return parseMIME(m, src)
}

// ExtractContinuation returns what a reply to e needs. The reply goes to
// the Reply-To addresses, or else to the sender. With replyAll, it also
// goes to the original To and Cc, without mailbox and without duplicates;
// Bcc is never copied, and aliases and mailing lists are not expanded.
func ExtractContinuation(e *Email, mailbox string, replyAll bool) (*Continuation, error) {
	account, err := normalizeMailbox(mailbox)
	if err != nil {
		return nil, err
	}
	recipients := e.ReplyTo
	if len(recipients) == 0 && e.From != nil {
		recipients = []Address{*e.From}
	}
	c := &Continuation{
		Mailbox:   account,
		ThreadID:  e.Message.ThreadID,
		MessageID: e.Message.ID,
		Subject:   e.Subject,
		InReplyTo: e.MessageID,
		To:        recipients,
	}
	if replyAll {
		seen := map[string]bool{}
		c.To = unique(append(append([]Address(nil), recipients...), e.To...), account, seen)
		c.Cc = unique(e.Cc, account, seen)
	}
	refs := referencePattern.FindAllString(e.References, -1)
	refs = refs[max(0, len(refs)-(maxReferences-1)):]
	if !slices.Contains(refs, c.InReplyTo) {
		refs = append(refs, c.InReplyTo)
	}
	c.References = refs
	if err := c.validate(); err != nil {
		return nil, err
	}
	return c, nil
}

// Compose writes out as a MIME message and returns it base64url-encoded,
// ready for Client.SendRaw. It returns an error wrapping ErrTooLarge for a
// message over MaxMessageSize.
func Compose(out Outgoing) (string, error) {
	from, err := normalizeMailbox(out.From)
	if err != nil {
		return "", err
	}
	c := out.Continuation
	if c != nil {
		if err := c.validate(); err != nil {
			return "", err
		}
	}
	to, cc, subject := out.To, out.Cc, out.Subject
	if to == nil && c != nil {
		to = c.To
	}
	if cc == nil && c != nil {
		cc = c.Cc
	}
	if c != nil {
		subject = c.Subject
	}
	if len(to) == 0 || len(to) > maxRecipients || len(cc) > maxRecipients {
		return "", fmt.Errorf("gmail: an email needs 1 to %d To and at most %d Cc recipients", maxRecipients, maxRecipients)
	}
	if err := checkHeader("subject", subject); err != nil {
		return "", err
	}

	var buf bytes.Buffer
	h := func(name, value string) { fmt.Fprintf(&buf, "%s: %s\r\n", name, value) }
	h("From", from)
	for _, field := range []struct {
		name  string
		addrs []Address
	}{{"To", to}, {"Cc", cc}} {
		if len(field.addrs) == 0 {
			continue
		}
		list := make([]string, len(field.addrs))
		for i, a := range field.addrs {
			if err := checkAddress(a); err != nil {
				return "", err
			}
			list[i] = (&mail.Address{Name: a.Name, Address: a.Address}).String()
		}
		h(field.name, strings.Join(list, ", "))
	}
	h("Subject", mime.QEncoding.Encode("utf-8", subject))
	if c != nil {
		h("In-Reply-To", c.InReplyTo)
		h("References", strings.Join(c.References, " "))
	}
	h("Date", time.Now().Format(time.RFC1123Z))
	h("MIME-Version", "1.0")
	if err := writeBody(&buf, out); err != nil {
		return "", err
	}
	if buf.Len() > MaxMessageSize {
		return "", fmt.Errorf("gmail: %w: over the 25 MB sending limit", ErrTooLarge)
	}
	return base64.RawURLEncoding.EncodeToString(buf.Bytes()), nil
}

// writeBody writes the Content-Type header and body: text, with HTML as an
// alternative, and attachments in a mixed multipart.
func writeBody(buf *bytes.Buffer, out Outgoing) error {
	textParts := []leaf{{"text/plain; charset=UTF-8", "", []byte(out.Text)}}
	if out.HTML != "" {
		textParts = append(textParts, leaf{"text/html; charset=UTF-8", "", []byte(out.HTML)})
	}
	var files []leaf
	for _, f := range out.Attachments {
		if err := checkHeader("filename", f.Filename); err != nil {
			return err
		}
		mimeType := f.MIMEType
		if mimeType == "" {
			mimeType = "application/octet-stream"
		}
		if err := checkHeader("MIME type", mimeType); err != nil {
			return err
		}
		mt, _, err := mime.ParseMediaType(mimeType)
		if err != nil {
			return fmt.Errorf("gmail: attachment %q: MIME type %q: %w", f.Filename, mimeType, err)
		}
		files = append(files, leaf{mime.FormatMediaType(mt, map[string]string{"name": f.Filename}), mime.FormatMediaType("attachment", map[string]string{"filename": f.Filename}), f.Data})
	}

	switch {
	case len(files) == 0 && len(textParts) == 1:
		return textParts[0].write(buf, true)
	case len(files) == 0:
		return writeMultipart(buf, "alternative", textParts)
	}
	mw := multipart.NewWriter(buf)
	fmt.Fprintf(buf, "Content-Type: multipart/mixed; boundary=%s\r\n\r\n", mw.Boundary())
	var first bytes.Buffer
	if len(textParts) == 1 {
		if err := textParts[0].write(&first, true); err != nil {
			return err
		}
	} else if err := writeMultipart(&first, "alternative", textParts); err != nil {
		return err
	}
	if err := rawPart(mw, first.Bytes()); err != nil {
		return err
	}
	for _, f := range files {
		var part bytes.Buffer
		if err := f.write(&part, true); err != nil {
			return err
		}
		if err := rawPart(mw, part.Bytes()); err != nil {
			return err
		}
	}
	return mw.Close()
}

// leaf is a single-part entity, written base64-encoded.
type leaf struct {
	contentType string
	disposition string
	data        []byte
}

// write writes the leaf's headers, a blank line and its body.
func (l leaf) write(w io.Writer, headers bool) error {
	var b strings.Builder
	if headers {
		fmt.Fprintf(&b, "Content-Type: %s\r\nContent-Transfer-Encoding: base64\r\n", l.contentType)
		if l.disposition != "" {
			fmt.Fprintf(&b, "Content-Disposition: %s\r\n", l.disposition)
		}
		b.WriteString("\r\n")
	}
	enc := base64.StdEncoding.EncodeToString(l.data)
	for len(enc) > 76 {
		b.WriteString(enc[:76] + "\r\n")
		enc = enc[76:]
	}
	b.WriteString(enc + "\r\n")
	_, err := io.WriteString(w, b.String())
	return err
}

// writeMultipart writes a multipart entity of the leaves, with its
// Content-Type header.
func writeMultipart(buf *bytes.Buffer, subtype string, parts []leaf) error {
	mw := multipart.NewWriter(buf)
	fmt.Fprintf(buf, "Content-Type: multipart/%s; boundary=%s\r\n\r\n", subtype, mw.Boundary())
	for _, p := range parts {
		var part bytes.Buffer
		if err := p.write(&part, true); err != nil {
			return err
		}
		if err := rawPart(mw, part.Bytes()); err != nil {
			return err
		}
	}
	return mw.Close()
}

// rawPart adds an entity whose headers are already written in entity.
func rawPart(mw *multipart.Writer, entity []byte) error {
	head, body, ok := bytes.Cut(entity, []byte("\r\n\r\n"))
	if !ok {
		return errors.New("gmail: malformed MIME part")
	}
	h := make(textproto.MIMEHeader)
	for line := range strings.SplitSeq(string(head), "\r\n") {
		name, value, _ := strings.Cut(line, ": ")
		h.Add(name, value)
	}
	w, err := mw.CreatePart(h)
	if err != nil {
		return err
	}
	_, err = w.Write(body)
	return err
}

func decodeRaw(raw string) ([]byte, error) {
	trimmed := strings.TrimRight(raw, "=")
	if base64.RawURLEncoding.DecodedLen(len(trimmed)) > MaxMessageSize {
		return nil, fmt.Errorf("gmail: %w: the message is over 25 MiB", ErrTooLarge)
	}
	src, err := base64.RawURLEncoding.DecodeString(trimmed)
	if err != nil {
		return nil, fmt.Errorf("gmail: %w: the raw message is not base64url: %w", ErrFormat, err)
	}
	return src, nil
}

func parseMIME(m *Message, src []byte) (*Email, error) {
	if end := headerEnd(src); end < 0 || end > maxHeaderSize {
		return nil, fmt.Errorf("gmail: %w: the header is missing or over 64 KiB", ErrFormat)
	}
	msg, err := mail.ReadMessage(bytes.NewReader(src))
	if err != nil {
		return nil, fmt.Errorf("gmail: %w: %w", ErrFormat, err)
	}
	dec := &mime.WordDecoder{CharsetReader: charsetReader}
	header := func(name string) string {
		v := msg.Header.Get(name)
		if d, err := dec.DecodeHeader(v); err == nil {
			return d
		}
		return v
	}
	parser := &mail.AddressParser{WordDecoder: dec}
	list := func(name string) []Address {
		v := msg.Header.Get(name)
		if v == "" {
			return nil
		}
		addrs, err := parser.ParseList(v)
		if err != nil {
			return nil // an unreadable optional header leaves no recipients, as an email client shows it
		}
		out := make([]Address, len(addrs))
		for i, a := range addrs {
			out[i] = Address{Address: a.Address, Name: a.Name}
		}
		return out
	}
	e := &Email{
		Message:    m,
		ReplyTo:    list("Reply-To"),
		To:         list("To"),
		Cc:         list("Cc"),
		Subject:    header("Subject"),
		MessageID:  strings.TrimSpace(msg.Header.Get("Message-ID")),
		References: msg.Header.Get("References"),
	}
	if from := list("From"); len(from) > 0 {
		e.From = &from[0]
	}
	if d, err := msg.Header.Date(); err == nil {
		e.Date = d
	}
	var texts, htmls []string
	err = walk(textproto.MIMEHeader(msg.Header), msg.Body, 0, func(p part) {
		switch {
		case p.attachment:
			e.Attachments = append(e.Attachments, File{Filename: p.filename, MIMEType: p.mediaType, Data: p.data})
		case p.mediaType == "text/html":
			htmls = append(htmls, toUTF8(p.data, p.charset))
		default:
			texts = append(texts, toUTF8(p.data, p.charset))
		}
	})
	if err != nil {
		return nil, fmt.Errorf("gmail: %w: %w", ErrFormat, err)
	}
	e.HTML = strings.Join(htmls, "\n")
	if len(texts) > 0 {
		e.Text = strings.Join(texts, "\n")
	} else {
		e.Text = htmlToText(e.HTML)
	}
	return e, nil
}

// part is a decoded leaf of a MIME tree.
type part struct {
	mediaType, charset, filename string
	attachment                   bool
	data                         []byte
}

// walk calls fn for each leaf of the entity with header h and body r.
func walk(h textproto.MIMEHeader, r io.Reader, depth int, fn func(part)) error {
	if depth > maxNesting {
		return fmt.Errorf("MIME parts nested deeper than %d", maxNesting)
	}
	mediaType, params, err := mime.ParseMediaType(h.Get("Content-Type"))
	if err != nil {
		mediaType, params = "text/plain", map[string]string{}
	}
	if strings.HasPrefix(mediaType, "multipart/") {
		boundary := params["boundary"]
		if boundary == "" {
			return errors.New("a multipart entity has no boundary")
		}
		mr := multipart.NewReader(r, boundary)
		for {
			p, err := mr.NextRawPart()
			if err == io.EOF {
				return nil
			}
			if err != nil {
				return err
			}
			if err := walk(p.Header, p, depth+1, fn); err != nil {
				return err
			}
		}
	}
	data, err := io.ReadAll(decodeTransfer(h.Get("Content-Transfer-Encoding"), r))
	if err != nil {
		return err
	}
	disposition, dparams, _ := mime.ParseMediaType(h.Get("Content-Disposition"))
	dec := &mime.WordDecoder{CharsetReader: charsetReader}
	filename := dparams["filename"]
	if filename == "" {
		filename = params["name"]
	}
	if d, err := dec.DecodeHeader(filename); err == nil {
		filename = d
	}
	p := part{mediaType: mediaType, charset: params["charset"], filename: filename, data: data}
	isText := mediaType == "text/plain" || mediaType == "text/html"
	p.attachment = disposition == "attachment" || !isText || (filename != "" && disposition != "inline")
	if p.attachment && p.filename == "" {
		p.filename = "attachment"
	}
	fn(p)
	return nil
}

func decodeTransfer(encoding string, r io.Reader) io.Reader {
	switch strings.ToLower(strings.TrimSpace(encoding)) {
	case "base64":
		return base64.NewDecoder(base64.StdEncoding, &base64Cleaner{r: bufio.NewReader(r)})
	case "quoted-printable":
		return quotedprintable.NewReader(r)
	}
	return r
}

// base64Cleaner drops the characters that are not base64, such as line
// breaks and spaces, which mail wraps base64 with.
type base64Cleaner struct{ r *bufio.Reader }

func (c *base64Cleaner) Read(p []byte) (int, error) {
	n := 0
	for n < len(p) {
		b, err := c.r.ReadByte()
		if err != nil {
			if n > 0 {
				return n, nil
			}
			return 0, err
		}
		if 'A' <= b && b <= 'Z' || 'a' <= b && b <= 'z' || '0' <= b && b <= '9' || b == '+' || b == '/' || b == '=' {
			p[n] = b
			n++
		}
	}
	return n, nil
}

// toUTF8 converts text in charset to UTF-8. Unknown charsets keep their
// bytes, with invalid UTF-8 replaced.
func toUTF8(data []byte, charset string) string {
	if charset != "" && !strings.EqualFold(charset, "utf-8") && !strings.EqualFold(charset, "us-ascii") {
		if enc, err := htmlindex.Get(charset); err == nil {
			if out, err := enc.NewDecoder().Bytes(data); err == nil {
				data = out
			}
		}
	}
	if utf8.Valid(data) {
		return string(data)
	}
	return strings.ToValidUTF8(string(data), "\uFFFD")
}

func charsetReader(charset string, input io.Reader) (io.Reader, error) {
	enc, err := htmlindex.Get(charset)
	if err != nil {
		return nil, err
	}
	return enc.NewDecoder().Reader(input), nil
}

// headerEnd returns where the header ends, or -1.
func headerEnd(src []byte) int {
	crlf, lf := bytes.Index(src, []byte("\r\n\r\n")), bytes.Index(src, []byte("\n\n"))
	switch {
	case crlf < 0:
		return lf
	case lf < 0:
		return crlf
	}
	return min(crlf, lf)
}

var (
	referencePattern = regexp.MustCompile(`<[^<>\s]+>`)
	messageIDPattern = regexp.MustCompile(`^<[^<>\s]+>$`)
)

func (c *Continuation) validate() error {
	switch {
	case !validIdentifier(c.ThreadID) || !validIdentifier(c.MessageID):
		return errors.New("gmail: continuation: invalid thread or message ID")
	case len(c.To) == 0 || len(c.To) > maxRecipients || len(c.Cc) > maxRecipients:
		return fmt.Errorf("gmail: continuation: needs 1 to %d recipients", maxRecipients)
	case len(c.References) > maxReferences:
		return fmt.Errorf("gmail: continuation: more than %d references", maxReferences)
	case !messageIDPattern.MatchString(c.InReplyTo) || len(c.InReplyTo) > maxHeaderLen:
		return fmt.Errorf("gmail: continuation: the message has no usable Message-ID (%q)", c.InReplyTo)
	}
	if _, err := normalizeMailbox(c.Mailbox); err != nil {
		return err
	}
	if err := checkHeader("subject", c.Subject); err != nil {
		return err
	}
	for _, r := range c.References {
		if !messageIDPattern.MatchString(r) || len(r) > maxHeaderLen {
			return fmt.Errorf("gmail: continuation: invalid reference %q", r)
		}
	}
	for _, a := range append(append([]Address(nil), c.To...), c.Cc...) {
		if err := checkAddress(a); err != nil {
			return err
		}
	}
	return nil
}

// unique drops account and addresses already seen. Addresses match with
// the local part as written and the domain in any case.
func unique(in []Address, account string, seen map[string]bool) []Address {
	var out []Address
	for _, a := range in {
		at := strings.LastIndexByte(a.Address, '@')
		key := a.Address[:max(at, 0)] + strings.ToLower(a.Address[max(at, 0):])
		if strings.EqualFold(a.Address, account) || seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, a)
	}
	return out
}

func checkAddress(a Address) error {
	if !validEmail(a.Address) {
		return fmt.Errorf("gmail: invalid email address %q", a.Address)
	}
	return checkHeader("address name", a.Name)
}

func checkHeader(what, v string) error {
	if len(v) > maxHeaderLen || strings.ContainsAny(v, "\r\n\x00") {
		return fmt.Errorf("gmail: the %s is over %d characters or holds a line break", what, maxHeaderLen)
	}
	return nil
}

// validEmail reports whether s is a bare email address.
func validEmail(s string) bool {
	if len(s) > 320 || !strings.Contains(s, "@") {
		return false
	}
	a, err := mail.ParseAddress(s)
	return err == nil && a.Name == "" && a.Address == s
}

// normalizeMailbox checks that s is an email address and lowercases it.
func normalizeMailbox(s string) (string, error) {
	if !validEmail(s) {
		return "", fmt.Errorf("gmail: the mailbox %q is not an email address", s)
	}
	return strings.ToLower(s), nil
}
