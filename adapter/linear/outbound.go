package linear

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/internal/mdcard"
)

// PostMessage implements chat.Adapter. In an issue thread it posts a
// top-level comment, in a comment thread a reply, and in an agent session
// a response activity. Linear has no file uploads here: files and
// attachments return an error wrapping chat.ErrNotSupported.
func (a *Adapter) PostMessage(ctx context.Context, threadID string, m chat.PostableMessage) (*chat.SentMessage, error) {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return nil, err
	}
	body, err := a.render(m)
	if err != nil {
		return nil, err
	}
	if t.AgentSessionID != "" {
		act, err := a.createActivity(ctx, t.AgentSessionID, bodyContent("response", body), false)
		if err != nil {
			return nil, err
		}
		return a.sentActivity(ctx, t, threadID, act), nil
	}
	if strings.TrimSpace(body) == "" {
		return nil, ErrEmptyComment
	}
	input := map[string]any{"issueId": t.IssueID, "body": body}
	if t.CommentID != "" {
		input["parentId"] = t.CommentID
	}
	var resp struct {
		CommentCreate commentPayload `json:"commentCreate"`
	}
	err = a.GraphQL(ctx, `mutation ChatCommentCreate($input: CommentCreateInput!) {
  commentCreate(input: $input) { success comment { ...CommentFields } }
}
`+commentFields, map[string]any{"input": input}, &resp)
	if err != nil {
		return nil, err
	}
	c, err := resp.CommentCreate.result("create")
	if err != nil {
		return nil, err
	}
	a.posted.add(c.ID, threadID)
	return a.sentComment(ctx, c, t, threadID), nil
}

// EditMessage implements chat.MessageEditor for comments. Agent session
// activities cannot be edited: they return ErrAppendOnly.
func (a *Adapter) EditMessage(ctx context.Context, threadID, messageID string, m chat.PostableMessage) (*chat.SentMessage, error) {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return nil, err
	}
	if t.AgentSessionID != "" {
		return nil, ErrAppendOnly
	}
	body, err := a.render(m)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(body) == "" {
		return nil, ErrEmptyComment
	}
	if err := a.checkInThread(ctx, t, threadID, messageID); err != nil {
		return nil, err
	}
	var resp struct {
		CommentUpdate commentPayload `json:"commentUpdate"`
	}
	err = a.GraphQL(ctx, `mutation ChatCommentUpdate($id: String!, $input: CommentUpdateInput!) {
  commentUpdate(id: $id, input: $input) { success comment { ...CommentFields } }
}
`+commentFields, map[string]any{"id": messageID, "input": map[string]any{"body": body}}, &resp)
	if err != nil {
		return nil, err
	}
	c, err := resp.CommentUpdate.result("update")
	if err != nil {
		return nil, err
	}
	return a.sentComment(ctx, c, t, threadID), nil
}

// DeleteMessage implements chat.MessageDeleter for comments. Agent session
// activities cannot be deleted: they return ErrAppendOnly.
func (a *Adapter) DeleteMessage(ctx context.Context, threadID, messageID string) error {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return err
	}
	if t.AgentSessionID != "" {
		return ErrAppendOnly
	}
	if err := a.checkInThread(ctx, t, threadID, messageID); err != nil {
		return err
	}
	return a.mutate(ctx, "commentDelete", `mutation ChatCommentDelete($id: String!) { commentDelete(id: $id) { success } }`, map[string]any{"id": messageID})
}

// AddReaction implements chat.Reactor: it reacts to a comment.
func (a *Adapter) AddReaction(ctx context.Context, threadID, messageID string, e chat.Emoji) error {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return err
	}
	if err := a.checkInThread(ctx, t, threadID, messageID); err != nil {
		return err
	}
	var resp struct {
		ReactionCreate struct {
			Success  bool `json:"success"`
			Reaction struct {
				Emoji string `json:"emoji"`
			} `json:"reaction"`
		} `json:"reactionCreate"`
	}
	input := map[string]any{"commentId": messageID, "emoji": a.reaction(e)}
	err = a.GraphQL(ctx, `mutation ChatReactionCreate($input: ReactionCreateInput!) { reactionCreate(input: $input) { success reaction { emoji } } }`, map[string]any{"input": input}, &resp)
	if err != nil {
		return err
	}
	if !resp.ReactionCreate.Success {
		return errors.New("linear: reactionCreate failed")
	}
	a.reactionNames.Store(e, resp.ReactionCreate.Reaction.Emoji)
	return nil
}

