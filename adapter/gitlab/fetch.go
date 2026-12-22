package gitlab

import (
	"context"
	"net/url"
	"slices"
	"strconv"

	chat "github.com/autonomousminds/chat-go"
)

// FetchMessages implements chat.Adapter, oldest first within a page. A
// merge request or issue thread pages through all its comments, a
// discussion thread through the discussion's, with a page number as cursor.
// System and internal notes are left out, so a page can be short; one left
// empty is skipped.
func (a *Adapter) FetchMessages(ctx context.Context, threadID string, opts chat.FetchOptions) (*chat.MessagePage, error) {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return nil, err
	}
	limit := pageSize(opts.Limit, maxPerPage)
	if t.DiscussionID != "" {
		return a.discussionPage(ctx, t, opts, limit)
	}
	page := &chat.MessagePage{NextCursor: opts.Cursor}
	for range maxPages {
		if page, err = a.notesPage(ctx, t, page.NextCursor, opts.Direction, limit); err != nil {
			return nil, err
		}
		if len(page.Messages) > 0 || page.NextCursor == "" {
			break
		}
	}
	return page, nil
}

// FetchMessage implements chat.MessageFetcher. It returns nil, nil for a
// missing, system or internal note, and for one that is not in the thread.
func (a *Adapter) FetchMessage(ctx context.Context, threadID, msgID string) (*chat.Message, error) {
	t, _, err := notePath(threadID, msgID)
	if err != nil {
		if _, terr := DecodeThreadID(threadID); terr != nil {
			return nil, terr
		}
		return nil, nil
	}
	n, err := a.findNote(ctx, t, msgID)
	if isNotFound(err) || err == nil && (n == nil || n.System || n.private()) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return a.ParseRaw(rawOf(*n, t)), nil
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
	q := url.Values{"state": {"opened"}, "order_by": {"updated_at"}, "sort": {"desc"}, "per_page": {strconv.Itoa(pageSize(limit, 30))}}
	if page := pageNumber(cursor); page > 1 {
		q.Set("page", strconv.Itoa(page))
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
		return nil, nil //nolint:nilerr // no user can have such an ID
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

// findNote returns a note of a merge request, issue or discussion, or nil when a
// discussion has no such note. GitLab does not say which discussion a note is
// in, so a discussion's notes are searched.
func (a *Adapter) findNote(ctx context.Context, t ThreadID, msgID string) (*Note, error) {
	if t.DiscussionID == "" {
		path, err := t.notePath(msgID)
		if err != nil {
			return nil, err
		}
		var n Note
		_, err = a.request(ctx, "GET", path, nil, &n)
		return &n, err
	}
	d, err := a.discussion(ctx, t)
	if err != nil {
		return nil, err
	}
	for i, n := range d.Notes {
		if strconv.FormatInt(n.ID, 10) == msgID {
			return &d.Notes[i], nil
		}
	}
	return nil, nil
}

// notesPage returns one of GitLab's pages of a merge request's or issue's
// comments.
func (a *Adapter) notesPage(ctx context.Context, t ThreadID, cursor string, dir chat.FetchDirection, limit int) (*chat.MessagePage, error) {
	sort := "desc"
	if dir == chat.Forward {
		sort = "asc"
	}
	q := url.Values{"order_by": {"created_at"}, "sort": {sort}, "per_page": {strconv.Itoa(limit)}}
	if page := pageNumber(cursor); page > 1 {
		q.Set("page", strconv.Itoa(page))
	}
	var notes []Note
	h, err := a.request(ctx, "GET", t.path()+"/notes?"+q.Encode(), nil, &notes)
	if err != nil {
		return nil, err
	}
	if dir == chat.Backward {
		slices.Reverse(notes)
	}
	return &chat.MessagePage{Messages: a.publicMessages(notes, t), NextCursor: h.Get("X-Next-Page")}, nil
}

// discussionPage returns a page of a discussion's comments. GitLab returns
// a discussion whole, so the pages are cut here.
func (a *Adapter) discussionPage(ctx context.Context, t ThreadID, opts chat.FetchOptions, limit int) (*chat.MessagePage, error) {
	d, err := a.discussion(ctx, t)
	if err != nil {
		return nil, err
	}
	all := a.publicMessages(d.Notes, t)
	slices.SortStableFunc(all, func(x, y *chat.Message) int { return x.Metadata.DateSent.Compare(y.Metadata.DateSent) })
	page := pageNumber(opts.Cursor)
	if page-1 > len(all)/limit {
		return &chat.MessagePage{}, nil
	}
	start := min((page-1)*limit, len(all))
	end := min(start+limit, len(all))
	out := &chat.MessagePage{}
	if end < len(all) {
		out.NextCursor = strconv.Itoa(page + 1)
	}
	if opts.Direction == chat.Backward {
		start, end = len(all)-end, len(all)-start
	}
	out.Messages = all[start:end]
	return out, nil
}

// discussion fetches a thread's discussion with all its notes.
func (a *Adapter) discussion(ctx context.Context, t ThreadID) (*Discussion, error) {
	var d Discussion
	_, err := a.request(ctx, "GET", t.path()+"/discussions/"+url.PathEscape(t.DiscussionID), nil, &d)
	return &d, err
}

// publicMessages returns the messages of notes, without system and internal
// ones.
func (a *Adapter) publicMessages(notes []Note, t ThreadID) []*chat.Message {
	var out []*chat.Message
	for _, n := range notes {
		if !n.System && !n.private() {
			out = append(out, a.ParseRaw(rawOf(n, t)))
		}
	}
	return out
}

// pageSize is the per_page for a requested limit: def when none is given,
// and at most maxPerPage.
func pageSize(limit, def int) int {
	if limit <= 0 {
		return def
	}
	return min(limit, maxPerPage)
}

// pageNumber reads a cursor. Anything but a page number is the first page.
func pageNumber(cursor string) int {
	n, err := strconv.Atoi(cursor)
	if err != nil || n < 1 {
		return 1
	}
	return n
}
