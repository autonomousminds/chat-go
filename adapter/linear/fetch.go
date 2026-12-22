package linear

import (
	"cmp"
	"context"
	"errors"
	"slices"

	chat "github.com/autonomousminds/chat-go"
)

// FetchMessage implements chat.MessageFetcher for comments. It returns nil
// and no error when the comment does not exist or is not in the thread;
// agent session activities are not comments and are never found.
func (a *Adapter) FetchMessage(ctx context.Context, threadID, messageID string) (*chat.Message, error) {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return nil, err
	}
	if t.AgentSessionID != "" {
		return nil, nil
	}
	c, err := a.commentInThread(ctx, t, messageID)
	if errors.Is(err, ErrNotInThread) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return a.commentMessage(ctx, &c.Comment, "", ""), nil
}

// FetchMessages implements chat.Adapter. An issue thread holds the issue's
// top-level comments; a comment thread the top-level comment and its
// replies; an agent session the comment thread it started from or, when it
// has none, its activities. The cursor is Linear's.
func (a *Adapter) FetchMessages(ctx context.Context, threadID string, opts chat.FetchOptions) (*chat.MessagePage, error) {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return nil, err
	}
	switch {
	case t.AgentSessionID != "":
		return a.fetchSession(ctx, t, opts)
	case t.CommentID != "":
		root, err := a.comment(ctx, t.CommentID)
		if err != nil {
			return nil, err
		}
		if same, err := a.sameIssue(ctx, t.IssueID, root.issueID()); err != nil || !same {
			return nil, cmp.Or(err, ErrNotInThread)
		}
		return a.fetchCommentThread(ctx, root.issueID(), root.ID, "", opts)
	}
	var resp struct {
		Issue *struct {
			Comments commentConnection `json:"comments"`
		} `json:"issue"`
	}
	vars := pageVars(opts)
	vars["id"] = t.IssueID
	vars["filter"] = map[string]any{"parent": map[string]any{"null": true}}
	err = a.GraphQL(ctx, `query ChatIssueComments($id: String!, $filter: CommentFilter, $first: Int, $after: String, $last: Int, $before: String) {
  issue(id: $id) { comments(filter: $filter, first: $first, after: $after, last: $last, before: $before) {
    nodes { ...CommentFields } pageInfo { hasNextPage hasPreviousPage endCursor }
  } }
}
`+commentFields, vars, &resp)
	if err != nil {
		return nil, err
	}
	if resp.Issue == nil {
		return nil, ErrNotInThread
	}
	return a.commentPage(ctx, resp.Issue.Comments, t.IssueID, "", opts), nil
}

// FetchThread implements chat.Adapter. The thread's channel is its issue,
// named "{identifier}: {title}"; Metadata holds issueId, agentSessionId,
// identifier, title and url.
func (a *Adapter) FetchThread(ctx context.Context, threadID string) (*chat.ThreadInfo, error) {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return nil, err
	}
	issue, err := a.issue(ctx, t.IssueID)
	if err != nil {
		return nil, err
	}
	meta := map[string]any{"issueId": t.IssueID, "identifier": issue.Identifier, "title": issue.Title, "url": issue.URL}
	if t.AgentSessionID != "" {
		meta["agentSessionId"] = t.AgentSessionID
	}
	return &chat.ThreadInfo{
		ID:          threadID,
		ChannelID:   ThreadID{IssueID: t.IssueID}.String(),
		ChannelName: issue.Identifier + ": " + issue.Title,
		Metadata:    meta,
	}, nil
}

