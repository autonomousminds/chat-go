package telegram

import (
	"cmp"
	"slices"
	"strconv"
	"strings"
	"sync"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/internal/recorded"
)

// The Bot API cannot read history, so the adapter keeps the messages it has
// seen and sent, for FetchMessages, FetchMessage and edits that Telegram
// confirms without returning the message.

const (
	defaultCachePerThread = 100
	defaultCacheTotal     = 20000
)

// messageCache holds recent messages per thread, oldest first. It is safe
// for concurrent use.
type messageCache struct {
	perThread, total int

	mu      sync.Mutex
	threads map[string][]*chat.Message
	// where maps a message's key, from whereKey, to its thread.
	where map[string]string
	size  int

	// deleted holds the keys, from whereKey, of messages that were removed.
	deleted recorded.Deleted
}

func newMessageCache(perThread, total int) *messageCache {
	return &messageCache{
		perThread: perThread,
		total:     total,
		threads:   map[string][]*chat.Message{},
		where:     map[string]string{},
	}
}

// put adds or replaces a copy of m, keeping its thread in order and the
// cache within its limits.
func (c *messageCache) put(m *chat.Message) {
	m = shallowCopy(m)
	c.mu.Lock()
	defer c.mu.Unlock()
	if thread, ok := c.where[whereKey(m.ThreadID, m.ID)]; ok {
		c.removeLocked(thread, m.ID)
	}
	msgs := c.threads[m.ThreadID]
	i, _ := slices.BinarySearchFunc(msgs, m, compareMessages)
	// Equal keys go after the ones already there.
	for i < len(msgs) && compareMessages(msgs[i], m) == 0 {
		i++
	}
	c.threads[m.ThreadID] = slices.Insert(msgs, i, m)
	c.where[whereKey(m.ThreadID, m.ID)] = m.ThreadID
	c.size++
	if len(c.threads[m.ThreadID]) > c.perThread {
		c.removeLocked(m.ThreadID, c.threads[m.ThreadID][0].ID)
	}
	for c.size > c.total {
		largest := ""
		for id, msgs := range c.threads {
			if largest == "" || len(msgs) > len(c.threads[largest]) {
				largest = id
			}
		}
		c.removeLocked(largest, c.threads[largest][0].ID)
	}
}

// get returns the cached message with the ID in threadID's conversation,
// or nil.
func (c *messageCache) get(threadID, id string) *chat.Message {
	c.mu.Lock()
	defer c.mu.Unlock()
	thread, ok := c.where[whereKey(threadID, id)]
	if !ok {
		return nil
	}
	for _, m := range c.threads[thread] {
		if m.ID == id {
			return shallowCopy(m)
		}
	}
	return nil
}

// remove drops the message with the ID in threadID's conversation.
func (c *messageCache) remove(threadID, id string) {
	c.deleted.Add(whereKey(threadID, id))
	c.mu.Lock()
	defer c.mu.Unlock()
	if thread, ok := c.where[whereKey(threadID, id)]; ok {
		c.removeLocked(thread, id)
	}
}

func (c *messageCache) removeLocked(thread, id string) {
	msgs := c.threads[thread]
	i := slices.IndexFunc(msgs, func(m *chat.Message) bool { return m.ID == id })
	if i < 0 {
		return
	}
	msgs = slices.Delete(msgs, i, i+1)
	if len(msgs) == 0 {
		delete(c.threads, thread)
	} else {
		c.threads[thread] = msgs
	}
	delete(c.where, whereKey(thread, id))
	c.size--
}

// whereKey keys a message by its ID and its business connection: a
// customer's chat through a business has the chat ID and message numbers
// of the customer's own chat with the bot. The connection, unlike the
// thread, does not change between a message and its topic.
func whereKey(threadID, id string) string {
	t, _ := DecodeThreadID(threadID)
	return t.BusinessConnectionID + "|" + id
}

// thread returns a copy of a thread's messages, oldest first.
func (c *messageCache) thread(id string) []*chat.Message {
	c.mu.Lock()
	defer c.mu.Unlock()
	return copies(c.threads[id])
}

// channel returns the messages of every thread in the chat of ch, oldest
// first.
func (c *messageCache) channel(ch ThreadID) []*chat.Message {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []*chat.Message
	for id, msgs := range c.threads {
		if t, err := DecodeThreadID(id); err == nil && t.ChatID == ch.ChatID && t.BusinessConnectionID == ch.BusinessConnectionID {
			out = append(out, copies(msgs)...)
		}
	}
	slices.SortStableFunc(out, compareMessages)
	return out
}

// latest returns the newest message of a thread, or nil.
func (c *messageCache) latest(thread string) *chat.Message {
	c.mu.Lock()
	defer c.mu.Unlock()
	msgs := c.threads[thread]
	if len(msgs) == 0 {
		return nil
	}
	return shallowCopy(msgs[len(msgs)-1])
}

// The cache hands out copies, so callers and the Chat, which owns the
// messages it is given, never share one with it.
func shallowCopy(m *chat.Message) *chat.Message {
	c := *m
	c.Attachments = slices.Clone(m.Attachments)
	c.Links = slices.Clone(m.Links)
	return &c
}

func copies(msgs []*chat.Message) []*chat.Message {
	out := make([]*chat.Message, len(msgs))
	for i, m := range msgs {
		out[i] = shallowCopy(m)
	}
	return out
}

// compareMessages orders messages by the time they were sent, then by
// message number, which Telegram assigns in order within a chat.
func compareMessages(a, b *chat.Message) int {
	if c := a.Metadata.DateSent.Compare(b.Metadata.DateSent); c != 0 {
		return c
	}
	return cmp.Compare(sequence(a.ID), sequence(b.ID))
}

func sequence(id string) int64 {
	n, _ := strconv.ParseInt(id[strings.LastIndexByte(id, ':')+1:], 10, 64)
	return n
}

// paginate returns a page of msgs, which are oldest first. The cursor is
// the ID of the message the previous page ended at.
func paginate(msgs []*chat.Message, opts chat.FetchOptions) *chat.MessagePage {
	limit := opts.Limit
	if limit <= 0 {
		limit = 50
	}
	limit = min(limit, 100)
	if len(msgs) == 0 {
		return &chat.MessagePage{}
	}
	if opts.Direction == chat.Backward {
		end := len(msgs)
		if opts.Cursor != "" {
			end = position(msgs, opts.Cursor)
		}
		start := max(0, end-limit)
		page := &chat.MessagePage{Messages: msgs[start:end]}
		if start > 0 && len(page.Messages) > 0 {
			page.NextCursor = page.Messages[0].ID
		}
		return page
	}
	start := 0
	if opts.Cursor != "" {
		if start = position(msgs, opts.Cursor); start < len(msgs) && msgs[start].ID == opts.Cursor {
			start++
		}
	}
	end := min(len(msgs), start+limit)
	page := &chat.MessagePage{Messages: msgs[start:end]}
	if end < len(msgs) && len(page.Messages) > 0 {
		page.NextCursor = page.Messages[len(page.Messages)-1].ID
	}
	return page
}

// position returns the index of the message id in msgs. For one that was
// deleted since, or is no longer in memory, it is the index of the first
// message after it.
func position(msgs []*chat.Message, id string) int {
	i := slices.IndexFunc(msgs, func(m *chat.Message) bool { return m.ID == id })
	if i < 0 {
		i = slices.IndexFunc(msgs, func(m *chat.Message) bool { return sequence(m.ID) > sequence(id) })
	}
	if i < 0 {
		return len(msgs)
	}
	return i
}
