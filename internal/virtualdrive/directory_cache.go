package virtualdrive

import (
	"context"
	"errors"
	"time"

	"github.com/NithishKumar2772/TBox-Drive/internal/core/cache"
	"github.com/NithishKumar2772/TBox-Drive/internal/core/provider"
)

const (
	defaultDirectoryCacheCapacity       = 128
	defaultDirectoryCacheBytes          = 32 << 20
	defaultDirectoryCacheTTL             = 5 * time.Second
	defaultDirectoryLoadConcurrency     = 8
	estimatedDirectoryFileOverhead      = 128
)

var errDirectorySnapshotInvalidated = errors.New("virtual drive: directory snapshot invalidated")

// directoryListCache bounds retained directory metadata and coalesces
// simultaneous loads for the same remote directory. Mutations detach active
// loads before clearing cached snapshots so stale responses cannot be published.
type directoryListCache struct {
	entries *cache.LRU[string, []provider.File]
	loads   *cache.Coalescer[string, []provider.File]
}

func newDirectoryListCache(capacity, maxBytes int, ttl time.Duration, now func() time.Time) *directoryListCache {
	return &directoryListCache{
		entries: cache.NewLRU[string, []provider.File](cache.LRUConfig[[]provider.File]{
			Capacity:  capacity,
			MaxWeight: maxBytes,
			TTL:       ttl,
			Now:       now,
			Weight: func(files []provider.File) int {
				weight := 0
				maxInt := int(^uint(0) >> 1)
				for _, file := range files {
					size := estimatedDirectoryFileOverhead + len(file.ID) + len(file.Name) + len(file.Path) + len(file.ETag)
					if size > maxInt-weight {
						return maxBytes + 1
					}
					weight += size
				}
				return weight
			},
			Clone: func(files []provider.File) []provider.File {
				return append([]provider.File(nil), files...)
			},
		}),
		loads: cache.NewCoalescer[string, []provider.File](defaultDirectoryLoadConcurrency),
	}
}

// getOrLoad returns a caller-owned snapshot. Concurrent requests for the same
// directory share one remote listing. Each caller may cancel independently;
// the shared load is canceled when its last waiter leaves.
func (c *directoryListCache) getOrLoad(
	ctx context.Context,
	key string,
	loader func(context.Context) ([]provider.File, error),
) ([]provider.File, error) {
	if ctx == nil {
		return nil, cache.ErrNilContext
	}
	if loader == nil {
		return nil, errors.New("virtual drive: directory loader is required")
	}
	if c == nil {
		return loader(ctx)
	}
	for {
		files, err := c.loads.Load(
			ctx,
			context.WithoutCancel(ctx),
			key,
			func() ([]provider.File, bool) {
				return c.entries.Get(key)
			},
			loader,
			func(value []provider.File) {
				c.entries.Put(key, value)
			},
		)
		if errors.Is(err, errDirectorySnapshotInvalidated) {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, ctxErr
			}
			continue
		}
		if err != nil {
			return nil, err
		}
		return append([]provider.File(nil), files...), nil
	}
}

// invalidateAll cancels in-flight snapshot loads and clears the LRU as one
// operation. A completion from an older load cannot overwrite fresh state.
func (c *directoryListCache) invalidateAll() {
	if c == nil {
		return
	}
	c.loads.InvalidateAll(errDirectorySnapshotInvalidated, c.entries.Clear)
}

func (c *directoryListCache) close() {
	if c == nil {
		return
	}
	c.loads.Close(context.Canceled)
	c.entries.Clear()
}

func (c *directoryListCache) len() int {
	if c == nil {
		return 0
	}
	return c.entries.Len()
}
