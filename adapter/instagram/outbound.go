package instagram

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"path"
	"strings"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/internal/cardmap"
	"github.com/autonomousminds/chat-go/internal/graph"
	"github.com/autonomousminds/chat-go/internal/plaintext"
	"github.com/autonomousminds/chat-go/internal/poststream"
	"github.com/autonomousminds/chat-go/internal/retry"
	"github.com/autonomousminds/chat-go/internal/textsplit"
	"github.com/autonomousminds/chat-go/markdown"
)

// Instagram's media size limits.
const (
	maxImageSize = 8 << 20
	maxOtherSize = 25 << 20
)

// PostMessage sends m within the 24-hour messaging window. Files and
// attachments are sent first, one message each, then the card or text; the
// SentMessage is the last message sent, and its Raw the *SendResponse. A
// card becomes quick replies or a template when one can show it (see
// CardToMessage), after a message with its text when that would leave some
// out. Text over MessageLimit is sent as several messages, split at
// paragraph breaks, line breaks or spaces where possible.
//
// When one of several messages fails, the last one that was sent is returned
// with the error, or nil when none was.
// When the window has closed, the error wraps ErrWindowClosed.
func (a *Adapter) PostMessage(ctx context.Context, threadID string, m chat.PostableMessage) (*chat.SentMessage, error) {
	return a.post(ctx, threadID, m, false)
}

// PostHumanAgentMessage sends m as PostMessage does, tagged HUMAN_AGENT,
// which lets a person answer up to 7 days after the customer's last
// message. Meta permits the tag for human support only, audits its use,
// and requires the app to have the Human Agent permission.
func (a *Adapter) PostHumanAgentMessage(ctx context.Context, threadID string, m chat.PostableMessage) (*chat.SentMessage, error) {
	return a.post(ctx, threadID, m, true)
}

func (a *Adapter) post(ctx context.Context, threadID string, m chat.PostableMessage, humanAgent bool) (*chat.SentMessage, error) {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return nil, err
	}
	if m.Native != nil {
		return nil, chat.NotSupported("instagram", "native messages")
	}
	var last *chat.SentMessage
	send := func(message map[string]any) error {
		sent, err := a.send(ctx, t, message, humanAgent)
		if err == nil {
			last = sent
		}
		return err
	}
	// failed ends a post of which only the given messages of text arrived.
	failed := func(err error, sent ...map[string]any) (*chat.SentMessage, error) {
		if last != nil {
			last.Delivered = new(plaintext.ToMarkdown(texts(sent)...))
		}
		return last, err
	}
	for _, f := range m.Files {
		media, err := a.uploadFile(ctx, f.Filename, f.MIMEType, f.Data)
		if err != nil {
			return failed(err)
		}
		if err := send(media.message()); err != nil {
			return failed(err)
		}
	}
	for _, att := range m.Attachments {
		media, err := a.resolveAttachment(ctx, att)
		if err != nil {
			return failed(err)
		}
		if err := send(media.message()); err != nil {
			return failed(err)
		}
	}

	messages := a.messages(m)
	if len(messages) == 0 && last == nil {
		return nil, ErrEmptyMessage
	}
	for i, message := range messages {
		if err := send(message); err != nil {
			if len(messages) > 1 {
				err = fmt.Errorf("instagram: message %d of %d: %w", i+1, len(messages), err)
			}
			return failed(err, messages[:i]...)
		}
	}
	return last, nil
}

// SendResponse is the Send API's answer.
type SendResponse struct {
	RecipientID string `json:"recipient_id"`
	MessageID   string `json:"message_id"`
}

// Stream sends a streamed reply once it is complete: Instagram messages
// cannot be edited as text arrives. When the stream fails or the turn is
// stopped, the text that had arrived is sent and the SentMessage is returned
// with the error.
func (a *Adapter) Stream(ctx context.Context, threadID string, chunks iter.Seq2[chat.StreamChunk, error], _ chat.StreamOptions) (*chat.SentMessage, error) {
	return poststream.Post(ctx, threadID, chunks, a.PostMessage)
}

