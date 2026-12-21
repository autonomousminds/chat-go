package github

import (
	"context"
	"net/url"
	"slices"
	"strconv"
	"strings"

	chat "github.com/autonomousminds/chat-go"
)

const (
	defaultPageSize = 100
	// maxReviewPages bounds how many pages of a pull request's review
	// comments are read to find one thread's.
	maxReviewPages = 10
)

// FetchMessage implements chat.MessageFetcher. It returns nil, nil when
// the message is not in the thread.
func (a *Adapter) FetchMessage(ctx context.Context, threadID, msgID string) (*chat.Message, error) {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return nil, err
	}
	inst, err := a.installation(ctx, t.Owner, t.Repo)
	if err != nil {
		return nil, err
	}
	repo := Repository{Name: t.Repo, FullName: t.Owner + "/" + t.Repo, Owner: User{Login: t.Owner, Type: "User"}}
	if t.Issue && msgID == threadID {
		var issue Issue
		if _, err := a.request(ctx, inst, "GET", repoPath(t.Owner, t.Repo)+"/issues/"+strconv.Itoa(t.Number), nil, &issue); err != nil {
			return nil, notFoundIsNil(err)
		}
		// The issues API also returns pull requests.
		if issue.PullRequest != nil || issue.User == nil || issue.Number != t.Number {
			return nil, nil
		}
		return a.parseIssue(&issue, repo), nil
	}
	id, err := commentID(msgID)
	if err != nil {
		return nil, nil
	}
	// Comments are looked up by repository, so each is checked to be in
	// the thread.
	var c Comment
	if t.ReviewCommentID != 0 {
		if _, err := a.request(ctx, inst, "GET", repoPath(t.Owner, t.Repo)+"/pulls/comments/"+strconv.FormatInt(id, 10), nil, &c); err != nil {
			return nil, notFoundIsNil(err)
		}
		root := c.InReplyToID
		if root == 0 {
			root = c.ID
		}
		if !strings.HasSuffix(c.PullRequestURL, "/pulls/"+strconv.Itoa(t.Number)) || root != t.ReviewCommentID || c.User == nil {
			return nil, nil
		}
		return a.parseComment(&c, rawReviewComment, repo, t), nil
	}
	if _, err := a.request(ctx, inst, "GET", repoPath(t.Owner, t.Repo)+"/issues/comments/"+strconv.FormatInt(id, 10), nil, &c); err != nil {
		return nil, notFoundIsNil(err)
	}
	if !strings.HasSuffix(c.IssueURL, "/issues/"+strconv.Itoa(t.Number)) || c.User == nil {
		return nil, nil
	}
	return a.parseComment(&c, rawIssueComment, repo, t), nil
}

// FetchMessages implements chat.Adapter. A conversation pages through its
// comments with the page number as cursor: backward from the last page,
// forward from the first. A review thread's comments are found among the
// pull request's (up to 1,000) and paged by offset.
func (a *Adapter) FetchMessages(ctx context.Context, threadID string, opts chat.FetchOptions) (*chat.MessagePage, error) {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return nil, err
	}
	inst, err := a.installation(ctx, t.Owner, t.Repo)
	if err != nil {
		return nil, err
	}
	limit := opts.Limit
	if limit <= 0 || limit > defaultPageSize {
		limit = defaultPageSize
	}
	repo := Repository{Name: t.Repo, FullName: t.Owner + "/" + t.Repo, Owner: User{Login: t.Owner, Type: "User"}}
	if t.ReviewCommentID != 0 {
		return a.fetchReviewThread(ctx, inst, t, repo, opts, limit)
	}

	page, err := cursorPage(opts.Cursor)
	if err != nil {
		return nil, err
	}
	path := func(page int) string {
		return repoPath(t.Owner, t.Repo) + "/issues/" + strconv.Itoa(t.Number) + "/comments?" + url.Values{
			"per_page": {strconv.Itoa(limit)}, "page": {strconv.Itoa(page)},
		}.Encode()
	}
	var comments []Comment
	h, err := a.request(ctx, inst, "GET", path(max(page, 1)), nil, &comments)
	if err != nil {
		return nil, err
	}
	next := ""
	if opts.Direction == chat.Forward {
		if nextLink(h) != "" {
			next = strconv.Itoa(max(page, 1) + 1)
		}
	} else {
		if page == 0 {
			// Backward starts at the last page.
			if page = lastPage(h); page > 1 {
				comments = nil
				if _, err := a.request(ctx, inst, "GET", path(page), nil, &comments); err != nil {
					return nil, err
				}
			} else {
				page = 1
			}
		}
		if page > 1 {
			next = strconv.Itoa(page - 1)
		}
	}
	out := &chat.MessagePage{NextCursor: next}
	for i := range comments {
		if comments[i].User != nil {
			out.Messages = append(out.Messages, a.parseComment(&comments[i], rawIssueComment, repo, t))
		}
	}
	sortByDate(out.Messages)
	return out, nil
}

