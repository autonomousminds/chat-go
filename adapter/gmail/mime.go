package gmail

import (
	"bytes"
	"cmp"
	"encoding/base64"
	"errors"
	"fmt"
	"iter"
	"maps"
	"mime"
	"mime/multipart"
	"net/mail"
	"net/textproto"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// Limits on parsing and composing MIME.
const (
	maxHeaderSize = 64 << 10
	maxNesting    = 30
	maxParts      = 10_000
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

	// From is the sender. It is nil when the header has no address, or
	// several, which could pass one sender off as another.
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

	// Text is the plain text body, with "\n" line breaks. HTML without a
	// plain text version is converted to text.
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
// the Reply-To addresses, or else to the sender; when the mailbox itself sent
// e, to the people it went to, as in Gmail. With replyAll, it also
// goes to the original To and Cc, without duplicates, and without mailbox
// unless nobody else is left in To.
// Malformed addresses are left out. Bcc is never copied, and aliases and
// mailing lists are not expanded.
func ExtractContinuation(e *Email, mailbox string, replyAll bool) (*Continuation, error) {
	account, err := normalizeMailbox(mailbox)
	if err != nil {
		return nil, err
	}
	usable := func(list []Address) []Address {
		return slices.DeleteFunc(slices.Clone(list), func(a Address) bool { return checkAddress(a) != nil })
	}
	recipients := usable(e.ReplyTo)
	if to := usable(e.To); len(to) > 0 && e.Message.hasLabel([]string{sentLabel}) {
		recipients = to
	}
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
		c.To = unique(slices.Concat(recipients, usable(e.To)), account, seen)
		c.Cc = unique(usable(e.Cc), account, seen)
		if len(c.To) == 0 {
			c.To = recipients // an email needs one, even if it is the mailbox
		}
	}
	refs := slices.DeleteFunc(referencePattern.FindAllString(e.References, -1), func(r string) bool { return len(r) > maxHeaderLen })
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
	h := func(name, value string) {
		// Fold between encoded words: a line holds at most 998 characters.
		fmt.Fprintf(&buf, "%s: %s\r\n", name, strings.ReplaceAll(value, "?= =?", "?=\r\n =?"))
	}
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
		h(field.name, strings.Join(list, ",\r\n "))
	}
	h("Subject", mime.QEncoding.Encode("utf-8", subject))
	if c != nil {
		h("In-Reply-To", c.InReplyTo)
		h("References", strings.Join(c.References, "\r\n "))
	}
	h("Date", time.Now().Format(time.RFC1123Z))
	h("MIME-Version", "1.0")
	if err := writeBody(&buf, out); err != nil {
		return "", err
	}
	if buf.Len() > MaxMessageSize {
		return "", fmt.Errorf("%w: over the 25 MB sending limit", ErrTooLarge)
	}
	return base64.RawURLEncoding.EncodeToString(buf.Bytes()), nil
}

// writeBody writes the Content-Type header and body: text, with HTML as an
// alternative, and attachments in a mixed multipart.
func writeBody(buf *bytes.Buffer, out Outgoing) error {
	content := leaf("text/plain; charset=UTF-8", []byte(out.Text))
	if out.HTML != "" {
		var err error
		if content, err = multipartOf("alternative", content, leaf("text/html; charset=UTF-8", []byte(out.HTML))); err != nil {
			return err
		}
	}
	if len(out.Attachments) > 0 {
		parts := []entity{content}
		for _, f := range out.Attachments {
			p, err := attachment(f)
			if err != nil {
				return err
			}
			parts = append(parts, p)
		}
		var err error
		if content, err = multipartOf("mixed", parts...); err != nil {
			return err
		}
	}
	for _, name := range slices.Sorted(maps.Keys(content.header)) {
		fmt.Fprintf(buf, "%s: %s\r\n", name, content.header.Get(name))
	}
	buf.WriteString("\r\n")
	buf.Write(content.body)
	return nil
}

// entity is a MIME entity with its body already encoded.
type entity struct {
	header textproto.MIMEHeader
	body   []byte
}

// leaf returns a single-part entity, base64-encoded.
func leaf(contentType string, data []byte) entity {
	enc := base64.StdEncoding.EncodeToString(data)
	var b bytes.Buffer
	for len(enc) > 76 {
		b.WriteString(enc[:76] + "\r\n")
		enc = enc[76:]
	}
	b.WriteString(enc + "\r\n")
	return entity{textproto.MIMEHeader{"Content-Type": {contentType}, "Content-Transfer-Encoding": {"base64"}}, b.Bytes()}
}

func attachment(f File) (entity, error) {
	if err := checkHeader("filename", f.Filename); err != nil {
		return entity{}, err
	}
	mimeType := cmp.Or(f.MIMEType, "application/octet-stream")
	if err := checkHeader("MIME type", mimeType); err != nil {
		return entity{}, err
	}
	mediaType, params, err := mime.ParseMediaType(mimeType)
	if err != nil {
		return entity{}, fmt.Errorf("gmail: attachment %q: MIME type %q: %w", f.Filename, mimeType, err)
	}
	params["name"] = f.Filename
	e := leaf(mime.FormatMediaType(mediaType, params), f.Data)
	e.header.Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": f.Filename}))
	return e, nil
}