// EditMessage returns an error wrapping chat.ErrNotSupported: Instagram
// messages cannot be edited.
func (a *Adapter) EditMessage(context.Context, string, string, chat.PostableMessage) (*chat.SentMessage, error) {
	return nil, chat.NotSupported("instagram", "editing messages")
}

// DeleteMessage returns an error wrapping chat.ErrNotSupported.
func (a *Adapter) DeleteMessage(context.Context, string, string) error {
	return chat.NotSupported("instagram", "deleting messages")
}

// AddReaction returns an error wrapping chat.ErrNotSupported.
func (a *Adapter) AddReaction(context.Context, string, string, chat.Emoji) error {
	return chat.NotSupported("instagram", "reactions")
}

// RemoveReaction returns an error wrapping chat.ErrNotSupported.
func (a *Adapter) RemoveReaction(context.Context, string, string, chat.Emoji) error {
	return chat.NotSupported("instagram", "reactions")
}

// StartTyping shows the typing indicator to the person.
func (a *Adapter) StartTyping(ctx context.Context, threadID string, _ chat.TypingOptions) error {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return err
	}
	body := map[string]any{"recipient": map[string]string{"id": t.UserID}, "sender_action": "typing_on"}
	return a.call(ctx, "send typing", "/"+t.AccountID+"/messages", body, nil)
}

// send posts one message to the person in t.
func (a *Adapter) send(ctx context.Context, t ThreadID, message map[string]any, humanAgent bool) (*chat.SentMessage, error) {
	body := map[string]any{"recipient": map[string]string{"id": t.UserID}, "message": message, "messaging_type": "RESPONSE"}
	if humanAgent {
		body["messaging_type"], body["tag"] = "MESSAGE_TAG", "HUMAN_AGENT"
	}
	var res SendResponse
	err := retry.Do(ctx, func(ctx context.Context) error {
		return a.call(ctx, "send message", "/"+t.AccountID+"/messages", body, &res)
	})
	if err != nil {
		return nil, err
	}
	return &chat.SentMessage{ID: res.MessageID, ThreadID: t.String(), Raw: &res}, nil
}

// call posts body as JSON, reporting a closed messaging window as
// ErrWindowClosed.
func (a *Adapter) call(ctx context.Context, op, path string, body, out any) error {
	err := a.graph.PostJSON(ctx, op, path, body, out)
	if gerr, ok := errors.AsType[*graph.Error](err); ok && windowClosed(gerr) {
		return fmt.Errorf("%w: %w", ErrWindowClosed, gerr)
	}
	return err
}

// windowClosed reports whether Meta refused a message for being outside
// the 24-hour window.
func windowClosed(e *graph.Error) bool {
	return e.Code == 1545041 || e.Subcode == 2018278 || e.Subcode == 2534022 ||
		strings.Contains(strings.ToLower(e.Message), "outside the allowed window")
}

// renderText renders m as plain text. Text is sent as it is; Markdown and
// AST are flattened with links written out.
func (a *Adapter) renderText(m chat.PostableMessage) string {
	switch {
	case m.Text != "":
		return m.Text
	case m.Markdown != "":
		return a.RenderMarkdown(markdown.Parse(m.Markdown))
	case m.AST != nil:
		return a.RenderMarkdown(m.AST)
	}
	return ""
}

// messages returns the message objects of the Send API that carry the card
// or text of m, or none when it is blank.
func (a *Adapter) messages(m chat.PostableMessage) []map[string]any {
	emoji := func(s string) string { return chat.ReplaceEmojiPlaceholders(s, a.emoji.Unicode) }
	if m.Card == nil {
		return textMessages(emoji(a.renderText(m)))
	}
	c := cardmap.Text(m.Card, emoji)
	cm := CardToMessage(c)
	if cm.Template != nil {
		template := map[string]any{"attachment": map[string]any{"type": "template", "payload": cm.Template}}
		return append(textMessages(overflowText(c, cm.Template)), template)
	}
	messages := textMessages(cm.Text)
	if len(cm.QuickReplies) > 0 {
		messages[len(messages)-1]["quick_replies"] = cm.QuickReplies // the text is never blank
	}
	return messages
}

