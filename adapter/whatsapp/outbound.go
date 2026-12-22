package whatsapp

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"maps"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/internal/poststream"
	"github.com/autonomousminds/chat-go/internal/retry"
	"github.com/autonomousminds/chat-go/internal/utf16"
	"github.com/autonomousminds/chat-go/internal/wamarkup"
	"github.com/autonomousminds/chat-go/markdown"
)

// WhatsApp's limits on outbound messages.
const (
	maxTextLength    = 4096
	maxCaptionLength = 1024
)

// PostMessage sends m to the thread's user. Text over 4096 characters is
// split into several messages, at paragraph breaks, line breaks or spaces
// where possible; a card becomes reply buttons where it can, after a message
// with its text when that is too long to go with them; files are uploaded
// and sent as media, the first captioned with the text.
//
// The last message sent is returned. When one of several fails, the last
// one that was sent is returned with the error, or nil when none was.
func (a *Adapter) PostMessage(ctx context.Context, threadID string, m chat.PostableMessage) (*chat.SentMessage, error) {
	return a.send(ctx, threadID, m, "")
}

// Reply sends m as a reply quoting the message messageID.
func (a *Adapter) Reply(ctx context.Context, threadID, messageID string, m chat.PostableMessage) (*chat.SentMessage, error) {
	return a.send(ctx, threadID, m, messageID)
}

// Stream sends a streamed reply once it is complete: WhatsApp messages cannot
// be edited as text arrives. When the stream fails or the turn is stopped,
// the text that had arrived is sent and the SentMessage is returned with the
// error.
func (a *Adapter) Stream(ctx context.Context, threadID string, chunks iter.Seq2[chat.StreamChunk, error], _ chat.StreamOptions) (*chat.SentMessage, error) {
	return poststream.Post(ctx, threadID, chunks, a.PostMessage)
}

// SendTemplate sends a pre-approved template message, the only kind
// WhatsApp delivers outside the 24-hour window after the user's last
// message. The adapter never substitutes a template by itself: call this
// when the window is closed.
//
// See https://developers.facebook.com/docs/whatsapp/cloud-api/guides/send-message-templates
func (a *Adapter) SendTemplate(ctx context.Context, threadID string, t Template) (*chat.SentMessage, error) {
	thread, err := outboundThread(threadID)
	if err != nil {
		return nil, err
	}
	to, err := a.recipientOf(ctx, thread)
	if err != nil {
		return nil, err
	}
	components := make([]TemplateComponent, len(t.Components))
	for i, c := range t.Components {
		// Only text is converted: payloads, URLs and media stay literal.
		params := make([]TemplateParameter, len(c.Parameters))
		for j, p := range c.Parameters {
			if p.Type == "text" {
				p.Text = a.unicodeEmoji(p.Text)
			}
			params[j] = p
		}
		c.Parameters = params
		components[i] = c
	}
	body := map[string]any{"name": t.Name, "language": map[string]string{"code": t.Language}}
	if len(components) > 0 {
		body["components"] = components
	}
	return a.sendMessage(ctx, thread, to, "", "template", body, nil)
}

// SendInteractive sends an interactive message built by hand, such as a
// list, which RenderCard never makes. The ID of the button or row the user
// chooses becomes the ActionID of the action event the Chat delivers.
func (a *Adapter) SendInteractive(ctx context.Context, threadID string, in *Interactive) (*chat.SentMessage, error) {
	thread, err := outboundThread(threadID)
	if err != nil {
		return nil, err
	}
	to, err := a.recipientOf(ctx, thread)
	if err != nil {
		return nil, err
	}
	return a.sendMessage(ctx, thread, to, "", "interactive", in, nil)
}

// AddReaction reacts to a message.
func (a *Adapter) AddReaction(ctx context.Context, threadID, messageID string, e chat.Emoji) error {
	return a.react(ctx, threadID, messageID, a.emoji.Unicode(e))
}

// RemoveReaction removes the bot's reaction from a message; WhatsApp keeps
// one reaction per message, whichever e is.
func (a *Adapter) RemoveReaction(ctx context.Context, threadID, messageID string, _ chat.Emoji) error {
	return a.react(ctx, threadID, messageID, "")
}