// FetchUser implements chat.UserFetcher. It returns nil and no error when
// there is no such user.
func (a *Adapter) FetchUser(ctx context.Context, userID string) (*chat.UserInfo, error) {
	var resp struct {
		User *User `json:"user"`
	}
	err := a.GraphQL(ctx, `query ChatUser($id: String!) { user(id: $id) { ...UserFields } }
`+userFields, map[string]any{"id": userID}, &resp)
	if isNotFound(err) || err == nil && resp.User == nil {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	u := resp.User
	return &chat.UserInfo{UserID: u.ID, UserName: u.DisplayName, FullName: u.Name, Email: u.Email, AvatarURL: u.AvatarURL, IsBot: u.App}, nil
}

// fetchSession fetches an agent session's messages.
func (a *Adapter) fetchSession(ctx context.Context, t ThreadID, opts chat.FetchOptions) (*chat.MessagePage, error) {
	var resp struct {
		AgentSession *struct {
			ID      string `json:"id"`
			URL     string `json:"url"`
			Issue   *idRef `json:"issue"`
			Comment *idRef `json:"comment"`
		} `json:"agentSession"`
	}
	err := a.GraphQL(ctx, `query ChatAgentSession($id: String!) { agentSession(id: $id) { id url issue { id } comment { id } } }`,
		map[string]any{"id": t.AgentSessionID}, &resp)
	if isNotFound(err) || err == nil && resp.AgentSession == nil {
		return nil, ErrNotInThread
	}
	if err != nil {
		return nil, err
	}
	s := resp.AgentSession
	issueID := s.Issue.id()
	if same, err := a.sameIssue(ctx, t.IssueID, issueID); err != nil || !same {
		return nil, cmp.Or(err, ErrNotInThread)
	}
	if s.Comment != nil {
		return a.fetchCommentThread(ctx, issueID, s.Comment.ID, s.ID, opts)
	}

	var acts struct {
		AgentSession struct {
			Activities struct {
				Nodes    []AgentActivity `json:"nodes"`
				PageInfo pageInfo        `json:"pageInfo"`
			} `json:"activities"`
		} `json:"agentSession"`
	}
	vars := pageVars(opts)
	vars["id"] = s.ID
	err = a.GraphQL(ctx, `query ChatAgentActivities($id: String!, $first: Int, $after: String, $last: Int, $before: String) {
  agentSession(id: $id) { activities(first: $first, after: $after, last: $last, before: $before) {
    nodes { ...ActivityFields } pageInfo { hasNextPage hasPreviousPage endCursor }
  } }
}
`+activityFields+"\n"+commentFields+"\n"+userFields, vars, &acts)
	if err != nil {
		return nil, err
	}
	nodes := acts.AgentSession.Activities.Nodes
	slices.SortStableFunc(nodes, func(x, y AgentActivity) int { return x.CreatedAt.Compare(y.CreatedAt) })
	page := &chat.MessagePage{NextCursor: nextCursor(acts.AgentSession.Activities.PageInfo, opts)}
	for i := range nodes {
		page.Messages = append(page.Messages, a.message(ctx, a.activityRaw(ctx, &nodes[i], issueID, s.ID, s.URL)))
	}
	return page, nil
}

// fetchCommentThread fetches a top-level comment and its replies, paged
// together so that the top-level comment counts toward the limit and
// appears once.
func (a *Adapter) fetchCommentThread(ctx context.Context, issueID, rootID, sessionID string, opts chat.FetchOptions) (*chat.MessagePage, error) {
	var resp struct {
		Comments commentConnection `json:"comments"`
	}
	vars := pageVars(opts)
	vars["filter"] = map[string]any{"or": []any{
		map[string]any{"id": map[string]any{"eq": rootID}},
		map[string]any{"parent": map[string]any{"id": map[string]any{"eq": rootID}}},
	}}
	err := a.GraphQL(ctx, `query ChatCommentThread($filter: CommentFilter, $first: Int, $after: String, $last: Int, $before: String) {
  comments(filter: $filter, first: $first, after: $after, last: $last, before: $before) {
    nodes { ...CommentFields } pageInfo { hasNextPage hasPreviousPage endCursor }
  }
}
`+commentFields, vars, &resp)
	if err != nil {
		return nil, err
	}
	return a.commentPage(ctx, resp.Comments, issueID, sessionID, opts), nil
}

// commentConnection is a page of comments.
type commentConnection struct {
	Nodes    []Comment `json:"nodes"`
	PageInfo pageInfo  `json:"pageInfo"`
}

// commentPage makes a page of messages, oldest first, from a page of
// comments.
func (a *Adapter) commentPage(ctx context.Context, conn commentConnection, issueID, sessionID string, opts chat.FetchOptions) *chat.MessagePage {
	slices.SortStableFunc(conn.Nodes, func(x, y Comment) int { return x.CreatedAt.Compare(y.CreatedAt) })
	page := &chat.MessagePage{NextCursor: nextCursor(conn.PageInfo, opts)}
	for i := range conn.Nodes {
		page.Messages = append(page.Messages, a.commentMessage(ctx, &conn.Nodes[i], issueID, sessionID))
	}
	return page
}

const (
	// defaultLimit is the page size when FetchOptions has none.
	defaultLimit = 50
	// maxLimit is the largest page Linear returns.
	maxLimit = 250
)

// pageVars are the paging arguments of a fetch. Linear returns the newest
// items first with first/after and the oldest first with last/before, and
// both continue from the end cursor of the page as Linear ordered it.
func pageVars(opts chat.FetchOptions) map[string]any {
	limit := opts.Limit
	if limit <= 0 {
		limit = defaultLimit
	}
	limit = min(limit, maxLimit)
	vars := map[string]any{}
	if opts.Direction == chat.Forward {
		vars["last"] = limit
		if opts.Cursor != "" {
			vars["before"] = opts.Cursor
		}
	} else {
		vars["first"] = limit
		if opts.Cursor != "" {
			vars["after"] = opts.Cursor
		}
	}
	return vars
}

// nextCursor is the cursor of the page after one, or "" when it is the
// last, or Linear repeated the cursor.
func nextCursor(p pageInfo, opts chat.FetchOptions) string {
	more := p.HasNextPage
	if opts.Direction == chat.Forward {
		more = p.HasPreviousPage
	}
	if !more || p.EndCursor == opts.Cursor {
		return ""
	}
	return p.EndCursor
}
