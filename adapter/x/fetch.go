package x

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"

	chat "github.com/autonomousminds/chat-go"
)

// FetchMessages returns a page of a thread's messages, oldest first. A DM
// thread is read from X, newest page first, whatever opts.Direction says.
// A post thread is read from the posts the adapter has received and sent,
// the latest 100 per thread: X has no API for reading a conversation back.
func (a *Adapter) FetchMessages(ctx context.Context, threadID string, opts chat.FetchOptions) (*chat.MessagePage, error) {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return nil, err
	}
	if t.Kind == KindPost {
		return paginate(a.cache.thread(threadID), opts), nil
	}
	q := url.Values{
		"dm_event.fields": {"id,text,sender_id,created_at,dm_conversation_id"},
		"event_types":     {"MessageCreate"},
		"max_results":     {strconv.Itoa(clampLimit(opts.Limit))},
	}
	if opts.Cursor != "" {
		q.Set("pagination_token", opts.Cursor)
	}
	r, err := call[[]DMEvent](ctx, a, http.MethodGet, "/2/dm_conversations/with/"+escape(t.ConversationID)+"/dm_events?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	page := &chat.MessagePage{NextCursor: r.Meta.NextToken}
	if r.Data != nil {
		for i := range *r.Data {
			e := &(*r.Data)[i]
			page.Messages = append(page.Messages, a.dmMessage(&RawMessage{Kind: KindDM, DMEvent: e}, threadID))
		}
	}
	slices.SortStableFunc(page.Messages, compareSent)
	return page, nil
}

// FetchMessage returns one message, from the adapter's memory or, for a
// post, from X. It returns nil and no error when there is no such message.
func (a *Adapter) FetchMessage(ctx context.Context, threadID, messageID string) (*chat.Message, error) {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return nil, err
	}
	if m := a.cache.get(messageID); m != nil && m.ThreadID == threadID {
		return m, nil
	}
	if t.Kind != KindPost {
		return nil, nil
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
		UserName:  firstNonEmpty(u.Username, u.ID),
		FullName:  firstNonEmpty(u.Name, u.Username, u.ID),
		AvatarURL: u.ProfileImageURL,
	}, nil
}

func notFound(err error) bool {
	var e *APIError
	return errors.As(err, &e) && e.NotFound()
}
