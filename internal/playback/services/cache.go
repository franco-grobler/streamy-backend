package services

import (
	"sync"
	"time"
)

// ttlCache is a bounded map whose entries expire. When it is full it is
// emptied rather than tracking recency: the bound exists to stop a scan of
// unknown identifiers from growing it without limit, not to tune hit rates.
type ttlCache[K comparable, V any] struct {
	mu      sync.Mutex
	ttl     time.Duration
	max     int
	now     func() time.Time
	entries map[K]cacheEntry[V]
}

type cacheEntry[V any] struct {
	value   V
	expires time.Time
}

func newTTLCache[K comparable, V any](
	ttl time.Duration,
	maxEntries int,
	now func() time.Time,
) *ttlCache[K, V] {
	return &ttlCache[K, V]{
		ttl:     ttl,
		max:     max(1, maxEntries),
		now:     now,
		entries: map[K]cacheEntry[V]{},
	}
}

func (c *ttlCache[K, V]) get(k K) (V, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	e, ok := c.entries[k]
	if !ok || !c.now().Before(e.expires) {
		var zero V
		return zero, false
	}

	return e.value, true
}

func (c *ttlCache[K, V]) set(k K, v V) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if len(c.entries) >= c.max {
		clear(c.entries)
	}
	c.entries[k] = cacheEntry[V]{value: v, expires: c.now().Add(c.ttl)}
}

func (c *ttlCache[K, V]) deleteFunc(match func(K) bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	for k := range c.entries {
		if match(k) {
			delete(c.entries, k)
		}
	}
}
