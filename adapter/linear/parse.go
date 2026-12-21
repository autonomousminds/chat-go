package linear

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/markdown"
)

// ParseRaw rebuilds a message from its RawMessage. ctx decides whether its
// author is the bot, in multi-tenant mode.
func (a *Adapter) ParseRaw(ctx context.Context, raw *RawMessage) *chat.Message {
	return a.message(ctx, raw)
}

// message makes the message of a raw comment. A comment's thread is its
// top-level comment; every entry of an agent session is in the session's
// thread and is a mention of the bot. Other comments are left to the Chat
// to find an @-mention in.
func (a *Adapter) message(ctx context.Context, raw *RawMessage) *chat.Message {
	c := &raw.Comment
	t := ThreadID{IssueID: c.IssueID, CommentID: firstNonEmpty(c.ParentID, c.ID)}
	session := raw.Kind == kindSessionEntry
	if session {
		t = ThreadID{IssueID: c.IssueID, AgentSessionID: raw.AgentSessionID}
	}
	bot := chat.NotBot
	if c.User.Type == "bot" {
		bot = chat.Bot
	}
	meta := chat.MessageMetadata{DateSent: c.CreatedAt}
	if !c.UpdatedAt.IsZero() && !c.UpdatedAt.Equal(c.CreatedAt) {
		meta.Edited, meta.EditedAt = true, c.UpdatedAt
	}
	formatted := markdown.Parse(c.Body)
	return &chat.Message{
		ID:        c.ID,
		ThreadID:  t.String(),
		Text:      markdown.PlainText(formatted),
		Formatted: formatted,
		Raw:       raw,
		Author: chat.Author{
			UserID:   c.User.ID,
			UserName: c.User.DisplayName,
			FullName: c.User.FullName,
			Email:    c.User.Email,
			IsBot:    bot,
			IsMe:     c.User.ID != "" && c.User.ID == a.identityOf(ctx).botUserID,
		},
		Metadata:       meta,
		IsMention:      session,
		MentionChecked: session,
	}
}

// commentMessage makes the message of a comment from the API, in an agent
// session's thread when sessionID is set.
func (a *Adapter) commentMessage(ctx context.Context, c *Comment, issueID, sessionID string) (*chat.Message, error) {
	raw, err := a.commentRaw(ctx, c, issueID, sessionID)
	if err != nil {
		return nil, err
	}
	return a.message(ctx, raw), nil
}

// commentRaw is the RawMessage of a comment from the API.
func (a *Adapter) commentRaw(ctx context.Context, c *Comment, issueID, sessionID string) (*RawMessage, error) {
	id := a.identityOf(ctx)
	var actor Actor
	switch {
	case c.User != nil:
		actor = Actor{Type: "user", ID: c.User.ID, DisplayName: c.User.DisplayName, FullName: c.User.Name, Email: c.User.Email, AvatarURL: c.User.AvatarURL}
	case c.BotActor != nil:
		// An app wrote it, possibly this one.
		b := c.BotActor
		actor = Actor{
			Type:        "bot",
			ID:          firstNonEmpty(b.ID, id.botUserID),
			DisplayName: firstNonEmpty(b.UserDisplayName, b.Name, "unknown"),
			FullName:    firstNonEmpty(b.Name, b.UserDisplayName, "unknown"),
			AvatarURL:   b.AvatarURL,
		}
	default:
		return nil, fmt.Errorf("linear: comment %s has neither a user nor a bot actor", c.ID)
	}
	updated := c.UpdatedAt
	if c.EditedAt != nil {
		updated = *c.EditedAt
	}
	raw := &RawMessage{
		Kind:           kindComment,
		OrganizationID: id.organizationID,
		Comment: CommentData{
			ID: c.ID, Body: c.Body, IssueID: firstNonEmpty(issueID, c.issueID()), ParentID: c.parentID(),
			User: actor, CreatedAt: c.CreatedAt, UpdatedAt: updated, URL: c.URL,
		},
	}
	if sessionID != "" {
		raw.Kind, raw.AgentSessionID = kindSessionEntry, sessionID
	}
	return raw, nil
}

// activityRaw is the RawMessage of an agent activity without a comment.
func (a *Adapter) activityRaw(ctx context.Context, act *AgentActivity, issueID, sessionID, url string) *RawMessage {
	id := a.identityOf(ctx)
	actor := Actor{Type: "user", ID: "unknown", DisplayName: "unknown", FullName: "unknown"}
	if !act.Content.isPrompt() {
		actor = Actor{Type: "bot", ID: id.botUserID, DisplayName: a.UserName(), FullName: a.UserName()}
	}
	if u := act.User; u != nil {
		actor.ID = u.ID
		actor.DisplayName = firstNonEmpty(u.DisplayName, u.Name, actor.DisplayName)
		actor.FullName = firstNonEmpty(u.Name, u.DisplayName, actor.FullName)
		actor.Email, actor.AvatarURL = u.Email, u.AvatarURL
	}
	return &RawMessage{
		Kind:           kindSessionEntry,
		OrganizationID: id.organizationID,
		AgentSessionID: sessionID,
		Comment: CommentData{
			ID: act.ID, Body: act.Content.text(), IssueID: issueID, User: actor,
			CreatedAt: act.CreatedAt, UpdatedAt: act.UpdatedAt, URL: url,
		},
	}
}

// botActor is the bot as the author of a comment it posted.
func (a *Adapter) botActor(ctx context.Context) Actor {
	name := a.UserName()
	return Actor{Type: "bot", ID: a.identityOf(ctx).botUserID, DisplayName: name, FullName: name}
}

var profilePattern = regexp.MustCompile(`^https://linear\.app/\S+/profiles/([^/?#]+)`)

// userNameFromProfile is the display name at the end of a Linear profile
// URL, or "".
func userNameFromProfile(url string) string {
	if m := profilePattern.FindStringSubmatch(url); m != nil {
		return m[1]
	}
	return ""
}

// reactionEmoji are the emoji whose Linear reaction differs from the
// well-known emoji, as the TypeScript SDK sends them.
var reactionEmoji = map[chat.Emoji]string{
	"laugh":  "\U0001F604",
	"hooray": "\U0001F389",
}

// reaction is the emoji Linear stores for e.
func (a *Adapter) reaction(e chat.Emoji) string {
	if s, ok := reactionEmoji[e]; ok {
		return s
	}
	return a.emoji.Unicode(e)
}

// fromReaction is the emoji of a Linear reaction, which is a character or,
// from some clients, a name.
func (a *Adapter) fromReaction(raw string) chat.Emoji {
	for e, s := range reactionEmoji {
		if s == raw {
			return e
		}
	}
	if e := a.emoji.FromUnicode(raw); e != chat.Emoji(raw) {
		return e
	}
	return a.emoji.FromSlack(raw)
}

func trim(s string) string { return strings.TrimSpace(s) }
