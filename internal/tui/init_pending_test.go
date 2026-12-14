package tui

import (
	"testing"

	tea "charm.land/bubbletea/v2"
)

// batchCmds invokes an Init command and unpacks the tea.BatchMsg it carries
// without running the individual commands (the sidebar tick blocks 30 s).
func batchCmds(t *testing.T, cmd tea.Cmd) tea.BatchMsg {
	t.Helper()
	batch, ok := cmd().(tea.BatchMsg)
	if !ok {
		t.Fatalf("Init command did not yield tea.BatchMsg")
	}
	return batch
}

// TestInitDeliversPendingModelChanged pins the startup-hang fix: a background
// model change (restore validation) that lands before the event loop exists
// must be delivered through Init, not sent inline by the runner. Program.Send
// is an unbuffered handoff to the loop, so an inline send from the main
// goroutine before p.Run parks it on the channel forever — the TUI then
// freezes before its first frame (a fast local-model validation wins that
// race routinely).
func TestInitDeliversPendingModelChanged(t *testing.T) {
	plain := batchCmds(t, NewModel(nil, nil).Init())

	m := NewModel(nil, nil)
	m.pendingModelChanged = true
	batch := batchCmds(t, m.Init())
	if len(batch) != len(plain)+1 {
		t.Fatalf("pending change added %d cmds, want exactly 1", len(batch)-len(plain))
	}
	if m.pendingModelChanged {
		t.Fatal("Init did not clear pendingModelChanged")
	}
	// The extra cmd is appended after the base batch (Focus, sidebar tick):
	// running it must produce the modelChangedMsg.
	msg := batch[len(plain)]()
	if _, ok := msg.(modelChangedMsg); !ok {
		t.Fatalf("pending cmd returned %T, want modelChangedMsg", msg)
	}

	// A second Init without a pending change stays at the base batch.
	if again := batchCmds(t, m.Init()); len(again) != len(plain) {
		t.Fatalf("second Init carried %d cmds, want %d", len(again), len(plain))
	}
}