// RemoveReaction implements chat.Reactor: it removes the bot's reaction
// from a comment, if it has one.
func (a *Adapter) RemoveReaction(ctx context.Context, threadID, messageID string, e chat.Emoji) error {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return err
	}
	c, err := a.commentInThread(ctx, t, messageID)
	if err != nil {
		return err
	}
	bot, sent := a.identityOf(ctx).botUserID, a.reaction(e)
	if bot == "" {
		return errors.New("linear: cannot tell the bot's reactions: its user is not known")
	}
	stored, _ := a.reactionNames.Load(e)
	id := ""
	for _, r := range c.Reactions {
		if r.User.id() != bot {
			continue
		}
		if r.Emoji == sent || r.Emoji == stored {
			id = r.ID
			break
		}
		// Several reactions can stand for one emoji: the exact one is
		// better.
		if id == "" && a.fromReaction(r.Emoji) == a.fromReaction(sent) {
			id = r.ID
		}
	}
	if id == "" {
		return nil
	}
	return a.mutate(ctx, "reactionDelete", `mutation ChatReactionDelete($id: String!) { reactionDelete(id: $id) { success } }`, map[string]any{"id": id})
}

// render is a message's comment body.
func (a *Adapter) render(m chat.PostableMessage) (string, error) {
	if len(m.Files) > 0 || len(m.Attachments) > 0 {
		return "", chat.NotSupported("linear", "files")
	}
	var body string
	switch b := m.Body.(type) {
	case chat.NativeBody:
		return "", chat.NotSupported("linear", "native messages")
	case chat.CardBody:
		body = mdcard.Render(b.Card, nil)
	case chat.TextBody:
		body = string(b)
	case chat.MarkdownBody:
		body = string(b)
	case chat.ASTBody:
		body = a.RenderMarkdown(b.Root)
	}
	return chat.ReplaceEmojiPlaceholders(body, a.emoji.Unicode), nil
}

// sentComment is the sent message of a comment the bot posted or edited.
func (a *Adapter) sentComment(ctx context.Context, c *Comment, t ThreadID, threadID string) *chat.SentMessage {
	raw := &RawMessage{
		Kind:           kindComment,
		OrganizationID: a.identityOf(ctx).organizationID,
		Comment: CommentData{
			ID: c.ID, Body: c.Body, IssueID: t.IssueID, ParentID: firstNonEmpty(c.parentID(), t.CommentID),
			User: a.botActor(ctx), CreatedAt: c.CreatedAt, UpdatedAt: c.UpdatedAt, URL: c.URL,
		},
	}
	return &chat.SentMessage{ID: c.ID, ThreadID: threadID, Raw: raw}
}

// sentActivity is the sent message of an activity the bot created: its
// comment, when Linear made one, or the activity itself.
func (a *Adapter) sentActivity(ctx context.Context, t ThreadID, threadID string, act *AgentActivity) *chat.SentMessage {
	if c := act.SourceComment; c != nil {
		return &chat.SentMessage{ID: c.ID, ThreadID: threadID, Raw: a.commentRaw(ctx, c, t.IssueID, t.AgentSessionID)}
	}
	raw := a.activityRaw(ctx, act, t.IssueID, t.AgentSessionID, "")
	raw.Comment.User = a.botActor(ctx)
	return &chat.SentMessage{ID: act.ID, ThreadID: threadID, Raw: raw}
}

// createActivity adds an activity to an agent session. An ephemeral one is
// replaced by the next.
//
// See https://linear.app/developers/agent-interaction#activities.
func (a *Adapter) createActivity(ctx context.Context, sessionID string, content activityContent, ephemeral bool) (*AgentActivity, error) {
	input := map[string]any{"agentSessionId": sessionID, "content": content}
	if ephemeral {
		input["ephemeral"] = true
	}
	var resp struct {
		AgentActivityCreate struct {
			Success       bool           `json:"success"`
			AgentActivity *AgentActivity `json:"agentActivity"`
		} `json:"agentActivityCreate"`
	}
	err := a.GraphQL(ctx, `mutation ChatAgentActivityCreate($input: AgentActivityCreateInput!) {
  agentActivityCreate(input: $input) { success agentActivity { ...ActivityFields } }
}
`+activityFields+"\n"+commentFields+"\n"+userFields, map[string]any{"input": input}, &resp)
	if err != nil {
		return nil, err
	}
	if !resp.AgentActivityCreate.Success || resp.AgentActivityCreate.AgentActivity == nil {
		return nil, fmt.Errorf("linear: creating an activity in agent session %s failed", sessionID)
	}
	return resp.AgentActivityCreate.AgentActivity, nil
}