func (a *Adapter) react(ctx context.Context, threadID, messageID, emoji string) error {
	thread, err := outboundThread(threadID)
	if err != nil {
		return err
	}
	to, err := a.recipientOf(ctx, thread)
	if err != nil {
		return err
	}
	_, err = a.sendMessage(ctx, thread, to, "", "reaction",
		map[string]string{"message_id": messageID, "emoji": emoji}, nil)
	return err
}

// StartTyping shows the typing indicator, which WhatsApp ties to a
// message from the user and which also marks that message as read: the
// message being answered, or else the user's latest in the thread's
// recorded history. It does nothing when there is none. WhatsApp shows no
// status text.
//
// See https://developers.facebook.com/documentation/business-messaging/whatsapp/typing-indicators
func (a *Adapter) StartTyping(ctx context.Context, threadID string, opts chat.TypingOptions) error {
	thread, err := outboundThread(threadID)
	if err != nil {
		return err
	}
	host, err := a.hostOf()
	if err != nil {
		return err
	}
	if opts.MessageID != "" && opts.InitiatorUserID != a.cfg.PhoneNumberID {
		target, err := userMessageID(ctx, host.State(), opts.MessageID)
		if err != nil {
			return err
		}
		return a.markRead(ctx, thread.PhoneNumberID, target, true)
	}
	msgs, err := chat.ThreadHistory(ctx, host.State(), threadID, 0)
	if err != nil {
		return err
	}
	var latest string
	for _, m := range slices.Backward(msgs) {
		if !m.Author.IsMe {
			latest = m.ID
			break
		}
	}
	if latest == "" {
		host.Logger().DebugContext(ctx, "whatsapp: no message from the user to show typing on", "threadId", threadID)
		return nil
	}
	return a.markRead(ctx, thread.PhoneNumberID, latest, true)
}

// MarkAsRead sends a read receipt for a message from the user, or for the
// user's latest press of a button when messageID is that of a card.
func (a *Adapter) MarkAsRead(ctx context.Context, threadID, messageID string) error {
	thread, err := outboundThread(threadID)
	if err != nil {
		return err
	}
	// Without a Chat no button press has been received.
	if host, err := a.hostOf(); err == nil {
		if messageID, err = userMessageID(ctx, host.State(), messageID); err != nil {
			return err
		}
	}
	return a.markRead(ctx, thread.PhoneNumberID, messageID, false)
}

// userMessageID returns the ID of the user's message that messageID stands
// for. The message of a button press is the bot's card, on which WhatsApp shows
// neither typing nor a read receipt: they go on the press instead.
func userMessageID(ctx context.Context, s chat.StateStore, messageID string) (string, error) {
	err := getJSON(ctx, s, pressKey(messageID), &messageID)
	return messageID, err
}

func (a *Adapter) markRead(ctx context.Context, phoneNumberID, messageID string, typing bool) error {
	body := map[string]any{"messaging_product": "whatsapp", "status": "read", "message_id": messageID}
	if typing {
		body["typing_indicator"] = map[string]string{"type": "text"}
	}
	var res struct {
		Success bool `json:"success"`
	}
	if err := a.post(ctx, "mark message as read", "/"+phoneNumberID+"/messages", body, &res); err != nil {
		return err
	}
	if !res.Success {
		return &APIError{Adapter: "whatsapp", Op: "mark message as read", StatusCode: 200, Message: "the API returned success=false"}
	}
	return nil
}

// send sends a message, as a reply to replyTo when it is set.
func (a *Adapter) send(ctx context.Context, threadID string, m chat.PostableMessage, replyTo string) (*chat.SentMessage, error) {
	if _, ok := m.Body.(chat.NativeBody); ok {
		return nil, chat.NotSupported("whatsapp", "Native messages")
	}
	thread, err := outboundThread(threadID)
	if err != nil {
		return nil, err
	}
	to, err := a.recipientOf(ctx, thread)
	if err != nil {
		return nil, err
	}
	if len(m.Files) > 0 || len(m.Attachments) > 0 {
		return a.sendWithMedia(ctx, thread, to, m, replyTo)
	}
	if b, ok := m.Body.(chat.CardBody); ok {
		interactive, text := renderCard(b.Card, CardOptions{Emoji: a.unicodeEmoji})
		if interactive != nil {
			return a.sendInteractive(ctx, thread, to, replyTo, interactive)
		}
		return a.sendText(ctx, thread, to, replyTo, text)
	}
	return a.sendText(ctx, thread, to, replyTo, a.unicodeEmoji(a.renderText(m)))
}

