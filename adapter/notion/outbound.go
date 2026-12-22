package notion

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strings"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/card"
	"github.com/autonomousminds/chat-go/markdown"
)

const (
	// maxAttachments is the most files Notion attaches to one comment.
	maxAttachments = 3
	// maxFileSize is the largest file Notion takes in one part.
	maxFileSize = 20 << 20
)

// PostMessage implements chat.Adapter. On a page it starts a page
// discussion, on a block a block discussion, and in a discussion it
// replies; the returned thread ID is always the discussion's. A message
// over 1,900 characters is split over several comments in the discussion,
// and its files, at most three, are attached to the last. Attachments by
// URL are imported by Notion when there is room and time, and linked
// otherwise.
//
// The thread's discussion or block is first checked to be on its page.
func (a *Adapter) PostMessage(ctx context.Context, threadID string, m chat.PostableMessage) (*chat.SentMessage, error) {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return nil, err
	}
	// Before rendering, which uploads the files.
	if err := a.checkTarget(ctx, t); err != nil {
		return nil, err
	}
	body, uploads, err := a.render(ctx, m, true)
	if err != nil {
		return nil, err
	}
	chunks := splitComment(body, maxCommentLength)
	if len(chunks) == 0 {
		chunks = []string{body}
	}
	return a.post(ctx, t, chunks, uploads)
}

// EditMessage implements chat.MessageEditor. Notion lets a connection edit only
// the comments it wrote. Files cannot be added in an edit; attachments by
// URL are linked.
func (a *Adapter) EditMessage(ctx context.Context, threadID, messageID string, m chat.PostableMessage) (*chat.SentMessage, error) {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return nil, err
	}
	c, err := a.commentInThread(ctx, t, messageID)
	if err != nil {
		return nil, err
	}
	body, _, err := a.render(ctx, m, false)
	if err != nil {
		return nil, err
	}
	return a.updateComment(ctx, t, threadID, c.ID, body)
}

// DeleteMessage implements chat.MessageDeleter. Notion lets a connection delete
// only the comments it wrote.
func (a *Adapter) DeleteMessage(ctx context.Context, threadID, messageID string) error {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return err
	}
	c, err := a.commentInThread(ctx, t, messageID)
	if err != nil {
		return err
	}
	return a.request(ctx, http.MethodDelete, "/comments/"+c.ID, nil, nil)
}

// post posts chunks as comments to t, whose target has been checked, and
// attaches uploads to the last. It returns the first comment, or, when only
// some could be posted, the last of those with the error.
func (a *Adapter) post(ctx context.Context, t ThreadID, chunks, uploads []string) (*chat.SentMessage, error) {
	var (
		posted  []Comment
		postErr error
	)
	discussion := t.DiscussionID
	for i, chunk := range chunks {
		req := map[string]any{"markdown": chunk}
		switch {
		case discussion != "":
			req["discussion_id"] = discussion
		case t.BlockID != "":
			req["parent"] = map[string]string{"block_id": t.BlockID}
		default:
			req["parent"] = map[string]string{"page_id": t.PageID}
		}
		if i == len(chunks)-1 && len(uploads) > 0 {
			var atts []map[string]string
			for _, id := range uploads {
				atts = append(atts, map[string]string{"type": "file_upload", "file_upload_id": id})
			}
			req["attachments"] = atts
		}
		var c Comment
		if err := a.request(ctx, http.MethodPost, "/comments", req, &c); err != nil {
			postErr = err
			break
		}
		a.recent.add(c.ID, a.now(), recentTTL)
		posted = append(posted, c)
		discussion = c.DiscussionID
	}
	if len(posted) == 0 {
		return nil, postErr
	}
	c := posted[0]
	if t.DiscussionID == "" {
		// The comment is posted; failing now would only make the caller
		// post it again, so a failure to record its page is logged.
		if err := a.rememberDiscussion(ctx, &c, t.PageID); err != nil {
			a.warn(ctx, "notion: recording the page of a new discussion", "discussion", c.DiscussionID, "error", err)
		}
	}
	var delivered *string
	if postErr != nil {
		c = posted[len(posted)-1]
		delivered = new(strings.Join(chunks[:len(posted)], "\n\n"))
	}
	thread := ThreadID{PageID: t.PageID, DiscussionID: c.DiscussionID}.String()
	return &chat.SentMessage{ID: c.ID, ThreadID: thread, Raw: &RawMessage{Comment: c, PageID: t.PageID}, Delivered: delivered}, postErr
}

// updateComment replaces a comment's text.
func (a *Adapter) updateComment(ctx context.Context, t ThreadID, threadID, commentID, body string) (*chat.SentMessage, error) {
	var c Comment
	if err := a.request(ctx, http.MethodPatch, "/comments/"+commentID, map[string]string{"markdown": body}, &c); err != nil {
		return nil, err
	}
	return &chat.SentMessage{ID: c.ID, ThreadID: threadID, Raw: &RawMessage{Comment: c, PageID: t.PageID}}, nil
}

