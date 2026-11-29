package virtualdrive

import (
	"context"
	"errors"

	"github.com/NithishKumar2772/TBox-Drive/internal/core/cache"
)

const defaultFileHydrationConcurrency = 4

// fileHydrationCache coalesces in-flight downloads without retaining a mutex
// for every file ever opened. Completed files remain in the disk cache and are
// checked by lookup before a new remote request is started.
type fileHydrationCache struct {
	loads *cache.Coalescer[string, string]
}

func newFileHydrationCache(maxConcurrent int) *fileHydrationCache {
	return &fileHydrationCache{
		loads: cache.NewCoalescer[string, string](maxConcurrent),
	}
}

func (c *fileHydrationCache) close() {
	if c == nil || c.loads == nil {
		return
	}
	c.loads.Close(context.Canceled)
}

func (c *fileHydrationCache) getOrLoad(
	ctx context.Context,
	key string,
	lookup func() (string, bool),
	loader func(context.Context) (string, error),
) (string, error) {
	if ctx == nil {
		return "", cache.ErrNilContext
	}
	if loader == nil {
		return "", errors.New("virtual drive: file hydration loader is required")
	}
	if c == nil {
		return loader(ctx)
	}
	return c.loads.Load(
		ctx,
		context.WithoutCancel(ctx),
		key,
		lookup,
		loader,
		nil,
	)
}