// sendWithMedia sends each file as a media message, the first captioned
// with the message's text, and then the card's buttons. Text too long for a
// caption, or with a first file that cannot carry one, goes first on its
// own.
func (a *Adapter) sendWithMedia(ctx context.Context, thread ThreadID, to recipient, m chat.PostableMessage, replyTo string) (*chat.SentMessage, error) {
	var text string
	var interactive *Interactive
	if b, ok := m.Body.(chat.CardBody); ok {
		// A card captioning media stays text: a call-to-action message would
		// be a second send without the caption.
		interactive, text = renderCard(b.Card, CardOptions{NoCTAURL: true, Emoji: a.unicodeEmoji})
	} else {
		text = a.unicodeEmoji(a.renderText(m))
	}

	media, err := a.resolveMedia(ctx, thread.PhoneNumberID, m)
	if err != nil {
		return nil, err
	}
	separate := text != "" && (utf16.Len(text) > maxCaptionLength || !media[0].captionable())
	var sent *chat.SentMessage
	if separate {
		if sent, err = a.sendText(ctx, thread, to, replyTo, text); err != nil {
			return sent, err
		}
		replyTo = ""
	}
	for i, md := range media {
		body := map[string]string{}
		if md.id != "" {
			body["id"] = md.id
		} else {
			body["link"] = md.link
		}
		if i == 0 && !separate && text != "" && md.captionable() {
			body["caption"] = text
		}
		if md.kind == "document" {
			body["filename"] = md.filename
		}
		next, err := a.sendMessage(ctx, thread, to, replyTo, md.kind, body, nil)
		if err != nil {
			if sent != nil {
				sent.Delivered = new(wamarkup.Literal(text))
			}
			return sent, fmt.Errorf("whatsapp: file %d of %d: %w", i+1, len(media), err)
		}
		sent, replyTo = next, ""
	}
	if interactive != nil {
		next, err := a.sendInteractive(ctx, thread, to, replyTo, interactive)
		if next == nil {
			sent.Delivered = new("") // only the files arrived
			return sent, err
		}
		return next, err
	}
	return sent, nil
}

// sendInteractive sends a card's interactive message. A body over WhatsApp's
// limit is sent first, as text, so none of it is lost.
func (a *Adapter) sendInteractive(ctx context.Context, thread ThreadID, to recipient, replyTo string, in *Interactive) (*chat.SentMessage, error) {
	if utf16.Len(in.Body.Text) <= maxInteractiveBody {
		return a.sendMessage(ctx, thread, to, replyTo, "interactive", in, nil)
	}
	text, err := a.sendText(ctx, thread, to, replyTo, in.Body.Text)
	if err != nil {
		return text, err
	}
	short := *in
	short.Body.Text = emptyBodies[in.Type]
	sent, err := a.sendMessage(ctx, thread, to, "", "interactive", &short, nil)
	if err != nil {
		text.Delivered = new(wamarkup.Literal(in.Body.Text))
		return text, err
	}
	return sent, nil
}

// sendText sends text, split into messages of at most 4096 characters, and
// returns the last one sent.
func (a *Adapter) sendText(ctx context.Context, thread ThreadID, to recipient, replyTo, text string) (*chat.SentMessage, error) {
	if strings.TrimSpace(text) == "" {
		return nil, ErrEmptyMessage
	}
	var sent *chat.SentMessage
	chunks := SplitText(text)
	for i, chunk := range chunks {
		if i > 0 {
			replyTo = ""
		}
		body := map[string]any{"preview_url": false, "body": chunk}
		next, err := a.sendMessage(ctx, thread, to, replyTo, "text", body, &TextBody{Body: chunk})
		if err != nil {
			if len(chunks) > 1 {
				err = fmt.Errorf("whatsapp: message %d of %d: %w", i+1, len(chunks), err)
			}
			if sent != nil {
				sent.Delivered = new(wamarkup.Literal(chunks[:i]...))
			}
			return sent, err
		}
		sent = next
	}
	return sent, nil
}

