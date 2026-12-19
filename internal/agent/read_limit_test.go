package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestReadFileRawBytesLimit pins REVIEW_FINDINGS #8's bounded read: a file at
// the limit is allowed, one byte over is rejected with a size error, and a
// directory is refused.
func TestReadFileRawBytesLimit(t *testing.T) {
	dir := t.TempDir()
	exec := NewExecutor(dir)
	const max = 1024

	exact := filepath.Join(dir, "exact.txt")
	if err := os.WriteFile(exact, []byte(strings.Repeat("a", max)), 0o644); err != nil {
		t.Fatal(err)
	}
	if data, err := exec.ReadFileRawBytesLimit("exact.txt", max); err != nil || len(data) != max {
		t.Fatalf("exact-size read = (%d bytes, %v), want %d bytes", len(data), err, max)
	}

	over := filepath.Join(dir, "over.txt")
	if err := os.WriteFile(over, []byte(strings.Repeat("a", max+1)), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := exec.ReadFileRawBytesLimit("over.txt", max); err == nil || !strings.Contains(err.Error(), "file too large") {
		t.Fatalf("over-limit read err = %v, want file too large", err)
	}

	if err := os.Mkdir(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := exec.ReadFileRawBytesLimit("sub", max); err == nil {
		t.Fatal("directory read should fail")
	}
}
