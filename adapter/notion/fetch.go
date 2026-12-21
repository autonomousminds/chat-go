package notion

import (
	"context"
	"errors"

	chat "github.com/autonomousminds/chat-go"
)

// defaultLimit is the page size when FetchOptions has none.
const defaultLimit = 50

// FetchMessage implements chat.MessageFetcher. It returns nil and no error
// when the comment does not exist or is not in the thread.
func (a *Adapter) FetchMessage(ctx context.Context, threadID, messageID string) (*chat.Message, error) {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return nil, err
	}
	c, err := a.commentInThread(ctx, t, messageID)
	if errors.Is(err, ErrNotInThread) || errors.Is(err, ErrInvalidID) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return a.commentMessage(ctx, c, t.PageID), nil
}

// FetchMessages implements chat.Adapter. A page thread holds the page's
// comments, a discussion thread the discussion's. Notion lists comments
// oldest first and pages only forward, so Forward reads one page from the
// cursor, and Backward reads up to 20 pages of 100 to return the newest
// comments; its NextCursor is set only when it stopped before the newest,
// and continues forward from there.
func (a *Adapter) FetchMessages(ctx context.Context, threadID string, opts chat.FetchOptions) (*chat.MessagePage, error) {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return nil, err
	}
	limit := opts.Limit
	if limit <= 0 {
		limit = defaultLimit
	}
	keep := func(cs []Comment) []Comment {
		if t.DiscussionID == "" {
			return cs
		}
		var out []Comment
		for _, c := range cs {
			if normalizeOrKeep(c.DiscussionID) == t.DiscussionID {
				out = append(out, c)
			}
		}
		return out
	}
	page := &chat.MessagePage{}
	var comments []Comment
	if opts.Direction == chat.Forward {
		list, err := a.listComments(ctx, t.PageID, opts.Cursor, min(limit, maxListSize))
		if err != nil {
			return nil, err
		}
		comments = keep(list.Results)
		comments = comments[:min(len(comments), limit)]
		if list.HasMore {
			page.NextCursor = list.NextCursor
		}
	} else {
		cursor := opts.Cursor
		for n := 1; ; n++ {
			list, err := a.listComments(ctx, t.PageID, cursor, maxListSize)
			if err != nil {
				return nil, err
			}
			comments = append(comments, keep(list.Results)...)
			if len(comments) > limit {
				comments = comments[len(comments)-limit:]
			}
			if !list.HasMore || list.NextCursor == "" {
				break
			}
			cursor = list.NextCursor
			if n == maxListPages {
				page.NextCursor = cursor
				break
			}
		}
	}
	for i := range comments {
		page.Messages = append(page.Messages, a.commentMessage(ctx, &comments[i], t.PageID))
	}
	return page, nil
}

// FetchThread implements chat.Adapter. Metadata holds pageId and, in a
// discussion, discussionId.
func (a *Adapter) FetchThread(ctx context.Context, threadID string) (*chat.ThreadInfo, error) {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return nil, err
	}
	meta := map[string]any{"pageId": t.PageID}
	if t.DiscussionID != "" {
		meta["discussionId"] = t.DiscussionID
	}
	return &chat.ThreadInfo{ID: threadID, ChannelID: ThreadID{PageID: t.PageID}.String(), Metadata: meta}, nil
}