// textMessages returns the message objects of text, split at MessageLimit,
// or none when text is blank.
func textMessages(text string) []map[string]any {
	if strings.TrimSpace(text) == "" {
		return nil
	}
	var out []map[string]any
	for _, piece := range textsplit.Bytes(text, MessageLimit) {
		out = append(out, map[string]any{"text": piece})
	}
	return out
}

// texts returns the texts of the messages that have one.
func texts(messages []map[string]any) []string {
	var out []string
	for _, m := range messages {
		if text, ok := m["text"].(string); ok {
			out = append(out, text)
		}
	}
	return out
}

// media is a file ready to send: uploaded, with an attachment ID, or at a
// public URL Instagram fetches.
type media struct {
	kind         string // "image", "video", "audio" or "file"
	attachmentID string
	url          string
}

func (m media) message() map[string]any {
	payload := map[string]string{"url": m.url}
	if m.attachmentID != "" {
		payload = map[string]string{"attachment_id": m.attachmentID}
	}
	return map[string]any{"attachment": map[string]any{"type": m.kind, "payload": payload}}
}

// resolveAttachment uploads an attachment that can be fetched, and sends
// one with only a URL by its URL, which must be public HTTPS.
func (a *Adapter) resolveAttachment(ctx context.Context, att chat.Attachment) (media, error) {
	kind := attachmentKind(att)
	if att.Fetch == nil {
		if !strings.HasPrefix(att.URL, "https://") {
			return media{}, ErrNoMediaSource
		}
		if err := checkSize(kind, att.Size); err != nil {
			return media{}, err
		}
		return media{kind: kind, url: att.URL}, nil
	}
	body, err := att.Fetch(ctx)
	if err != nil {
		return media{}, fmt.Errorf("instagram: fetching attachment %q: %w", att.Name, err)
	}
	defer body.Close()
	data, err := io.ReadAll(io.LimitReader(body, maxOtherSize+1))
	if err != nil {
		return media{}, fmt.Errorf("instagram: fetching attachment %q: %w", att.Name, err)
	}
	mimeType := att.MIMEType
	if mimeType == "" {
		name := att.Name
		if u, err := url.Parse(att.URL); name == "" && err == nil {
			name = u.Path
		}
		mimeType = inferMIMEType(name, data)
		if att.Type == "" {
			kind = kindOfMIMEType(mimeType)
		} else if kind != "file" && kindOfMIMEType(mimeType) != kind {
			mimeType = mimeTypes["."+extension(kind)] // the bytes say less than att.Type
		}
	}
	name := att.Name
	if name == "" {
		name = "attachment." + extension(kind)
		if _, sub, _ := strings.Cut(mimeType, "/"); mimeTypes["."+sub] == mimeType {
			name = "attachment." + sub
		}
	}
	id, err := a.upload(ctx, kind, name, mimeType, data)
	return media{kind: kind, attachmentID: id}, err
}

// uploadFile uploads a file to send, its kind taken from its MIME type.
func (a *Adapter) uploadFile(ctx context.Context, filename, mimeType string, data []byte) (media, error) {
	if mimeType == "" {
		mimeType = inferMIMEType(filename, data)
	}
	kind := kindOfMIMEType(mimeType)
	id, err := a.upload(ctx, kind, filename, mimeType, data)
	return media{kind: kind, attachmentID: id}, err
}

