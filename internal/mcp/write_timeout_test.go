package mcp

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"
)

// TestCallWriteBoundedWhenServerStopsReading pins REVIEW_FINDINGS #4a: the
// request write used to run synchronously BEFORE the timeout select, so a
// server that accepted the process but never drained its stdin could block
// call() forever and the call timeout never got a chance to fire. The stdin
// pipe now carries a write deadline derived from the call context, so the call
// returns near its timeout instead of hanging.
func TestCallWriteBoundedWhenServerStopsReading(t *testing.T) {
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = pr.Close()
		_ = pw.Close()
	})
	// Never read from pr: once the kernel pipe buffer fills, further writes
	// block, exactly like a wedged MCP server.

	const callTimeout = 300 * time.Millisecond
	c := &Client{
		stdin:       pw,
		callTimeout: callTimeout,
		pending:     map[int64]chan jsonRPCResponse{},
		closed:      make(chan struct{}),
		readerDone:  make(chan struct{}),
	}

	// A payload far larger than any pipe buffer forces the write to block.
	big := strings.Repeat("x", 4<<20)
	start := time.Now()
	_, err = c.call(context.Background(), "tools/call", big)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected the blocked write to fail, got nil")
	}
	if elapsed > 3*time.Second {
		t.Fatalf("call blocked for %v, want it bounded near the %v call timeout", elapsed, callTimeout)
	}
}

// TestNotifyWriteBoundedWhenServerStopsReading pins the same bound on
// notifications: a notification write must not block forever when the server
// stopped reading stdin (it backs the cancellation notification and initialize).
func TestNotifyWriteBoundedWhenServerStopsReading(t *testing.T) {
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = pr.Close()
		_ = pw.Close()
	})
	c := &Client{
		stdin:  pw,
		closed: make(chan struct{}),
	}

	big := strings.Repeat("x", 4<<20)
	start := time.Now()
	err = c.notifyBefore(time.Now().Add(300*time.Millisecond), "notifications/cancelled", map[string]any{"blob": big})
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected the blocked notification write to fail, got nil")
	}
	if elapsed > 3*time.Second {
		t.Fatalf("notification write blocked for %v, want it bounded by the deadline", elapsed)
	}
}
