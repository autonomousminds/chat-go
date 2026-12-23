package x

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"mime"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/internal/cardmap"
	"github.com/autonomousminds/chat-go/internal/plaintext"
	"github.com/autonomousminds/chat-go/internal/poststream"
	"github.com/autonomousminds/chat-go/internal/recorded"
	"github.com/autonomousminds/chat-go/internal/utf16"
	"github.com/autonomousminds/chat-go/markdown"
)

// Media limits.
const (
	// MaxMedia is the most images on one post or DM.
	MaxMedia = 4
	// MaxImageSize is the largest image X takes, in bytes.
	MaxImageSize = 5 << 20
	// mediaChunkSize is the size of each uploaded chunk.
	mediaChunkSize = 4 << 20
)

// PostMessage posts m. In a post thread it is a reply to the latest
// mention there, or to the bot's own reply after it, so a conversation's
// replies chain; in a DM thread it is a direct message. Markdown and cards
// are flattened to plain text. Files and attachments, PNG, JPEG or WebP
// images, up to MaxMedia, are uploaded and attached. The SentMessage's Raw
// is the *RawMessage of the post or DM.
func (a *Adapter) PostMessage(ctx context.Context, threadID string, m chat.PostableMessage) (*chat.SentMessage, error) {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return nil, err
	}
	text, mediaIDs, err := a.prepare(ctx, m, t.Kind)
	if err != nil {
		return nil, err
	}
	if t.Kind == KindDM {
		return a.sendFitting(m, text, func(text string) (*chat.SentMessage, error) { return a.sendDM(ctx, t, text, mediaIDs) })
	}
	reply := map[string]string{"in_reply_to_tweet_id": a.replyTarget(ctx, threadID, t.ConversationID)}
	sent, err := a.sendFitting(m, text, func(text string) (*chat.SentMessage, error) {
		body := postBody(text, mediaIDs)
		body["reply"] = reply
		return a.createPost(ctx, threadID, body, text, "")
	})
	if err != nil {
		return nil, err
	}
	a.replyTo.set(threadID, sent.ID)
	return sent, nil
}

// replyTarget returns the post that the next reply in a post thread answers.
// The one this process remembers may be gone, as X refuses a reply to a
// deleted post, or be from before a restart. Then it is the latest mention or
// post of the bot that is known and still on X, or else the post that started
// the thread. A state store that fails is no reason to leave the reply out: it
// answers the post this process knows of.
func (a *Adapter) replyTarget(ctx context.Context, threadID, conversationID string) string {
	if target, ok := a.replyTo.get(threadID); ok {
		host, err := a.hostOf()
		if err != nil {
			return target // there is no record before Initialize
		}
		if gone, err := recorded.Deleted(ctx, host.State(), threadID, target); err != nil || !gone {
			return target
		}
	}
	posts, err := a.known(ctx, threadID)
	if err != nil {
		posts = a.cache.thread(threadID)
	}
	tries := 3 // each is a request
	for _, m := range slices.Backward(posts) {
		if !m.IsMention && !m.Author.IsMe {
			continue
		}
		if !a.isGone(ctx, m.ID) {
			return m.ID
		}
		if tries--; tries == 0 {
			break
		}
	}
	return conversationID
}

// isGone reports whether X says that there is no such post, as when its author
// deleted it. Any other failure is for the reply to meet.
func (a *Adapter) isGone(ctx context.Context, postID string) bool {
	r, err := call[Post](ctx, a, http.MethodGet, "/2/tweets/"+escape(postID), nil)
	return err != nil && notFound(err) || err == nil && r.Data == nil
}

// PostChannelMessage posts m as a new top-level post, which starts its own
// thread. channelID must be PublicChannel.
func (a *Adapter) PostChannelMessage(ctx context.Context, channelID string, m chat.PostableMessage) (*chat.SentMessage, error) {
	if channelID != PublicChannel {
		return nil, fmt.Errorf("%w, not %q", ErrNotPublicChannel, channelID)
	}
	text, mediaIDs, err := a.prepare(ctx, m, KindPost)
	if err != nil {
		return nil, err
	}
	return a.sendFitting(m, text, func(text string) (*chat.SentMessage, error) {
		return a.createPost(ctx, "", postBody(text, mediaIDs), text, "")
	})
}

