//go:build unix

package mcp

import (
	"os/exec"
	"syscall"
)

// setMCPProcessGroup puts the MCP server in its own process group, so Close
// can take down the whole tree it spawned (a launcher like `npx` commonly
// forks the real server process; killing only the direct child orphaned it —
// REVIEW_FINDINGS #4b).
func setMCPProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// killMCPProcessTree terminates the child's process group with SIGKILL. SIGKILL
// cannot be ignored, so the whole tree dies promptly; the caller then reaps the
// direct child with cmd.Wait. Falls back to killing the direct process if the
// group signal fails.
func killMCPProcessTree(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	pid := cmd.Process.Pid
	if err := syscall.Kill(-pid, syscall.SIGKILL); err != nil {
		_ = cmd.Process.Kill()
	}
}
