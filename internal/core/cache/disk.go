// Package cache contains bounded in-memory and on-disk caches.
package cache

import (
	"container/heap"
	"container/list"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

var (
	// ErrDiskCacheDisabled means the configured budget does not permit caching.
	ErrDiskCacheDisabled = errors.New("thumbnail cache is disabled")
	// ErrDiskCacheEntryTooLarge means one value cannot fit within the cache budget.
	ErrDiskCacheEntryTooLarge = errors.New("thumbnail cache diskEntry exceeds budget")
	// ErrDiskCacheFull means existing files could not be evicted to reserve space.
	ErrDiskCacheFull = errors.New("thumbnail cache is full")
)

const (
	diskCacheFileSuffix = ".bin"
	diskCacheTempPrefix = ".tmp-"
	diskCacheDirMode    = 0o700
	diskCacheFileMode   = 0o600

	// The byte budget normally limits the cache first. The diskEntry cap also
	// bounds metadata for deployments containing millions of tiny files.
	defaultMaxDiskCacheEntries = 64 << 10
)

// DiskCache is a size-capped, on-disk store of generated thumbnails. Values are
// opaque bytes keyed by an arbitrary string; the caller is responsible for any
// encryption of the value before Put (encrypted drives store ciphertext here).
//
// Eviction is least-recently-used, approximated by an in-memory "last used"
// timestamp that is refreshed on every Get and Put. The index is built once by
// scanning the directory on first use, so the cache survives app restarts.
//
// All methods are safe for concurrent use. A nil *DiskCache is valid and behaves
// as a disabled cache (Get always misses, Put is a no-op), which lets the
// caller treat caching as optional.
type DiskCache struct {
	dir        string
	maxBytes   int64
	maxEntries int

	mu      sync.Mutex
	entries map[string]*list.Element
	lru     *list.List
	used    int64
	pending int64
	// Overflow files could not be deleted during startup trimming. Keep their
	// footprint without retaining an unbounded path index; new writes stay
	// disabled until Clear or a later restart can clean them up.
	overflowBytes   int64
	overflowEntries int
	inited          bool
	active          int
	cond            *sync.Cond

	// removeFile is replaceable in tests. Production always uses os.Remove.
	removeFile func(string) error
}

type diskEntry struct {
	name string
	size int64
	used time.Time
}

// NewDiskCache returns a disk cache rooted at dir, holding at most maxBytes of
// thumbnails. The directory is created lazily on first write.
func NewDiskCache(dir string, maxBytes int64) *DiskCache {
	c := &DiskCache{
		dir:        dir,
		maxBytes:   maxBytes,
		maxEntries: defaultMaxDiskCacheEntries,
		entries:    make(map[string]*list.Element),
		lru:        list.New(),
		removeFile: os.Remove,
	}
	c.cond = sync.NewCond(&c.mu)
	return c
}

// Get returns the cached bytes for key and refreshes its recency. The boolean
// is false on a miss (including a disabled cache or an diskEntry that vanished
// from disk underneath us).
func (c *DiskCache) Get(key string) ([]byte, bool) {
	return c.GetLimited(key, 64<<20)
}

// GetLimited bounds disk input before allocation, including files modified after
// the LRU index was built. Corrupt or oversized entries behave as a cache miss.
func (c *DiskCache) GetLimited(key string, limit int64) ([]byte, bool) {
	if c == nil || c.dir == "" || limit <= 0 || limit > 64<<20 {
		return nil, false
	}
	c.mu.Lock()
	c.ensureInitLocked()
	name, known := c.lookupNameLocked(key)
	c.mu.Unlock()
	if !known {
		return nil, false
	}

	path := filepath.Join(c.dir, name)
	file, err := os.Open(path)
	if err != nil {
		c.mu.Lock()
		c.forgetLocked(name)
		c.mu.Unlock()
		return nil, false
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || info.Size() <= 0 || info.Size() > limit {
		return nil, false
	}
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if int64(len(data)) > limit {
		return nil, false
	}
	if err != nil {
		c.mu.Lock()
		c.forgetLocked(name)
		c.mu.Unlock()
		return nil, false
	}

	now := time.Now()
	c.mu.Lock()
	c.touchLocked(name, now)
	c.mu.Unlock()
	_ = os.Chtimes(path, now, now)
	return data, true
}

// Has reports whether key is present and refreshes recency without reading the
// value. It is used by background schedulers that only need to avoid duplicate
// work; callers that need bytes should still use Get.
func (c *DiskCache) Has(key string) bool {
	if c == nil || c.dir == "" {
		return false
	}
	c.mu.Lock()
	c.ensureInitLocked()
	name, known := c.lookupNameLocked(key)
	if !known {
		c.mu.Unlock()
		return false
	}
	c.mu.Unlock()

	path := filepath.Join(c.dir, name)
	if _, err := os.Stat(path); err != nil {
		c.mu.Lock()
		c.forgetLocked(name)
		c.mu.Unlock()
		return false
	}
	now := time.Now()
	c.mu.Lock()
	c.touchLocked(name, now)
	c.mu.Unlock()
	_ = os.Chtimes(path, now, now)
	return true
}

// Put stores data under key, replacing any previous value, and evicts the
// least-recently-used entries until the cache is within its size budget.
// Empty data is a no-op. Disabled or oversized caches return a typed error;
// a failed Put leaves the cache consistent.
func (c *DiskCache) Put(key string, data []byte) error {
	if c == nil || c.dir == "" || len(data) == 0 {
		return nil
	}
	c.mu.Lock()
	if c.maxBytes <= 0 {
		c.mu.Unlock()
		return ErrDiskCacheDisabled
	}
	if int64(len(data)) > c.maxBytes {
		c.mu.Unlock()
		return ErrDiskCacheEntryTooLarge
	}
	// Build the index before publishing any temporary file. Otherwise the first
	// concurrent Put could classify another writer's live temp file as crash
	// residue and remove it before rename. Reserve the entire temporary file
	// while writing, so concurrent writers cannot exceed the disk budget.
	c.ensureInitLocked()
	if !c.reserveLocked(int64(len(data))) {
		c.mu.Unlock()
		return ErrDiskCacheFull
	}
	c.active++
	c.mu.Unlock()
	reserved := true
	defer func() {
		c.mu.Lock()
		if reserved {
			c.pending -= int64(len(data))
		}
		c.active--
		c.cond.Broadcast()
		c.mu.Unlock()
	}()
	name := diskCacheRelativeName(key)

	path := filepath.Join(c.dir, name)
	entryDir := filepath.Dir(path)
	if err := os.MkdirAll(entryDir, diskCacheDirMode); err != nil {
		return err
	}
	// Chmod after MkdirAll repairs directories created by older versions or a
	// process umask while retaining private cache contents.
	_ = os.Chmod(c.dir, diskCacheDirMode)
	_ = os.Chmod(filepath.Dir(entryDir), diskCacheDirMode)
	_ = os.Chmod(entryDir, diskCacheDirMode)

	tmp, err := os.CreateTemp(entryDir, diskCacheTempPrefix+"*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	if err := tmp.Chmod(diskCacheFileMode); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}

	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	_ = os.Chmod(path, diskCacheFileMode)

	now := time.Now()
	_ = os.Chtimes(path, now, now)

	c.mu.Lock()
	c.ensureInitLocked()
	// Rename consumed the temporary reservation. Count the published file only
	// once before deciding whether any other entries must be evicted.
	c.pending -= int64(len(data))
	reserved = false
	// Another Put for this key may have published after our rename. Account the
	// file that is actually on disk, rather than this caller's input length, so
	// concurrent same-key writes cannot drift the byte budget.
	info, statErr := os.Stat(path)
	if statErr != nil {
		c.forgetLocked(name)
		if os.IsNotExist(statErr) {
			c.mu.Unlock()
			return nil
		}
		c.mu.Unlock()
		return statErr
	}
	c.forgetLocked(name)
	legacy := diskCacheLegacyFileName(key)
	if legacy != name {
		c.removeLocked(legacy)
	}
	elem := c.lru.PushFront(diskEntry{name: name, size: info.Size(), used: now})
	c.entries[name] = elem
	c.used += info.Size()
	c.evictLocked()
	c.mu.Unlock()
	return nil
}

// Usage returns the indexed bytes, configured byte budget, and diskEntry count.
// It is safe while reads, writes, and clearing are in progress.
func (c *DiskCache) Usage() (used, maxBytes int64, entries int) {
	if c == nil {
		return 0, 0, 0
	}
	c.mu.Lock()
	c.ensureInitLocked()
	used = c.used + c.overflowBytes
	maxBytes = c.maxBytes
	entries = len(c.entries) + c.overflowEntries
	c.mu.Unlock()
	return used, maxBytes, entries
}

// Clear removes every cached thumbnail. It waits for active writers so files
// created before Clear cannot reappear after it returns.
func (c *DiskCache) Clear() error {
	if c == nil || c.dir == "" {
		return nil
	}
	c.mu.Lock()
	for c.active > 0 {
		c.cond.Wait()
	}
	err := os.RemoveAll(c.dir)
	c.entries = make(map[string]*list.Element)
	c.lru.Init()
	c.used = 0
	c.pending = 0
	c.overflowBytes = 0
	c.overflowEntries = 0
	c.inited = err == nil
	c.mu.Unlock()
	return err
}

// ensureInitLocked walks the sharded cache once to rebuild the bounded
// in-memory index. It also recognizes legacy flat entries so upgrades keep
// their warm cache. Stray temporary and zero-byte files are removed.
func (c *DiskCache) ensureInitLocked() {
	if c.inited {
		return
	}
	c.inited = true

	found := make(diskEntryHeap, 0, min(c.entryLimit(), 1024))
	var foundBytes int64
	err := filepath.WalkDir(c.dir, func(path string, de os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if de.IsDir() {
			_ = os.Chmod(path, diskCacheDirMode)
			return nil
		}
		if de.Type()&os.ModeSymlink != 0 {
			return nil
		}
		name := de.Name()
		if strings.HasPrefix(name, diskCacheTempPrefix) {
			_ = os.Remove(path)
			return nil
		}
		if !strings.HasSuffix(name, diskCacheFileSuffix) {
			return nil
		}
		info, err := de.Info()
		if err != nil {
			return nil
		}
		if info.Size() <= 0 {
			_ = os.Remove(path)
			return nil
		}
		relative, err := filepath.Rel(c.dir, path)
		if err != nil || relative == "." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
			return nil
		}
		candidate := diskEntry{name: relative, size: info.Size(), used: info.ModTime()}
		heap.Push(&found, candidate)
		foundBytes += candidate.size
		for len(found) > 1 && (len(found) > c.entryLimit() || foundBytes > c.maxBytes) {
			oldest := heap.Pop(&found).(diskEntry)
			if err := c.removeFile(filepath.Join(c.dir, oldest.name)); err != nil && !os.IsNotExist(err) {
				// An undeletable file still occupies disk. Track its aggregate
				// footprint without retaining every path from a failed cleanup.
				// That keeps startup metadata bounded and blocks admission until
				// Clear (or the next startup) can retry the cleanup.
				foundBytes -= oldest.size
				c.overflowBytes += oldest.size
				c.overflowEntries++
				continue
			}
			foundBytes -= oldest.size
		}
		return nil
	})
	if err != nil {
		return // a missing directory is an empty cache
	}
	// Most recently used first, so the LRU list is rebuilt newest to oldest.
	slices.SortFunc(found, func(a, b diskEntry) int {
		if order := b.used.Compare(a.used); order != 0 {
			return order
		}
		return strings.Compare(a.name, b.name)
	})
	for _, e := range found {
		elem := c.lru.PushBack(e)
		c.entries[e.name] = elem
		c.used += e.size
	}
	c.evictLocked()
}

// evictLocked removes least-recently-used entries until the cache fits its
// budget. Failed removals remain accounted for and are skipped so eviction
// makes progress where possible. Must hold c.mu.
func (c *DiskCache) evictLocked() bool {
	if c.overflowEntries > 0 {
		return false
	}
	for c.used+c.pending > c.maxBytes || len(c.entries) > c.entryLimit() {
		removed := false
		for elem := c.lru.Back(); elem != nil; elem = elem.Prev() {
			if c.removeLocked(elem.Value.(diskEntry).name) {
				removed = true
				break
			}
		}
		if !removed {
			return false
		}
	}
	return true
}

func (c *DiskCache) reserveLocked(size int64) bool {
	c.pending += size
	if c.evictLocked() {
		return true
	}
	c.pending -= size
	return false
}

func (c *DiskCache) entryLimit() int {
	if c.maxEntries < 1 {
		return 1
	}
	return c.maxEntries
}

func (c *DiskCache) removeLocked(name string) bool {
	if _, ok := c.entries[name]; !ok {
		return true
	}
	if err := c.removeFile(filepath.Join(c.dir, name)); err != nil && !os.IsNotExist(err) {
		return false
	}
	c.forgetLocked(name)
	// Best-effort cleanup prevents empty hash directories from accumulating.
	parent := filepath.Dir(filepath.Join(c.dir, name))
	if parent != c.dir {
		_ = c.removeFile(parent)
		grandparent := filepath.Dir(parent)
		if grandparent != c.dir {
			_ = c.removeFile(grandparent)
		}
	}
	return true
}

func (c *DiskCache) forgetLocked(name string) {
	if elem, ok := c.entries[name]; ok {
		e := elem.Value.(diskEntry)
		c.used -= e.size
		c.lru.Remove(elem)
		delete(c.entries, name)
	}
}

func (c *DiskCache) touchLocked(name string, now time.Time) {
	elem, ok := c.entries[name]
	if !ok {
		return
	}
	e := elem.Value.(diskEntry)
	e.used = now
	elem.Value = e
	c.lru.MoveToFront(elem)
}

func (c *DiskCache) lookupNameLocked(key string) (string, bool) {
	name := diskCacheRelativeName(key)
	if _, ok := c.entries[name]; ok {
		return name, true
	}
	legacy := diskCacheLegacyFileName(key)
	_, ok := c.entries[legacy]
	return legacy, ok
}

// diskCacheRelativeName maps arbitrary key bytes to a deterministic, collision-
// resistant two-level path. No caller-controlled path component reaches disk.
func diskCacheRelativeName(key string) string {
	digest := sha256.Sum256([]byte(key))
	encoded := hex.EncodeToString(digest[:])
	return filepath.Join(encoded[:2], encoded[2:4], encoded+diskCacheFileSuffix)
}

// diskCacheLegacyFileName supports caches created before hash sharding. New writes never
// use this lossy mapping, and Put removes a matching legacy diskEntry.
func diskCacheLegacyFileName(key string) string {
	var b strings.Builder
	b.Grow(len(key) + len(diskCacheFileSuffix))
	for _, r := range key {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	b.WriteString(diskCacheFileSuffix)
	return b.String()
}

type diskEntryHeap []diskEntry

func (h diskEntryHeap) Len() int { return len(h) }
func (h diskEntryHeap) Less(i, j int) bool {
	if h[i].used.Equal(h[j].used) {
		return h[i].name > h[j].name
	}
	return h[i].used.Before(h[j].used)
}
func (h diskEntryHeap) Swap(i, j int)   { h[i], h[j] = h[j], h[i] }
func (h *diskEntryHeap) Push(value any) { *h = append(*h, value.(diskEntry)) }
func (h *diskEntryHeap) Pop() any {
	old := *h
	last := len(old) - 1
	value := old[last]
	*h = old[:last]
	return value
}
