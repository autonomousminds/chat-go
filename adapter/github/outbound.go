package github

import (
	"context"
	"errors"
	"strconv"
	"strings"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/internal/mdcard"
)

// PostMessage implements chat.Adapter: it comments on the issue or pull
// request, or replies in the review comment thread. A card is drawn in
// Markdown, its buttons as labels, since a comment cannot hold controls.
//
// See https://docs.github.com/en/rest/issues/comments#create-an-issue-comment
// and https://docs.github.com/en/rest/pulls/comments#create-a-reply-for-a-review-comment
func (a *Adapter) PostMessage(ctx context.Context, threadID string, m chat.PostableMessage) (*chat.SentMessage, error) {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return nil, err
	}
	body, err := a.render(m)
	if err != nil {
		return nil, err
	}
	inst, err := a.installation(ctx, t.Owner, t.Repo)
	if err != nil {
		return nil, err
	}
	path := repoPath(t.Owner, t.Repo) + "/issues/" + strconv.Itoa(t.Number) + "/comments"
	if t.ReviewCommentID != 0 {
		path = repoPath(t.Owner, t.Repo) + "/pulls/" + strconv.Itoa(t.Number) + "/comments/" + strconv.FormatInt(t.ReviewCommentID, 10) + "/replies"
	}
	var c Comment
	if _, err := a.request(ctx, inst, "POST", path, map[string]string{"body": body}, &c); err != nil {
		return nil, err
	}
	a.learnBotUserID(c.User)
	return a.sent(&c, t), nil
}

// EditMessage implements chat.MessageEditor.
func (a *Adapter) EditMessage(ctx context.Context, threadID, msgID string, m chat.PostableMessage) (*chat.SentMessage, error) {
	t, path, inst, err := a.commentPath(ctx, threadID, msgID)
	if err != nil {
		return nil, err
	}
	body, err := a.render(m)
	if err != nil {
		return nil, err
	}
	var c Comment
	if _, err := a.request(ctx, inst, "PATCH", path, map[string]string{"body": body}, &c); err != nil {
		return nil, err
	}
	return a.sent(&c, t), nil
}

// DeleteMessage implements chat.MessageDeleter.
func (a *Adapter) DeleteMessage(ctx context.Context, threadID, msgID string) error {
	_, path, inst, err := a.commentPath(ctx, threadID, msgID)
	if err != nil {
		return err
	}
	_, err = a.request(ctx, inst, "DELETE", path, nil, nil)
	return err
}

// AddReaction implements chat.Reactor. GitHub has eight reactions; other
// emoji become 👍. The opening message of an issue reacts on the issue.
//
// See https://docs.github.com/en/rest/reactions/reactions
func (a *Adapter) AddReaction(ctx context.Context, threadID, msgID string, e chat.Emoji) error {
	path, inst, err := a.reactionsPath(ctx, threadID, msgID)
	if err != nil {
		return err
	}
	var r Reaction
	if _, err := a.request(ctx, inst, "POST", path, map[string]string{"content": a.reaction(e)}, &r); err != nil {
		return err
	}
	a.learnBotUserID(r.User)
	return nil
}

// RemoveReaction implements chat.Reactor: it finds the bot's reaction
// among the message's and deletes it. It does nothing when there is none.
func (a *Adapter) RemoveReaction(ctx context.Context, threadID, msgID string, e chat.Emoji) error {
	path, inst, err := a.reactionsPath(ctx, threadID, msgID)
	if err != nil {
		return err
	}
	if err := a.detectBotUserID(ctx, inst); err != nil {
		return err
	}
	if a.botUserID.Load() == 0 {
		return errors.New("github: the bot's user ID is not known, so its reaction cannot be told from others; set Config.BotUserID")
	}
	content := a.reaction(e)
	for page := path; page != ""; {
		var reactions []Reaction
		h, err := a.request(ctx, inst, "GET", page, nil, &reactions)
		if err != nil {
			return err
		}
		for _, r := range reactions {
			if r.Content == content && a.isBot(r.User) {
				_, err := a.request(ctx, inst, "DELETE", path+"/"+strconv.FormatInt(r.ID, 10), nil, nil)
				return err
			}
		}
		page = nextLink(h)
	}
	return nil
}

