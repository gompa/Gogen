package agent

import (
	"context"
	"strings"
	"testing"
	"time"
)

// TestExecuteCommandMaxDurationBoundsNoisyCommand pins REVIEW_FINDINGS #11: a
// command that keeps producing output never trips the idle killer, so a
// separate wall-clock cap must bound its total runtime. A noisy loop with a
// generous idle timeout is killed by the max-duration cap with a distinct
// diagnostic (not "idle").
func TestExecuteCommandMaxDurationBoundsNoisyCommand(t *testing.T) {
	exec := NewExecutor(t.TempDir())
	exec.SetIdleTimeout(10 * time.Second) // idle never fires
	exec.SetMaxCommandDuration(400 * time.Millisecond)

	start := time.Now()
	// Prints every ~50ms for ~2s total, so the idle killer would never fire.
	// The wall-clock cap must stop it near 400ms.
	_, err := exec.ExecuteCommand(context.Background(),
		"i=0; while [ $i -lt 40 ]; do echo tick$i; i=$((i+1)); sleep 0.05; done")
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected a max-duration error for a noisy command")
	}
	if !strings.Contains(err.Error(), "maximum duration") {
		t.Fatalf("error = %q, want a max-duration diagnostic", err)
	}
	if elapsed > 1500*time.Millisecond {
		t.Fatalf("noisy command ran %s, want it bounded near the 400ms cap", elapsed)
	}
}
