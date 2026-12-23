package x

import (
	"cmp"
	"container/list"
	"slices"
	"sync"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/markdown"
)

// X has no API for reading a post conversation, so the adapter keeps the
// posts and DMs it has seen and sent, for FetchMessages and FetchMessage.

const (
	defaultCachePerThread = 100
	// defaultCacheWeight bounds the cache's estimated size in bytes.
	defaultCacheWeight = 64 << 20
	// Weight estimates: a fixed cost per message and per Markdown node.
	messageBaseWeight = 1024
	nodeWeight        = 200
)

// messageCache holds recent messages per thread, oldest first. When its
// estimated size passes its budget, the heaviest thread gives up its oldest
// message first, so one busy conversation does not cost quiet ones theirs.
// It is safe for concurrent use.
type messageCache struct {
	perThread int
	budget    int

	mu      sync.Mutex
	threads map[string]*cachedThread
	weight  int
}

type cachedThread struct {
	messages []*chat.Message
	weights  []int
	weight   int
}

func newMessageCache(perThread, budget int) *messageCache {
	return &messageCache{perThread: perThread, budget: budget, threads: map[string]*cachedThread{}}
}

// put adds or replaces a copy of m. A message heavier than the whole budget
// is not kept.
func (c *messageCache) put(m *chat.Message) {
	m = shallowCopy(m)
	w := messageWeight(m)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.removeLocked(m.ThreadID, m.ID)
	if w > c.budget {
		return
	}
	t := c.threads[m.ThreadID]
	if t == nil {
		t = &cachedThread{}
		c.threads[m.ThreadID] = t
	}
	// Equal send times keep their arrival order.
	i, _ := slices.BinarySearchFunc(t.messages, m, compareSent)
	for i < len(t.messages) && compareSent(t.messages[i], m) == 0 {
		i++
	}
	t.messages = slices.Insert(t.messages, i, m)
	t.weights = slices.Insert(t.weights, i, w)
	t.weight += w
	c.weight += w
	if len(t.messages) > c.perThread {
		c.removeAtLocked(m.ThreadID, 0)
	}
	for c.weight > c.budget {
		heaviest := ""
		for id, t := range c.threads {
			if id == m.ThreadID && len(t.messages) == 1 {
				continue // spare the message just added
			}
			if heaviest == "" || t.weight > c.threads[heaviest].weight {
				heaviest = id
			}
		}
		if heaviest == "" {
			return
		}
		oldest := 0
		if c.threads[heaviest].messages[0] == m {
			oldest = 1
		}
		c.removeAtLocked(heaviest, oldest)
	}
}

// get returns a copy of the message with the ID, from any thread, or nil.
func (c *messageCache) get(id string) *chat.Message {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, t := range c.threads {
		for _, m := range t.messages {
			if m.ID == id {
				return shallowCopy(m)
			}
		}
	}
	return nil
}

// remove drops the message with the ID from every thread.
func (c *messageCache) remove(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for threadID := range c.threads {
		c.removeLocked(threadID, id)
	}
}

// thread returns copies of a thread's messages, oldest first.
func (c *messageCache) thread(threadID string) []*chat.Message {
	c.mu.Lock()
	defer c.mu.Unlock()
	t := c.threads[threadID]
	if t == nil {
		return nil
	}
	out := make([]*chat.Message, len(t.messages))
	for i, m := range t.messages {
		out[i] = shallowCopy(m)
	}
	return out
}

func (c *messageCache) removeLocked(threadID, id string) {
	if t := c.threads[threadID]; t != nil {
		if i := slices.IndexFunc(t.messages, func(m *chat.Message) bool { return m.ID == id }); i >= 0 {
			c.removeAtLocked(threadID, i)
		}
	}
}

func (c *messageCache) removeAtLocked(threadID string, i int) {
	t := c.threads[threadID]
	t.weight -= t.weights[i]
	c.weight -= t.weights[i]
	t.messages = slices.Delete(t.messages, i, i+1)
	t.weights = slices.Delete(t.weights, i, i+1)
	if len(t.messages) == 0 {
		delete(c.threads, threadID)
	}
}

