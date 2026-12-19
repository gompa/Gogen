//go:build unix

package mcp

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"gogen/internal/config"
)

// TestCloseKillsMCPProcessTree pins REVIEW_FINDINGS #4b: MCP launchers such as
// npx commonly fork the real server as a child. Close used to kill only the
// direct child, orphaning the actual server and its descendants. The client now
// starts the server in its own process group and kills the whole tree.
func TestCloseKillsMCPProcessTree(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "grandchild.pid")
	// The launcher backgrounds a child that records its pid, then waits. The
	// backgrounded `sleep` is the stand-in for the real server behind a
	// launcher and shares the launcher's process group.
	script := fmt.Sprintf("sleep 60 & echo $! > %s; wait", pidFile)
	c, err := startClient(config.MCPServerConfig{
		Name:    "launcher",
		Command: "/bin/sh",
		Args:    []string{"-c", script},
	})
	if err != nil {
		t.Fatalf("startClient: %v", err)
	}
	defer func() { _ = c.Close() }()

	pid := waitForPIDFile(t, pidFile)
	if err := syscall.Kill(pid, 0); err != nil {
		t.Fatalf("grandchild pid %d is not running before Close: %v", pid, err)
	}

	if err := c.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	deadline := time.Now().Add(5 * time.Second)
	for {
		if err := syscall.Kill(pid, 0); err != nil {
			return // ESRCH: the grandchild is gone, so the whole tree was killed
		}
		if time.Now().After(deadline) {
			_ = syscall.Kill(pid, syscall.SIGKILL) // do not leak it if the assertion fails
			t.Fatalf("grandchild pid %d survived Close — only the direct child was killed", pid)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// waitForPIDFile polls until the launcher writes its child's pid to path.
func waitForPIDFile(t *testing.T, path string) int {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		data, err := os.ReadFile(path)
		if err == nil {
			if s := strings.TrimSpace(string(data)); s != "" {
				if pid, convErr := strconv.Atoi(s); convErr == nil {
					return pid
				}
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("launcher never wrote its child pid to %s (last err=%v)", path, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
