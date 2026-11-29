package virtualdrive

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/NithishKumar2772/TBox-Drive/internal/core/provider"
)

func TestDirectoryListCacheCloseRejectsNewLoads(t *testing.T) {
	cache := newDirectoryListCache(2, 1<<20, time.Minute, nil)
	cache.close()
	var called atomic.Int32
	_, err := cache.getOrLoad(context.Background(), "/after-close", func(context.Context) ([]provider.File, error) {
		called.Add(1)
		return []provider.File{{ID: "unexpected"}}, nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("getOrLoad() after close error = %v, want context.Canceled", err)
	}
	if got := called.Load(); got != 0 {
		t.Fatalf("loader calls after close = %d, want 0", got)
	}
}

func TestDirectoryListCacheClonesSnapshotsAndExpires(t *testing.T) {
	now := time.Date(2026, time.November, 29, 10, 0, 0, 0, time.UTC)
	cache := newDirectoryListCache(2, 1<<20, time.Minute, func() time.Time { return now })
	source := []provider.File{{ID: "1", Name: "report.txt", Path: "/root/report.txt"}}
	var calls atomic.Int32
	loader := func(context.Context) ([]provider.File, error) {
		calls.Add(1)
		return source, nil
	}

	first, err := cache.getOrLoad(context.Background(), "/root", loader)
	if err != nil {
		t.Fatalf("first getOrLoad() error = %v", err)
	}
	first[0].Name = "mutated by caller"
	source[0].Name = "mutated by source"
	second, err := cache.getOrLoad(context.Background(), "/root", loader)
	if err != nil {
		t.Fatalf("second getOrLoad() error = %v", err)
	}
	if second[0].Name != "report.txt" {
		t.Fatalf("cached snapshot = %+v; want isolated original", second)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("loader calls before expiry = %d, want 1", got)
	}

	now = now.Add(time.Minute)
	if _, err := cache.getOrLoad(context.Background(), "/root", loader); err != nil {
		t.Fatalf("getOrLoad() after expiry error = %v", err)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("loader calls after expiry = %d, want 2", got)
	}
}

func TestDirectoryListCacheBoundsEstimatedBytes(t *testing.T) {
	cache := newDirectoryListCache(2, 400, time.Minute, nil)
	load := func(files []provider.File) func(context.Context) ([]provider.File, error) {
		return func(context.Context) ([]provider.File, error) { return files, nil }
	}
	if _, err := cache.getOrLoad(context.Background(), "/one", load([]provider.File{{ID: "1"}, {ID: "2"}})); err != nil {
		t.Fatal(err)
	}
	if _, err := cache.getOrLoad(context.Background(), "/two", load([]provider.File{{ID: "3"}, {ID: "4"}})); err != nil {
		t.Fatal(err)
	}
	if got := cache.len(); got != 1 {
		t.Fatalf("cache retained %d folders, want oldest weighted entry evicted leaving 1", got)
	}

	large := []provider.File{{ID: "large", Name: strings.Repeat("x", 500)}}
	if _, err := cache.getOrLoad(context.Background(), "/oversized", load(large)); err != nil {
		t.Fatal(err)
	}
	if got := cache.len(); got != 1 {
		t.Fatalf("oversized snapshot changed cached folder count to %d, want 1", got)
	}
}

func TestDirectoryListCacheCoalescesLoadsAndKeepsRemainingWaiters(t *testing.T) {
	cache := newDirectoryListCache(4, 1<<20, time.Minute, nil)
	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	loader := func(ctx context.Context) ([]provider.File, error) {
		calls.Add(1)
		close(started)
		select {
		case <-release:
			return []provider.File{{ID: "shared", Name: "directory-entry"}}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}

	ctx1, cancel1 := context.WithCancel(context.Background())
	first := make(chan error, 1)
	go func() {
		_, err := cache.getOrLoad(ctx1, "/shared", loader)
		first <- err
	}()
	waitDirectorySignal(t, started, "first directory listing")

	second := make(chan []provider.File, 1)
	secondErr := make(chan error, 1)
	go func() {
		files, err := cache.getOrLoad(context.Background(), "/shared", loader)
		second <- files
		secondErr <- err
	}()
	waitDirectoryCondition(t, func() bool { return cache.loads.Waiters("/shared") == 2 }, "second directory waiter")

	cancel1()
	if err := waitDirectoryError(t, first); !errors.Is(err, context.Canceled) {
		t.Fatalf("first waiter error = %v, want context.Canceled", err)
	}
	close(release)
	files := waitDirectoryFiles(t, second)
	if err := waitDirectoryError(t, secondErr); err != nil {
		t.Fatalf("remaining waiter error = %v", err)
	}
	if len(files) != 1 || files[0].ID != "shared" {
		t.Fatalf("remaining waiter files = %+v", files)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("remote listing calls = %d, want 1", got)
	}
}

func TestDirectoryListCacheInvalidationDetachesStaleLoad(t *testing.T) {
	cache := newDirectoryListCache(2, 1<<20, time.Minute, nil)
	started := make(chan struct{})
	releaseStale := make(chan struct{})
	staleCanceled := make(chan struct{})
	staleReturned := make(chan struct{})
	var calls atomic.Int32
	loader := func(ctx context.Context) ([]provider.File, error) {
		if calls.Add(1) == 1 {
			close(started)
			<-ctx.Done()
			close(staleCanceled)
			<-releaseStale
			close(staleReturned)
			return []provider.File{{ID: "stale"}}, nil
		}
		return []provider.File{{ID: "fresh"}}, nil
	}

	result := make(chan []provider.File, 1)
	resultErr := make(chan error, 1)
	go func() {
		files, err := cache.getOrLoad(context.Background(), "/dir", loader)
		result <- files
		resultErr <- err
	}()
	waitDirectorySignal(t, started, "stale directory listing")
	cache.invalidateAll()
	waitDirectorySignal(t, staleCanceled, "stale listing cancellation")

	files := waitDirectoryFiles(t, result)
	if err := waitDirectoryError(t, resultErr); err != nil {
		t.Fatalf("getOrLoad() after invalidation error = %v", err)
	}
	if len(files) != 1 || files[0].ID != "fresh" {
		t.Fatalf("getOrLoad() after invalidation = %+v, want fresh snapshot", files)
	}
	close(releaseStale)
	waitDirectorySignal(t, staleReturned, "stale listing completion")
	cached, err := cache.getOrLoad(context.Background(), "/dir", func(context.Context) ([]provider.File, error) {
		t.Fatal("fresh listing should have been cached")
		return nil, nil
	})
	if err != nil || len(cached) != 1 || cached[0].ID != "fresh" {
		t.Fatalf("cached snapshot after stale completion = %+v, %v", cached, err)
	}
}

func waitDirectorySignal(t *testing.T, signal <-chan struct{}, description string) {
	t.Helper()
	select {
	case <-signal:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for %s", description)
	}
}

func waitDirectoryError(t *testing.T, results <-chan error) error {
	t.Helper()
	select {
	case err := <-results:
		return err
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for directory result")
		return nil
	}
}

func waitDirectoryFiles(t *testing.T, results <-chan []provider.File) []provider.File {
	t.Helper()
	select {
	case files := <-results:
		return files
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for directory files")
		return nil
	}
}

func waitDirectoryCondition(t *testing.T, condition func() bool, description string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", description)
		}
		time.Sleep(time.Millisecond)
	}
}