// messageWeight estimates the bytes a message holds: its text twice, once
// as Text and once in Formatted, and its tree's nodes.
func messageWeight(m *chat.Message) int {
	w := messageBaseWeight + 2*len(m.Text)
	if m.Formatted != nil {
		for range markdown.All(m.Formatted) {
			w += nodeWeight
		}
	}
	return w
}

func compareSent(a, b *chat.Message) int { return a.Metadata.DateSent.Compare(b.Metadata.DateSent) }

// The cache hands out copies, so callers and the Chat, which owns the
// messages it is given, never share one with it.
func shallowCopy(m *chat.Message) *chat.Message {
	c := *m
	c.Attachments = slices.Clone(m.Attachments)
	c.Links = slices.Clone(m.Links)
	return &c
}

// paginate returns a page of msgs, which are oldest first. The cursor is
// the ID of the message the previous page ended at.
func paginate(msgs []*chat.Message, opts chat.FetchOptions) *chat.MessagePage {
	limit := clampLimit(opts.Limit)
	page := &chat.MessagePage{}
	if opts.Direction == chat.Backward {
		end := len(msgs)
		if opts.Cursor != "" {
			end, _ = position(msgs, opts.Cursor)
		}
		start := max(0, end-limit)
		page.Messages = msgs[start:end]
		if start > 0 && len(page.Messages) > 0 {
			page.NextCursor = page.Messages[0].ID
		}
		return page
	}
	start := 0
	if opts.Cursor != "" {
		var found bool
		if start, found = position(msgs, opts.Cursor); found {
			start++
		}
	}
	end := min(len(msgs), start+limit)
	page.Messages = msgs[start:end]
	if end < len(msgs) && len(page.Messages) > 0 {
		page.NextCursor = page.Messages[len(page.Messages)-1].ID
	}
	return page
}

// position returns the index of the message with the ID in msgs. For one that
// is gone, such as a deleted one, it is where the message was: after the last
// one with a smaller ID, as X's IDs grow with time. An edited post keeps its
// place under a larger ID, so the first one with a larger ID does not tell.
func position(msgs []*chat.Message, id string) (i int, found bool) {
	if i := slices.IndexFunc(msgs, func(m *chat.Message) bool { return m.ID == id }); i >= 0 {
		return i, true
	}
	for i, m := range slices.Backward(msgs) {
		if cmp.Or(cmp.Compare(len(m.ID), len(id)), cmp.Compare(m.ID, id)) < 0 {
			return i + 1, false
		}
	}
	return 0, false
}

// clampLimit returns a page size from 1 to 100, 50 by default.
func clampLimit(limit int) int {
	if limit <= 0 {
		return 50
	}
	return min(limit, 100)
}

// recent is a bounded map that forgets the entry least recently set.
type recent struct {
	limit int

	mu    sync.Mutex
	order *list.List // of string keys, least recent first
	items map[string]*list.Element
	value map[string]string
}

func newRecent(limit int) *recent {
	return &recent{limit: limit, order: list.New(), items: map[string]*list.Element{}, value: map[string]string{}}
}

func (r *recent) set(key, value string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.setLocked(key, value)
}

func (r *recent) setLocked(key, value string) {
	if e, ok := r.items[key]; ok {
		r.order.MoveToBack(e)
	} else {
		r.items[key] = r.order.PushBack(key)
	}
	r.value[key] = value
	if r.order.Len() > r.limit {
		oldest := r.order.Remove(r.order.Front()).(string)
		delete(r.items, oldest)
		delete(r.value, oldest)
	}
}

func (r *recent) get(key string) (string, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	v, ok := r.value[key]
	return v, ok
}

// replace sets key to value when it holds old. A key that is not there
// counts as holding missing.
func (r *recent) replace(key, old, value, missing string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	current, ok := r.value[key]
	if !ok {
		current = missing
	}
	if current == old {
		r.setLocked(key, value)
	}
}

// deleteIf removes key when it holds value.
func (r *recent) deleteIf(key, value string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if v, ok := r.value[key]; ok && v == value {
		r.order.Remove(r.items[key])
		delete(r.items, key)
		delete(r.value, key)
	}
}
