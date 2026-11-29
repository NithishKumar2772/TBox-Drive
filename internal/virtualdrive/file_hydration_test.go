package virtualdrive

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	corecache "github.com/NithishKumar2772/TBox-Drive/internal/core/cache"
)

func TestFileHydrationCacheCloseRejectsNewLoads(t *testing.T) {
	cache := newFileHydrationCache(1)
	cache.close()
	var called atomic.Int32
	_, err := cache.getOrLoad(context.Background(), "after-close", nil, func(context.Context) (string, error) {
		called.Add(1)
		return "unexpected", nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("getOrLoad() after close error = %v, want context.Canceled", err)
	}
	if got := called.Load(); got != 0 {
		t.Fatalf("loader calls after close = %d, want 0", got)
	}
}

func TestFileHydrationCacheCoalescesDownloadsAndKeepsRemainingWaiter(t *testing.T) {
	cache := newFileHydrationCache(2)
	started := make(chan struct{})
	release := make(chan struct{})
	ctx1, cancel1 := context.WithCancel(context.Background())
	var calls atomic.Int32
	loader := func(ctx context.Context) (string, error) {
		calls.Add(1)
		close(started)
		select {
		case <-release:
			return "cache/file-1", nil
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}

	first := make(chan error, 1)
	go func() {
		_, err := cache.getOrLoad(ctx1, "file-version-1", func() (string, bool) {
			return "", false
		}, loader)
		first <- err
	}()
	waitFileHydrationSignal(t, started, "first download")

	second := make(chan string, 1)
	secondErr := make(chan error, 1)
	go func() {
		value, err := cache.getOrLoad(context.Background(), "file-version-1", func() (string, bool) {
			return "", false
		}, loader)
		second <- value
		secondErr <- err
	}()
	waitFileHydrationCondition(t, func() bool {
		return cache.loads.Waiters("file-version-1") == 2
	}, "second file hydration waiter")

	cancel1()
	if err := waitFileHydrationError(t, first); !errors.Is(err, context.Canceled) {
		t.Fatalf("first waiter error = %v, want context.Canceled", err)
	}
	close(release)
	value := waitFileHydrationValue(t, second)
	if err := waitFileHydrationError(t, secondErr); err != nil {
		t.Fatalf("remaining waiter error = %v", err)
	}
	if value != "cache/file-1" {
		t.Fatalf("remaining waiter path = %q, want cache/file-1", value)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("download calls = %d, want one shared request", got)
	}
}

func TestFileHydrationCacheUsesDiskLookupAfterLoadCompletes(t *testing.T) {
	cache := newFileHydrationCache(1)
	downloaded := false
	lookup := func() (string, bool) {
		if downloaded {
			return "cache/file-2", true
		}
		return "", false
	}
	loader := func(context.Context) (string, error) {
		downloaded = true
		return "cache/file-2", nil
	}
	first, err := cache.getOrLoad(context.Background(), "file-version-2", lookup, loader)
	if err != nil || first != "cache/file-2" {
		t.Fatalf("first hydration = %q, %v", first, err)
	}
	second, err := cache.getOrLoad(context.Background(), "file-version-2", lookup, func(context.Context) (string, error) {
		t.Fatal("disk cache hit should not start another download")
		return "", nil
	})
	if err != nil || second != "cache/file-2" {
		t.Fatalf("disk cache hit = %q, %v", second, err)
	}
}

func TestFileHydrationCacheValidatesInputs(t *testing.T) {
	cache := newFileHydrationCache(1)
	if _, err := cache.getOrLoad(nil, "key", nil, func(context.Context) (string, error) {
		return "unexpected", nil
	}); !errors.Is(err, corecache.ErrNilContext) {
		t.Fatalf("nil context error = %v, want ErrNilContext", err)
	}
	if _, err := cache.getOrLoad(context.Background(), "key", nil, nil); err == nil {
		t.Fatal("nil loader was accepted")
	}
}

func waitFileHydrationSignal(t *testing.T, signal <-chan struct{}, description string) {
	t.Helper()
	select {
	case <-signal:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for %s", description)
	}
}

func waitFileHydrationError(t *testing.T, results <-chan error) error {
	t.Helper()
	select {
	case err := <-results:
		return err
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for file hydration result")
		return nil
	}
}

func waitFileHydrationValue(t *testing.T, results <-chan string) string {
	t.Helper()
	select {
	case value := <-results:
		return value
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for hydrated file path")
		return ""
	}
}

func waitFileHydrationCondition(t *testing.T, condition func() bool, description string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", description)
		}
		time.Sleep(time.Millisecond)
	}
}