// multipartOf returns a multipart entity of parts.
func multipartOf(subtype string, parts ...entity) (entity, error) {
	var b bytes.Buffer
	mw := multipart.NewWriter(&b)
	for _, p := range parts {
		w, err := mw.CreatePart(p.header)
		if err != nil {
			return entity{}, err
		}
		if _, err := w.Write(p.body); err != nil {
			return entity{}, err
		}
	}
	if err := mw.Close(); err != nil {
		return entity{}, err
	}
	return entity{textproto.MIMEHeader{"Content-Type": {"multipart/" + subtype + "; boundary=" + mw.Boundary()}}, b.Bytes()}, nil
}

func decodeRaw(raw string) ([]byte, error) {
	trimmed := strings.TrimRight(raw, "=")
	if base64.RawURLEncoding.DecodedLen(len(trimmed)) > MaxMessageSize {
		return nil, fmt.Errorf("%w: the message is over 25 MiB", ErrTooLarge)
	}
	src, err := base64.RawURLEncoding.DecodeString(trimmed)
	if err != nil {
		return nil, fmt.Errorf("%w: the raw message is not base64url: %w", ErrFormat, err)
	}
	return src, nil
}

func parseMIME(m *Message, src []byte) (*Email, error) {
	h, content, err := readHeader(src)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrFormat, err)
	}
	e := &Email{
		Message:    m,
		From:       parseSender(h["From"]),
		ReplyTo:    parseAddresses(h["Reply-To"]),
		To:         parseAddresses(h["To"]),
		Cc:         parseAddresses(h["Cc"]),
		Subject:    decodeWords(h.Get("Subject")),
		MessageID:  h.Get("Message-ID"),
		References: h.Get("References"),
	}
	if id := referencePattern.FindString(e.MessageID); id != "" {
		e.MessageID = id // without a comment after it
	}
	if d, err := mail.ParseDate(h.Get("Date")); err == nil {
		e.Date = d
	}
	var p mimeParser
	if err := p.parse(h, content, nil, 0); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrFormat, err)
	}
	e.Attachments = p.attachments
	var texts, htmls []string
	for _, b := range p.bodies {
		if len(b.texts)+len(b.htmls) == 0 {
			continue // an alternative of attachments only
		}
		text, html := strings.Join(b.texts, "\n"), strings.Join(b.htmls, "\n")
		if strings.TrimSpace(text) == "" && html != "" {
			text = htmlToText(html)
		}
		texts = append(texts, text)
		if html != "" {
			htmls = append(htmls, html)
		}
	}
	e.Text, e.HTML = strings.Join(texts, "\n"), strings.Join(htmls, "\n")
	return e, nil
}

// mimeParser collects the bodies and attachments of a MIME tree.
type mimeParser struct {
	bodies      []*body
	attachments []File
	parts       int
}

// body is one piece of an email's text: a text part, or the versions of a
// multipart/alternative, of which a reader sees one.
type body struct{ texts, htmls []string }

// parse reads the entity with header h and content data. alternative is the
// body its text belongs to, or nil outside a multipart/alternative.
func (p *mimeParser) parse(h textproto.MIMEHeader, data []byte, alternative *body, depth int) error {
	if p.parts++; p.parts > maxParts {
		return fmt.Errorf("more than %d MIME parts", maxParts)
	}
	if depth > maxNesting {
		return fmt.Errorf("MIME parts nested deeper than %d", maxNesting)
	}
	mediaType, params := parseParams(h.Get("Content-Type"))
	if strings.HasPrefix(mediaType, "multipart/") && params["boundary"] != "" {
		if mediaType == "multipart/alternative" {
			alternative = &body{}
			p.bodies = append(p.bodies, alternative)
		}
		for part := range splitParts(data, params["boundary"]) {
			ph, pdata, err := readHeader(part)
			if err != nil {
				return err
			}
			if err := p.parse(ph, pdata, alternative, depth+1); err != nil {
				return err
			}
		}
		return nil
	}
	if !strings.Contains(mediaType, "/") || strings.HasPrefix(mediaType, "multipart/") {
		mediaType = "text/plain" // the default of RFC 2045, section 5.2
	}
	data = decodeTransfer(h.Get("Content-Transfer-Encoding"), data)
	disposition, dparams := parseParams(h.Get("Content-Disposition"))
	if disposition == "attachment" || mediaType != "text/plain" && mediaType != "text/html" {
		filename := decodeWords(cmp.Or(dparams["filename"], params["name"], "attachment"))
		p.attachments = append(p.attachments, File{Filename: filename, MIMEType: mediaType, Data: data})
		return nil
	}
	if alternative == nil {
		alternative = &body{}
		p.bodies = append(p.bodies, alternative)
	}
	declared := params["charset"]
	if declared == "" && mediaType == "text/html" {
		declared = htmlCharset(data)
	}
	text := strings.ReplaceAll(toUTF8(data, declared), "\r\n", "\n")
	switch {
	case mediaType == "text/html":
		alternative.htmls = append(alternative.htmls, text)
	case strings.EqualFold(params["format"], "flowed"):
		alternative.texts = append(alternative.texts, unflow(text, strings.EqualFold(params["delsp"], "yes")))
	default:
		alternative.texts = append(alternative.texts, text)
	}
	return nil
}

