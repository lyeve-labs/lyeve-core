package cache

import (
	"container/list"
	"context"
	"math"
	"sync"
	"time"
)

// entryOverhead is what one entry costs beyond its value in a cache bounded
// in bytes: the list element, the map slot and the key. It keeps a cache of
// empty values bounded too.
const entryOverhead = 256

// memEntry holds a single cached value in the LRU list.
type memEntry[K comparable, V any] struct {
	key       K
	value     V
	size      int64     // bytes counted against maxBytes. 0 without a bound
	expiresAt time.Time // zero = never expires
}

// MemoryCache is a thread-safe in-process LRU cache with optional per-entry TTL.
// When maxEntries is exceeded the least-recently-used entry is evicted.
type MemoryCache[K comparable, V any] struct {
	mu         sync.Mutex
	maxEntries int
	maxBytes   int64         // 0 = no bound in bytes
	size       func(V) int64 // what a value holds in bytes. Set with maxBytes
	bytes      int64         // the sizes of every entry held
	defaultTTL time.Duration
	ll         *list.List
	items      map[K]*list.Element
	clock      func() time.Time // injectable for tests. Defaults to time.Now
}

// NewMemory returns a MemoryCache.
// maxEntries ≤ 0 defaults to 1 000.
// defaultTTL = 0 means entries never expire unless evicted by LRU pressure.
func NewMemory[K comparable, V any](maxEntries int, defaultTTL time.Duration) *MemoryCache[K, V] {
	if maxEntries <= 0 {
		maxEntries = 1000
	}
	return &MemoryCache[K, V]{
		maxEntries: maxEntries,
		defaultTTL: defaultTTL,
		ll:         list.New(),
		items:      make(map[K]*list.Element),
		clock:      time.Now,
	}
}

// NewMemoryBytes returns a MemoryCache bounded by the bytes its entries hold
// rather than by their count. size answers what a value holds, and each
// entry counts entryOverhead more. An entry larger than maxBytes is not kept
// and evicts nothing.
func NewMemoryBytes[K comparable, V any](maxBytes int64, defaultTTL time.Duration, size func(V) int64) *MemoryCache[K, V] {
	c := NewMemory[K, V](math.MaxInt, defaultTTL)
	c.maxBytes, c.size = maxBytes, size
	return c
}

// remove drops el and gives its bytes back. The caller holds mu.
func (c *MemoryCache[K, V]) remove(el *list.Element) {
	e := el.Value.(*memEntry[K, V])
	delete(c.items, e.key)
	c.ll.Remove(el)
	c.bytes -= e.size
}

// Get returns the cached value and true on a hit, or zero and false on miss/expiry.
func (c *MemoryCache[K, V]) Get(_ context.Context, key K) (V, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	el, ok := c.items[key]
	if !ok {
		var zero V
		return zero, false
	}
	e := el.Value.(*memEntry[K, V])
	if !e.expiresAt.IsZero() && c.clock().After(e.expiresAt) {
		c.remove(el)
		var zero V
		return zero, false
	}
	c.ll.MoveToFront(el)
	return e.value, true
}

// Set stores value under key, evicting the LRU entry when over capacity.
func (c *MemoryCache[K, V]) Set(_ context.Context, key K, value V, ttl time.Duration) error {
	var size int64
	if c.size != nil {
		size = c.size(value) + entryOverhead
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	// A value larger than the whole bound would evict every other entry and
	// then itself. It is not kept, and the key's earlier value goes with it.
	if c.maxBytes > 0 && size > c.maxBytes {
		if el, ok := c.items[key]; ok {
			c.remove(el)
		}
		return nil
	}

	if ttl == 0 {
		ttl = c.defaultTTL
	}
	var expiresAt time.Time
	if ttl > 0 {
		expiresAt = c.clock().Add(ttl)
	}

	if el, ok := c.items[key]; ok {
		c.ll.MoveToFront(el)
		e := el.Value.(*memEntry[K, V])
		e.value = value
		e.expiresAt = expiresAt
		c.bytes += size - e.size
		e.size = size
	} else {
		c.items[key] = c.ll.PushFront(&memEntry[K, V]{key: key, value: value, size: size, expiresAt: expiresAt})
		c.bytes += size
	}

	for c.ll.Len() > c.maxEntries || (c.maxBytes > 0 && c.bytes > c.maxBytes) {
		c.remove(c.ll.Back())
	}
	return nil
}

// Delete removes key. No-op when key is absent.
func (c *MemoryCache[K, V]) Delete(_ context.Context, key K) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.items[key]; ok {
		c.remove(el)
	}
	return nil
}

// DeleteFunc removes every entry whose key match accepts and reports how many
// it removed.
func (c *MemoryCache[K, V]) DeleteFunc(_ context.Context, match func(K) bool) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for key, el := range c.items {
		if match(key) {
			c.remove(el)
			n++
		}
	}
	return n
}

// Flush evicts all entries.
func (c *MemoryCache[K, V]) Flush(_ context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ll.Init()
	c.items = make(map[K]*list.Element)
	c.bytes = 0
	return nil
}