func (a *Adapter) fetchReviewThread(ctx context.Context, inst int64, t ThreadID, repo Repository, opts chat.FetchOptions, limit int) (*chat.MessagePage, error) {
	var all []*chat.Message
	page := repoPath(t.Owner, t.Repo) + "/pulls/" + strconv.Itoa(t.Number) + "/comments?per_page=100"
	for i := 0; page != "" && i < maxReviewPages; i++ {
		var comments []Comment
		h, err := a.request(ctx, inst, "GET", page, nil, &comments)
		if err != nil {
			return nil, err
		}
		for j := range comments {
			c := &comments[j]
			if (c.ID == t.ReviewCommentID || c.InReplyToID == t.ReviewCommentID) && c.User != nil {
				all = append(all, a.parseComment(c, rawReviewComment, repo, t))
			}
		}
		page = nextLink(h)
	}
	sortByDate(all)
	offset, err := cursorPage(opts.Cursor)
	if err != nil {
		return nil, err
	}
	// The cursor counts messages already returned, from the end going
	// backward or from the start going forward.
	n := len(all)
	if offset > n {
		offset = n
	}
	var from, to int
	if opts.Direction == chat.Forward {
		from, to = offset, min(offset+limit, n)
	} else {
		from, to = max(n-offset-limit, 0), n-offset
	}
	out := &chat.MessagePage{Messages: all[from:to]}
	if seen := offset + (to - from); seen < n {
		out.NextCursor = strconv.Itoa(seen)
	}
	return out, nil
}

// FetchThread implements chat.Adapter, with the issue's or pull request's
// title and state in Metadata.
func (a *Adapter) FetchThread(ctx context.Context, threadID string) (*chat.ThreadInfo, error) {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return nil, err
	}
	inst, err := a.installation(ctx, t.Owner, t.Repo)
	if err != nil {
		return nil, err
	}
	info := &chat.ThreadInfo{
		ID:          threadID,
		ChannelID:   "github:" + t.Owner + "/" + t.Repo,
		ChannelName: t.Repo + " #" + strconv.Itoa(t.Number),
		Visibility:  chat.VisibilityUnknown,
		Metadata:    map[string]any{"owner": t.Owner, "repo": t.Repo},
	}
	if t.Issue {
		var issue Issue
		if _, err := a.request(ctx, inst, "GET", repoPath(t.Owner, t.Repo)+"/issues/"+strconv.Itoa(t.Number), nil, &issue); err != nil {
			return nil, err
		}
		info.Metadata["type"] = "issue"
		info.Metadata["issueNumber"] = t.Number
		info.Metadata["issueTitle"] = issue.Title
		info.Metadata["issueState"] = issue.State
		return info, nil
	}
	var pr PullRequest
	if _, err := a.request(ctx, inst, "GET", repoPath(t.Owner, t.Repo)+"/pulls/"+strconv.Itoa(t.Number), nil, &pr); err != nil {
		return nil, err
	}
	info.Metadata["prNumber"] = t.Number
	info.Metadata["prTitle"] = pr.Title
	info.Metadata["prState"] = pr.State
	if t.ReviewCommentID != 0 {
		info.Metadata["reviewCommentId"] = t.ReviewCommentID
	}
	return info, nil
}

