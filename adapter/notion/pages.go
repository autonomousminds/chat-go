package notion

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"time"
)

// The functions in this file find the page a comment, block or discussion
// is on. Notion routes a discussion or block without looking at the page,
// so every write is checked against the page in its thread ID.

const (
	// maxListPages bounds how many pages of comments one lookup reads.
	maxListPages = 20
	// maxListSize is the most comments Notion returns in one page.
	maxListSize = 100
	// maxBlockDepth bounds the walk from a block up to its page.
	maxBlockDepth = 20
	// missTTL is how long a discussion not found on a page is not looked
	// for again.
	missTTL = time.Minute
)

// commentPage is the page a comment is on: the webhook event's page, the
// comment's parent page, or its parent block's page. fresh skips the
// cache, to check a comment that is about to be changed.
func (a *Adapter) commentPage(ctx context.Context, c *Comment, event *WebhookEvent, fresh bool) (string, error) {
	if event != nil && event.Data != nil && event.Data.PageID != "" {
		return NormalizeID(event.Data.PageID)
	}
	if c.Parent.Type == "page_id" {
		return NormalizeID(c.Parent.PageID)
	}
	blockID, err := NormalizeID(c.Parent.BlockID)
	if err != nil {
		return "", err
	}
	return a.blockPage(ctx, blockID, fresh)
}

// blockPage walks up from a block to the page it is on, and caches the
// page of every block on the way. It returns ErrNotInThread when the walk
// does not end at a page.
func (a *Adapter) blockPage(ctx context.Context, blockID string, fresh bool) (string, error) {
	if !fresh {
		if page, err := a.cached(ctx, &a.blockPages, "notion:block-page:", blockID); err != nil || page != "" {
			return page, err
		}
	}
	visited := []string{blockID}
	for range maxBlockDepth {
		pageID, parentID, err := a.blockParent(ctx, visited[len(visited)-1])
		if err != nil {
			return "", err
		}
		if pageID == "" {
			visited = append(visited, parentID)
			if v, ok := a.blockPages.Load(parentID); ok && !fresh {
				for _, id := range visited {
					a.blockPages.Store(id, v)
				}
				return v.(string), nil
			}
			continue
		}
		for _, id := range visited {
			if err := a.remember(ctx, &a.blockPages, "notion:block-page:", id, pageID); err != nil {
				return "", err
			}
		}
		return pageID, nil
	}
	return "", ErrNotInThread
}

// blockParent returns the page that a block is directly on, or else the
// block it is in. It returns ErrNotInThread when the block is gone or is
// in neither, such as in a database.
func (a *Adapter) blockParent(ctx context.Context, blockID string) (pageID, parentID string, err error) {
	var b block
	err = a.request(ctx, http.MethodGet, "/blocks/"+blockID, nil, &b)
	switch {
	case isNotFound(err):
		return "", "", ErrNotInThread
	case err != nil:
		return "", "", err
	case b.Parent.Type == "page_id" && b.Parent.PageID != "":
		pageID, err = NormalizeID(b.Parent.PageID)
	case b.Parent.Type == "block_id" && b.Parent.BlockID != "":
		parentID, err = NormalizeID(b.Parent.BlockID)
	default:
		return "", "", ErrNotInThread
	}
	return pageID, parentID, err
}

