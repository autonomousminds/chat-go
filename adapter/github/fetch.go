package github

import (
	"context"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	chat "github.com/autonomousminds/chat-go"
)

// maxPageSize is the most items GitHub returns in a page.
const maxPageSize = 100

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
	repo := repositoryOf(t.Owner, t.Repo)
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
		return nil, nil //nolint:nilerr // no message can have such an ID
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
		if !strings.HasSuffix(c.PullRequestURL, "/pulls/"+strconv.Itoa(t.Number)) || root != t.ReviewCommentID {
			return nil, nil
		}
		return a.parseComment(&c, rawReviewComment, repo, t), nil
	}
	if _, err := a.request(ctx, inst, "GET", repoPath(t.Owner, t.Repo)+"/issues/comments/"+strconv.FormatInt(id, 10), nil, &c); err != nil {
		return nil, notFoundIsNil(err)
	}
	if !strings.HasSuffix(c.IssueURL, "/issues/"+strconv.Itoa(t.Number)) {
		return nil, nil
	}
	return a.parseComment(&c, rawIssueComment, repo, t), nil
}

// FetchMessages implements chat.Adapter. GitHub has no list of one review
// thread's comments, so they are picked from all of the pull request's.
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
	if limit <= 0 || limit > maxPageSize {
		limit = maxPageSize
	}
	repo := repositoryOf(t.Owner, t.Repo)
	if t.ReviewCommentID != 0 {
		return a.fetchReviewThread(ctx, inst, t, repo, opts, limit)
	}

	comments := func(page int) ([]Comment, http.Header, error) {
		q := url.Values{"per_page": {strconv.Itoa(limit)}, "page": {strconv.Itoa(page)}}
		var out []Comment
		h, err := a.request(ctx, inst, "GET", repoPath(t.Owner, t.Repo)+"/issues/"+strconv.Itoa(t.Number)+"/comments?"+q.Encode(), nil, &out)
		return out, h, err
	}
	fetch := latestComments
	if opts.Direction == chat.Forward {
		fetch = earliestComments
	}
	cursor, err := parseCursor(opts.Cursor)
	if err != nil {
		return nil, err
	}
	found, next, err := fetch(comments, cursor, limit)
	if err != nil {
		return nil, err
	}
	out := &chat.MessagePage{}
	if next > 0 {
		out.NextCursor = strconv.Itoa(next)
	}
	for i := range found {
		out.Messages = append(out.Messages, a.parseComment(&found[i], rawIssueComment, repo, t))
	}
	sortByDate(out.Messages)
	return out, nil
}

// commentPages returns a page of a conversation's comments, oldest first,
// counting pages from 1.
type commentPages func(page int) ([]Comment, http.Header, error)

// earliestComments returns the page of comments that cursor numbers, and
// the number of the page after it or 0.
func earliestComments(fetch commentPages, cursor, _ int) ([]Comment, int, error) {
	page := max(cursor, 1)
	comments, h, err := fetch(page)
	if err != nil || nextLink(h) == "" {
		return comments, 0, err
	}
	return comments, page + 1, nil
}

// latestComments returns the newest of the conversation's first cursor
// comments, or of all when cursor is 0, and how many comments are older
// than those. size is the page size.
func latestComments(fetch commentPages, cursor, size int) ([]Comment, int, error) {
	if cursor > 0 {
		page := (cursor-1)/size + 1
		older := (page - 1) * size
		comments, _, err := fetch(page)
		return comments[:min(len(comments), cursor-older)], older, err
	}
	// GitHub lists the oldest first, so the first page only says which is
	// the last.
	comments, h, err := fetch(1)
	last := lastPage(h)
	if err != nil || last <= 1 {
		return comments, 0, err
	}
	before := comments
	if comments, _, err = fetch(last); err != nil {
		return nil, 0, err
	}
	older := (last - 1) * size
	if missing := size - len(comments); missing > 0 {
		// The last page is seldom full: take the rest from the one before.
		if last > 2 {
			if before, _, err = fetch(last - 1); err != nil {
				return nil, 0, err
			}
		}
		n := min(missing, len(before))
		comments = append(slices.Clone(before[len(before)-n:]), comments...)
		older -= n
	}
	return comments, older, nil
}

// fetchReviewThread returns a page of a review thread's messages. Its
// cursor counts the messages already returned, from the end going backward
// or from the start going forward.
func (a *Adapter) fetchReviewThread(ctx context.Context, inst int64, t ThreadID, repo Repository, opts chat.FetchOptions, limit int) (*chat.MessagePage, error) {
	offset, err := parseCursor(opts.Cursor)
	if err != nil {
		return nil, err
	}
	var all []*chat.Message
	page := repoPath(t.Owner, t.Repo) + "/pulls/" + strconv.Itoa(t.Number) + "/comments?per_page=" + strconv.Itoa(maxPageSize)
	for page != "" {
		var comments []Comment
		h, err := a.request(ctx, inst, "GET", page, nil, &comments)
		if err != nil {
			return nil, err
		}
		for j := range comments {
			c := &comments[j]
			if c.ID == t.ReviewCommentID || c.InReplyToID == t.ReviewCommentID {
				all = append(all, a.parseComment(c, rawReviewComment, repo, t))
			}
		}
		page = nextLink(h)
	}
	sortByDate(all)
	n := len(all)
	offset = min(offset, n)
	from, to := max(n-offset-limit, 0), n-offset
	if opts.Direction == chat.Forward {
		from, to = offset, min(offset+limit, n)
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
	if limit <= 0 {
		limit = 30
	}
	limit = min(limit, maxPageSize)
	page, err := parseCursor(cursor)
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
			Repository: repositoryOf(owner, repo), Number: pr.Number, ThreadType: "pr",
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
// nil, nil for an unknown user. A multi-tenant App looks the user up as the
// installation whose webhook is being handled, so ctx must be a handler's;
// otherwise the error is ErrNoInstallation.
func (a *Adapter) FetchUser(ctx context.Context, userID string) (*chat.UserInfo, error) {
	id, err := strconv.ParseInt(userID, 10, 64)
	if err != nil || id <= 0 {
		return nil, nil //nolint:nilerr // no user can have such an ID
	}
	inst, _ := ctx.Value(installationContext{}).(int64)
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

// notFoundIsNil returns err, or nil when it says that something does not
// exist, or no longer does (410, for a deleted issue).
func notFoundIsNil(err error) error {
	if hasStatus(err, http.StatusNotFound) || hasStatus(err, http.StatusGone) {
		return nil
	}
	return err
}

// parseCursor parses a cursor, a positive number; "" is 0.
func parseCursor(cursor string) (int, error) {
	if cursor == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(cursor)
	if err != nil || n < 1 {
		return 0, &chat.PlatformError{Adapter: "github", Op: "cursor", Code: "invalid_cursor"}
	}
	return n, nil
}

// sortByDate puts the oldest message first.
func sortByDate(msgs []*chat.Message) {
	slices.SortStableFunc(msgs, func(x, y *chat.Message) int { return x.Metadata.DateSent.Compare(y.Metadata.DateSent) })
}
