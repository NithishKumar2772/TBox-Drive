package virtualdrive

import (
	"strings"
	"testing"
	"time"

	"github.com/NithishKumar2772/TBox-Drive/internal/core/provider"
)

func TestDirectoryListCacheClonesSnapshotsAndExpires(t *testing.T) {
	now := time.Date(2026, time.November, 29, 10, 0, 0, 0, time.UTC)
	cache := newDirectoryListCache(2, 1<<20, time.Minute, func() time.Time { return now })
	files := []provider.File{{ID: "1", Name: "report.txt", Path: "/root/report.txt"}}
	epoch, _, found := cache.get("/root")
	if found {
		t.Fatal("unexpected initial cache hit")
	}
	if !cache.put("/root", files, epoch) {
		t.Fatal("fresh snapshot was not cached")
	}
	files[0].Name = "mutated by caller"
	_, got, found := cache.get("/root")
	if !found || got[0].Name != "report.txt" {
		t.Fatalf("cached snapshot = %+v, found %v; want isolated original", got, found)
	}
	got[0].Name = "mutated after lookup"
	_, again, found := cache.get("/root")
	if !found || again[0].Name != "report.txt" {
		t.Fatalf("second lookup = %+v, found %v; want isolated cached value", again, found)
	}
	now = now.Add(time.Minute)
	if _, _, found := cache.get("/root"); found {
		t.Fatal("expired directory snapshot remained cached")
	}
}

func TestDirectoryListCacheBoundsEstimatedBytesAndInvalidatesOldLoads(t *testing.T) {
	cache := newDirectoryListCache(2, 400, time.Minute, nil)
	epoch, _, _ := cache.get("/one")
	if !cache.put("/one", []provider.File{{ID: "1"}, {ID: "2"}}, epoch) {
		t.Fatal("first snapshot was not cached")
	}
	epoch, _, _ = cache.get("/two")
	if !cache.put("/two", []provider.File{{ID: "3"}, {ID: "4"}}, epoch) {
		t.Fatal("second snapshot was not cached")
	}
	if got := cache.len(); got != 1 {
		t.Fatalf("cache retained %d folders, want oldest weighted entry evicted leaving 1", got)
	}
	epoch, _, _ = cache.get("/oversized")
	if cache.put("/oversized", []provider.File{{ID: "large", Name: strings.Repeat("x", 500)}}, epoch) {
		t.Fatal("oversized listing was admitted")
	}
	epoch, _, _ = cache.get("/stale-load")
	cache.invalidateAll()
	if cache.put("/stale-load", []provider.File{{ID: "late"}}, epoch) {
		t.Fatal("pre-invalidation listing was allowed to repopulate cache")
	}
	if got := cache.len(); got != 0 {
		t.Fatalf("cache length after invalidation = %d, want 0", got)
	}
}
