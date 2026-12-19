//go:build unix

package agent

import (
	"context"
	"strings"
	"testing"
)

// TestTerminalOpenCap pins REVIEW_FINDINGS #7a: a session may not open an
// unbounded number of live PTY sessions.
func TestTerminalOpenCap(t *testing.T) {
	a := newTerminalTestAgent(t)
	defer a.Close()
	a.termMax = 2

	for i := 0; i < 2; i++ {
		if _, err := handleTerminal(context.Background(), a, map[string]any{"action": "open", "shell": "/bin/sh"}); err != nil {
			t.Fatalf("open %d: %v", i, err)
		}
	}
	_, err := handleTerminal(context.Background(), a, map[string]any{"action": "open", "shell": "/bin/sh"})
	if err == nil {
		t.Fatal("third terminal opened, want cap rejection")
	}
	if !strings.Contains(err.Error(), "too many open terminals") {
		t.Fatalf("err = %v, want terminal-cap message", err)
	}
}

// TestTerminalSendRunningCap pins the concurrent background terminal-send cap.
func TestTerminalSendRunningCap(t *testing.T) {
	a := newTerminalTestAgent(t)
	defer a.Close()
	id := openTestTerminal(t, a)
	a.termJobMax = 1

	// Register one "running" terminal send (done still open).
	a.termMu.Lock()
	if a.termJobs == nil {
		a.termJobs = make(map[string]*terminalJob)
	}
	a.termJobs["tjob-busy"] = &terminalJob{ID: "tjob-busy", SessionID: id, done: make(chan struct{})}
	a.termMu.Unlock()

	_, err := handleTerminal(context.Background(), a, map[string]any{
		"action": "send", "session_id": id, "text": "echo hi", "run_in_background": true,
	})
	if err == nil || !strings.Contains(err.Error(), "too many background terminal sends") {
		t.Fatalf("err = %v, want running-cap rejection", err)
	}
}

// TestCloseTerminalsStopsReapers pins REVIEW_FINDINGS #7b: the retention timer
// for a finished terminal-send job is stored on the job and STOPPED when the
// session closes, so a pending time.AfterFunc cannot keep a closed Agent (and
// its session state) reachable for the 30-minute retention window.
func TestCloseTerminalsStopsReapers(t *testing.T) {
	a := newTerminalTestAgent(t)

	job := &terminalJob{ID: "tjob-reap", done: make(chan struct{})}
	close(job.done) // finished
	a.termMu.Lock()
	if a.termJobs == nil {
		a.termJobs = make(map[string]*terminalJob)
	}
	a.termJobs[job.ID] = job
	a.termMu.Unlock()

	a.armTerminalJobReaper(job)
	if job.reaper == nil {
		t.Fatal("reaper was not armed for a registered terminal job")
	}

	a.closeTerminals()
	// Stop() returns true only if it stopped a still-active timer. Because the
	// 30-minute retention cannot have elapsed, a true here means closeTerminals
	// left the timer running.
	if job.reaper.Stop() {
		t.Fatal("closeTerminals did not stop the retention timer (it keeps the closed Agent alive)")
	}

	// An unregistered job (session already closed) must never arm a timer.
	orphan := &terminalJob{ID: "tjob-orphan", done: make(chan struct{})}
	close(orphan.done)
	a.armTerminalJobReaper(orphan)
	if orphan.reaper != nil {
		t.Fatal("reaper armed for an unregistered job; it could outlive a closed session")
	}
}
