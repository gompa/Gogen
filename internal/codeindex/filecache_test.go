package codeindex

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// ageFile moves a file's mtime into the past, so its cache entry is past the
// racy window (see fileCacheRacyWindow) on the next refresh. A freshly
// written file is deliberately NOT reusable.
func ageFile(t *testing.T, path string) {
	t.Helper()
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
}

// countRefreshReads runs fn with the testRefreshRead hook installed and
// reports which files refresh read (and chunked) from disk.
func countRefreshReads(t *testing.T, fn func()) []string {
	t.Helper()
	var reads []string
	testRefreshRead = func(rel string) { reads = append(reads, rel) }
	defer func() { testRefreshRead = nil }()
	fn()
	return reads
}

// TestFileCacheSkipsUnchangedFiles: an unchanged tree must not be read or
// re-parsed on the next search. Only the file that actually changed is read.
func TestFileCacheSkipsUnchangedFiles(t *testing.T) {
	dir := t.TempDir()
	a := filepath.Join(dir, "a.go")
	b := filepath.Join(dir, "b.go")
	writeTree(t, a, "alpha\n")
	writeTree(t, b, "bravo\n")
	ageFile(t, a)
	ageFile(t, b)

	emb := &fakeEmb{vec: unitVec}
	ix := Open(dir)
	id := Identity{Model: "m", ChunkLines: 40, ChunkOverlap: 5}
	ctx := context.Background()
	if err := ix.Rebuild(ctx, emb, id); err != nil {
		t.Fatal(err)
	}
	// The rebuild recorded both files; nothing is re-read on the next search.
	reads := countRefreshReads(t, func() {
		if _, err := ix.Search(ctx, emb, id, "q", ""); err != nil {
			t.Fatal(err)
		}
	})
	if len(reads) != 0 {
		t.Fatalf("unchanged tree was re-read: %v", reads)
	}
	// Touch one file with new content: only that file is read again, and the
	// new content is what the refresh sees.
	writeTree(t, a, "charlie\n")
	ageFile(t, a)
	reads = countRefreshReads(t, func() {
		if _, err := ix.Search(ctx, emb, id, "q", ""); err != nil {
			t.Fatal(err)
		}
	})
	if len(reads) != 1 || reads[0] != "a.go" {
		t.Fatalf("reads = %v, want [a.go]", reads)
	}
	if emb.countContaining("charlie") == 0 {
		t.Fatal("changed file was not re-embedded")
	}
	// A second search over the now-current tree reads nothing again.
	if reads := countRefreshReads(t, func() {
		if _, err := ix.Search(ctx, emb, id, "q", ""); err != nil {
			t.Fatal(err)
		}
	}); len(reads) != 0 {
		t.Fatalf("re-read after the change settled: %v", reads)
	}
}

// TestFileCacheRereadsFreshlyWrittenFile: a file whose mtime is too close to
// the moment the entry was recorded is not trusted (racy-git). It is re-read
// until its mtime is old enough.
func TestFileCacheRereadsFreshlyWrittenFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a.go")
	writeTree(t, path, "alpha\n") // mtime = now

	emb := &fakeEmb{vec: unitVec}
	ix := Open(dir)
	id := Identity{Model: "m", ChunkLines: 40, ChunkOverlap: 5}
	ctx := context.Background()
	if err := ix.Rebuild(ctx, emb, id); err != nil {
		t.Fatal(err)
	}
	// The entry was recorded milliseconds after the write, so it is inside
	// the racy window and must not stand for the file yet.
	if reads := countRefreshReads(t, func() {
		if _, err := ix.Search(ctx, emb, id, "q", ""); err != nil {
			t.Fatal(err)
		}
	}); len(reads) != 1 {
		t.Fatalf("fresh file was trusted: reads=%v", reads)
	}
	// Aging the file (and letting that refresh record it) makes it reusable.
	ageFile(t, path)
	if reads := countRefreshReads(t, func() {
		if _, err := ix.Search(ctx, emb, id, "q", ""); err != nil {
			t.Fatal(err)
		}
	}); len(reads) != 1 {
		t.Fatalf("stale entry was reused: reads=%v", reads)
	}
	if reads := countRefreshReads(t, func() {
		if _, err := ix.Search(ctx, emb, id, "q", ""); err != nil {
			t.Fatal(err)
		}
	}); len(reads) != 0 {
		t.Fatalf("aged file was re-read: %v", reads)
	}
}