// sendMessage sends one message of the given type, whose content goes in
// the field named after the type.
func (a *Adapter) sendMessage(ctx context.Context, thread ThreadID, to recipient, replyTo, kind string, content any, text *TextBody) (*chat.SentMessage, error) {
	body := map[string]any{
		"messaging_product": "whatsapp",
		"recipient_type":    "individual",
		"type":              kind,
		kind:                content,
	}
	if to.To != "" {
		body["to"] = to.To
	}
	if to.Recipient != "" {
		body["recipient"] = to.Recipient
	}
	if replyTo != "" {
		body["context"] = map[string]string{"message_id": replyTo}
	}
	var res struct {
		Messages []struct {
			ID string `json:"id"`
		} `json:"messages"`
	}
	op := "send " + kind + " message"
	err := retry.Do(ctx, func(ctx context.Context) error {
		return a.post(ctx, op, "/"+thread.PhoneNumberID+"/messages", body, &res)
	})
	if err != nil {
		return nil, err
	}
	if len(res.Messages) == 0 || res.Messages[0].ID == "" {
		return nil, fmt.Errorf("whatsapp: %s: %w", op, ErrNoMessageID)
	}
	id := res.Messages[0].ID
	return &chat.SentMessage{
		ID:       id,
		ThreadID: thread.String(),
		Raw: &RawMessage{
			Message: InboundMessage{
				ID:        id,
				From:      thread.PhoneNumberID,
				Timestamp: strconv.FormatInt(time.Now().Unix(), 10),
				Type:      kind,
				Text:      text,
			},
			PhoneNumberID: thread.PhoneNumberID,
		},
	}, nil
}

// SplitText splits text into pieces of at most 4096 characters, WhatsApp's
// limit, cutting at a paragraph break in the second half of a piece if
// there is one, else at a line break, else at a space, else at the limit.
// A code block that is cut is closed and opened again.
func SplitText(text string) []string { return wamarkup.Split(text, maxTextLength) }

// renderText renders the text of m in WhatsApp markup.
func (a *Adapter) renderText(m chat.PostableMessage) string {
	switch b := m.Body.(type) {
	case chat.TextBody:
		return string(b)
	case chat.MarkdownBody:
		// Converted first, as a table is drawn to the width of its text.
		return RenderMarkdown(markdown.Parse(a.unicodeEmoji(string(b))))
	case chat.ASTBody:
		return wamarkup.RenderEmoji(b.Root, a.unicodeEmoji)
	default: // not text
		return ""
	}
}

func (a *Adapter) unicodeEmoji(s string) string {
	return chat.ReplaceEmojiPlaceholders(s, a.emoji.Unicode)
}

// media is a file ready to send: uploaded, with its media ID, or by link.
type media struct {
	kind     string // "image", "document", "video" or "audio"
	id, link string
	filename string
}

// captionable reports whether WhatsApp shows a caption with the file.
func (m media) captionable() bool { return m.kind != "audio" }

// MediaType returns the WhatsApp message type a file of the MIME type is
// sent as: JPEG, PNG and WebP as "image", MP4 and 3GPP as "video", AAC, AMR, MP3,
// MP4 and Ogg audio as "audio", and anything else, other images and sounds
// included, as "document".
//
// See https://developers.facebook.com/documentation/business-messaging/whatsapp/business-phone-numbers/media
func MediaType(mimeType string) string {
	t, _, _ := strings.Cut(strings.ToLower(canonicalMIMEType(mimeType)), ";")
	switch strings.TrimSpace(t) {
	case "image/jpeg", "image/png", "image/webp":
		return "image"
	case "video/mp4", "video/3gpp":
		return "video"
	case "audio/aac", "audio/amr", "audio/mpeg", "audio/mp4", "audio/ogg", "audio/opus":
		return "audio"
	}
	return "document"
}

// mediaLimits are WhatsApp's upload limits in bytes.
var mediaLimits = map[string]int64{
	"image":    5 << 20,
	"audio":    16 << 20,
	"video":    16 << 20,
	"document": 100 << 20,
}

// ErrMediaTooLarge means a file is larger than WhatsApp accepts for its
// type.
var ErrMediaTooLarge = errors.New("whatsapp: file too large")

func checkSize(kind string, size int64) error {
	if limit := mediaLimits[kind]; size > limit {
		return fmt.Errorf("%w: %d bytes is over the %d-byte limit of %s messages", ErrMediaTooLarge, size, limit, kind)
	}
	return nil
}