// EditMessage replaces the text of the bot's post, which gives it a new ID:
// the SentMessage's. X decides which posts can be edited, and for how long,
// by the account's plan; its refusal is returned. DMs cannot be edited.
func (a *Adapter) EditMessage(ctx context.Context, threadID, messageID string, m chat.PostableMessage) (*chat.SentMessage, error) {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return nil, err
	}
	if t.Kind == KindDM {
		return nil, chat.NotSupported("x", "editing DMs")
	}
	if len(m.Files) > 0 || len(m.Attachments) > 0 {
		return nil, chat.NotSupported("x", "files and attachments in edits")
	}
	text, err := a.render(m)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(text) == "" {
		return nil, ErrEmptyMessage
	}
	sent, err := a.sendFitting(m, text, func(text string) (*chat.SentMessage, error) {
		return a.createPost(ctx, threadID, map[string]any{
			"text":         text,
			"edit_options": map[string]string{"previous_post_id": messageID},
		}, text, messageID)
	})
	if err != nil {
		return nil, err
	}
	// The next reply answers the new version. In a thread without replies
	// it would answer the post that started it.
	a.replyTo.replace(threadID, messageID, sent.ID, t.ConversationID)
	return sent, nil
}

// DeleteMessage deletes a post, or removes a DM for the bot: X cannot
// delete a DM for the other person.
func (a *Adapter) DeleteMessage(ctx context.Context, threadID, messageID string) error {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return err
	}
	resource := "/2/tweets/"
	if t.Kind == KindDM {
		resource = "/2/dm_events/"
	}
	r, err := call[struct {
		Deleted bool `json:"deleted"`
	}](ctx, a, http.MethodDelete, resource+escape(messageID), nil)
	if err != nil {
		return err
	}
	if r.Data == nil || !r.Data.Deleted {
		return fmt.Errorf("%w: %s", ErrNotDeleted, messageID)
	}
	a.cache.remove(messageID)
	a.replyTo.deleteIf(threadID, messageID)
	return nil
}

// AddReaction likes a post. A like is the only reaction X has: e must be
// chat.EmojiHeart, or "like"; others return ErrNotLike. DMs cannot be
// liked.
func (a *Adapter) AddReaction(ctx context.Context, threadID, messageID string, e chat.Emoji) error {
	botID, err := a.likeTarget(threadID, e)
	if err != nil {
		return err
	}
	_, err = call[struct{}](ctx, a, http.MethodPost, "/2/users/"+escape(botID)+"/likes", map[string]string{"tweet_id": messageID})
	return err
}

// RemoveReaction unlikes a post. e must be a like, as for AddReaction.
func (a *Adapter) RemoveReaction(ctx context.Context, threadID, messageID string, e chat.Emoji) error {
	botID, err := a.likeTarget(threadID, e)
	if err != nil {
		return err
	}
	_, err = call[struct{}](ctx, a, http.MethodDelete, "/2/users/"+escape(botID)+"/likes/"+escape(messageID), nil)
	return err
}

// likeTarget checks that a reaction is a like on a post, and returns the
// bot's user ID, which likes it.
func (a *Adapter) likeTarget(threadID string, e chat.Emoji) (string, error) {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return "", err
	}
	if t.Kind == KindDM {
		return "", chat.NotSupported("x", "reactions on DMs")
	}
	if !a.isLike(e) {
		return "", fmt.Errorf("%w, not %q", ErrNotLike, e)
	}
	botID, _ := a.identity()
	if botID == "" {
		return "", errors.New("x: liking a post needs the bot's user ID")
	}
	return botID, nil
}

// isLike reports whether e is a heart, by name or character, or "like".
func (a *Adapter) isLike(e chat.Emoji) bool {
	switch strings.ToLower(string(e)) {
	case string(chat.EmojiHeart), "like", "red_heart", "❤️", "♥️", "❤":
		return true
	}
	u := a.emoji.Unicode(e)
	return u == "❤️" || u == "♥️" || u == "❤"
}

// Stream posts a streamed reply once it is complete. Editing a public post
// as text arrives is rate-limited, limited by plan and reads as noisy
// automation under X's rules. A stream that fails posts nothing, so half an
// answer is never published; its error is returned.
func (a *Adapter) Stream(ctx context.Context, threadID string, chunks iter.Seq2[chat.StreamChunk, error], _ chat.StreamOptions) (*chat.SentMessage, error) {
	var text strings.Builder
	for c, err := range chunks {
		if err != nil {
			return nil, err
		}
		text.WriteString(c.Markdown)
	}
	return poststream.Whole(ctx, threadID, chat.Markdown(text.String()), a.PostMessage)
}

