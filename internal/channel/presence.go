package channel

import (
	"container/list"
	"sync"
	"time"

	"github.com/vibeidle/morning-plugin-telegram/internal/contract"
)

const defaultPresenceCacheCapacity = 5000

type presenceEntry struct {
	userID   string
	presence contract.UserPresence
}

// presenceCache is a thread-safe bounded LRU holding pure in-memory Telegram user presence
// (SPEC v2 §2.4: max 5000 entries, ZERO SQLite writes, ZERO host events).
type presenceCache struct {
	mu       sync.Mutex
	capacity int
	ll       *list.List
	items    map[string]*list.Element
}

func newPresenceCache(capacity int) *presenceCache {
	if capacity <= 0 {
		capacity = defaultPresenceCacheCapacity
	}
	return &presenceCache{
		capacity: capacity,
		ll:       list.New(),
		items:    make(map[string]*list.Element, min(capacity, 256)),
	}
}

// Set inserts or updates a user's in-memory presence, evicting the least-recently-used entry if over capacity.
func (c *presenceCache) Set(userID string, p contract.UserPresence) {
	if c == nil || userID == "" || p.Kind == "" || p.Kind == "unknown" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if elem, ok := c.items[userID]; ok {
		elem.Value.(*presenceEntry).presence = p
		c.ll.MoveToFront(elem)
		return
	}
	elem := c.ll.PushFront(&presenceEntry{userID: userID, presence: p})
	c.items[userID] = elem
	for c.ll.Len() > c.capacity {
		oldest := c.ll.Back()
		if oldest == nil {
			break
		}
		c.ll.Remove(oldest)
		delete(c.items, oldest.Value.(*presenceEntry).userID)
	}
}

// Get retrieves a user's presence at the given wall-clock time.
// If kind == "online" and now >= expiresAt, dynamically returns kind == "offline" with lastSeenAt == expiresAt.
func (c *presenceCache) Get(userID string, now time.Time) (contract.UserPresence, bool) {
	if c == nil || userID == "" {
		return contract.UserPresence{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	elem, ok := c.items[userID]
	if !ok {
		return contract.UserPresence{}, false
	}
	c.ll.MoveToFront(elem)
	p := elem.Value.(*presenceEntry).presence
	if p.Kind == "online" && p.ExpiresAt != "" {
		if exp, err := time.Parse(time.RFC3339, p.ExpiresAt); err == nil && !now.Before(exp) {
			return contract.UserPresence{
				Kind:       "offline",
				LastSeenAt: p.ExpiresAt,
			}, true
		}
	}
	return p, true
}

// Len returns the current number of cached presence entries.
func (c *presenceCache) Len() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.ll.Len()
}