// ListThreads implements chat.ThreadLister: a repository's open pull
// requests, most recently updated first, with the page number as cursor.
// Issues are not listed.
func (a *Adapter) ListThreads(ctx context.Context, channelID, cursor string, limit int) (*chat.ThreadPage, error) {
	owner, repo, err := decodeChannelID(channelID)
	if err != nil {
		return nil, err
	}
	inst, err := a.installation(ctx, owner, repo)
	if err != nil {
		return nil, err
	}
	if limit <= 0 || limit > 100 {
		limit = 30
	}
	page, err := cursorPage(cursor)
	if err != nil {
		return nil, err
	}
	page = max(page, 1)
	q := url.Values{
		"state": {"open"}, "sort": {"updated"}, "direction": {"desc"},
		"per_page": {strconv.Itoa(limit)}, "page": {strconv.Itoa(page)},
	}
	var pulls []PullRequest
	if _, err := a.request(ctx, inst, "GET", repoPath(owner, repo)+"/pulls?"+q.Encode(), nil, &pulls); err != nil {
		return nil, err
	}
	r := Repository{Name: repo, FullName: owner + "/" + repo, Owner: User{Login: owner, Type: "User"}}
	out := &chat.ThreadPage{}
	for _, pr := range pulls {
		t := ThreadID{Owner: owner, Repo: repo, Number: pr.Number}
		root := a.parseBody(pr.Title)
		root.ID, root.ThreadID = strconv.Itoa(pr.Number), t.String()
		root.Author = a.author(pr.User)
		root.Metadata = chat.MessageMetadata{DateSent: pr.CreatedAt, Edited: !pr.UpdatedAt.Equal(pr.CreatedAt)}
		root.Raw = &RawMessage{
			Type: rawIssueComment,
			Comment: Comment{
				ID: int64(pr.Number), Body: firstNonEmpty(pr.Body, pr.Title), User: pr.User,
				CreatedAt: pr.CreatedAt, UpdatedAt: pr.UpdatedAt, HTMLURL: pr.HTMLURL,
			},
			Repository: r, Number: pr.Number, ThreadType: "pr",
		}
		out.Threads = append(out.Threads, chat.ThreadSummary{ID: t.String(), RootMessage: root, LastReplyAt: pr.UpdatedAt})
	}
	if len(pulls) == limit {
		out.NextCursor = strconv.Itoa(page + 1)
	}
	return out, nil
}

// FetchRepository returns a channel's repository.
func (a *Adapter) FetchRepository(ctx context.Context, channelID string) (*Repository, error) {
	owner, repo, err := decodeChannelID(channelID)
	if err != nil {
		return nil, err
	}
	inst, err := a.installation(ctx, owner, repo)
	if err != nil {
		return nil, err
	}
	var r Repository
	if _, err := a.request(ctx, inst, "GET", repoPath(owner, repo), nil, &r); err != nil {
		return nil, err
	}
	return &r, nil
}

// FetchUser implements chat.UserFetcher, by numeric user ID. It returns
// nil, nil for an unknown user.
func (a *Adapter) FetchUser(ctx context.Context, userID string) (*chat.UserInfo, error) {
	id, err := strconv.ParseInt(userID, 10, 64)
	if err != nil || id <= 0 {
		return nil, nil
	}
	if a.multiTenant() {
		// A user is not in a repository, so no installation is known.
		return nil, ErrNoInstallation
	}
	inst := a.cfg.InstallationID
	var u User
	if _, err := a.request(ctx, inst, "GET", "/user/"+strconv.FormatInt(id, 10), nil, &u); err != nil {
		return nil, notFoundIsNil(err)
	}
	return &chat.UserInfo{
		UserID:    strconv.FormatInt(u.ID, 10),
		UserName:  u.Login,
		FullName:  firstNonEmpty(u.Name, u.Login),
		Email:     u.Email,
		AvatarURL: u.AvatarURL,
		IsBot:     u.Type == "Bot",
	}, nil
}

func notFoundIsNil(err error) error {
	if isNotFound(err) {
		return nil
	}
	return err
}

// cursorPage parses a numeric cursor; "" is 0.
func cursorPage(cursor string) (int, error) {
	if cursor == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(cursor)
	if err != nil || n < 1 {
		return 0, &chat.PlatformError{Adapter: "github", Op: "cursor", Code: "invalid_cursor"}
	}
	return n, nil
}

func sortByDate(msgs []*chat.Message) {
	slices.SortStableFunc(msgs, func(x, y *chat.Message) int { return x.Metadata.DateSent.Compare(y.Metadata.DateSent) })
}
