package projectfile

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// Instruction byte budgets for AGENTS.md/CLAUDE.md content. Caps keep the
// appended instructions bounded so enabling the feature can never blow up
// the system prompt.
const (
	// MaxInstructionFileBytes is the per-file cap: a larger instruction
	// file is skipped entirely (never truncated).
	MaxInstructionFileBytes = 32 * 1024
	// MaxInstructionTotalBytes is the aggregate cap: discovery stops
	// collecting once the rendered total would exceed it.
	MaxInstructionTotalBytes = 64 * 1024
)

// InstructionFile is one discovered workspace instruction file (AGENTS.md or
// CLAUDE.md) with its trimmed body.
type InstructionFile struct {
	// Path is the absolute file path (also used as the rendered header).
	Path string
	// Content is the trimmed markdown body.
	Content string
}

// hasVCSMarker reports whether dir contains a .git or .hg marker (a
// directory, or a file for git worktrees). It identifies the project root
// where the upward instruction walk stops.
func hasVCSMarker(dir string) bool {
	for _, name := range []string{".git", ".hg"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err == nil {
			return true
		}
	}
	return false
}

// sameDir reports whether a and b name the same directory. Exact comparison
// on Unix; on Windows the filesystem is case-insensitive and paths may use
// 8.3 short-name aliases, so os.SameFile resolves both when the directories
// exist, with a case-insensitive string fallback.
func sameDir(a, b string) bool {
	if runtime.GOOS != "windows" {
		return a == b
	}
	fa, errA := os.Stat(a)
	fb, errB := os.Stat(b)
	if errA == nil && errB == nil && os.SameFile(fa, fb) {
		return true
	}
	return strings.EqualFold(filepath.Clean(a), filepath.Clean(b))
}

// DiscoverInstructions walks up from workingDir to the project root and
// collects AGENTS.md then CLAUDE.md per directory, nearest directory first.
//
// The walk stops at the first directory containing a .git/.hg marker (that
// directory's own files are included), at the user's home directory (its
// files are NOT read), or at the filesystem root. Duplicate trimmed content
// is collapsed to its first occurrence; files over the per-file cap are
// skipped; collection stops once the total cap is reached. Missing roots and
// unreadable files are skipped — never an error.
func DiscoverInstructions(workingDir string) ([]InstructionFile, error) {
	dir, err := filepath.Abs(workingDir)
	if err != nil {
		return nil, err
	}
	home := HomeDir()

	var files []InstructionFile
	seen := make(map[string]struct{})
	total := 0
	for {
		// Never read instruction files from the home directory itself:
		// the walk covers project directories below it only.
		if home != "" && home != "." && sameDir(dir, home) {
			break
		}
		for _, name := range []string{"AGENTS.md", "CLAUDE.md"} {
			if total >= MaxInstructionTotalBytes {
				return files, nil
			}
			p := filepath.Join(dir, name)
			data, ok := readFileBounded(p, MaxInstructionFileBytes)
			if !ok {
				continue
			}
			body := strings.TrimSpace(string(data))
			if body == "" {
				continue
			}
			if _, dup := seen[body]; dup {
				continue
			}
			// Never exceed the total cap: a file that would push the
			// aggregate over the budget ends discovery (the earlier files
			// stay).
			if total+len(body) > MaxInstructionTotalBytes {
				return files, nil
			}
			seen[body] = struct{}{}
			files = append(files, InstructionFile{Path: p, Content: body})
			total += len(body)
		}
		if hasVCSMarker(dir) {
			break
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break // filesystem root
		}
		dir = parent
	}
	return files, nil
}

// readFileBounded reads at most max bytes from path, returning ok=false when
// the file is missing, not a regular file, or larger than max — WITHOUT
// buffering the whole content. os.Stat rejects the common oversized case and
// the io.LimitReader caps a file that grew between the stat and the read
// (REVIEW_FINDINGS #8).
func readFileBounded(path string, max int64) ([]byte, bool) {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() || info.Size() > max {
		return nil, false
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil || int64(len(data)) > max {
		return nil, false
	}
	return data, true
}

// RenderInstructions renders discovered instruction files as markdown
// sections with per-file headers so the model can attribute each rule to
// its source file. Returns "" for no files.
func RenderInstructions(files []InstructionFile) string {
	if len(files) == 0 {
		return ""
	}
	var b strings.Builder
	for _, f := range files {
		fmt.Fprintf(&b, "\n## From %s\n\n%s\n", f.Path, f.Content)
	}
	return strings.TrimSpace(b.String())
}

// LoadInstructions discovers and renders workspace instruction files.
// Returns "" (never an error) when no instruction files exist.
func LoadInstructions(workingDir string) (string, error) {
	files, err := DiscoverInstructions(workingDir)
	if err != nil {
		return "", err
	}
	return RenderInstructions(files), nil
}