// prepare renders m and uploads its media for a post or DM.
func (a *Adapter) prepare(ctx context.Context, m chat.PostableMessage, kind Kind) (string, []string, error) {
	text, err := a.render(m)
	if err != nil {
		return "", nil, err
	}
	mediaIDs, err := a.uploadMedia(ctx, m, kind)
	if err != nil {
		return "", nil, err
	}
	if strings.TrimSpace(text) == "" && len(mediaIDs) == 0 {
		return "", nil, ErrEmptyMessage
	}
	return text, mediaIDs, nil
}

// alwaysFits is a length that X never refuses: 280 characters, of which some,
// such as Chinese ones, count twice. Longer posts depend on the account's plan,
// which the adapter does not know.
const alwaysFits = 140

// sendFitting sends text, which is m rendered. When X refuses it and it may be
// too long because of the addresses of a table's links, it is sent without them.
func (a *Adapter) sendFitting(m chat.PostableMessage, text string, send func(text string) (*chat.SentMessage, error)) (*chat.SentMessage, error) {
	sent, err := send(text)
	apiErr, ok := errors.AsType[*APIError](err)
	if !ok || apiErr.StatusCode >= 500 || apiErr.AuthFailed() || utf16.Len(text) <= alwaysFits ||
		strings.Contains(strings.ToLower(apiErr.Detail), "duplicate") { // it is there already
		return sent, err
	}
	short, renderErr := a.renderWith(m, plaintext.DrawTablesAlone)
	if renderErr != nil || short == text {
		return sent, err
	}
	return send(short)
}

// render renders m as plain text, with emoji placeholders replaced.
func (a *Adapter) render(m chat.PostableMessage) (string, error) {
	return a.renderWith(m, plaintext.DrawTables)
}

func (a *Adapter) renderWith(m chat.PostableMessage, drawTables func(*markdown.Root, func(string) string) *markdown.Root) (string, error) {
	unicode := func(s string) string { return chat.ReplaceEmojiPlaceholders(s, a.emoji.Unicode) }
	// Tables have their emoji first, as they are drawn to the width of
	// their text.
	var text string
	switch b := m.Body.(type) {
	case chat.NativeBody:
		return "", chat.NotSupported("x", "native messages")
	case chat.CardBody:
		text = CardText(cardmap.Text(b.Card, unicode))
	case chat.TextBody:
		text = string(b)
	case chat.MarkdownBody:
		text = RenderMarkdown(drawTables(markdown.Parse(string(b)), unicode))
	case chat.ASTBody:
		text = RenderMarkdown(drawTables(b.Root, unicode))
	}
	return unicode(text), nil
}

// createPost creates a post and remembers it as the bot's. threadID is ""
// for a top-level post, which starts its own thread. replaces is the ID of
// the post that this one is an edit of, or "".
func (a *Adapter) createPost(ctx context.Context, threadID string, body map[string]any, text, replaces string) (*chat.SentMessage, error) {
	r, err := call[struct {
		ID string `json:"id"`
	}](ctx, a, http.MethodPost, "/2/tweets", body)
	if err != nil {
		return nil, err
	}
	data, err := requireData(r, "the new post")
	if err != nil {
		return nil, err
	}
	a.sent.set(data.ID, "")
	conversation := data.ID
	if threadID == "" {
		threadID = ThreadID{Kind: KindPost, ConversationID: data.ID}.String()
	} else if t, err := DecodeThreadID(threadID); err == nil {
		conversation = t.ConversationID
	}
	botID, _ := a.identity()
	raw := &RawMessage{Kind: KindPost, Post: &Post{
		ID:             data.ID,
		Text:           escapeText.Replace(text),
		AuthorID:       botID,
		ConversationID: conversation,
		CreatedAt:      time.Now().UTC().Format(time.RFC3339Nano),
	}}
	m := a.postMessage(raw, threadID, true, false)
	if replaces != "" {
		m.Metadata.Edited = true
		if sent, ok := a.sentAt(ctx, threadID, replaces); ok {
			m.Metadata.DateSent = sent
		}
		a.cache.remove(replaces) // first, so that a full thread drops no other
	}
	a.cache.put(m)
	return &chat.SentMessage{ID: data.ID, ThreadID: threadID, Raw: raw}, nil
}

