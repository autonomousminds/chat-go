package gitlab

import (
	"context"
	"net/url"
	"slices"
	"strconv"

	chat "github.com/autonomousminds/chat-go"
)

// FetchMessages implements chat.Adapter, oldest first within a page. A
// merge request or issue thread pages through all its comments, with
// GitLab's page number as cursor; a discussion thread returns the
// discussion's. System and internal notes are left out.
func (a *Adapter) FetchMessages(ctx context.Context, threadID string, opts chat.FetchOptions) (*chat.MessagePage, error) {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return nil, err
	}
	limit := opts.Limit
	if limit <= 0 || limit > maxPerPage {
		limit = maxPerPage
	}
	var notes []Note
	out := &chat.MessagePage{}
	if t.DiscussionID == "" {
		sort := "desc"
		if opts.Direction == chat.Forward {
			sort = "asc"
		}
		q := url.Values{"order_by": {"created_at"}, "sort": {sort}, "per_page": {strconv.Itoa(limit)}}
		if validPage(opts.Cursor) {
			q.Set("page", opts.Cursor)
		}
		h, err := a.request(ctx, "GET", t.path()+"/notes?"+q.Encode(), nil, &notes)
		if err != nil {
			return nil, err
		}
		out.NextCursor = h.Get("X-Next-Page")
	} else {
		var d Discussion
		if _, err := a.request(ctx, "GET", t.path()+"/discussions/"+url.PathEscape(t.DiscussionID), nil, &d); err != nil {
			return nil, err
		}
		notes = d.Notes
	}
	for _, n := range notes {
		if !n.System && !n.private() {
			out.Messages = append(out.Messages, a.ParseRaw(rawOf(n, t)))
		}
	}
	slices.SortStableFunc(out.Messages, func(x, y *chat.Message) int { return x.Metadata.DateSent.Compare(y.Metadata.DateSent) })
	if t.DiscussionID != "" && len(out.Messages) > limit {
		if opts.Direction == chat.Forward {
			out.Messages = out.Messages[:limit]
		} else {
			out.Messages = out.Messages[len(out.Messages)-limit:]
		}
	}
	return out, nil
}

// FetchMessage implements chat.MessageFetcher. It returns nil, nil for a
// missing or internal note.
func (a *Adapter) FetchMessage(ctx context.Context, threadID, msgID string) (*chat.Message, error) {
	t, path, err := notePath(threadID, msgID)
	if err != nil {
		if _, terr := DecodeThreadID(threadID); terr != nil {
			return nil, terr
		}
		return nil, nil
	}
	var n Note
	if _, err := a.request(ctx, "GET", path, nil, &n); err != nil {
		if isNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	if n.private() {
		return nil, nil
	}
	return a.ParseRaw(rawOf(n, t)), nil
}

// FetchThread implements chat.Adapter, with the merge request's or issue's
// title, state and URL in Metadata.
func (a *Adapter) FetchThread(ctx context.Context, threadID string) (*chat.ThreadInfo, error) {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return nil, err
	}
	var n Noteable
	if _, err := a.request(ctx, "GET", t.path(), nil, &n); err != nil {
		return nil, err
	}
	name := "#" + strconv.FormatInt(t.IID, 10)
	if t.MergeRequest {
		name = "!" + strconv.FormatInt(t.IID, 10)
	}
	if n.References != nil && n.References.Full != "" {
		name = n.References.Full
	}
	return &chat.ThreadInfo{
		ID:          threadID,
		ChannelID:   "gitlab:" + strconv.FormatInt(t.ProjectID, 10),
		ChannelName: name,
		Visibility:  chat.VisibilityUnknown,
		Metadata: map[string]any{
			"projectId": t.ProjectID, "noteableType": t.noteableType(), "noteableIid": t.IID,
			"discussionId": t.DiscussionID, "title": n.Title, "state": n.State, "webUrl": n.WebURL,
		},
	}, nil
}

// ListThreads implements chat.ThreadLister: a project's open merge
// requests, most recently updated first. Each root message has the ID
// "mr-{iid}" and the description as text.
func (a *Adapter) ListThreads(ctx context.Context, channelID, cursor string, limit int) (*chat.ThreadPage, error) {
	project, err := decodeChannelID(channelID)
	if err != nil {
		return nil, err
	}
	if limit <= 0 || limit > maxPerPage {
		limit = 30
	}
	q := url.Values{"state": {"opened"}, "order_by": {"updated_at"}, "sort": {"desc"}, "per_page": {strconv.Itoa(limit)}}
	if validPage(cursor) {
		q.Set("page", cursor)
	}
	var mrs []Noteable
	h, err := a.request(ctx, "GET", "/projects/"+strconv.FormatInt(project, 10)+"/merge_requests?"+q.Encode(), nil, &mrs)
	if err != nil {
		return nil, err
	}
	out := &chat.ThreadPage{NextCursor: h.Get("X-Next-Page")}
	for _, mr := range mrs {
		t := ThreadID{ProjectID: project, MergeRequest: true, IID: mr.IID}
		n := Note{ID: mr.ID, Body: firstNonEmpty(mr.Description, mr.Title), Author: mr.Author, CreatedAt: mr.CreatedAt, UpdatedAt: mr.UpdatedAt}
		root := a.message(rawOf(n, t), "mr-"+strconv.FormatInt(mr.IID, 10))
		out.Threads = append(out.Threads, chat.ThreadSummary{ID: t.String(), RootMessage: root, LastReplyAt: mr.UpdatedAt.Time})
	}
	return out, nil
}

// FetchProject returns a channel's project.
func (a *Adapter) FetchProject(ctx context.Context, channelID string) (*Project, error) {
	project, err := decodeChannelID(channelID)
	if err != nil {
		return nil, err
	}
	var p Project
	if _, err := a.request(ctx, "GET", "/projects/"+strconv.FormatInt(project, 10), nil, &p); err != nil {
		return nil, err
	}
	return &p, nil
}

// FetchUser implements chat.UserFetcher, by numeric user ID. It returns
// nil, nil for an unknown user.
func (a *Adapter) FetchUser(ctx context.Context, userID string) (*chat.UserInfo, error) {
	id, err := strconv.ParseInt(userID, 10, 64)
	if err != nil || id <= 0 {
		return nil, nil
	}
	var u User
	if _, err := a.request(ctx, "GET", "/users/"+strconv.FormatInt(id, 10), nil, &u); err != nil {
		if isNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	return &chat.UserInfo{
		UserID:    strconv.FormatInt(u.ID, 10),
		UserName:  u.Username,
		FullName:  firstNonEmpty(u.Name, u.Username),
		Email:     u.PublicEmail,
		AvatarURL: u.AvatarURL,
		IsBot:     u.isBot(),
	}, nil
}

// validPage reports whether a cursor is a page number; any other cursor
// reads the first page.
func validPage(cursor string) bool {
	n, err := strconv.Atoi(cursor)
	return err == nil && n >= 1
}