// resolveMedia uploads the files and attachments of m, or passes an
// attachment that cannot be downloaded by its public HTTPS link.
func (a *Adapter) resolveMedia(ctx context.Context, phoneNumberID string, m chat.PostableMessage) ([]media, error) {
	var out []media
	for _, f := range m.Files {
		mimeType := inferMIMEType(f.Filename, f.MIMEType, f.Data)
		kind := MediaType(mimeType)
		if len(f.Data) == 0 {
			return nil, fmt.Errorf("whatsapp: file %q is empty", f.Filename)
		}
		if err := checkSize(kind, int64(len(f.Data))); err != nil {
			return nil, err
		}
		name := withExtension(cmp.Or(f.Filename, "attachment"), mimeType)
		id, err := a.uploadMedia(ctx, phoneNumberID, name, mimeType, f.Data)
		if err != nil {
			return nil, err
		}
		out = append(out, media{kind: kind, id: id, filename: name})
	}
	for _, att := range m.Attachments {
		name := attachmentName(att)
		kind := attachmentMediaType(att)
		if att.Fetch != nil {
			data, err := readAll(ctx, att, kind)
			if err != nil {
				return nil, err
			}
			mimeType := inferMIMEType(name, att.MIMEType, data)
			if att.Type == "" {
				kind = MediaType(mimeType) // the bytes may show more than the name
				if err := checkSize(kind, int64(len(data))); err != nil {
					return nil, err
				}
			}
			kind, mimeType = fetchedMediaType(kind, mimeType)
			name = withExtension(name, mimeType)
			id, err := a.uploadMedia(ctx, phoneNumberID, name, mimeType, data)
			if err != nil {
				return nil, err
			}
			out = append(out, media{kind: kind, id: id, filename: name})
			continue
		}
		if !strings.HasPrefix(att.URL, "https://") {
			return nil, fmt.Errorf("whatsapp: attachment %q needs a Fetch function or a public HTTPS URL", name)
		}
		if err := checkSize(kind, att.Size); err != nil {
			return nil, err
		}
		out = append(out, media{kind: kind, link: att.URL, filename: withExtension(name, att.MIMEType)})
	}
	return out, nil
}

// fetchedMediaType returns the message type and MIME type of a file that is to
// be sent as kind and whose name or first bytes show mimeType.
func fetchedMediaType(kind, mimeType string) (string, string) {
	switch {
	case strings.HasPrefix(mimeType, kind+"/"):
		return MediaType(mimeType), mimeType // such as a GIF or WebM, a document
	case kind == "audio" && strings.EqualFold(mimeType, "video/mp4"):
		return kind, "audio/mp4" // the container is the same
	case kind == "audio" && mimeType == "application/octet-stream":
		return kind, "audio/mpeg" // an MP3 without tags shows nothing
	}
	return kind, mimeType
}

// readAll downloads an attachment, refusing one over the limit of its
// message type.
func readAll(ctx context.Context, att chat.Attachment, kind string) ([]byte, error) {
	rc, err := att.Fetch(ctx)
	if err != nil {
		return nil, fmt.Errorf("whatsapp: downloading attachment %q: %w", att.Name, err)
	}
	defer rc.Close()
	data, err := io.ReadAll(io.LimitReader(rc, mediaLimits[kind]+1))
	if err != nil {
		return nil, fmt.Errorf("whatsapp: downloading attachment %q: %w", att.Name, err)
	}
	if len(data) == 0 {
		return nil, fmt.Errorf("whatsapp: attachment %q is empty", att.Name)
	}
	return data, checkSize(kind, int64(len(data)))
}

// attachmentName returns the file name to send an attachment with: its own,
// with the extension of its URL when it has none, or that in its URL.
func attachmentName(att chat.Attachment) string {
	base := ""
	if u, err := url.Parse(att.URL); err == nil && hasExtension(u.Path) {
		base = path.Base(u.Path)
	}
	switch {
	case att.Name == "":
		return cmp.Or(base, "attachment")
	case hasExtension(att.Name):
		return att.Name
	}
	return att.Name + path.Ext(base)
}

