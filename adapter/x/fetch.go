package x

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/internal/recorded"
)

// FetchMessages returns a page of a thread's messages, oldest first. A DM
// thread is read from X, which starts at the newest message, so the first
// page going forward takes a request for each page of the conversation, of
// the 15 that X allows in 15 minutes. X has no API for reading a post thread
// back: it is read from the posts this process has received and sent, the
// latest 100 per thread, and those the Chat has recorded.
func (a *Adapter) FetchMessages(ctx context.Context, threadID string, opts chat.FetchOptions) (*chat.MessagePage, error) {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return nil, err
	}
	if t.Kind == KindPost {
		posts, err := a.known(ctx, threadID)
		if err != nil {
			return nil, err
		}
		return paginate(posts, opts), nil
	}
	r, err := a.listDMs(ctx, t, opts.Cursor, opts.Limit)
	if err != nil {
		return nil, err
	}
	next := r.Meta.NextToken
	if opts.Direction == chat.Forward {
		if opts.Cursor == "" {
			// The oldest page is the last one; from there on the pages before
			// it lead to the newest.
			for r.Meta.NextToken != "" {
				if r, err = a.listDMs(ctx, t, r.Meta.NextToken, opts.Limit); err != nil {
					return nil, err
				}
			}
		}
		next = r.Meta.PreviousToken
		if opts.Cursor != "" && (r.Data == nil || len(*r.Data) == 0) {
			next = "" // past the newest message
		}
	}
	page := &chat.MessagePage{NextCursor: next}
	if r.Data != nil {
		for i := range *r.Data {
			e := &(*r.Data)[i]
			page.Messages = append(page.Messages, a.dmMessage(&RawMessage{Kind: KindDM, DMEvent: e}, threadID))
		}
	}
	slices.SortStableFunc(page.Messages, compareSent)
	return page, nil
}

// FetchMessage returns one message: a post from the adapter's memory or X, a
// DM from that memory or what the Chat has recorded. It returns nil and no
// error when there is no such message.
func (a *Adapter) FetchMessage(ctx context.Context, threadID, messageID string) (*chat.Message, error) {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return nil, err
	}
	// X may still know a post by the ID that it had before an edit.
	if host, err := a.hostOf(); err == nil {
		if gone, err := recorded.Deleted(ctx, host.State(), threadID, messageID); err != nil || gone {
			return nil, err
		}
	}
	if m := a.cache.get(messageID); m != nil && m.ThreadID == threadID {
		return m, nil
	}
	if t.Kind != KindPost {
		dms, err := a.known(ctx, threadID)
		if i := slices.IndexFunc(dms, func(m *chat.Message) bool { return m.ID == messageID }); i >= 0 {
			return dms[i], nil
		}
		return nil, err
	}
	q := url.Values{
		"expansions":   {"author_id"},
		"tweet.fields": {"author_id,conversation_id,created_at,note_tweet"},
		"user.fields":  {"name,username"},
	}
	r, err := call[Post](ctx, a, http.MethodGet, "/2/tweets/"+escape(messageID)+"?"+q.Encode(), nil)
	if err != nil {
		if notFound(err) {
			return nil, nil
		}
		return nil, err
	}
	if r.Data == nil {
		return nil, nil
	}
	raw := &RawMessage{Kind: KindPost, Post: r.Data, Author: findUser(r.Includes.Users, r.Data.AuthorID)}
	return a.postMessage(raw, threadID, false, false), nil
}

// FetchUser looks up an X user by ID. It returns nil and no error when
// there is no such user.
func (a *Adapter) FetchUser(ctx context.Context, userID string) (*chat.UserInfo, error) {
	r, err := call[User](ctx, a, http.MethodGet, "/2/users/"+escape(userID)+"?user.fields=name,username,profile_image_url", nil)
	if err != nil {
		if notFound(err) {
			return nil, nil
		}
		return nil, err
	}
	if r.Data == nil {
		return nil, nil
	}
	u := r.Data
	return &chat.UserInfo{
		UserID:    u.ID,
		UserName:  cmp.Or(u.Username, u.ID),
		FullName:  cmp.Or(u.Name, u.Username, u.ID),
		AvatarURL: u.ProfileImageURL,
	}, nil
}

// known returns the messages of a thread that this process has seen or the
// Chat has recorded, oldest first.
func (a *Adapter) known(ctx context.Context, threadID string) ([]*chat.Message, error) {
	seen := a.cache.thread(threadID)
	host, err := a.hostOf()
	if err != nil {
		return seen, nil //nolint:nilerr // there is no record before Initialize
	}
	msgs, err := recorded.Merge(ctx, host.State(), a, threadID, seen, nil)
	if err != nil {
		return nil, err
	}
	slices.SortStableFunc(msgs, compareSent)
	return msgs, nil
}

// listDMs reads a page of a DM conversation, newest first. The token is one
// from the page before or after it, or "" for the newest page.
func (a *Adapter) listDMs(ctx context.Context, t ThreadID, token string, limit int) (*response[[]DMEvent], error) {
	q := url.Values{
		"dm_event.fields": {"id,text,sender_id,created_at,dm_conversation_id"},
		"event_types":     {"MessageCreate"},
		"max_results":     {strconv.Itoa(clampLimit(limit))},
	}
	if token != "" {
		q.Set("pagination_token", token)
	}
	return call[[]DMEvent](ctx, a, http.MethodGet, "/2/dm_conversations/with/"+escape(t.ConversationID)+"/dm_events?"+q.Encode(), nil)
}

func notFound(err error) bool {
	var e *APIError
	return errors.As(err, &e) && e.NotFound()
}
