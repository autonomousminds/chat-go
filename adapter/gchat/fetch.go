package gchat

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"

	chat "github.com/autonomousminds/chat-go"
)

// Reading message history needs the chat.messages.readonly scope, which an
// app has only with ImpersonateUser; history calls are made as that user
// when it is set.

// FetchMessages implements chat.Adapter: one page of a thread's messages,
// oldest first, from the newest back (chat.Backward) or from the oldest on
// (chat.Forward). Limit defaults to 100.
func (a *Adapter) FetchMessages(ctx context.Context, threadID string, opts chat.FetchOptions) (*chat.MessagePage, error) {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return nil, err
	}
	limit := opts.Limit
	if limit <= 0 {
		limit = 100
	}
	query := url.Values{"pageSize": {strconv.Itoa(min(limit, 1000))}, "orderBy": {"createTime desc"}}
	if opts.Direction == chat.Forward {
		query.Set("orderBy", "createTime asc")
	}
	if opts.Cursor != "" {
		query.Set("pageToken", opts.Cursor)
	}
	if t.Thread != "" {
		query.Set("filter", "thread.name = "+jsonString(t.Thread))
	}
	list, err := a.listMessages(ctx, t.Space, query)
	if err != nil {
		return nil, err
	}
	if opts.Direction != chat.Forward {
		slices.Reverse(list.Messages)
	}
	page := &chat.MessagePage{NextCursor: list.NextPageToken}
	for i := range list.Messages {
		page.Messages = append(page.Messages, a.parseListed(ctx, &list.Messages[i], t.Space, t.DM))
	}
	return page, nil
}

// FetchMessage implements chat.MessageFetcher. The message's ThreadID is
// the thread Google reports it in, not threadID, so a caller can check
// where it belongs. It returns nil and no error when there is no such
// message.
func (a *Adapter) FetchMessage(ctx context.Context, threadID, messageID string) (*chat.Message, error) {
	t, err := checkMessageInSpace(threadID, messageID)
	if err != nil {
		return nil, err
	}
	var m Message
	if err := a.call(ctx, asBot, request{op: "spaces.messages.get", method: http.MethodGet, url: a.api + resourcePath(messageID)}, &m); err != nil {
		if isNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	dm, err := a.inDM(ctx, m.Space, t.Space)
	if err != nil {
		return nil, err
	}
	return a.parseListed(ctx, &m, t.Space, dm), nil
}

// FetchThread implements chat.Adapter with the thread's space.
func (a *Adapter) FetchThread(ctx context.Context, threadID string) (*chat.ThreadInfo, error) {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return nil, err
	}
	space, err := a.getSpace(ctx, t.Space)
	if err != nil {
		return nil, err
	}
	return &chat.ThreadInfo{
		ID:          threadID,
		ChannelID:   "gchat:" + t.Space,
		ChannelName: space.DisplayName,
		IsDM:        space.isDM(t.DM),
		Metadata:    map[string]any{"space": space},
	}, nil
}

// FetchChannelInfo implements chat.ChannelFetcher with the space's details.
// MemberCount is not set: Google Chat does not count members.
func (a *Adapter) FetchChannelInfo(ctx context.Context, channelID string) (*chat.ChannelInfo, error) {
	name, err := spaceOfChannel(channelID)
	if err != nil {
		return nil, err
	}
	space, err := a.getSpace(ctx, name)
	if err != nil {
		return nil, err
	}
	return &chat.ChannelInfo{
		ID:   channelID,
		Name: space.DisplayName,
		IsDM: space.isDM(false),
		Metadata: map[string]any{
			"spaceType":           space.SpaceType,
			"spaceThreadingState": space.SpaceThreadingState,
			"raw":                 space,
		},
	}, nil
}

