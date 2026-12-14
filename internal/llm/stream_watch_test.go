package llm

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

// TestStreamWatchdogStallSignal: a silent stream reports OnStreamStall after
// the stall window, and touching the watchdog keeps it quiet.
func TestStreamWatchdogStallSignal(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var stalls atomic.Int32
	w := startStreamWatch(ctx, func() error { return nil }, func() { stalls.Add(1) }, 20*time.Millisecond)
	defer w.stop()

	// Keep touching for longer than the window: no stall may fire.
	deadline := time.Now().Add(80 * time.Millisecond)
	for time.Now().Before(deadline) {
		w.touch()
		time.Sleep(5 * time.Millisecond)
	}
	if n := stalls.Load(); n != 0 {
		t.Fatalf("touched watchdog reported %d stalls", n)
	}
	// Stop touching: the stall signal fires within a couple of windows.
	time.Sleep(120 * time.Millisecond)
	if stalls.Load() == 0 {
		t.Fatal("silent stream reported no stall")
	}
}

// TestStreamWatchdogClosesStreamOnCancel: cancelling the attempt context
// closes the stream (which is what unblocks a stuck Next), and stop ends the
// watchers without closing anything.
func TestStreamWatchdogClosesStreamOnCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	var closed atomic.Int32
	w := startStreamWatch(ctx, func() error { closed.Add(1); return nil }, nil, 0)
	cancel()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) && closed.Load() == 0 {
		time.Sleep(5 * time.Millisecond)
	}
	if closed.Load() != 1 {
		t.Fatalf("closeStream calls = %d, want 1", closed.Load())
	}
	w.stop()

	// A second watchdog stopped before any cancel must not close the stream.
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	var closed2 atomic.Int32
	w2 := startStreamWatch(ctx2, func() error { closed2.Add(1); return nil }, nil, 0)
	w2.stop()
	time.Sleep(20 * time.Millisecond)
	cancel2()
	time.Sleep(20 * time.Millisecond)
	if closed2.Load() != 0 {
		t.Fatalf("stopped watchdog closed the stream %d times", closed2.Load())
	}
}