// withExtension adds the extension of the MIME type to a file name without
// one: a phone needs it to open a document.
func withExtension(name, mimeType string) string {
	if hasExtension(name) {
		return name
	}
	t, _, _ := strings.Cut(strings.ToLower(mimeType), ";")
	switch t = strings.TrimSpace(t); t {
	case "text/plain":
		return name + ".txt"
	case "text/csv":
		return name + ".csv"
	}
	for _, ext := range slices.Sorted(maps.Keys(extensionTypes)) {
		if extensionTypes[ext] == t {
			return name + ext
		}
	}
	return name
}

// hasExtension reports whether name ends in a file extension, as "a.pdf" does
// and "Release 1.2" and "Q3 vs. plan" do not.
func hasExtension(name string) bool {
	ext := strings.TrimPrefix(path.Ext(name), ".")
	return ext != "" && len(ext) <= 5 && strings.Trim(ext, "0123456789") != "" &&
		!strings.ContainsFunc(ext, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
}

// attachmentMediaType returns the WhatsApp message type of an attachment. One
// whose extension shows a format WhatsApp has no image, video or audio message
// for, such as a GIF, is a document whatever its Type, as it is when it has a
// MIME type.
func attachmentMediaType(att chat.Attachment) string {
	if t := canonicalMIMEType(att.MIMEType); t != "" {
		if att.Type == chat.AttachmentAudio && strings.EqualFold(t, "video/mp4") {
			return "audio" // the bytes of an M4A file show the type of its container
		}
		return MediaType(t)
	}
	byExtension, known := extensionTypes[strings.ToLower(path.Ext(attachmentName(att)))]
	if known && MediaType(byExtension) == "document" {
		return "document"
	}
	switch att.Type {
	case chat.AttachmentImage:
		return "image"
	case chat.AttachmentVideo:
		return "video"
	case chat.AttachmentAudio:
		return "audio"
	case "":
		return MediaType(byExtension)
	}
	return "document"
}

// canonicalMIMEType returns mimeType under the name WhatsApp knows it by, or ""
// when it says nothing, as that of a file from a store that kept no type.
func canonicalMIMEType(mimeType string) string {
	switch strings.ToLower(strings.TrimSpace(mimeType)) {
	case "application/octet-stream", "binary/octet-stream":
		return ""
	case "image/jpg", "image/pjpeg":
		return "image/jpeg"
	case "audio/mp3":
		return "audio/mpeg"
	case "audio/m4a", "audio/x-m4a":
		return "audio/mp4"
	case "application/ogg": // what http.DetectContentType says
		return "audio/ogg"
	}
	return mimeType
}

// inferMIMEType returns the canonical mimeType, or else the type of the file's extension,
// or else what its first bytes show.
func inferMIMEType(filename, mimeType string, data []byte) string {
	if t := canonicalMIMEType(mimeType); t != "" {
		return t
	}
	if t, ok := extensionTypes[strings.ToLower(path.Ext(filename))]; ok {
		return t
	}
	if len(data) == 0 {
		return "application/octet-stream"
	}
	t, _, _ := strings.Cut(http.DetectContentType(data), ";")
	return cmp.Or(canonicalMIMEType(t), t)
}

// extensionTypes are the MIME types of the file extensions WhatsApp sends
// as media. The table is fixed, unlike the system's, so a file is sent the
// same way everywhere.
var extensionTypes = map[string]string{
	".3gp":  "video/3gpp",
	".aac":  "audio/aac",
	".amr":  "audio/amr",
	".csv":  "text/plain", // WhatsApp takes no text type but this one
	".doc":  "application/msword",
	".docx": "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
	".gif":  "image/gif",
	".jpeg": "image/jpeg",
	".jpg":  "image/jpeg",
	".m4a":  "audio/mp4",
	".mov":  "video/quicktime",
	".mp3":  "audio/mpeg",
	".mp4":  "video/mp4",
	".ogg":  "audio/ogg",
	".opus": "audio/ogg",
	".pdf":  "application/pdf",
	".png":  "image/png",
	".ppt":  "application/vnd.ms-powerpoint",
	".pptx": "application/vnd.openxmlformats-officedocument.presentationml.presentation",
	".txt":  "text/plain",
	".wav":  "audio/wav",
	".webm": "video/webm",
	".webp": "image/webp",
	".xls":  "application/vnd.ms-excel",
	".xlsx": "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
}