// blockTargetPage is the page a new discussion on a block would be on, or
// "" when that is not the block's page: comments on a child page or
// database block land on the child.
func (a *Adapter) blockTargetPage(ctx context.Context, blockID string) (string, error) {
	var b block
	err := a.request(ctx, http.MethodGet, "/blocks/"+blockID, nil, &b)
	if isNotFound(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if b.Type == "child_page" || b.Type == "child_database" {
		return "", nil
	}
	var page string
	switch {
	case b.Parent.Type == "page_id" && b.Parent.PageID != "":
		page, err = NormalizeID(b.Parent.PageID)
	case b.Parent.Type == "block_id" && b.Parent.BlockID != "":
		var parent string
		if parent, err = NormalizeID(b.Parent.BlockID); err == nil {
			page, err = a.blockPage(ctx, parent, true)
		}
	default:
		return "", nil
	}
	if errors.Is(err, ErrNotInThread) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return page, a.remember(ctx, &a.blockPages, "notion:block-page:", blockID, page)
}

// discussionPage finds the page a discussion is on: from what the adapter
// recorded, or by listing the claimed page's comments. It returns "" when
// it cannot tell; inline discussions are not listed under their page.
func (a *Adapter) discussionPage(ctx context.Context, discussionID, claimedPage string) (string, error) {
	if page, err := a.cached(ctx, &a.discussionPages, "notion:discussion-page:", discussionID); err != nil || page != "" {
		return page, err
	}
	missKey := claimedPage + ":" + discussionID
	if a.misses.has(missKey, a.now()) {
		return "", nil
	}
	cursor := ""
	for range maxListPages {
		list, err := a.listComments(ctx, claimedPage, cursor, maxListSize)
		if err != nil {
			return "", err
		}
		// The page is taken from the comment, not from the claim: Notion
		// lists a block's comments too, when the claimed page is a block.
		var found *Comment
		for i, c := range list.Results {
			id, err := NormalizeID(c.DiscussionID)
			if err != nil {
				continue
			}
			if id == discussionID {
				found = &list.Results[i]
			} else if page, err := NormalizeID(c.Parent.PageID); err == nil {
				// Only in memory, so that one lookup on a busy page does
				// not write hundreds of state keys.
				a.discussionPages.Store(id, page)
			}
		}
		if found != nil {
			page, err := a.commentPage(ctx, found, nil, false)
			if err != nil {
				return "", err
			}
			return page, a.rememberDiscussion(ctx, found, page)
		}
		if !list.HasMore || list.NextCursor == "" {
			break
		}
		cursor = list.NextCursor
	}
	a.misses.add(missKey, a.now(), missTTL)
	return "", nil
}

// rememberDiscussion records the page the discussion of c is on, as Notion
// reported it, and its block when it is an inline discussion.
func (a *Adapter) rememberDiscussion(ctx context.Context, c *Comment, pageID string) error {
	d, err := NormalizeID(c.DiscussionID)
	if err != nil {
		return err
	}
	if c.Parent.Type == "block_id" {
		block, err := NormalizeID(c.Parent.BlockID)
		if err != nil {
			return err
		}
		if err := a.remember(ctx, &a.discussionBlocks, "notion:discussion-block:", d, block); err != nil {
			return err
		}
	}
	return a.remember(ctx, &a.discussionPages, "notion:discussion-page:", d, pageID)
}

// cached looks the page or block of id up in memory, then in the state store. It returns
// "" when neither has it.
func (a *Adapter) cached(ctx context.Context, mem *sync.Map, prefix, id string) (string, error) {
	if v, ok := mem.Load(id); ok {
		return v.(string), nil
	}
	host, err := a.hostOrErr()
	if err != nil {
		return "", err
	}
	raw, err := host.State().Get(ctx, prefix+id)
	if err != nil {
		return "", fmt.Errorf("notion: reading %s%s: %w", prefix, id, err)
	}
	var place string
	if raw == nil || json.Unmarshal(raw, &place) != nil {
		return "", nil //nolint:nilerr // an unreadable record is as good as none
	}
	if place != "" {
		mem.Store(id, place)
	}
	return place, nil
}

// remember records the page or block of id in memory and in the state store.
func (a *Adapter) remember(ctx context.Context, mem *sync.Map, prefix, id, place string) error {
	mem.Store(id, place)
	host, err := a.hostOrErr()
	if err != nil {
		return err
	}
	raw, _ := json.Marshal(place)
	if err := host.State().Set(ctx, prefix+id, raw, 0); err != nil {
		return fmt.Errorf("notion: recording %s%s: %w", prefix, id, err)
	}
	return nil
}

// listComments reads one page of a page's or block's comments, oldest
// first.
func (a *Adapter) listComments(ctx context.Context, blockID, cursor string, size int) (*commentList, error) {
	q := url.Values{"block_id": {blockID}, "page_size": {strconv.Itoa(size)}}
	if cursor != "" {
		q.Set("start_cursor", cursor)
	}
	var list commentList
	if err := a.request(ctx, http.MethodGet, "/comments?"+q.Encode(), nil, &list); err != nil {
		return nil, err
	}
	return &list, nil
}

// checkTarget checks that a thread's discussion or block is on its page,
// before posting to it.
func (a *Adapter) checkTarget(ctx context.Context, t ThreadID) error {
	switch {
	case t.DiscussionID != "":
		page, err := a.discussionPage(ctx, t.DiscussionID, t.PageID)
		if err != nil {
			return err
		}
		if page == "" {
			return fmt.Errorf("%w: discussion %s; inline discussions are learnt from their webhooks", ErrUnknownDiscussion, t.DiscussionID)
		}
		if page != t.PageID {
			return fmt.Errorf("%w: discussion %s is not on page %s", ErrNotInThread, t.DiscussionID, t.PageID)
		}
	case t.BlockID != "":
		page, err := a.blockTargetPage(ctx, t.BlockID)
		if err != nil {
			return err
		}
		if page != t.PageID {
			return fmt.Errorf("%w: block %s is not on page %s", ErrNotInThread, t.BlockID, t.PageID)
		}
	}
	return nil
}

// commentInThread looks a comment up and checks that it is in thread t:
// in its discussion or on its block, and on its page. It returns
// ErrNotInThread when it is not, or does not exist.
func (a *Adapter) commentInThread(ctx context.Context, t ThreadID, messageID string) (*Comment, error) {
	id, err := NormalizeID(messageID)
	if err != nil {
		return nil, err
	}
	c, err := a.comment(ctx, id)
	if err != nil {
		return nil, err
	}
	if t.DiscussionID != "" && normalizeOrKeep(c.DiscussionID) != t.DiscussionID {
		return nil, ErrNotInThread
	}
	if t.BlockID != "" && (c.Parent.Type != "block_id" || normalizeOrKeep(c.Parent.BlockID) != t.BlockID) {
		return nil, ErrNotInThread
	}
	page, err := a.commentPage(ctx, c, nil, true)
	if err != nil {
		return nil, err
	}
	if page != t.PageID {
		return nil, ErrNotInThread
	}
	return c, nil
}

// comment fetches a comment. It returns ErrNotInThread when there is none.
func (a *Adapter) comment(ctx context.Context, id string) (*Comment, error) {
	var c Comment
	err := a.request(ctx, http.MethodGet, "/comments/"+id, nil, &c)
	if isNotFound(err) {
		return nil, ErrNotInThread
	}
	if err != nil {
		return nil, err
	}
	return &c, nil
}
