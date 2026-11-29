package virtualdrive

import (
	"sync"
	"time"

	"github.com/NithishKumar2772/TBox-Drive/internal/core/cache"
	"github.com/NithishKumar2772/TBox-Drive/internal/core/provider"
)

const (
	defaultDirectoryCacheCapacity = 128
	defaultDirectoryCacheEntries  = 20000
	defaultDirectoryCacheTTL      = 5 * time.Second
)

// directoryListCache bounds both the number of cached folders and the number
// of retained file entries. A generation prevents a list request that began
// before a cloud mutation from repopulating the cache with stale contents.
type directoryListCache struct {
	mu      sync.Mutex
	entries *cache.LRU[string, []provider.File]
	epoch   uint64
}

func newDirectoryListCache(capacity, maxEntries int, ttl time.Duration, now func() time.Time) *directoryListCache {
	return &directoryListCache{
		entries: cache.NewLRU[string, []provider.File](cache.LRUConfig[[]provider.File]{
			Capacity:  capacity,
			MaxWeight: maxEntries,
			TTL:       ttl,
			Now:       now,
			Weight:    func(files []provider.File) int { return len(files) },
			Clone: func(files []provider.File) []provider.File {
				return append([]provider.File(nil), files...)
			},
		}),
	}
}

// get returns a snapshot and the cache generation observed atomically.
func (c *directoryListCache) get(key string) (uint64, []provider.File, bool) {
	if c == nil {
		return 0, nil, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	files, found := c.entries.Get(key)
	return c.epoch, files, found
}

// put stores a snapshot only when no mutation has invalidated the generation
// observed by the corresponding remote listing request.
func (c *directoryListCache) put(key string, files []provider.File, observedEpoch uint64) bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.epoch != observedEpoch {
		return false
	}
	return c.entries.Put(key, files)
}

// invalidateAll clears all snapshots and detaches in-flight listing results
// from the old generation. It is deliberately global because moving/deleting
// a folder can make every cached descendant path stale.
func (c *directoryListCache) invalidateAll() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.epoch++
	c.entries.Clear()
	c.mu.Unlock()
}

func (c *directoryListCache) len() int {
	if c == nil {
		return 0
	}
	return c.entries.Len()
}
