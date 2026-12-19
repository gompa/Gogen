package codeindex

import (
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestIndexCloseStopsProgress pins REVIEW_FINDINGS #6b: Close stops the
// progress delivery goroutine and waits for it, drops the callback, and makes
// later progress updates a safe no-op so a discarded index is collectable.
func TestIndexCloseStopsProgress(t *testing.T) {
	ix := Open(t.TempDir())
	var calls atomic.Int32
	ix.SetProgress(func(Progress) { calls.Add(1) })
	ix.setProgress(Progress{Phase: PhaseWalking})
	deadline := time.Now().Add(2 * time.Second)
	for calls.Load() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("progress callback never fired")
		}
		time.Sleep(5 * time.Millisecond)
	}
	done := ix.progressDone
	ix.Close()
	select {
	case <-done:
	default:
		t.Fatal("Close returned without waiting for the delivery goroutine to exit")
	}

	// Further updates after Close must not panic or fire the (dropped) callback.
	before := calls.Load()
	ix.setProgress(Progress{Phase: PhaseIdle})
	ix.setProgress(Progress{Phase: PhaseEmbedding})
	time.Sleep(50 * time.Millisecond)
	if calls.Load() != before {
		t.Fatal("progress callback fired after Close")
	}
	// Close is idempotent, and a never-started index closes cleanly too.
	ix.Close()
	Open(t.TempDir()).Close()
}

// TestIndexCloseConcurrentWithKick hammers Close against concurrent progress
// enqueues under -race: a send on the closed channel would panic, so this pins
// that the close is guarded.
func TestIndexCloseConcurrentWithKick(t *testing.T) {
	ix := Open(t.TempDir())
	ix.SetProgress(func(Progress) {})
	var wg sync.WaitGroup
	stop := make(chan struct{})
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(base int) {
			defer wg.Done()
			for seq := 0; ; seq++ {
				select {
				case <-stop:
					return
				default:
					ix.kickProgress(Progress{Seq: uint64(base + seq), Phase: PhaseEmbedding})
				}
			}
		}(i * 100000)
	}
	time.Sleep(20 * time.Millisecond)
	ix.Close()
	close(stop)
	wg.Wait()
}

// TestStreamedGenerationRoundTrips pins REVIEW_FINDINGS #6a's streaming I/O:
// publish writes chunks and vectors incrementally and load reads them back
// identically; a vectors file of the wrong size is rejected.
func TestStreamedGenerationRoundTrips(t *testing.T) {
	root := filepath.Join(t.TempDir(), ".gogen", "index")
	const rows, dim = 64, 8
	chunks := make([]diskChunk, rows)
	vectors := make([][]float32, rows)
	for i := 0; i < rows; i++ {
		chunks[i] = diskChunk{Path: "f.go", Start: i, End: i + 1, Hash: "h"}
		vectors[i] = make([]float32, dim)
		for j := 0; j < dim; j++ {
			vectors[i][j] = float32(i*dim + j)
		}
	}
	meta := metaFile{Model: "m", Dimension: dim, Files: 1, Chunks: rows}
	if err := publish(root, meta, chunks, vectors); err != nil {
		t.Fatalf("publish: %v", err)
	}
	st, ok := loadStored(root)
	if !ok {
		t.Fatal("loadStored failed after a streamed publish")
	}
	if len(st.Chunks) != rows || len(st.Vectors) != rows {
		t.Fatalf("round-trip sizes = %d chunks / %d vectors, want %d", len(st.Chunks), len(st.Vectors), rows)
	}
	for i := 0; i < rows; i++ {
		for j := 0; j < dim; j++ {
			if want := float32(i*dim + j); st.Vectors[i][j] != want {
				t.Fatalf("vector[%d][%d] = %v, want %v", i, j, st.Vectors[i][j], want)
			}
		}
	}

	// A vectors file whose size does not match rows*dim*4 is rejected.
	vecPath := filepath.Join(root, st.Meta.VectorsFile)
	if err := os.WriteFile(vecPath, make([]byte, rows*dim*4-4), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, ok := loadStored(root); ok {
		t.Fatal("loadStored accepted a short vectors file")
	}
}