// FetchChannelMessages implements chat.ChannelFetcher: one page of the
// space's top-level messages, the first message of each thread, oldest
// first. Google Chat cannot filter for them, so pages of all messages are
// read until there are enough.
func (a *Adapter) FetchChannelMessages(ctx context.Context, channelID string, opts chat.FetchOptions) (*chat.MessagePage, error) {
	space, err := spaceOfChannel(channelID)
	if err != nil {
		return nil, err
	}
	limit := opts.Limit
	if limit <= 0 {
		limit = 100
	}
	order := "createTime desc"
	if opts.Direction == chat.Forward {
		order = "createTime asc"
	}
	// The cursor is a page token and how many thread roots of that page
	// were already returned, so a page is never skipped half read.
	token, skip := decodeCursor(opts.Cursor)
	var roots []Message
	next := ""
	for len(roots) < limit {
		query := url.Values{"pageSize": {strconv.Itoa(min(limit*3, 1000))}, "orderBy": {order}}
		if token != "" {
			query.Set("pageToken", token)
		}
		list, err := a.listMessages(ctx, space, query)
		if err != nil {
			return nil, err
		}
		var pageRoots []Message
		for _, m := range list.Messages {
			if isThreadRoot(&m) {
				pageRoots = append(pageRoots, m)
			}
		}
		pageRoots = pageRoots[min(skip, len(pageRoots)):]
		take := min(len(pageRoots), limit-len(roots))
		roots = append(roots, pageRoots[:take]...)
		if take < len(pageRoots) {
			next = encodeCursor(token, skip+take)
			break
		}
		token, skip = list.NextPageToken, 0
		next = token
		if token == "" {
			break
		}
	}
	if opts.Direction != chat.Forward {
		slices.Reverse(roots)
	}
	dm, err := a.listedInDM(ctx, space, roots)
	if err != nil {
		return nil, err
	}
	page := &chat.MessagePage{NextCursor: next}
	for i := range roots {
		page.Messages = append(page.Messages, a.parseListed(ctx, &roots[i], space, dm))
	}
	return page, nil
}

// ListThreads implements chat.ThreadLister from one page of the space's
// newest messages, grouped by conversation. Limit defaults to 50. A page of
// messages with more conversations than limit is read again for the next
// page of threads, so none is left out. A thread whose messages reach into
// an older page of messages is listed again there, with those messages.
func (a *Adapter) ListThreads(ctx context.Context, channelID, cursor string, limit int) (*chat.ThreadPage, error) {
	space, err := spaceOfChannel(channelID)
	if err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = 50
	}
	query := url.Values{"pageSize": {strconv.Itoa(min(limit*3, 1000))}, "orderBy": {"createTime desc"}}
	token, skip := decodeCursor(cursor)
	if token != "" {
		query.Set("pageToken", token)
	}
	list, err := a.listMessages(ctx, space, query)
	if err != nil {
		return nil, err
	}
	inDM, err := a.listedInDM(ctx, space, list.Messages)
	if err != nil {
		return nil, err
	}
	type group struct {
		newest *Message
		dm     bool
		count  int
	}
	var order []string
	groups := map[string]*group{}
	for i := range list.Messages {
		m := &list.Messages[i]
		dm := m.Space.isDM(inDM)
		if (m.Thread == nil || m.Thread.Name == "") && !dm {
			continue
		}
		var thread string
		if m.Thread != nil {
			thread = m.Thread.Name
		}
		id := conversationID(space, thread, dm)
		if g, ok := groups[id]; ok {
			g.count++
			continue
		}
		groups[id] = &group{newest: m, dm: dm, count: 1}
		order = append(order, id)
	}
	page := &chat.ThreadPage{NextCursor: list.NextPageToken}
	order = order[min(skip, len(order)):]
	if len(order) > limit {
		order, page.NextCursor = order[:limit], encodeCursor(token, skip+limit)
	}
	for _, id := range order {
		g := groups[id]
		page.Threads = append(page.Threads, chat.ThreadSummary{
			ID:          id,
			RootMessage: a.parseListed(ctx, g.newest, space, g.dm),
			ReplyCount:  g.count,
			LastReplyAt: g.newest.created(),
		})
	}
	return page, nil
}

// OnThreadSubscribe implements chat.SubscriptionObserver: it subscribes the
// thread's space to Workspace Events, when PubSubTopic is set, so that the
// app receives every message there.
func (a *Adapter) OnThreadSubscribe(ctx context.Context, threadID string) error {
	if a.cfg.PubSubTopic == "" {
		return nil
	}
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return err
	}
	return a.EnsureSpaceSubscription(ctx, t.Space)
}

type messageList struct {
	Messages      []Message `json:"messages"`
	NextPageToken string    `json:"nextPageToken"`
}

func (a *Adapter) listMessages(ctx context.Context, space string, query url.Values) (*messageList, error) {
	var list messageList
	if err := a.call(ctx, asUser, request{op: "spaces.messages.list", method: http.MethodGet, url: a.api + resourcePath(space) + "/messages", query: query}, &list); err != nil {
		return nil, err
	}
	return &list, nil
}

