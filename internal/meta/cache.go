package meta

import (
	"sync"
	"time"
)

// Limits of a Cache.
const (
	// cacheTTL is short enough that a changed name is noticed and the
	// expiring URLs of Meta's profile pictures still work.
	cacheTTL  = time.Hour
	cacheSize = 10_000
)

// Cache remembers values, such as profiles, by user ID for an hour. It holds
// a bounded number of them. The zero Cache is ready to use, by several
// goroutines at once.
type Cache[V any] struct {
	mu      sync.Mutex
	entries map[string]cacheEntry[V]
}

type cacheEntry[V any] struct {
	value   V
	expires time.Time
}

// Get returns the value stored for id, unless it is too old.
func (c *Cache[V]) Get(id string) (V, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[id]
	if !ok || !time.Now().Before(e.expires) {
		var zero V
		return zero, false
	}
	return e.value, true
}

// Put stores the value of id.
func (c *Cache[V]) Put(id string, value V) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = map[string]cacheEntry[V]{}
	}
	if _, ok := c.entries[id]; !ok && len(c.entries) >= cacheSize {
		c.makeRoom()
	}
	c.entries[id] = cacheEntry[V]{value, time.Now().Add(cacheTTL)}
}

// makeRoom drops the entries that have expired, or any one if none has.
func (c *Cache[V]) makeRoom() {
	now := time.Now()
	for id, e := range c.entries {
		if !now.Before(e.expires) {
			delete(c.entries, id)
		}
	}
	for id := range c.entries {
		if len(c.entries) < cacheSize {
			return
		}
		delete(c.entries, id)
	}
}
