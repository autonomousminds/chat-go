package whatsapp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"path"
	"strconv"
	"strings"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/markdown"
)

// WhatsApp's limits on outbound messages.
const (
	maxTextLength    = 4096
	maxCaptionLength = 1024
)

// PostMessage sends m to the thread's user. Text over 4096 characters is
// split into several messages, cut at paragraph or line breaks; a card
// becomes reply buttons where it can; files are uploaded and sent as media,
// the first captioned with the text. The returned message is the last one
// sent.
func (a *Adapter) PostMessage(ctx context.Context, threadID string, m chat.PostableMessage) (*chat.SentMessage, error) {
	return a.send(ctx, threadID, m, "")
}

// Reply sends m as a reply quoting the message messageID.
func (a *Adapter) Reply(ctx context.Context, threadID, messageID string, m chat.PostableMessage) (*chat.SentMessage, error) {
	return a.send(ctx, threadID, m, messageID)
}

// Stream sends a streamed reply once it is complete: WhatsApp messages
// cannot be edited as text arrives.
func (a *Adapter) Stream(ctx context.Context, threadID string, chunks iter.Seq2[chat.StreamChunk, error], _ chat.StreamOptions) (*chat.SentMessage, error) {
	var text strings.Builder
	for c, err := range chunks {
		if err != nil {
			return nil, err
		}
		text.WriteString(c.Markdown)
	}
	if text.Len() == 0 {
		return &chat.SentMessage{ThreadID: threadID}, nil
	}
	return a.PostMessage(ctx, threadID, chat.Markdown(text.String()))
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
	return a.sendMessage(ctx, thread, a.recipientOf(ctx, thread), "", "template", body, nil)
}

// SendInteractive sends an interactive message built by hand, such as a
// list, which RenderCard never makes. The ID of the button or row the user
// chooses becomes the ActionID of the action event the Chat delivers.
func (a *Adapter) SendInteractive(ctx context.Context, threadID string, in *Interactive) (*chat.SentMessage, error) {
	thread, err := outboundThread(threadID)
	if err != nil {
		return nil, err
	}
	return a.sendMessage(ctx, thread, a.recipientOf(ctx, thread), "", "interactive", in, nil)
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
	_, err = a.sendMessage(ctx, thread, a.recipientOf(ctx, thread), "", "reaction",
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
	if opts.MessageID != "" && opts.InitiatorUserID != a.cfg.PhoneNumberID {
		return a.markRead(ctx, thread.PhoneNumberID, opts.MessageID, true)
	}
	host, err := a.hostOf()
	if err != nil {
		return err
	}
	msgs, err := chat.ThreadHistory(ctx, host.State(), threadID, 0)
	if err != nil {
		return err
	}
	var latest string
	for i := len(msgs) - 1; i >= 0 && latest == ""; i-- {
		if !msgs[i].Author.IsMe {
			latest = msgs[i].ID
		}
	}
	if latest == "" {
		host.Logger().DebugContext(ctx, "whatsapp: no message from the user to show typing on", "threadId", threadID)
		return nil
	}
	return a.markRead(ctx, thread.PhoneNumberID, latest, true)
}

// MarkAsRead sends a read receipt for a message from the user.
func (a *Adapter) MarkAsRead(ctx context.Context, threadID, messageID string) error {
	thread, err := outboundThread(threadID)
	if err != nil {
		return err
	}
	return a.markRead(ctx, thread.PhoneNumberID, messageID, false)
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
		return &APIError{Op: "mark message as read", StatusCode: 200, Message: "the API returned success=false"}
	}
	return nil
}

