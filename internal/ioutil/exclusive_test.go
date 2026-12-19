package ioutil

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
)

// TestWriteFileExclusiveRefusesExisting pins REVIEW_FINDINGS #12's create-only
// contract: a second exclusive write to an existing path is refused and the
// original content is preserved.
func TestWriteFileExclusiveRefusesExisting(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a.txt")
	if err := WriteFileExclusive(path, []byte("first"), 0o644); err != nil {
		t.Fatalf("first write: %v", err)
	}
	if err := WriteFileExclusive(path, []byte("second"), 0o644); !errors.Is(err, ErrFileExists) {
		t.Fatalf("second write err = %v, want ErrFileExists", err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "first" {
		t.Fatalf("content = %q, want first (no overwrite)", got)
	}
}

// TestWriteFileExclusiveConcurrentCreator pins the atomic no-replace guarantee
// under concurrency: exactly one creator wins, the rest get ErrFileExists, and
// the file holds the winner's content.
func TestWriteFileExclusiveConcurrentCreator(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "race.txt")
	const n = 16
	var wg sync.WaitGroup
	var winners atomic.Int32
	winnerCh := make(chan string, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			content := fmt.Sprintf("writer-%d", i)
			err := WriteFileExclusive(path, []byte(content), 0o644)
			switch {
			case err == nil:
				winners.Add(1)
				winnerCh <- content
			case errors.Is(err, ErrFileExists):
				// expected for losers
			default:
				t.Errorf("writer %d: unexpected error: %v", i, err)
			}
		}(i)
	}
	wg.Wait()
	close(winnerCh)
	if got := winners.Load(); got != 1 {
		t.Fatalf("winners = %d, want exactly 1", got)
	}
	winner := <-winnerCh
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != winner {
		t.Fatalf("content = %q, want the winner %q", got, winner)
	}
}
