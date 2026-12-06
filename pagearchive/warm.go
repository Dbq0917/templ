package pagearchive

import (
	"sync"
	"time"
)

// WarmEntry is a ready full page held in layer one after preheat or a request.
type WarmEntry struct {
	Key     string      `json:"key"`
	URL     string      `json:"url"`
	Title   string      `json:"title,omitempty"`
	Seq     uint64      `json:"seq"`
	ReadyAt time.Time   `json:"ready_at"`
	Source  ServeSource `json:"source"`
	HTML    string      `json:"html"`

	// Snapshot is the committed base record backing this warm entry. It is
	// not serialized because the public JSON view carries the page body.
	Snapshot *Snapshot `json:"-"`
}

// WarmCache is the in-memory hot part of layer one. Entries are indexed by
// canonical key and their keys are kept in the order pages became ready, which
// matches the arrival order used by the queue. The durable base layer remains
// the source of truth; the warm cache is a read-through accelerator that is
// safely rebuilt from the base after a cold start.
type WarmCache struct {
	mu      sync.RWMutex
	now     func() time.Time
	entries map[string]*WarmEntry
	order   []string
}

// NewWarmCache creates an empty warm cache.
func NewWarmCache() *WarmCache {
	return &WarmCache{
		now:     time.Now,
		entries: map[string]*WarmEntry{},
	}
}

// Get returns the warm entry for key.
func (c *WarmCache) Get(key string) (*WarmEntry, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	entry, ok := c.entries[key]
	if !ok {
		return nil, false
	}
	copyEntry := *entry
	return &copyEntry, true
}

// Put stores a committed snapshot as a warm entry. A key already present keeps
// its original ready position; its content and source are refreshed.
func (c *WarmCache) Put(snap *Snapshot, source ServeSource) *WarmEntry {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry := &WarmEntry{
		Key:      snap.Key,
		URL:      snap.URL,
		Title:    snap.Title,
		Seq:      snap.ArrivalSeq,
		ReadyAt:  c.now(),
		Source:   source,
		HTML:     snap.HTML,
		Snapshot: snap,
	}
	if _, exists := c.entries[snap.Key]; !exists {
		c.order = append(c.order, snap.Key)
	}
	c.entries[snap.Key] = entry
	copyEntry := *entry
	return &copyEntry
}

// Remove drops a warm entry (for example when the base layer evicts the page
// under its retention cap). It is a no-op when the key is absent.
func (c *WarmCache) Remove(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.entries[key]; !ok {
		return
	}
	delete(c.entries, key)
	filtered := c.order[:0]
	for _, orderedKey := range c.order {
		if orderedKey != key {
			filtered = append(filtered, orderedKey)
		}
	}
	c.order = filtered
}

// Order returns warm keys in the order they became ready (arrival order).
func (c *WarmCache) Order() []string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return append([]string(nil), c.order...)
}

// Len returns the number of warm entries.
func (c *WarmCache) Len() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return len(c.entries)
}

// Snapshot returns all warm entries in ready order.
func (c *WarmCache) Snapshot() []WarmEntry {
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := make([]WarmEntry, 0, len(c.order))
	for _, key := range c.order {
		if entry, ok := c.entries[key]; ok {
			out = append(out, *entry)
		}
	}
	return out
}
