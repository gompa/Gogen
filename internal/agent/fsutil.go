package agent

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// defaultFilePerm is the default file permission used when creating or
// overwriting files. Readable and writable by owner, readable by others.
const defaultFilePerm os.FileMode = 0o644

// evalPath resolves symlinks for an existing path, or for the nearest existing
// parent when creating a new file.
func evalPath(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	if _, lerr := os.Lstat(abs); lerr == nil {
		return filepath.EvalSymlinks(abs)
	} else if !os.IsNotExist(lerr) {
		return "", lerr
	}
	parent := filepath.Dir(abs)
	if parent == abs {
		return abs, nil
	}
	resolvedParent, err := evalPath(parent)
	if err != nil {
		return "", err
	}
	return filepath.Join(resolvedParent, filepath.Base(abs)), nil
}

func isWithinRoot(resolvedPath, resolvedRoot string) bool {
	if resolvedPath == resolvedRoot {
		return true
	}
	rel, err := filepath.Rel(resolvedRoot, resolvedPath)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// secureBase is the shared boundary-resolution state for SecurePath and
// SecurePathNoFollow: the trimmed request path, its working-directory-relative
// absolute path (final component still unresolved), the resolved boundary root
// and the boundary path as written for diagnostics.
type secureBase struct {
	path         string
	absPath      string
	resolvedRoot string
	rootAbs      string
}

// secureBaseFor applies the boundary rules shared by SecurePath and
// SecurePathNoFollow: trim/validate the request, determine the boundary root
// (PathBoundary, e.g. $HOME in global mode, or WorkingDir in project mode) and
// resolve the requested path relative to the working directory (not the
// boundary), so relative paths work as expected.
func (e *Executor) secureBaseFor(path string) (secureBase, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return secureBase{}, fmt.Errorf("path is required")
	}

	root := e.PathBoundary
	if root == "" {
		root = e.GetWorkingDir()
	}
	rootAbs, err := filepath.Abs(root)
	if err != nil {
		return secureBase{}, err
	}
	resolvedRoot, err := evalPath(rootAbs)
	if err != nil {
		return secureBase{}, fmt.Errorf("path boundary: %w", err)
	}

	wdAbs, err := filepath.Abs(e.GetWorkingDir())
	if err != nil {
		return secureBase{}, err
	}
	absPath, err := resolveExecutorPath(wdAbs, path)
	if err != nil {
		return secureBase{}, err
	}
	return secureBase{
		path:         path,
		absPath:      absPath,
		resolvedRoot: resolvedRoot,
		rootAbs:      rootAbs,
	}, nil
}

// SecurePath validates path and resolves it within the executor's boundary
// (PathBoundary, else the working directory), following symlinks.
func (e *Executor) SecurePath(path string) (string, error) {
	b, err := e.secureBaseFor(path)
	if err != nil {
		return "", err
	}
	resolvedPath, err := evalPath(b.absPath)
	if err != nil {
		return "", err
	}
	if !isWithinRoot(resolvedPath, b.resolvedRoot) {
		return "", fmt.Errorf("path %s is outside of allowed boundary %s", b.path, b.rootAbs)
	}
	return resolvedPath, nil
}

// SecurePathNoFollow applies the same boundary rules as SecurePath but leaves
// the FINAL component unresolved, so the caller acts on the entry itself rather
// than on its target. Removal needs this: deleting "config.yml" when it is a
// symlink must unlink the link, not delete the file it points at (which also
// left the link dangling over a hole).
func (e *Executor) SecurePathNoFollow(path string) (string, error) {
	b, err := e.secureBaseFor(path)
	if err != nil {
		return "", err
	}
	base := filepath.Base(b.absPath)
	if base == "." || base == ".." || base == string(filepath.Separator) {
		return "", fmt.Errorf("path %s must name a file or entry, not a directory", b.path)
	}
	resolvedDir, err := evalPath(filepath.Dir(b.absPath))
	if err != nil {
		return "", err
	}
	candidate := filepath.Join(resolvedDir, base)
	if !isWithinRoot(candidate, b.resolvedRoot) {
		return "", fmt.Errorf("path %s is outside of allowed boundary %s", b.path, b.rootAbs)
	}
	return candidate, nil
}

// resolveExecutorPath maps a user/model path to an absolute path under the working directory.
func resolveExecutorPath(workingDir, path string) (string, error) {
	if filepath.IsAbs(path) {
		return filepath.Abs(path)
	}

	joined, err := filepath.Abs(filepath.Join(workingDir, path))
	if err != nil {
		return "", err
	}

	if fixed, ok := fixDoubledWorkingDirPath(joined, workingDir); ok {
		return fixed, nil
	}
	return joined, nil
}

// fixDoubledWorkingDirPath detects when filepath.Join(WD, path) produced a
// doubled WD prefix (e.g. model passes "a/b/file" → joined to "/a/b/a/b/file").
// When the suffix after the first WD prefix itself starts with the WD path
// (from root), the model intended an absolute-like path; we return the correct
// resolution by treating the suffix as the intended absolute path.
func fixDoubledWorkingDirPath(absPath, workingDir string) (string, bool) {
	// A real file at the literal joined path is authoritative: the model
	// passed a genuine relative path (e.g. WD=/a/b with path "a/b/x" that
	// really exists at /a/b/a/b/x), and rewriting it to the doubled-prefix
	// candidate would silently target a different file. The heuristic only
	// fires when the literal path does not exist — the accidental-doubling
	// case it exists for.
	if _, err := os.Stat(absPath); err == nil {
		return "", false
	}
	wd, err := filepath.Abs(workingDir)
	if err != nil {
		return "", false
	}
	wd = filepath.Clean(wd)
	absPath = filepath.Clean(absPath)

	prefix := wd + string(filepath.Separator)
	if !strings.HasPrefix(absPath, prefix) {
		return "", false
	}
	suffix := strings.TrimPrefix(absPath, prefix)
	wdFromRoot := strings.TrimPrefix(filepath.ToSlash(wd), "/")
	suffixSlash := filepath.ToSlash(suffix)
	// Check if the suffix contains the WD path again (doubled prefix).
	if suffixSlash != wdFromRoot && !strings.HasPrefix(suffixSlash, wdFromRoot+"/") {
		return "", false
	}

	// The suffix is the intended absolute-like path; prepend "/" to resolve.
	candidate := filepath.Clean(string(filepath.Separator) + suffixSlash)
	_, statErr := os.Stat(candidate)
	if statErr != nil {
		// For new files, verify the parent directory exists.
		_, perr := os.Stat(filepath.Dir(candidate))
		if perr != nil {
			return "", false
		}
		return candidate, true
	}
	return candidate, true
}
