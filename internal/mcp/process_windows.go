//go:build windows

package mcp

import (
	"os/exec"
	"strconv"
)

// setMCPProcessGroup is a no-op on Windows: os/exec has no process group to
// join. The whole-tree kill is done with taskkill /T in killMCPProcessTree,
// matching the repo's other Windows launcher cancellations.
func setMCPProcessGroup(*exec.Cmd) {}

// killMCPProcessTree terminates the child and its descendants. taskkill ships
// with every Windows install and walks the child tree via /T; if it is missing
// or fails we fall back to killing the direct process. The caller reaps the
// direct child with cmd.Wait.
func killMCPProcessTree(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	if err := exec.Command("taskkill", "/PID", strconv.Itoa(cmd.Process.Pid), "/T", "/F").Run(); err != nil {
		_ = cmd.Process.Kill()
	}
}
