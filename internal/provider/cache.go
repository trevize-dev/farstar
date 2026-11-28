package provider

import "sync"

// Cache is a small concurrency-safe map with a size cap, for per-sandbox
// data a driver can always fetch again (access tokens, base URLs). When it is
// full the oldest entry is dropped, so sandboxes that were deleted elsewhere
// or simply expired never make it grow without bound. The zero value is not
// usable; call NewCache.
type Cache[K comparable, V any] struct {
	mu    sync.Mutex
	max   int
	seq   uint64
	items map[K]cacheEntry[V]
	order []cacheKey[K] // insertion order; may hold stale keys
}

type cacheEntry[V any] struct {
	v   V
	seq uint64
}

type cacheKey[K comparable] struct {
	k   K
	seq uint64
}

// NewCache returns a cache that holds at most max entries (at least 1).
func NewCache[K comparable, V any](max int) *Cache[K, V] {
	if max < 1 {
		max = 1
	}
	return &Cache[K, V]{max: max, items: make(map[K]cacheEntry[V])}
}

// Load returns the value for key.
func (c *Cache[K, V]) Load(key K) (V, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.items[key]
	return e.v, ok
}

// Store sets the value for key, evicting the oldest entries when full.
func (c *Cache[K, V]) Store(key K, v V) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.items[key]; ok {
		c.items[key] = cacheEntry[V]{v: v, seq: e.seq}
		return
	}
	c.seq++
	c.items[key] = cacheEntry[V]{v: v, seq: c.seq}
	c.order = append(c.order, cacheKey[K]{k: key, seq: c.seq})
	for len(c.items) > c.max && len(c.order) > 0 {
		oldest := c.order[0]
		c.order = c.order[1:]
		if e, ok := c.items[oldest.k]; ok && e.seq == oldest.seq {
			delete(c.items, oldest.k)
		}
	}
	// Drop the stale keys of deleted entries once they pile up.
	if len(c.order) > 2*c.max {
		live := make([]cacheKey[K], 0, len(c.items))
		for _, ck := range c.order {
			if e, ok := c.items[ck.k]; ok && e.seq == ck.seq {
				live = append(live, ck)
			}
		}
		c.order = live
	}
}

// Delete removes key.
func (c *Cache[K, V]) Delete(key K) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.items, key)
}

// Len returns the number of entries.
func (c *Cache[K, V]) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.items)
}