// sentAt returns when a post of the thread was sent, if this process has seen
// it or the Chat has recorded it.
func (a *Adapter) sentAt(ctx context.Context, threadID, messageID string) (time.Time, bool) {
	if m := a.cache.get(messageID); m != nil {
		return m.Metadata.DateSent, true
	}
	// It is asked for once the edit is out, so a state store that fails must
	// not make the edit look failed.
	posts, _ := a.known(ctx, threadID)
	if i := slices.IndexFunc(posts, func(m *chat.Message) bool { return m.ID == messageID }); i >= 0 {
		return posts[i].Metadata.DateSent, true
	}
	return time.Time{}, false
}

// sendDM sends a direct message to the thread's person. X keys the send by
// participant, as the adapter keys DM threads.
func (a *Adapter) sendDM(ctx context.Context, t ThreadID, text string, mediaIDs []string) (*chat.SentMessage, error) {
	body := map[string]any{}
	if strings.TrimSpace(text) != "" {
		body["text"] = text
	}
	if len(mediaIDs) > 0 {
		attachments := make([]map[string]string, len(mediaIDs))
		for i, id := range mediaIDs {
			attachments[i] = map[string]string{"media_id": id}
		}
		body["attachments"] = attachments
	}
	r, err := call[struct {
		ConversationID string `json:"dm_conversation_id"`
		EventID        string `json:"dm_event_id"`
	}](ctx, a, http.MethodPost, "/2/dm_conversations/with/"+escape(t.ConversationID)+"/messages", body)
	if err != nil {
		return nil, err
	}
	data, err := requireData(r, "the new DM")
	if err != nil {
		return nil, err
	}
	a.sent.set(data.EventID, "")
	botID, _ := a.identity()
	raw := &RawMessage{Kind: KindDM, DMEvent: &DMEvent{
		ID:               data.EventID,
		Text:             text,
		SenderID:         botID,
		RecipientID:      t.ConversationID,
		ConversationID:   data.ConversationID,
		CreatedTimestamp: strconv.FormatInt(time.Now().UnixMilli(), 10),
	}}
	threadID := t.String()
	a.cache.put(a.dmMessage(raw, threadID))
	return &chat.SentMessage{ID: data.EventID, ThreadID: threadID, Raw: raw}, nil
}

func postBody(text string, mediaIDs []string) map[string]any {
	body := map[string]any{}
	if strings.TrimSpace(text) != "" {
		body["text"] = text
	}
	if len(mediaIDs) > 0 {
		body["media"] = map[string]any{"media_ids": mediaIDs}
	}
	return body
}

// upload is one file to upload.
type upload struct {
	name, mimeType string
	data           []byte
	fetch          func(context.Context) (io.ReadCloser, error)
}

