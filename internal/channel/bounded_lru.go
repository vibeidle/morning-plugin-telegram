package channel

import (
	"container/list"
	"sync"
)

const defaultBoundedLRUCapacity = 4096

type lruEntry[K comparable, V any] struct {
	key   K
	value V
}

// boundedLRU is a concurrency-safe generic bounded LRU cache (SPEC v3 §1.4.3 N12).
type boundedLRU[K comparable, V any] struct {
	mu       sync.Mutex
	capacity int
	ll       *list.List
	items    map[K]*list.Element
}

func newBoundedLRU[K comparable, V any](capacity int) *boundedLRU[K, V] {
	if capacity <= 0 {
		capacity = defaultBoundedLRUCapacity
	}
	return &boundedLRU[K, V]{
		capacity: capacity,
		ll:       list.New(),
		items:    make(map[K]*list.Element, min(capacity, 256)),
	}
}

// Get returns the value for key and refreshes its recency position.
func (c *boundedLRU[K, V]) Get(key K) (V, bool) {
	var zero V
	if c == nil {
		return zero, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	elem, ok := c.items[key]
	if !ok {
		return zero, false
	}
	c.ll.MoveToFront(elem)
	return elem.Value.(*lruEntry[K, V]).value, true
}

// Has reports whether key is currently cached and refreshes its recency position.
func (c *boundedLRU[K, V]) Has(key K) bool {
	_, ok := c.Get(key)
	return ok
}

// Set inserts or updates key, evicting the least-recently-used entry if over capacity.
func (c *boundedLRU[K, V]) Set(key K, val V) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if elem, ok := c.items[key]; ok {
		elem.Value.(*lruEntry[K, V]).value = val
		c.ll.MoveToFront(elem)
		return
	}
	elem := c.ll.PushFront(&lruEntry[K, V]{key: key, value: val})
	c.items[key] = elem
	for c.ll.Len() > c.capacity {
		oldest := c.ll.Back()
		if oldest == nil {
			break
		}
		c.ll.Remove(oldest)
		delete(c.items, oldest.Value.(*lruEntry[K, V]).key)
	}
}

// Delete removes key from the cache if present.
func (c *boundedLRU[K, V]) Delete(key K) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if elem, ok := c.items[key]; ok {
		c.ll.Remove(elem)
		delete(c.items, key)
	}
}

// Len returns the current number of cached entries.
func (c *boundedLRU[K, V]) Len() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.ll.Len()
}
