package codeindex

import (
	"os"
	"path/filepath"
	"time"
)

// fileCacheRacyWindow is how much older a file's mtime must be, relative to
// the moment its cache entry was recorded, before the entry may stand for the
// file. A write that lands inside the window can carry the same mtime on a
// coarse filesystem clock (FAT: 2 s, HFS+: 1 s), which would make the entry
// look current for content it never saw. Files inside the window are re-read
// instead: the racy-git rule.
const fileCacheRacyWindow = 2 * time.Second

// fileStat is the size and mtime of one file, the identity a cached chunk
// list is keyed by.
type fileStat struct {
	size    int64
	modTime time.Time
}

// cachedFile is one file's chunk boundaries as of the last refresh that read
// it (see Index.files). The chunk TEXT is deliberately not retained: an
// unchanged file only needs its span/hash list, because the vectors are
// already in the stored index.
type cachedFile struct {
	stat fileStat
	// at is when the entry was recorded, so reusable can refuse a file whose
	// mtime is too close to it (fileCacheRacyWindow).
	at     time.Time
	chunks []diskChunk
}

// reusable reports whether the recorded mtime is old enough that any later
// write must produce a different one on the file's clock.
func (c cachedFile) reusable() bool {
	return !c.stat.modTime.IsZero() && c.at.Sub(c.stat.modTime) >= fileCacheRacyWindow
}

// fileCacheKey normalizes the coarse Identity fields, so two identities that
// Identity.Same treats as equal produce the same key.
func fileCacheKey(id Identity) Identity {
	id.EmbedTokens = id.EmbedLimit()
	id.Boundaries = canonicalBoundaries(id.Boundaries)
	return id
}

// indexableStat reports the size and mtime of the file the walk would index
// under r, without reading it. A missing, non-regular or oversized file
// reports ok=false — the same filter readIndexable applies.
func indexableStat(r *os.Root, rel string) (fileStat, bool) {
	info, err := r.Lstat(filepath.FromSlash(rel))
	if err != nil || !info.Mode().IsRegular() || info.Size() > MaxFileBytes {
		return fileStat{}, false
	}
	return fileStat{size: info.Size(), modTime: info.ModTime()}, true
}

// cachedFileHit returns the chunk list recorded for rel when the file is
// still the one that was chunked (same size and mtime, past the racy window)
// and every chunk's vector is still in the stored index. ok is false on a
// miss, and the caller reads and chunks the file as usual.
//
// The vector check is what ties the cache to the index on disk: the cache is
// only an identity-and-stat-keyed shortcut, never a source of vectors. An
// index that moved (another process republished it with different chunking,
// or a fresh generation was installed) makes the check miss and the file is
// re-read.
func cachedFileHit(entry cachedFile, root *os.Root, rel string, known map[chunkKey][]float32) ([]diskChunk, bool) {
	if !entry.reusable() {
		return nil, false
	}
	stat, ok := indexableStat(root, rel)
	// Equal, not ==: a Time compared with == also compares its location
	// pointer, which a TZ change between the two calls would break (a false
	// miss is harmless, but there is no reason to have one).
	if !ok || stat.size != entry.stat.size || !stat.modTime.Equal(entry.stat.modTime) {
		return nil, false
	}
	for _, c := range entry.chunks {
		if v, found := known[chunkKey{Path: c.Path, Hash: c.Hash}]; !found || v == nil {
			return nil, false
		}
	}
	return entry.chunks, true
}