// send sends a message, as a reply to replyTo when it is set.
func (a *Adapter) send(ctx context.Context, threadID string, m chat.PostableMessage, replyTo string) (*chat.SentMessage, error) {
	thread, err := outboundThread(threadID)
	if err != nil {
		return nil, err
	}
	to := a.recipientOf(ctx, thread)
	if len(m.Files) > 0 || len(m.Attachments) > 0 {
		return a.sendWithMedia(ctx, thread, to, m, replyTo)
	}
	if m.Card != nil {
		interactive, text := RenderCard(m.Card, CardOptions{Emoji: a.unicodeEmoji})
		if interactive != nil {
			return a.sendMessage(ctx, thread, to, replyTo, "interactive", interactive, nil)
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
	if m.Card != nil {
		// A card captioning media stays text: a call-to-action message would
		// be a second send without the caption.
		var cardText string
		interactive, cardText = RenderCard(m.Card, CardOptions{NoCTAURL: true, Emoji: a.unicodeEmoji})
		if interactive == nil {
			text = a.unicodeEmoji(captionText(m.Card))
			if text == "" {
				text = cardText
			}
		}
	} else {
		text = a.unicodeEmoji(a.renderText(m))
	}

	media, err := a.resolveMedia(ctx, thread.PhoneNumberID, m)
	if err != nil {
		return nil, err
	}
	separate := text != "" && (utf16Len(text) > maxCaptionLength || !media[0].captionable())
	var sent *chat.SentMessage
	if separate {
		if sent, err = a.sendText(ctx, thread, to, replyTo, text); err != nil {
			return nil, err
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
		if md.kind == "document" && md.filename != "" {
			body["filename"] = md.filename
		}
		if sent, err = a.sendMessage(ctx, thread, to, replyTo, md.kind, body, nil); err != nil {
			return nil, err
		}
		replyTo = ""
	}
	if interactive != nil {
		return a.sendMessage(ctx, thread, to, replyTo, "interactive", interactive, nil)
	}
	return sent, nil
}

// sendText sends text, split into messages of at most 4096 characters, and
// returns the last.
func (a *Adapter) sendText(ctx context.Context, thread ThreadID, to recipient, replyTo, text string) (*chat.SentMessage, error) {
	var sent *chat.SentMessage
	for i, chunk := range SplitText(text) {
		if i > 0 {
			replyTo = ""
		}
		body := map[string]any{"preview_url": false, "body": chunk}
		var err error
		if sent, err = a.sendMessage(ctx, thread, to, replyTo, "text", body, &TextBody{Body: chunk}); err != nil {
			return nil, err
		}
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
	if err := a.post(ctx, op, "/"+thread.PhoneNumberID+"/messages", body, &res); err != nil {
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
// there is one, else at a line break, else at the limit.
func SplitText(text string) []string {
	var chunks []string
	for utf16Len(text) > maxTextLength {
		head := prefixUTF16(text, maxTextLength)
		// A break in the first half would make too short a piece.
		tooEarly := func(i int) bool { return i == -1 || utf16Len(head[:i]) < maxTextLength/2 }
		cut := strings.LastIndex(head, "\n\n")
		if tooEarly(cut) {
			cut = strings.LastIndex(head, "\n")
		}
		if tooEarly(cut) {
			cut = len(head)
		}
		chunks = append(chunks, strings.TrimRight(text[:cut], " \t\n\r"))
		text = strings.TrimLeft(text[cut:], " \t\n\r")
	}
	if text != "" || len(chunks) == 0 {
		chunks = append(chunks, text)
	}
	return chunks
}

// renderText renders the text of m in WhatsApp markup.
func (a *Adapter) renderText(m chat.PostableMessage) string {
	switch {
	case m.Text != "":
		return m.Text
	case m.Markdown != "":
		return RenderMarkdown(markdown.Parse(m.Markdown))
	case m.AST != nil:
		return RenderMarkdown(m.AST)
	}
	return ""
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
// sent as: JPEG and PNG as "image", MP4 and 3GPP as "video", audio as
// "audio", and anything else, other images included, as "document".
func MediaType(mimeType string) string {
	t, _, _ := strings.Cut(strings.ToLower(mimeType), ";")
	switch t = strings.TrimSpace(t); {
	case t == "image/jpeg" || t == "image/png":
		return "image"
	case t == "video/mp4" || t == "video/3gpp":
		return "video"
	case strings.HasPrefix(t, "audio/"):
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
		mimeType := inferMIMEType(f.Filename, f.MIMEType)
		kind := MediaType(mimeType)
		if len(f.Data) == 0 {
			return nil, fmt.Errorf("whatsapp: file %q is empty", f.Filename)
		}
		if err := checkSize(kind, int64(len(f.Data))); err != nil {
			return nil, err
		}
		id, err := a.uploadMedia(ctx, phoneNumberID, f.Filename, mimeType, f.Data)
		if err != nil {
			return nil, err
		}
		out = append(out, media{kind: kind, id: id, filename: f.Filename})
	}
	for _, att := range m.Attachments {
		name := firstNonEmpty(att.Name, "attachment")
		mimeType := inferMIMEType(name, att.MIMEType)
		kind := attachmentMediaType(att)
		if att.Fetch != nil {
			data, err := readAll(ctx, att, kind)
			if err != nil {
				return nil, err
			}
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
		out = append(out, media{kind: kind, link: att.URL, filename: name})
	}
	return out, nil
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

func attachmentMediaType(att chat.Attachment) string {
	if att.MIMEType != "" {
		return MediaType(att.MIMEType)
	}
	switch att.Type {
	case chat.AttachmentImage:
		return "image"
	case chat.AttachmentVideo:
		return "video"
	case chat.AttachmentAudio:
		return "audio"
	}
	return "document"
}

// inferMIMEType returns mimeType, or the type of the file's extension.
func inferMIMEType(filename, mimeType string) string {
	if mimeType != "" {
		return mimeType
	}
	if t, ok := extensionTypes[strings.ToLower(path.Ext(filename))]; ok {
		return t
	}
	return "application/octet-stream"
}

// extensionTypes are the MIME types of the file extensions WhatsApp sends
// as media. The table is fixed, unlike the system's, so a file is sent the
// same way everywhere.
var extensionTypes = map[string]string{
	".gif":  "image/gif",
	".jpeg": "image/jpeg",
	".jpg":  "image/jpeg",
	".mp3":  "audio/mpeg",
	".mp4":  "video/mp4",
	".ogg":  "audio/ogg",
	".pdf":  "application/pdf",
	".png":  "image/png",
	".webp": "image/webp",
}

// prefixUTF16 returns the longest prefix of s of at most n UTF-16 code
// units.
func prefixUTF16(s string, n int) string {
	units := 0
	for i, r := range s {
		w := 1
		if r > 0xFFFF {
			w = 2
		}
		if units+w > n {
			return s[:i]
		}
		units += w
	}
	return s
}
