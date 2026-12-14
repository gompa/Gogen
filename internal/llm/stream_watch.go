package llm

import (
	"context"
	"sync/atomic"
	"time"
)

// streamWatchdog runs the two background watchers one streaming attempt
// needs, for as long as that attempt lasts:
//
//   - ctx watcher: stream.Next can block on the response body even after the
//     context is cancelled when the transport is slow to abort, so the stream
//     is closed from a goroutine to unblock it promptly (important for --web
//     Ctrl+C).
//   - stall watchdog: a stretch with no surfaced SSE chunk (long prefill,
//     server-side queueing, a stalled upstream) fires OnStreamStall so hosts
//     can show a "still waiting" state instead of a bare spinner. Informational
//     only: chunk arrivals reset the clock, and the signal never interrupts the
//     stream — the per-read idle deadline (streamReadIdleTimeout) stays the
//     hard bound.
//
// Both streaming adapters (chat completions and responses) drive one of these
// instead of each carrying a copy, so the lifetime and the stall contract are
// defined in one place. Call touch for every chunk received and stop once when
// the attempt ends (defer).
type streamWatchdog struct {
	done chan struct{}
	last atomic.Int64
}

// startStreamWatch starts the watchers for one attempt. closeStream is called
// from the ctx watcher when ctx is cancelled; onStall may be nil (no signal);
// stallAfter <= 0 disables the stall watchdog (GOGEN_STREAM_STALL off).
func startStreamWatch(ctx context.Context, closeStream func() error, onStall func(), stallAfter time.Duration) *streamWatchdog {
	w := &streamWatchdog{done: make(chan struct{})}
	w.last.Store(time.Now().UnixNano())
	go func() {
		select {
		case <-ctx.Done():
			_ = closeStream()
		case <-w.done:
		}
	}()
	if stallAfter > 0 {
		if onStall == nil {
			onStall = func() {}
		}
		go func() {
			ticker := time.NewTicker(stallAfter)
			defer ticker.Stop()
			for {
				select {
				case <-w.done:
					return
				case <-ticker.C:
					if time.Since(time.Unix(0, w.last.Load())) >= stallAfter {
						onStall()
					}
				}
			}
		}()
	}
	return w
}

// touch records that a chunk arrived now, resetting the stall clock. It is
// nil-safe so an adapter need not guard the call.
func (w *streamWatchdog) touch() {
	if w == nil {
		return
	}
	w.last.Store(time.Now().UnixNano())
}

// stop releases both watchers. Call it exactly once per startStreamWatch
// (a deferred call is the intended use); the watchers then exit.
func (w *streamWatchdog) stop() {
	if w == nil {
		return
	}
	close(w.done)
}
