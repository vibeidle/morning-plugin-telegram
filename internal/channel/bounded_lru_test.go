package channel

import (
	"fmt"
	"sync"
	"testing"
)

func TestBoundedLRUEvictionAndRecency(t *testing.T) {
	t.Parallel()

	cache := newBoundedLRU[string, int](3)
	cache.Set("a", 1)
	cache.Set("b", 2)
	cache.Set("c", 3)
	if got := cache.Len(); got != 3 {
		t.Fatalf("Len = %d, want 3", got)
	}

	// Touch "a" so "b" becomes least recently used.
	if v, ok := cache.Get("a"); !ok || v != 1 {
		t.Fatalf("Get(a) = (%d, %v), want (1, true)", v, ok)
	}

	// Inserting "d" must evict "b", keeping "a", "c", "d".
	cache.Set("d", 4)
	if got := cache.Len(); got != 3 {
		t.Fatalf("Len after eviction = %d, want 3", got)
	}
	if cache.Has("b") {
		t.Fatalf("expected LRU key 'b' to be evicted")
	}
	for _, k := range []string{"a", "c", "d"} {
		if !cache.Has(k) {
			t.Fatalf("expected key %q to remain in cache", k)
		}
	}

	// Updating existing key must not grow Len.
	cache.Set("a", 10)
	if v, ok := cache.Get("a"); !ok || v != 10 {
		t.Fatalf("updated Get(a) = (%d, %v), want (10, true)", v, ok)
	}
	if got := cache.Len(); got != 3 {
		t.Fatalf("Len after update = %d, want 3", got)
	}

	// Delete removes entry cleanly.
	cache.Delete("c")
	if cache.Has("c") || cache.Len() != 2 {
		t.Fatalf("Delete(c) failed: has=%v len=%d", cache.Has("c"), cache.Len())
	}
}

func TestBoundedLRUExceedsDefaultCapAndConcurrentSafe(t *testing.T) {
	t.Parallel()

	const capLimit = 64
	cache := newBoundedLRU[string, struct{}](capLimit)

	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				k := fmt.Sprintf("w%d:%d", worker, i)
				cache.Set(k, struct{}{})
				_ = cache.Has(k)
				_, _ = cache.Get(k)
			}
		}(g)
	}
	wg.Wait()

	if got := cache.Len(); got > capLimit {
		t.Fatalf("Len = %d, exceeds capacity %d", got, capLimit)
	}
	if got := cache.Len(); got != capLimit {
		t.Fatalf("Len = %d, want exactly %d after 800 inserts", got, capLimit)
	}
}