func (a *Adapter) getSpace(ctx context.Context, name string) (*Space, error) {
	var space Space
	if err := a.call(ctx, asBot, request{op: "spaces.get", method: http.MethodGet, url: a.api + resourcePath(name)}, &space); err != nil {
		return nil, err
	}
	return &space, nil
}

// listedInDM reports whether the listed messages of a space are a direct
// message. Lists read as a user leave out the space's type, on which the
// messages' thread IDs depend, so the space is asked for it.
func (a *Adapter) listedInDM(ctx context.Context, space string, messages []Message) (bool, error) {
	if len(messages) == 0 {
		return false, nil
	}
	return a.inDM(ctx, messages[0].Space, space)
}

// inDM reports whether the space called name is a direct message. described
// is what a message or an event says of the space, which is often no more
// than its name; Google Chat is then asked, once for each space.
func (a *Adapter) inDM(ctx context.Context, described *Space, name string) (bool, error) {
	if described.saysType() {
		dm := described.isDM(false)
		a.spaces.learn(name, dm)
		return dm, nil
	}
	if dm, ok := a.spaces.isDM(name); ok {
		return dm, nil
	}
	if !spaceNamePattern.MatchString(name) {
		return false, nil
	}
	s, err := a.getSpace(ctx, name)
	if isUnreadable(err) {
		return false, nil // the app is not in the space, so it is no DM with the app
	}
	if err != nil {
		return false, err
	}
	dm := s.isDM(false)
	a.spaces.learn(name, dm)
	return dm, nil
}

// isUnreadable reports whether err says that something does not exist or is
// not for the app to see.
func isUnreadable(err error) bool {
	var apiErr *APIError
	return errors.As(err, &apiErr) && (apiErr.StatusCode == http.StatusForbidden || apiErr.StatusCode == http.StatusNotFound)
}

// spaceKinds remembers which spaces are direct messages. A space never
// becomes one or stops being one.
type spaceKinds struct {
	mu sync.Mutex
	dm map[string]bool // by space name
}

func (k *spaceKinds) isDM(name string) (dm, known bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	dm, known = k.dm[name]
	return dm, known
}

func (k *spaceKinds) learn(name string, dm bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.dm == nil || len(k.dm) >= maxSpaceKinds {
		k.dm = make(map[string]bool)
	}
	k.dm[name] = dm
}

// maxSpaceKinds caps the spaces remembered.
const maxSpaceKinds = 10_000

// parseListed converts a message from the REST API, which lacks the
// sender's display name: it comes from the user cache. List responses may
// leave out the space's type, so dm says whether the caller knows the
// space to be a direct message.
func (a *Adapter) parseListed(ctx context.Context, m *Message, space string, dm bool) *chat.Message {
	var thread string
	if m.Thread != nil {
		thread = m.Thread.Name
	}
	threadID := conversationID(space, thread, m.Space.isDM(dm))
	name, email, err := a.users.resolve(ctx, m.senderID(), m.senderName(), a.cfg.BotUserID, a.UserName())
	if err != nil {
		// Names are cosmetic: the message is still worth returning.
		if host, hostErr := a.hostOf(); hostErr == nil {
			host.Logger().WarnContext(ctx, "gchat: looking up a sender", "error", err)
		}
		name = strings.Replace(m.senderID(), "users/", "User ", 1)
	}
	return a.parseMessage(m, threadID, name, cmp.Or(m.senderEmail(), email), m)
}

// isThreadRoot reports whether m starts its thread: its ID,
// "{thread}.{message}", names its thread twice. A message without a thread
// or a dotted ID is top-level.
func isThreadRoot(m *Message) bool {
	if m.Thread == nil || m.Thread.Name == "" || m.Name == "" {
		return true
	}
	threadID := m.Thread.Name[strings.LastIndexByte(m.Thread.Name, '/')+1:]
	msgID := m.Name[strings.LastIndexByte(m.Name, '/')+1:]
	head, tail, dotted := strings.Cut(msgID, ".")
	return !dotted || head == threadID && tail == threadID
}

func encodeCursor(token string, skip int) string {
	if skip == 0 {
		return token
	}
	return token + "|" + strconv.Itoa(skip)
}

func decodeCursor(cursor string) (string, int) {
	token, n, ok := strings.Cut(cursor, "|")
	if !ok {
		return cursor, 0
	}
	skip, err := strconv.Atoi(n)
	if err != nil || skip < 0 {
		return token, 0
	}
	return token, skip
}
