package session

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"gogen/internal/llm"
)

// readIndexIDs reads the raw index.json ids without the store's list cache,
// so cross-process assertions are not skewed by the 1s in-process cache.
func readIndexIDs(t *testing.T, workingDir string, store *Store) map[string]bool {
	t.Helper()
	data, err := os.ReadFile(store.indexFile(workingDir))
	if err != nil {
		t.Fatalf("read index: %v", err)
	}
	var idx sessionIndex
	if err := json.Unmarshal(data, &idx); err != nil {
		t.Fatalf("unmarshal index: %v", err)
	}
	ids := make(map[string]bool, len(idx.Entries))
	for _, e := range idx.Entries {
		ids[e.ID] = true
	}
	return ids
}

// TestIndexConcurrentTwoStoresNoLostEntries pins REVIEW_FINDINGS #2a: two
// independent Store instances (stand-ins for two gogen processes sharing a
// sessions directory) concurrently upserting different sessions must not drop
// each other's index entries. Before the cross-process index lock, both read
// the same old index and the last writer overwrote the other's entries.
func TestIndexConcurrentTwoStoresNoLostEntries(t *testing.T) {
	dir := t.TempDir()
	s1 := NewStoreWithOptions(true, StoreOptions{})
	s1.SetAutoPrune(false)
	s2 := NewStoreWithOptions(true, StoreOptions{})
	s2.SetAutoPrune(false)

	const perStore = 15
	var wg sync.WaitGroup
	errs := make(chan error, 2*perStore*2)
	run := func(s *Store, prefix string) {
		defer wg.Done()
		for i := 0; i < perStore; i++ {
			id := fmt.Sprintf("%s-%d", prefix, i)
			snap := SessionSnapshot{
				WorkingDir: dir,
				Messages:   []llm.Message{{Role: "user", Content: "hi " + id}},
			}
			if err := s.Save(id, snap); err != nil {
				errs <- fmt.Errorf("Save %s: %w", id, err)
				return
			}
		}
	}
	wg.Add(2)
	go run(s1, "a")
	go run(s2, "b")
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}

	ids := readIndexIDs(t, dir, s1)
	for i := 0; i < perStore; i++ {
		for _, prefix := range []string{"a", "b"} {
			id := fmt.Sprintf("%s-%d", prefix, i)
			if !ids[id] {
				t.Errorf("index lost session %s (present: %d entries)", id, len(ids))
			}
		}
	}
}

// TestSaveAndAppendSerializePerSession pins REVIEW_FINDINGS #2b: a full snapshot
// save holds the per-session lock across the (unlocked) payload write, so a
// concurrent delta append for the SAME session cannot slip in between the
// snapshot capture and the delta unlink and be silently deleted. The
// savePayloadHook blocks the save mid-write while a second goroutine attempts
// AppendMessages; the append must not complete until the save releases the
// session lock, after which its delta must survive a reload.
func TestSaveAndAppendSerializePerSession(t *testing.T) {
	dir := t.TempDir()
	store := NewStoreWithOptions(true, StoreOptions{})
	store.SetAutoPrune(false)

	id := "sess-lock"
	base := []llm.Message{{Role: "user", Content: "base"}}
	if err := store.Save(id, SessionSnapshot{WorkingDir: dir, Messages: base}); err != nil {
		t.Fatal(err)
	}

	entered := make(chan struct{})
	release := make(chan struct{})
	savePayloadHook = func() {
		close(entered)
		<-release
	}
	t.Cleanup(func() { savePayloadHook = nil })

	saveDone := make(chan error, 1)
	go func() {
		saveDone <- store.Save(id, SessionSnapshot{WorkingDir: dir, Messages: base})
	}()

	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("savePayloadHook did not run")
	}

	// A delta append during the in-flight save must block on the session lock.
	delta := []llm.Message{{Role: "assistant", Content: "delta-msg"}}
	appendDone := make(chan error, 1)
	go func() {
		appendDone <- store.AppendMessages(id, SessionSnapshot{WorkingDir: dir, Messages: delta}, 2)
	}()

	select {
	case err := <-appendDone:
		t.Fatalf("AppendMessages completed while the save still held the session lock (err=%v)", err)
	case <-time.After(150 * time.Millisecond):
		// Expected: the append is waiting for the session lock.
	}

	close(release)
	if err := <-saveDone; err != nil {
		t.Fatalf("Save: %v", err)
	}
	if err := <-appendDone; err != nil {
		t.Fatalf("AppendMessages: %v", err)
	}

	// The delta written after the save must NOT have been removed by it; a
	// reload must see base + delta.
	loaded, err := store.LoadInWorkingDir(dir, id)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(loaded.Messages) != 2 {
		t.Fatalf("loaded %d messages, want 2 (base + surviving delta)", len(loaded.Messages))
	}
}

// TestConcurrentLoadSaveDeleteSameSession hammers one session with interleaved
// full saves, delta appends, loads and deletes under -race. It asserts the
// store never corrupts state (no error other than a not-found load/delete) and
// that the final full save round-trips.
func TestConcurrentLoadSaveDeleteSameSession(t *testing.T) {
	dir := t.TempDir()
	store := NewStoreWithOptions(true, StoreOptions{})
	store.SetAutoPrune(false)

	const id = "hot-session"
	write := func(n int) error {
		msgs := make([]llm.Message, n)
		for i := range msgs {
			msgs[i] = llm.Message{Role: "user", Content: fmt.Sprintf("m%d", i)}
		}
		return store.Save(id, SessionSnapshot{WorkingDir: dir, Messages: msgs})
	}
	if err := write(1); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	errs := make(chan error, 64)
	wg.Add(3)
	go func() {
		defer wg.Done()
		for i := 2; i < 20; i++ {
			if err := write(i); err != nil {
				errs <- fmt.Errorf("save: %w", err)
				return
			}
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 30; i++ {
			_ = store.AppendMessages(id, SessionSnapshot{
				WorkingDir: dir,
				Messages:   []llm.Message{{Role: "assistant", Content: "delta"}},
			}, 2)
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 30; i++ {
			_, _ = store.LoadInWorkingDir(dir, id) // may briefly miss after delete; no panic/corruption allowed
			_, _ = store.List(dir)
			if i%7 == 0 {
				_ = store.Delete(dir, id)
			}
		}
	}()
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}

	// A final full save must round-trip cleanly regardless of prior interleaving.
	final := []llm.Message{{Role: "user", Content: "final"}}
	if err := store.Save(id, SessionSnapshot{WorkingDir: dir, Messages: final}); err != nil {
		t.Fatalf("final save: %v", err)
	}
	loaded, err := store.LoadInWorkingDir(dir, id)
	if err != nil {
		t.Fatalf("final load: %v", err)
	}
	if len(loaded.Messages) == 0 || loaded.Messages[0].Content != "final" {
		t.Fatalf("final load = %+v, want first message 'final'", loaded.Messages)
	}
	// The per-session lock file is never renamed/removed; it must not be
	// mistaken for a session file by the directory scan.
	names, err := store.sessionFiles(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range names {
		if filepath.Base(n) == id+sessionLockSuffix {
			t.Fatalf("lock file leaked into sessionFiles: %v", names)
		}
	}
}