// mutate runs a mutation whose result is only a success flag.
func (a *Adapter) mutate(ctx context.Context, name, query string, vars map[string]any) error {
	var resp map[string]struct {
		Success bool `json:"success"`
	}
	if err := a.GraphQL(ctx, query, vars, &resp); err != nil {
		return err
	}
	if !resp[name].Success {
		return fmt.Errorf("linear: %s failed", name)
	}
	return nil
}

// commentPayload is the result of a comment mutation.
type commentPayload struct {
	Success bool     `json:"success"`
	Comment *Comment `json:"comment"`
}

func (p commentPayload) result(op string) (*Comment, error) {
	if !p.Success || p.Comment == nil {
		return nil, fmt.Errorf("linear: comment %s returned no comment", op)
	}
	return p.Comment, nil
}

// checkInThread checks that a comment belongs to thread t, so that a
// message ID from elsewhere cannot change another issue's comments. A
// comment the adapter posted to the thread itself needs no lookup.
func (a *Adapter) checkInThread(ctx context.Context, t ThreadID, threadID, commentID string) error {
	if a.posted.in(commentID, threadID) {
		return nil
	}
	_, err := a.commentInThread(ctx, t, commentID)
	return err
}

// commentInThread looks a comment up and checks that it is on t's issue
// and, in a comment thread, is its top-level comment or a reply to it. It
// returns ErrNotInThread when it is not, or does not exist.
func (a *Adapter) commentInThread(ctx context.Context, t ThreadID, commentID string) (*commentWithReactions, error) {
	c, err := a.comment(ctx, commentID)
	if err != nil {
		return nil, err
	}
	same, err := a.sameIssue(ctx, t.IssueID, c.issueID())
	if err != nil {
		return nil, err
	}
	if root := t.CommentID; !same || root != "" && !strings.EqualFold(c.ID, root) && !strings.EqualFold(c.parentID(), root) {
		return nil, ErrNotInThread
	}
	return c, nil
}

// commentWithReactions is a comment with its reactions.
type commentWithReactions struct {
	Comment
	Reactions []struct {
		ID    string `json:"id"`
		Emoji string `json:"emoji"`
		User  *idRef `json:"user"`
	} `json:"reactions"`
}

// comment looks a comment up by ID. It returns ErrNotInThread when there
// is none.
func (a *Adapter) comment(ctx context.Context, id string) (*commentWithReactions, error) {
	var resp struct {
		Comment *commentWithReactions `json:"comment"`
	}
	err := a.GraphQL(ctx, `query ChatComment($id: String!) {
  comment(id: $id) { ...CommentFields reactions { id emoji user { id } } }
}
`+commentFields, map[string]any{"id": id}, &resp)
	if isNotFound(err) || err == nil && resp.Comment == nil {
		return nil, ErrNotInThread
	}
	if err != nil {
		return nil, err
	}
	return resp.Comment, nil
}

// identifierPattern matches an issue identifier such as "ENG-123".
var identifierPattern = regexp.MustCompile(`^[A-Z][A-Z0-9]*-\d+$`)

// sameIssue reports whether a thread's issue, by UUID or identifier, is
// the issue with UUID issueID. An identifier is looked up; one that names
// no issue returns ErrNotInThread.
func (a *Adapter) sameIssue(ctx context.Context, threadIssue, issueID string) (bool, error) {
	if issueID == "" {
		return false, nil
	}
	if strings.EqualFold(threadIssue, issueID) {
		return true, nil
	}
	if !identifierPattern.MatchString(threadIssue) {
		return false, nil
	}
	issue, err := a.issue(ctx, threadIssue)
	if isNotFound(err) {
		return false, ErrNotInThread
	}
	if err != nil {
		return false, err
	}
	return strings.EqualFold(issue.ID, issueID), nil
}

// issue looks an issue up by UUID or identifier.
func (a *Adapter) issue(ctx context.Context, id string) (*Issue, error) {
	var resp struct {
		Issue *Issue `json:"issue"`
	}
	err := a.GraphQL(ctx, `query ChatIssue($id: String!) { issue(id: $id) { id identifier title url } }`, map[string]any{"id": id}, &resp)
	if err != nil {
		return nil, err
	}
	if resp.Issue == nil {
		return nil, &APIError{Type: "invalid input", Message: "Entity not found: Issue"}
	}
	return resp.Issue, nil
}