// TestFileCacheHonorsIdentityChange: a different chunking identity drops the
// cache, because the recorded spans were computed with the old parameters.
func TestFileCacheHonorsIdentityChange(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a.go")
	writeTree(t, path, "alpha\n")
	ageFile(t, path)

	emb := &fakeEmb{vec: unitVec}
	ix := Open(dir)
	ctx := context.Background()
	first := Identity{Model: "m", ChunkLines: 40, ChunkOverlap: 5}
	if err := ix.Rebuild(ctx, emb, first); err != nil {
		t.Fatal(err)
	}
	other := Identity{Model: "m", ChunkLines: 20, ChunkOverlap: 0}
	if reads := countRefreshReads(t, func() {
		if _, err := ix.Search(ctx, emb, other, "q", ""); err != nil {
			t.Fatal(err)
		}
	}); len(reads) != 1 {
		t.Fatalf("chunking change reused the old spans: reads=%v", reads)
	}
	// Back to the first identity: the recorded spans are now the other
	// identity's, so the file is read once more rather than trusted.
	if reads := countRefreshReads(t, func() {
		if _, err := ix.Search(ctx, emb, first, "q", ""); err != nil {
			t.Fatal(err)
		}
	}); len(reads) != 1 {
		t.Fatalf("spans from another identity were reused: reads=%v", reads)
	}
}

// TestFileCacheHitRejectsMissingVector: the cache is only a shortcut. A chunk
// whose vector is not in the stored index must send the refresh back to the
// file, or the publish would fail with a missing embedding.
func TestFileCacheHitRejectsMissingVector(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a.go")
	writeTree(t, path, "alpha\n")
	ageFile(t, path)

	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	stat, ok := indexableStat(root, "a.go")
	if !ok {
		t.Fatal("a.go is not indexable")
	}
	entry := cachedFile{
		stat:   stat,
		at:     stat.modTime.Add(time.Hour),
		chunks: []diskChunk{{Path: "a.go", Start: 1, End: 1, Hash: chunkHash("alpha")}},
	}
	known := map[chunkKey][]float32{
		{Path: "a.go", Hash: chunkHash("alpha")}: {1, 0},
	}
	if _, ok := cachedFileHit(entry, root, "a.go", known); !ok {
		t.Fatal("matching stat and vector did not hit")
	}
	if _, ok := cachedFileHit(entry, root, "a.go", nil); ok {
		t.Fatal("hit with an empty index")
	}
	// A stat mismatch (content changed) misses.
	if err := os.WriteFile(path, []byte("alphax\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, ok := cachedFileHit(entry, root, "a.go", known); ok {
		t.Fatal("hit after the size changed")
	}
	// An entry inside the racy window misses even when the stat matches.
	entry.at = entry.stat.modTime
	if _, ok := cachedFileHit(entry, root, "a.go", known); ok {
		t.Fatal("hit inside the racy window")
	}
}

// TestFileCacheKeepsSearchResultsCurrent: the end-to-end property — a changed
// file is found by its new content, and the old content stops matching.
func TestFileCacheKeepsSearchResultsCurrent(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a.go")
	writeTree(t, path, "alpha\n")
	ageFile(t, path)

	// A vector that identifies the text, so the result set is observable.
	emb := &fakeEmb{vec: func(text string) []float32 {
		if strings.Contains(text, "needle") {
			return []float32{1, 0}
		}
		return []float32{0, 1}
	}}
	query := &fakeEmb{vec: func(string) []float32 { return []float32{1, 0} }}
	ix := Open(dir)
	id := Identity{Model: "m", ChunkLines: 40, ChunkOverlap: 5}
	ctx := context.Background()
	if err := ix.Rebuild(ctx, emb, id); err != nil {
		t.Fatal(err)
	}
	out, err := ix.Search(ctx, query, id, "q", "")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "a.go (score: 1.00)") {
		t.Fatalf("unexpected strong hit before the change: %s", out)
	}
	writeTree(t, path, "needle\n")
	ageFile(t, path)
	out, err = ix.Search(ctx, query, id, "q", "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "a.go (score: 1.00)") {
		t.Fatalf("changed file not re-scored: %s", out)
	}
}
