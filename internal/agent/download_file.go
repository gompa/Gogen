package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"gogen/internal/ioutil"
)

const (
	// downloadDefaultMaxBytes is the default cap for download_file when
	// max_bytes is not provided. Larger than web_fetch's default because
	// downloads target source trees and binaries, not rendered pages.
	downloadDefaultMaxBytes = 50 * 1024 * 1024
	// downloadHardMaxBytes is the absolute ceiling for a single download.
	downloadHardMaxBytes = 200 * 1024 * 1024
	// downloadTimeout bounds a single download (headers + body). Generous
	// enough for multi-MB files over slow links; the caller's context
	// deadline still applies on top.
	downloadTimeout = 5 * time.Minute
)

// DownloadFile fetches rawURL and writes the response body to targetPath
// under the working directory (path boundary enforced via SecurePath).
//
// Unlike WebFetch it does not strip HTML or extract text: the raw bytes are
// written verbatim, so source files and binaries arrive intact and can then
// be explored with read_file offset/limit, search_code, list_definitions,
// patch_file, etc. This is the intended path for files larger than the
// web_fetch text caps (~256 KB default body / 2 MB max).
//
// The same network policy as web_fetch applies: https-only in the default
// mode, private/internal hosts and redirects blocked, domain allowlist
// honored. The response must fit within maxBytes (default
// downloadDefaultMaxBytes, capped at downloadHardMaxBytes); a larger body
// fails with an error instead of writing a truncated file. Existing files
// are not overwritten unless overwrite is true.
func (e *Executor) DownloadFile(ctx context.Context, rawURL, targetPath string, maxBytes int, overwrite bool) (string, error) {
	if !webCfg.isFetchOn() {
		return "", fmt.Errorf("download_file is disabled (set GOGEN_WEB_FETCH=on to re-enable)")
	}
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return "", fmt.Errorf("url is required")
	}
	targetPath = strings.TrimSpace(targetPath)
	if targetPath == "" {
		return "", fmt.Errorf("path is required")
	}
	if maxBytes <= 0 {
		maxBytes = downloadDefaultMaxBytes
	}
	if maxBytes > downloadHardMaxBytes {
		maxBytes = downloadHardMaxBytes
	}

	parsed, err := fetchURLValidator(rawURL)
	if err != nil {
		return "", err
	}

	secure, err := e.SecurePath(targetPath)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(secure)
	switch {
	case err == nil && info.IsDir():
		return "", fmt.Errorf("path is a directory: %s", targetPath)
	case err == nil && !overwrite:
		return "", fmt.Errorf("file already exists: %s (pass overwrite=true to replace it)", targetPath)
	case err == nil:
		// overwrite requested — fall through
	case !os.IsNotExist(err):
		return "", err
	}

	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, downloadTimeout)
	defer cancel()

	// Stream the response body straight into a temp file so a large download
	// never has to sit on the heap: the buffered doFetch path would hold the
	// entire body in memory and then copy it into the temp file, roughly
	// tripling the peak footprint. When overwrite is false the file is opened
	// with O_CREATE|O_EXCL: the create-only check is atomic, closing the window
	// between the Stat above and the publish where another writer could create
	// the file and then be overwritten (REVIEW_FINDINGS #12).
	var writer *ioutil.AtomicWriter
	if overwrite {
		writer, err = ioutil.NewAtomicWriter(secure, defaultFilePerm)
	} else {
		writer, err = ioutil.NewExclusiveWriter(secure, defaultFilePerm)
	}
	if err != nil {
		if errors.Is(err, ioutil.ErrFileExists) {
			return "", fmt.Errorf("file already exists: %s (pass overwrite=true to replace it)", targetPath)
		}
		return "", err
	}
	_, finalURL, written, truncated, err := doFetchStream(ctx, fetchRequest{
		URL:      parsed.String(),
		MaxBytes: maxBytes,
	}, writer)
	if err != nil {
		writer.Abort()
		return "", err
	}
	if truncated {
		writer.Abort()
		return "", fmt.Errorf("download exceeds max_bytes (%d); body is larger than %d bytes — raise max_bytes (up to %d) or use execute_command with curl for larger files",
			maxBytes, maxBytes, downloadHardMaxBytes)
	}
	if err := writer.Commit(); err != nil {
		return "", err
	}

	from := parsed.String()
	if finalURL != from {
		from = fmt.Sprintf("%s (final URL %s)", from, finalURL)
	}
	return fmt.Sprintf("Downloaded %d bytes to %s (from %s)", written, targetPath, from), nil
}