// uploadMedia uploads m's files and attachments and returns their media
// IDs. Every file is checked before the first is uploaded.
func (a *Adapter) uploadMedia(ctx context.Context, m chat.PostableMessage, kind Kind) ([]string, error) {
	var uploads []upload
	for _, f := range m.Files {
		uploads = append(uploads, upload{name: f.Filename, mimeType: f.MIMEType, data: f.Data})
	}
	for _, att := range m.Attachments {
		if att.Fetch == nil {
			return nil, fmt.Errorf("%w: %q", ErrNoMediaSource, cmp.Or(att.Name, att.URL))
		}
		uploads = append(uploads, upload{name: att.Name, mimeType: att.MIMEType, fetch: att.Fetch})
	}
	if len(uploads) > MaxMedia {
		return nil, fmt.Errorf("%w: %d, X allows %d", ErrTooManyMedia, len(uploads), MaxMedia)
	}
	for i := range uploads {
		u := &uploads[i]
		mt, err := mediaType(u.mimeType, u.name)
		if err != nil {
			return nil, err
		}
		u.mimeType = mt
		if len(u.data) > MaxImageSize {
			return nil, fmt.Errorf("%w: %q is %d bytes", ErrMediaTooLarge, u.name, len(u.data))
		}
	}
	ids := make([]string, 0, len(uploads))
	for _, u := range uploads {
		data := u.data
		if u.fetch != nil {
			var err error
			if data, err = fetchImage(ctx, u); err != nil {
				return nil, err
			}
		}
		id, err := a.uploadImage(ctx, data, u.mimeType, kind)
		if err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, nil
}

// uploadImage uploads one image through X's chunked upload: initialize,
// append each chunk, finalize. A DM's image has its own media category.
func (a *Adapter) uploadImage(ctx context.Context, data []byte, mimeType string, kind Kind) (string, error) {
	category := "tweet_image"
	if kind == KindDM {
		category = "dm_image"
	}
	init, err := call[mediaUpload](ctx, a, http.MethodPost, "/2/media/upload/initialize", map[string]any{
		"media_category": category,
		"media_type":     mimeType,
		"total_bytes":    len(data),
	})
	if err != nil {
		return "", err
	}
	media, err := requireData(init, "the media upload")
	if err != nil {
		return "", err
	}
	id := media.ID
	for segment, offset := 0, 0; offset < len(data); segment, offset = segment+1, offset+mediaChunkSize {
		chunk := data[offset:min(offset+mediaChunkSize, len(data))]
		if err := a.appendChunk(ctx, id, segment, chunk, mimeType); err != nil {
			return "", err
		}
	}
	final, err := call[mediaUpload](ctx, a, http.MethodPost, "/2/media/upload/"+escape(id)+"/finalize", nil)
	if err != nil {
		return "", err
	}
	if final.Data != nil && final.Data.ProcessingInfo != nil {
		if state := final.Data.ProcessingInfo.State; state != "" && state != "succeeded" {
			return "", fmt.Errorf("%w: X is still processing media %s (%s); only images are supported", ErrUnsupportedMedia, id, state)
		}
	}
	return id, nil
}

type mediaUpload struct {
	ID             string `json:"id"`
	ProcessingInfo *struct {
		State string `json:"state"`
	} `json:"processing_info"`
}

// appendChunk uploads one chunk of an initialized upload.
func (a *Adapter) appendChunk(ctx context.Context, mediaID string, segment int, chunk []byte, mimeType string) error {
	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	if err := w.WriteField("segment_index", strconv.Itoa(segment)); err != nil {
		return err
	}
	h := textproto.MIMEHeader{}
	h.Set("Content-Disposition", `form-data; name="media"; filename="chunk"`)
	h.Set("Content-Type", mimeType)
	part, err := w.CreatePart(h)
	if err != nil {
		return err
	}
	if _, err := part.Write(chunk); err != nil {
		return err
	}
	if err := w.Close(); err != nil {
		return err
	}
	_, err = a.do(ctx, http.MethodPost, "/2/media/upload/"+escape(mediaID)+"/append", body.Bytes(), w.FormDataContentType())
	return err
}

// fetchImage downloads an attachment, up to MaxImageSize.
func fetchImage(ctx context.Context, u upload) ([]byte, error) {
	body, err := u.fetch(ctx)
	if err != nil {
		return nil, fmt.Errorf("x: fetching attachment %q: %w", u.name, err)
	}
	defer body.Close()
	data, err := io.ReadAll(io.LimitReader(body, MaxImageSize+1))
	if err != nil {
		return nil, fmt.Errorf("x: fetching attachment %q: %w", u.name, err)
	}
	if len(data) > MaxImageSize {
		return nil, fmt.Errorf("%w: %q is over %d bytes", ErrMediaTooLarge, u.name, MaxImageSize)
	}
	return data, nil
}

// mediaType returns the image type of a file, from its MIME type or else
// its name.
func mediaType(mimeType, name string) (string, error) {
	if mimeType == "" {
		mimeType = imageTypes[strings.ToLower(strings.TrimPrefix(path.Ext(name), "."))]
	}
	mt, _, err := mime.ParseMediaType(mimeType)
	if err != nil || !supportedImage(mt) {
		return "", fmt.Errorf("%w: %q (%s); X takes PNG, JPEG and WebP images", ErrUnsupportedMedia, name, cmp.Or(mimeType, "unknown type"))
	}
	return mt, nil
}

var imageTypes = map[string]string{
	"png":  "image/png",
	"jpg":  "image/jpeg",
	"jpeg": "image/jpeg",
	"webp": "image/webp",
	"gif":  "image/gif",
	"mp4":  "video/mp4",
}

func supportedImage(mt string) bool {
	return mt == "image/png" || mt == "image/jpeg" || mt == "image/webp"
}
