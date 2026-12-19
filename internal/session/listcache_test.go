package session

import (
	"fmt"
	"testing"

	"gogen/internal/llm"
)

// TestListCacheNotAliasedByCaller pins the list-cache aliasing fix: the cold
// List path used to cache and return the same slice, so a caller mutating its
// result corrupted the cached listing for the TTL window. A later cached List
// must still see the original data.
func TestListCacheNotAliasedByCaller(t *testing.T) {
	dir := t.TempDir()
	store := NewStoreWithOptions(true, StoreOptions{})
	store.SetAutoPrune(false)
	if err := store.Save("s1", SessionSnapshot{
		WorkingDir: dir,
		Label:      "original",
		Messages:   []llm.Message{{Role: "user", Content: "hi"}},
	}); err != nil {
		t.Fatal(err)
	}

	first, err := store.List(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(first) != 1 {
		t.Fatalf("first list len = %d, want 1", len(first))
	}
	if first[0].Label != "original" {
		t.Fatalf("first label = %q, want original", first[0].Label)
	}
	// Mutate the returned slice — this must not touch the cached copy.
	first[0].Label = "MUTATED"

	second, err := store.List(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(second) != 1 || second[0].Label != "original" {
		t.Fatalf("cached list was mutated by the caller: %+v", second)
	}
}

// TestListCacheHardCap pins the hard-bound fix: more than listCacheSweepThreshold
// fresh entries must not accumulate in the cache.
func TestListCacheHardCap(t *testing.T) {
	listCacheMu.Lock()
	saved := listCache
	listCache = make(map[string]listCacheEntry)
	listCacheMu.Unlock()
	t.Cleanup(func() {
		listCacheMu.Lock()
		listCache = saved
		listCacheMu.Unlock()
	})

	for i := 0; i < listCacheSweepThreshold*3; i++ {
		cacheList(fmt.Sprintf("dir-%d", i), []SessionInfo{{ID: "x"}})
	}
	listCacheMu.RLock()
	n := len(listCache)
	listCacheMu.RUnlock()
	if n > listCacheSweepThreshold {
		t.Fatalf("list cache holds %d entries, want <= %d", n, listCacheSweepThreshold)
	}
}
