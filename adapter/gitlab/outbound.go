package gitlab

import (
	"context"
	"net/url"
	"strconv"
	"strings"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/internal/mdcard"
)

// PostMessage implements chat.Adapter: a new top-level comment in a merge
// request or issue thread, or a reply in a discussion thread (which turns
// a top-level comment into a thread). Files are uploaded to the project
// and linked below the text. A message of nothing but GitLab quick actions
// ("/close") runs them and returns ErrNoComment.
//
// See https://docs.gitlab.com/api/notes/ and https://docs.gitlab.com/api/discussions/
func (a *Adapter) PostMessage(ctx context.Context, threadID string, m chat.PostableMessage) (*chat.SentMessage, error) {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return nil, err
	}
	body, err := a.compose(ctx, t, m)
	if err != nil {
		return nil, err
	}
	path := t.path() + "/notes"
	if t.DiscussionID != "" {
		path = t.path() + "/discussions/" + url.PathEscape(t.DiscussionID) + "/notes"
	}
	var n Note
	if _, err := a.request(ctx, "POST", path, map[string]string{"body": body}, &n); err != nil {
		return nil, err
	}
	if n.ID == 0 {
		return nil, ErrNoComment
	}
	a.learnBotUser(n.Author)
	return sent(n, t, threadID), nil
}

// EditMessage implements chat.MessageEditor. Files are uploaded and linked, as in
// PostMessage. Editing a comment down to nothing but quick actions deletes
// it, and returns ErrNoComment.
func (a *Adapter) EditMessage(ctx context.Context, threadID, msgID string, m chat.PostableMessage) (*chat.SentMessage, error) {
	t, path, err := notePath(threadID, msgID)
	if err != nil {
		return nil, err
	}
	body, err := a.compose(ctx, t, m)
	if err != nil {
		return nil, err
	}
	var n Note
	if _, err := a.request(ctx, "PUT", path, map[string]string{"body": body}, &n); err != nil {
		return nil, err
	}
	if n.ID == 0 {
		return nil, ErrNoComment
	}
	return sent(n, t, threadID), nil
}

// DeleteMessage implements chat.MessageDeleter.
func (a *Adapter) DeleteMessage(ctx context.Context, threadID, msgID string) error {
	_, path, err := notePath(threadID, msgID)
	if err != nil {
		return err
	}
	_, err = a.request(ctx, "DELETE", path, nil, nil)
	return err
}

// AddReaction implements chat.Reactor: it awards an emoji to a comment.
// An award the bot already gave counts as added.
//
// See https://docs.gitlab.com/api/emoji_reactions/
func (a *Adapter) AddReaction(ctx context.Context, threadID, msgID string, e chat.Emoji) error {
	_, path, err := notePath(threadID, msgID)
	if err != nil {
		return err
	}
	path += "/award_emoji"
	name := a.awardName(e)
	_, err = a.request(ctx, "POST", path, map[string]string{"name": name}, nil)
	if err == nil || !isNotFound(err) || a.botUserID.Load() == 0 {
		return err
	}
	// GitLab answers 404 both for an unknown emoji and for an award the
	// bot already gave.
	if award, ferr := a.findAward(ctx, path, name); ferr != nil || award == nil {
		return err
	}
	return nil
}

// RemoveReaction implements chat.Reactor. It does nothing when the bot
// gave no such award.
func (a *Adapter) RemoveReaction(ctx context.Context, threadID, msgID string, e chat.Emoji) error {
	_, path, err := notePath(threadID, msgID)
	if err != nil {
		return err
	}
	path += "/award_emoji"
	if a.botUserID.Load() == 0 {
		if err := a.detectBotUser(ctx); err != nil {
			return err
		}
		if a.botUserID.Load() == 0 {
			return ErrUnknownBot
		}
	}
	award, err := a.findAward(ctx, path, a.awardName(e))
	if err != nil || award == nil {
		return err
	}
	_, err = a.request(ctx, "DELETE", path+"/"+strconv.FormatInt(award.ID, 10), nil, nil)
	return err
}

// findAward returns the bot's award of the given name, or nil.
func (a *Adapter) findAward(ctx context.Context, path, name string) (*AwardEmoji, error) {
	awards, err := requestAll[AwardEmoji](ctx, a, path)
	if err != nil {
		return nil, err
	}
	bot := a.botUserID.Load()
	for i, aw := range awards {
		if aw.Name == name && aw.User != nil && aw.User.ID == bot {
			return &awards[i], nil
		}
	}
	return nil, nil
}

// compose returns the comment body of a message to thread t, uploading its
// files. It refuses what GitLab cannot take before uploading anything.
func (a *Adapter) compose(ctx context.Context, t ThreadID, m chat.PostableMessage) (string, error) {
	if len(m.Attachments) > 0 {
		return "", chat.NotSupported("gitlab", "attachments")
	}
	body, err := a.render(m)
	if err != nil {
		return "", err
	}
	var parts []string
	if strings.TrimSpace(body) != "" {
		parts = append(parts, body)
	}
	for _, f := range m.Files {
		ref, err := a.upload(ctx, t.ProjectID, f)
		if err != nil {
			return "", err
		}
		parts = append(parts, ref)
	}
	if len(parts) == 0 {
		return "", ErrEmptyComment
	}
	return strings.Join(parts, "\n\n"), nil
}

// render renders a message as a comment's Markdown. Markdown is sent as
// written.
func (a *Adapter) render(m chat.PostableMessage) (string, error) {
	var body string
	switch b := m.Body.(type) {
	case chat.NativeBody:
		return "", chat.NotSupported("gitlab", "native messages")
	case chat.CardBody:
		body = mdcard.Render(b.Card, escapeURL)
	case chat.TextBody:
		body = string(b)
	case chat.MarkdownBody:
		body = string(b)
	case chat.ASTBody:
		body = a.RenderMarkdown(b.Root)
	}
	return chat.ReplaceEmojiPlaceholders(body, a.emoji.Unicode), nil
}

// escapeURL percent-encodes the characters that end a Markdown link
// destination, and escapes "$": GitLab shows what is between a "$" in the text
// before a link and one in its URL as a formula.
func escapeURL(u string) string {
	return urlEscaper.Replace(u)
}

var urlEscaper = strings.NewReplacer(" ", "%20", "\t", "%09", "\n", "%0A", "\r", "%0D", "(", "%28", ")", "%29", "<", "%3C", ">", "%3E", `\`, "%5C", "$", `\$`)

// sent is the note GitLab returned for a message to threadID.
func sent(n Note, t ThreadID, threadID string) *chat.SentMessage {
	return &chat.SentMessage{ID: strconv.FormatInt(n.ID, 10), ThreadID: threadID, Raw: rawOf(n, t)}
}

// notePath returns a decoded thread ID and the API path of one of its notes.
func notePath(threadID, msgID string) (ThreadID, string, error) {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return t, "", err
	}
	path, err := t.notePath(msgID)
	return t, path, err
}
