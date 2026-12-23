package notion

import (
	"context"
	"errors"
	"fmt"
	"slices"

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
	return a.commentMessage(c, t.PageID), nil
}

// FetchMessages implements chat.Adapter. A page thread holds the page's
// comments, a block thread the block's and a discussion thread the
// discussion's. Notion lists the comments of an inline discussion only
// under its block, which the adapter learns from webhooks and its own
// posts; until then such a discussion reads as empty.
//
// Notion lists comments oldest first and pages only forward, so Forward
// reads one page, and Backward reads all comments up to the page it returns,
// 100 in a request. A backward cursor is the ID of the oldest comment of the
// page before.
func (a *Adapter) FetchMessages(ctx context.Context, threadID string, opts chat.FetchOptions) (*chat.MessagePage, error) {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return nil, err
	}
	source, err := a.commentSource(ctx, t)
	if err != nil {
		return nil, err
	}
	limit := opts.Limit
	if limit <= 0 {
		limit = defaultLimit
	}
	page := &chat.MessagePage{}
	var comments []Comment
	if opts.Direction == chat.Forward {
		list, err := a.listComments(ctx, source, opts.Cursor, min(limit, maxListSize))
		if err != nil {
			return nil, err
		}
		comments = inDiscussion(list.Results, t.DiscussionID)
		comments = comments[:min(len(comments), limit)]
		if list.HasMore {
			page.NextCursor = list.NextCursor
		}
	} else {
		var older bool
		if comments, older, err = a.commentsBefore(ctx, source, t.DiscussionID, opts.Cursor, limit); err != nil {
			return nil, err
		}
		if older {
			page.NextCursor = comments[0].ID
		}
	}
	for i := range comments {
		page.Messages = append(page.Messages, a.commentMessage(&comments[i], t.PageID))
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

// commentsBefore returns the newest limit comments before the one with ID
// before, or of all when before is "", oldest first. It reports whether there
// are older ones.
func (a *Adapter) commentsBefore(ctx context.Context, source, discussionID, before string, limit int) (comments []Comment, older bool, err error) {
	for cursor := ""; ; {
		list, err := a.listComments(ctx, source, cursor, maxListSize)
		if err != nil {
			return nil, false, err
		}
		found := inDiscussion(list.Results, discussionID)
		end := -1
		if before != "" {
			end = slices.IndexFunc(found, func(c Comment) bool { return c.ID == before })
		}
		if end >= 0 {
			found = found[:end]
		}
		comments = append(comments, found...)
		if extra := len(comments) - limit; extra > 0 {
			comments, older = comments[extra:], true
		}
		if end >= 0 {
			return comments, older, nil
		}
		if !list.HasMore || list.NextCursor == "" {
			if before != "" {
				return nil, false, fmt.Errorf("notion: comment %q of the cursor is not in the thread", before)
			}
			return comments, older, nil
		}
		cursor = list.NextCursor
	}
}

// commentSource is the page or block whose comment list holds a thread's
// comments.
func (a *Adapter) commentSource(ctx context.Context, t ThreadID) (string, error) {
	switch {
	case t.DiscussionID != "":
		block, err := a.cached(ctx, &a.discussionBlocks, "notion:discussion-block:", t.DiscussionID)
		if err != nil {
			return "", err
		}
		if block == "" {
			break
		}
		// The block is only read through the discussion's own page.
		page, err := a.cached(ctx, &a.discussionPages, "notion:discussion-page:", t.DiscussionID)
		if err != nil {
			return "", err
		}
		if page == t.PageID {
			return block, nil
		}
	case t.BlockID != "":
		return t.BlockID, a.checkTarget(ctx, t)
	}
	return t.PageID, nil
}

// inDiscussion returns the comments of a discussion, or all of them when
// discussionID is "".
func inDiscussion(comments []Comment, discussionID string) []Comment {
	if discussionID == "" {
		return comments
	}
	var out []Comment
	for _, c := range comments {
		if normalizeOrKeep(c.DiscussionID) == discussionID {
			out = append(out, c)
		}
	}
	return out
}