// render is a message's comment Markdown and, when attach is set, the
// file uploads to attach to it.
func (a *Adapter) render(ctx context.Context, m chat.PostableMessage, attach bool) (string, []string, error) {
	var body string
	switch b := m.Body.(type) {
	case chat.NativeBody:
		return "", nil, chat.NotSupported("notion", "native messages")
	case chat.CardBody:
		// Buttons cannot be pressed in a comment; they are left out.
		body = escapeDollars(flattenMarkdown(card.FallbackText(b.Card)))
	case chat.TextBody:
		body = flattenMarkdown(string(b))
	case chat.MarkdownBody:
		body = a.RenderMarkdown(markdown.Parse(string(b)))
	case chat.ASTBody:
		body = a.RenderMarkdown(b.Root)
	}
	body = chat.ReplaceEmojiPlaceholders(body, a.emoji.Unicode)

	// Attachments without a URL cannot be linked, so they are files too.
	files := len(m.Files)
	for _, att := range m.Attachments {
		switch {
		case att.URL != "":
		case att.Fetch != nil:
			files++
		default:
			return "", nil, fmt.Errorf("notion: attachment %q has neither data nor a URL", att.Name)
		}
	}
	if files > 0 && !attach {
		return "", nil, chat.NotSupported("notion", "files in an edit")
	}
	if files > maxAttachments {
		return "", nil, fmt.Errorf("notion: a comment takes at most %d files, not %d: %w", maxAttachments, files, chat.ErrNotSupported)
	}
	var uploads, links []string
	for _, f := range m.Files {
		id, err := a.uploadFile(ctx, f)
		if err != nil {
			return "", nil, err
		}
		uploads = append(uploads, id)
	}
	for _, att := range m.Attachments {
		if att.URL != "" {
			continue
		}
		f, err := fetchAttachment(ctx, att)
		if err != nil {
			return "", nil, err
		}
		id, err := a.uploadFile(ctx, f)
		if err != nil {
			return "", nil, err
		}
		uploads = append(uploads, id)
	}
	for _, att := range m.Attachments {
		if att.URL == "" {
			continue
		}
		if attach && len(uploads) < maxAttachments {
			id, err := a.importURL(ctx, att)
			if err != nil {
				return "", nil, err
			}
			if id != "" {
				uploads = append(uploads, id)
				continue
			}
		}
		links = append(links, att.URL)
	}
	if len(links) > 0 {
		body = strings.TrimSpace(body + "\n\n" + strings.Join(links, "\n"))
	}
	return body, uploads, nil
}

// fetchAttachment downloads an attachment that has no URL.
func fetchAttachment(ctx context.Context, att chat.Attachment) (chat.FileUpload, error) {
	name := firstNonEmpty(att.Name, "file")
	r, err := att.Fetch(ctx)
	if err != nil {
		return chat.FileUpload{}, fmt.Errorf("notion: fetching %s: %w", name, err)
	}
	defer r.Close()
	data, err := io.ReadAll(io.LimitReader(r, maxFileSize+1))
	if err != nil {
		return chat.FileUpload{}, fmt.Errorf("notion: fetching %s: %w", name, err)
	}
	if len(data) > maxFileSize {
		return chat.FileUpload{}, fmt.Errorf("notion: %s is over %d MB", name, maxFileSize>>20)
	}
	return chat.FileUpload{Filename: name, MIMEType: att.MIMEType, Data: data}, nil
}

// uploadFile uploads a file with Notion's File Uploads API and returns its
// ID.
//
// See https://developers.notion.com/docs/uploading-small-files.
func (a *Adapter) uploadFile(ctx context.Context, f chat.FileUpload) (string, error) {
	req := map[string]string{"filename": f.Filename}
	if f.MIMEType != "" {
		req["content_type"] = f.MIMEType
	}
	var created fileUpload
	if err := a.request(ctx, http.MethodPost, "/file_uploads", req, &created); err != nil {
		return "", err
	}
	if created.ID == "" {
		return "", fmt.Errorf("notion: file upload of %s returned no ID", f.Filename)
	}
	var sent fileUpload
	if err := a.sendFile(ctx, created.ID, f, &sent); err != nil {
		return "", err
	}
	if sent.Status != "" && sent.Status != "uploaded" {
		return "", fmt.Errorf("notion: file upload of %s is %s", f.Filename, sent.Status)
	}
	return created.ID, nil
}

// importURL has Notion import an attachment from its URL and waits for it, as
// Config.ExternalURLPollDelays says. It returns "" when the import fails
// or is not done in time, so that the URL is linked instead.
//
// See https://developers.notion.com/docs/importing-external-files.
func (a *Adapter) importURL(ctx context.Context, att chat.Attachment) (string, error) {
	req := map[string]string{"mode": "external_url", "external_url": att.URL, "filename": importName(att)}
	if att.MIMEType != "" {
		req["content_type"] = att.MIMEType
	}
	var up fileUpload
	if err := a.request(ctx, http.MethodPost, "/file_uploads", req, &up); err != nil || up.ID == "" {
		// Notion cannot import every URL; it is linked instead.
		return "", ctx.Err()
	}
	for _, d := range a.pollDelays {
		if up.Status == "uploaded" || up.Status == "failed" || up.Status == "expired" {
			break
		}
		if d > 0 {
			if err := a.sleep(ctx, d); err != nil {
				return "", err
			}
		}
		if err := a.request(ctx, http.MethodGet, "/file_uploads/"+up.ID, nil, &up); err != nil {
			return "", ctx.Err()
		}
	}
	if up.Status != "uploaded" {
		return "", nil
	}
	return up.ID, nil
}

// importName is the filename of an attachment to import, which Notion
// requires: its name, else the last part of the URL's path. Notion tells the
// file's type from the extension when there is no MIME type, so a name
// without one takes the URL's.
func importName(att chat.Attachment) string {
	var base string
	if u, err := url.Parse(att.URL); err == nil {
		base = path.Base(u.Path)
	}
	switch {
	case att.Name == "" && strings.Trim(base, "./") == "":
		return "file"
	case att.Name == "":
		return base
	case att.MIMEType == "" && path.Ext(att.Name) == "":
		return att.Name + path.Ext(base)
	}
	return att.Name
}

// warn logs a problem that does not stop the call it happened in.
func (a *Adapter) warn(ctx context.Context, msg string, args ...any) {
	if host, err := a.hostOrErr(); err == nil {
		host.Logger().WarnContext(ctx, msg, args...)
	}
}