// splitParts iterates over the parts of a multipart body. A body cut off
// before its closing boundary ends its last part.
func splitParts(data []byte, boundary string) iter.Seq[[]byte] {
	return func(yield func([]byte) bool) {
		delimiter := "--" + strings.TrimRight(boundary, " \t")
		start, pos := -1, 0 // the current part, and the current line
		for line := range bytes.Lines(data) {
			begin := pos
			pos += len(line)
			if !bytes.HasPrefix(line, []byte(delimiter)) {
				continue
			}
			tail := strings.TrimRight(string(line[len(delimiter):]), " \t\r\n")
			if tail != "" && tail != "--" {
				continue
			}
			if start >= 0 {
				// The line break before a boundary belongs to the boundary.
				part := bytes.TrimSuffix(data[start:begin], []byte("\n"))
				if !yield(bytes.TrimSuffix(part, []byte("\r"))) {
					return
				}
			}
			if tail == "--" {
				return
			}
			start = pos
		}
		if start >= 0 {
			yield(data[start:])
		}
	}
}

func decodeTransfer(encoding string, data []byte) []byte {
	switch strings.ToLower(strings.TrimSpace(encoding)) {
	case "base64":
		return decodeBase64(data)
	case "quoted-printable":
		return decodeQuotedPrintable(data)
	}
	return data
}

// decodeBase64 decodes base64 as mail carries it: it skips the characters
// that are not base64, and accepts missing padding and padding between
// blocks that were encoded one by one.
func decodeBase64(data []byte) []byte {
	if out, err := base64.StdEncoding.AppendDecode(nil, data); err == nil {
		return out
	}
	out := make([]byte, 0, base64.StdEncoding.DecodedLen(len(data)))
	var group []byte
	flush := func() {
		// An error means a lone character, which holds no whole byte.
		if d, err := base64.RawStdEncoding.AppendDecode(out, group); err == nil {
			out = d
		}
		group = group[:0]
	}
	for _, b := range data {
		switch {
		case 'A' <= b && b <= 'Z' || 'a' <= b && b <= 'z' || '0' <= b && b <= '9' || b == '+' || b == '/':
			if group = append(group, b); len(group) == 4 {
				flush()
			}
		case b == '=':
			flush()
		}
	}
	flush()
	return out
}

// decodeQuotedPrintable decodes quoted-printable text, keeping what is not
// valid as it is.
func decodeQuotedPrintable(data []byte) []byte {
	out := make([]byte, 0, len(data))
	for line := range bytes.Lines(data) {
		content := bytes.TrimRight(line, "\r\n")
		text := bytes.TrimRight(content, " \t")
		if soft, ok := bytes.CutSuffix(text, []byte("=")); ok {
			out = append(out, decodeEscapes(string(soft), '=')...)
			continue
		}
		out = append(out, decodeEscapes(string(text), '=')...)
		out = append(out, line[len(content):]...)
	}
	return out
}

// unflow joins the wrapped lines of format=flowed text (RFC 3676): a line
// that ends with a space continues on the next line of the same quote depth.
// delSp drops that space.
func unflow(text string, delSp bool) string {
	var b strings.Builder
	flowed := -1 // the quote depth of the line to continue, or -1
	first := true
	for line := range strings.SplitSeq(text, "\n") {
		content := strings.TrimLeft(line, ">")
		depth := len(line) - len(content)
		content = strings.TrimPrefix(content, " ") // space-stuffing
		signature := content == "-- "
		if flowed != depth || signature {
			if !first {
				b.WriteByte('\n')
			}
			if depth > 0 {
				b.WriteString(line[:depth] + " ")
			}
		}
		first = false
		flowed = -1
		if strings.HasSuffix(content, " ") && !signature {
			flowed = depth
			if delSp {
				content = content[:len(content)-1]
			}
		}
		b.WriteString(content)
	}
	return b.String()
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
	for _, a := range slices.Concat(c.To, c.Cc) {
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
	if utf8.RuneCountInString(v) > maxHeaderLen || strings.ContainsAny(v, "\r\n\x00") {
		return fmt.Errorf("gmail: the %s is over %d characters or holds a line break", what, maxHeaderLen)
	}
	return nil
}

// validEmail reports whether s is a bare email address.
func validEmail(s string) bool {
	if len(s) > maxAddressLen || !strings.Contains(s, "@") {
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
