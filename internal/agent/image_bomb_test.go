package agent

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"hash/crc32"
	"image"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gogen/internal/llm"
)

// pngWithDeclaredSize rewrites the IHDR dimensions of a small valid PNG to
// w×h and fixes the IHDR CRC, producing a tiny compressed file that declares
// enormous dimensions — the decompression-bomb shape (REVIEW_FINDINGS #5).
func pngWithDeclaredSize(t *testing.T, w, h uint32) []byte {
	t.Helper()
	data := append([]byte(nil), mustDecodePNG(t)...)
	// Signature (8) + chunk length (4) + "IHDR" (4) = 16, then w, h big-endian.
	if len(data) < 33 || string(data[12:16]) != "IHDR" {
		t.Fatalf("unexpected PNG layout: chunk type %q", data[12:16])
	}
	binary.BigEndian.PutUint32(data[16:20], w)
	binary.BigEndian.PutUint32(data[20:24], h)
	// The IHDR CRC covers the chunk type + data (bytes 12..28) and lives at
	// bytes 29..32; recompute it so the header stays well-formed.
	binary.BigEndian.PutUint32(data[29:33], crc32.ChecksumIEEE(data[12:29]))
	return data
}

// TestImageDecodeBudgetBounds pins the header-only dimension guard.
func TestImageDecodeBudgetBounds(t *testing.T) {
	cases := []struct {
		name string
		w, h int
		want bool
	}{
		{"normal", 1920, 1080, false},
		{"edge at limit", imageMaxDecodeEdgePx, 10, false},
		{"edge over limit", imageMaxDecodeEdgePx + 1, 10, true},
		{"pixels over limit", 8000, 8000, true},
		{"pixels under limit", 7000, 7000, false},
		{"zero width", 0, 10, true},
		{"negative height", 10, -1, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := imageDecodeBudgetExceeded(tc.w, tc.h); got != tc.want {
				t.Fatalf("imageDecodeBudgetExceeded(%d, %d) = %v, want %v", tc.w, tc.h, got, tc.want)
			}
		})
	}
}

// TestImageDecodeBudgetRejectsDecompressionBomb pins REVIEW_FINDINGS #5: a tiny
// valid PNG that declares extreme dimensions must be rejected from its header
// alone, without ever calling image.Decode (which would allocate for the
// declared 60000×60000 ≈ 14 GB). Both the read_image path and the user-message
// batch path must refuse it.
func TestImageDecodeBudgetRejectsDecompressionBomb(t *testing.T) {
	bombPNG := pngWithDeclaredSize(t, 60000, 60000)
	if len(bombPNG) > 4096 {
		t.Fatalf("bomb fixture is %d bytes; want a tiny file", len(bombPNG))
	}
	// Sanity: the header really does declare the extreme dimensions.
	cfg, _, err := image.DecodeConfig(bytes.NewReader(bombPNG))
	if err != nil {
		t.Fatalf("DecodeConfig on bomb: %v", err)
	}
	if cfg.Width != 60000 || cfg.Height != 60000 {
		t.Fatalf("declared size = %dx%d, want 60000x60000", cfg.Width, cfg.Height)
	}

	src := "data:image/png;base64," + base64.StdEncoding.EncodeToString(bombPNG)

	// The checked normalizer must reject it without decoding.
	start := time.Now()
	if _, keep := normalizeImageChecked(llm.ImageInput{DataURL: src}); keep {
		t.Fatal("normalizeImageChecked kept a decompression bomb; want rejection")
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("rejecting the bomb took %v; it must short-circuit on the header", elapsed)
	}

	// The user-message batch path drops it and keeps a normal image.
	good := pngDataURL(t, gradientImage(8, 8, false))
	out := normalizeImages([]llm.ImageInput{{DataURL: src, Detail: "auto"}, {DataURL: good, Detail: "low"}})
	if len(out) != 1 {
		t.Fatalf("normalizeImages kept %d images, want 1 (bomb dropped)", len(out))
	}
	if out[0].DataURL != good || out[0].Detail != "low" {
		t.Fatalf("normalizeImages kept the wrong image: %+v", out[0])
	}

	// read_image rejects the same bytes with a clear error before attaching.
	dir := t.TempDir()
	exec := NewExecutor(dir)
	a := NewAgent(nil, exec, nil)
	writeTestImage(t, filepath.Join(dir, "bomb.png"), bombPNG)
	_, err = a.executeTool(context.Background(), llm.ToolCall{Name: "read_image", Args: map[string]any{"path": "bomb.png"}})
	if err == nil {
		t.Fatal("read_image attached a decompression bomb")
	}
	if !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("read_image bomb error = %v, want a decode-budget error", err)
	}
}