// render renders a message as a comment's Markdown.
func (a *Adapter) render(m chat.PostableMessage) (string, error) {
	var body string
	switch b := m.Body.(type) {
	case chat.NativeBody:
		return "", chat.NotSupported("github", "native messages")
	case chat.CardBody:
		body = mdcard.Render(b.Card, nil)
	case chat.TextBody:
		body = string(b)
	case chat.MarkdownBody:
		// Posted as written: parsing and printing it again would escape
		// GitHub's own syntax, such as "> [!NOTE]".
		body = string(b)
	case chat.ASTBody:
		body = a.RenderMarkdown(b.Root)
	}
	if len(m.Files) > 0 || len(m.Attachments) > 0 {
		return "", chat.NotSupported("github", "files")
	}
	body = chat.ReplaceEmojiPlaceholders(body, a.emoji.Unicode)
	if strings.TrimSpace(body) == "" {
		return "", errors.New("github: empty comment")
	}
	return body, nil
}

// sent records a comment the bot made.
func (a *Adapter) sent(c *Comment, t ThreadID) *chat.SentMessage {
	kind := rawIssueComment
	if t.ReviewCommentID != 0 {
		kind = rawReviewComment
	}
	m := a.parseComment(c, kind, repositoryOf(t.Owner, t.Repo), t)
	return &chat.SentMessage{ID: m.ID, ThreadID: m.ThreadID, Raw: m.Raw}
}

// commentPath is the API path of a comment of a thread.
func (a *Adapter) commentPath(ctx context.Context, threadID, msgID string) (ThreadID, string, int64, error) {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return t, "", 0, err
	}
	id, err := commentID(msgID)
	if err != nil {
		return t, "", 0, err
	}
	inst, err := a.installation(ctx, t.Owner, t.Repo)
	if err != nil {
		return t, "", 0, err
	}
	kind := "/issues/comments/"
	if t.ReviewCommentID != 0 {
		kind = "/pulls/comments/"
	}
	return t, repoPath(t.Owner, t.Repo) + kind + strconv.FormatInt(id, 10), inst, nil
}

// reactionsPath is the API path of a message's reactions: the issue's for
// its opening message, else the comment's.
func (a *Adapter) reactionsPath(ctx context.Context, threadID, msgID string) (string, int64, error) {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return "", 0, err
	}
	if t.Issue && msgID == threadID {
		inst, err := a.installation(ctx, t.Owner, t.Repo)
		return repoPath(t.Owner, t.Repo) + "/issues/" + strconv.Itoa(t.Number) + "/reactions", inst, err
	}
	_, path, inst, err := a.commentPath(ctx, threadID, msgID)
	return path + "/reactions", inst, err
}

// reactions maps emoji names and characters to GitHub's reactions.
var reactions = map[string]string{
	"👍": "+1", "👎": "-1", "😄": "laugh", "😆": "laugh", "😂": "laugh", "🎉": "hooray",
	"😕": "confused", "❤": "heart", "🚀": "rocket", "👀": "eyes",
	"thumbs_up": "+1", "+1": "+1", "thumbs_down": "-1", "-1": "-1",
	"laugh": "laugh", "smile": "laugh", "confused": "confused", "thinking": "confused",
	"heart": "heart", "love_eyes": "heart", "hooray": "hooray", "party": "hooray",
	"confetti": "hooray", "rocket": "rocket", "eyes": "eyes",
}

// reaction is the GitHub reaction for e: by name, then by its character
// without presentation selector or skin tone; 👍 when there is none.
func (a *Adapter) reaction(e chat.Emoji) string {
	if r, ok := reactions[string(e)]; ok {
		return r
	}
	for _, s := range []string{string(e), a.emoji.Unicode(e)} {
		if r, ok := reactions[baseEmoji(s)]; ok {
			return r
		}
	}
	return "+1"
}

// baseEmoji strips the variation selector and skin tone modifier from a
// single emoji.
func baseEmoji(s string) string {
	runes := []rune(s)
	if len(runes) == 0 {
		return ""
	}
	for _, r := range runes[1:] {
		if r != '\uFE0F' && (r < 0x1F3FB || r > 0x1F3FF) {
			return s
		}
	}
	return string(runes[0])
}
