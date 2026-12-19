package agent

import (
	"context"
	"strings"
	"testing"
)

// TestBackgroundJobRunningCap pins REVIEW_FINDINGS #7a: a session may not start
// an unbounded number of concurrently RUNNING background shell jobs. The
// finished-job cap bounds retained records, not live processes.
func TestBackgroundJobRunningCap(t *testing.T) {
	a := NewAgent(nil, NewExecutor(t.TempDir()), nil)
	defer a.Close()
	a.bgMaxRunning = 2

	for i := 0; i < 2; i++ {
		if _, err := a.StartBackgroundCommand(context.Background(), "sleep 30"); err != nil {
			t.Fatalf("start %d: %v", i, err)
		}
	}
	_, err := a.StartBackgroundCommand(context.Background(), "sleep 30")
	if err == nil {
		t.Fatal("third concurrent background command started, want running-cap rejection")
	}
	if !strings.Contains(err.Error(), "too many background commands") {
		t.Fatalf("err = %v, want running-cap message", err)
	}
}