// upload sends a file to the Attachment Upload API and returns its
// reusable attachment ID.
func (a *Adapter) upload(ctx context.Context, kind, filename, mimeType string, data []byte) (string, error) {
	if len(data) == 0 {
		return "", fmt.Errorf("instagram: file %q is empty", filename)
	}
	if err := checkSize(kind, int64(len(data))); err != nil {
		return "", err
	}
	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	message, err := json.Marshal(map[string]any{"attachment": map[string]any{"type": kind, "payload": map[string]bool{"is_reusable": true}}})
	if err != nil {
		return "", err
	}
	if err := w.WriteField("message", string(message)); err != nil {
		return "", err
	}
	h := make(textproto.MIMEHeader)
	h.Set("Content-Disposition", multipart.FileContentDisposition("filedata", filename))
	h.Set("Content-Type", mimeType)
	part, err := w.CreatePart(h)
	if err != nil {
		return "", err
	}
	if _, err := part.Write(data); err != nil {
		return "", err
	}
	if err := w.Close(); err != nil {
		return "", err
	}
	var res struct {
		AttachmentID string `json:"attachment_id"`
	}
	if err := a.graph.Upload(ctx, "upload attachment", "/"+a.cfg.AccountID+"/message_attachments", w.FormDataContentType(), body.Bytes(), &res); err != nil {
		return "", err
	}
	if res.AttachmentID == "" {
		return "", errors.New("instagram: upload attachment: the API returned no attachment ID")
	}
	return res.AttachmentID, nil
}

// attachmentKind returns the kind of media to send an attachment as: by its
// type, else its MIME type, else the extension of its name or URL.
func attachmentKind(att chat.Attachment) string {
	switch {
	case att.Type != "":
		return mediaKind(string(att.Type))
	case att.MIMEType != "":
		return kindOfMIMEType(att.MIMEType)
	case att.Name != "":
		return kindOfMIMEType(mimeTypeOf(att.Name))
	}
	u, err := url.Parse(att.URL)
	if err != nil {
		return "file"
	}
	return kindOfMIMEType(mimeTypeOf(u.Path))
}

func kindOfMIMEType(mimeType string) string {
	top, _, _ := strings.Cut(mimeType, "/")
	return mediaKind(strings.ToLower(top))
}

// mediaKind maps an attachment type or the top-level part of a MIME type
// to the kind of media Instagram sends.
func mediaKind(t string) string {
	switch t {
	case "image", "video", "audio":
		return t
	}
	return "file"
}

func checkSize(kind string, size int64) error {
	limit := int64(maxOtherSize)
	if kind == "image" {
		limit = maxImageSize
	}
	if size > limit {
		return fmt.Errorf("%w: %s of %d bytes, limit %d MB", ErrMediaTooLarge, kind, size, limit>>20)
	}
	return nil
}

// mimeTypes are the MIME types of the file extensions Instagram sends,
// fixed rather than read from the system so that they do not vary.
var mimeTypes = map[string]string{
	".aac": "audio/aac", ".avi": "video/x-msvideo", ".gif": "image/gif", ".jpeg": "image/jpeg", ".jpg": "image/jpeg",
	".m4a": "audio/mp4", ".mov": "video/quicktime", ".mp3": "audio/mpeg", ".mp4": "video/mp4",
	".ogg": "audio/ogg", ".pdf": "application/pdf", ".png": "image/png", ".wav": "audio/wav",
	".webm": "video/webm",
}

// inferMIMEType returns the type of the file's extension, or else what its
// first bytes show.
func inferMIMEType(filename string, data []byte) string {
	if t, ok := mimeTypes[strings.ToLower(path.Ext(filename))]; ok {
		return t
	}
	t, _, _ := strings.Cut(http.DetectContentType(data), ";")
	return t
}

func mimeTypeOf(filename string) string {
	if t, ok := mimeTypes[strings.ToLower(path.Ext(filename))]; ok {
		return t
	}
	return "application/octet-stream"
}

func extension(kind string) string {
	switch kind {
	case "image":
		return "jpg"
	case "video":
		return "mp4"
	case "audio":
		return "m4a"
	}
	return "pdf"
}
