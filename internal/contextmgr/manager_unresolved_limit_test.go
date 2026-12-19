package contextmgr

import (
	"context"
	"sync"
	"testing"
	"time"
)

// flakyLimitProvider reports a configurable context window, simulating a
// provider whose window is unknown at first (models.dev registry still
// warming, endpoint briefly unreachable) and resolvable later. It counts
// probes so the retry throttle can be asserted.
type flakyLimitProvider struct {
	stubProvider
	mu    sync.Mutex
	limit int
	calls int
}

func (p *flakyLimitProvider) ModelContextLimit(context.Context) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls++
	return p.limit, nil
}

func (p *flakyLimitProvider) setLimit(n int) {
	p.mu.Lock()
	p.limit = n
	p.mu.Unlock()
}

func (p *flakyLimitProvider) probeCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

// noLimitRetryThrottle disables (and restores) the retry throttle around a
// test that asserts the retried probe.
func noLimitRetryThrottle(t *testing.T) {
	t.Helper()
	prev := limitRetryInterval
	limitRetryInterval = 0
	t.Cleanup(func() { limitRetryInterval = prev })
}

// TestUnresolvedContextLimitIsRetried pins the retry contract: a session
// restored with a pre-warmed limit whose re-probe cannot resolve the window
// (provider reports 0) must not budget against the previous model's limit.
func TestUnresolvedContextLimitIsRetried(t *testing.T) {
	noLimitRetryThrottle(t)

	p := &flakyLimitProvider{}
	m := NewManager(p, Settings{})
	m.SetContextLimit(64000) // restore pre-warm, marked resolved

	// The new model's window cannot be resolved yet.
	m.RefreshAfterModelChange(context.Background())
	if got := m.ContextLimit(); got != 0 || m.BudgetLimit() != provisionalWindow {
		t.Fatalf("limit after failed refresh = %d, want an unknown window with a provisional budget", got)
	}
	if m.Snapshot(nil, nil).LimitResolved {
		t.Fatal("unresolved window must not be reported as resolved")
	}

	// The registry/endpoint answers later: the next turn's probe resolves it.
	p.setLimit(200000)
	m.EnsureContextLimit(context.Background())
	if got := m.ContextLimit(); got != 200000 {
		t.Fatalf("limit after retry = %d, want 200000", got)
	}
	if !m.Snapshot(nil, nil).LimitResolved {
		t.Fatal("resolved window must be marked resolved")
	}
}

// TestUnresolvedContextLimitProbeIsThrottled pins the retry throttle: after
// a probe fails to resolve the window, the per-round EnsureContextLimit path
// must not pay another provider probe immediately (an unresolvable model
// would otherwise stall every round for the probe's budget), while an
// explicit model change still forces a fresh attempt.
func TestUnresolvedContextLimitProbeIsThrottled(t *testing.T) {
	p := &flakyLimitProvider{}
	m := NewManager(p, Settings{})

	m.EnsureContextLimit(context.Background())
	if got := p.probeCount(); got != 1 {
		t.Fatalf("probes after first resolution = %d, want 1", got)
	}
	m.EnsureContextLimit(context.Background())
	if got := p.probeCount(); got != 1 {
		t.Fatalf("probes after throttled retry = %d, want 1 (still throttled)", got)
	}

	// A model change is an explicit refresh: it probes regardless of the
	// throttle.
	m.RefreshAfterModelChange(context.Background())
	if got := p.probeCount(); got != 2 {
		t.Fatalf("probes after model change = %d, want 2", got)
	}
}

// TestUnresolvedContextLimitNotStampedResolved pins the no-snapshot case: a
// failed first probe must not store the 128k display fallback as the model's
// window (which used to make the session claim a resolved 128k while /models
// resolved the real size).
func TestUnresolvedContextLimitNotStampedResolved(t *testing.T) {
	m := NewManager(&flakyLimitProvider{}, Settings{})
	m.EnsureContextLimit(context.Background())

	if got := m.ContextLimit(); got != 0 {
		t.Fatalf("ContextLimit = %d, want 0 (unknown; no real window stored)", got)
	}
	snap := m.Snapshot(nil, nil)
	if snap.LimitResolved {
		t.Fatal("unresolved window must not be reported as resolved")
	}
	if snap.Limit != provisionalWindow || snap.ContextSource != "fallback" {
		t.Fatalf("snapshot = %+v, want the %d provisional budget", snap, provisionalWindow)
	}
	if got := m.ResolvedContextLimit(); got != 0 {
		t.Fatalf("ResolvedContextLimit = %d, want 0 (unresolved)", got)
	}
}

// TestResolvedContextLimitReportsResolvedWindow pins the persistence
// accessor: it reports the window only once it is genuinely resolved, so a
// session snapshot never stores a display-guess.
func TestResolvedContextLimitReportsResolvedWindow(t *testing.T) {
	m := NewManager(&flakyLimitProvider{limit: 64000}, Settings{})
	if got := m.ResolvedContextLimit(); got != 0 {
		t.Fatalf("before resolution: ResolvedContextLimit = %d, want 0", got)
	}
	m.EnsureContextLimit(context.Background())
	if got := m.ResolvedContextLimit(); got != 64000 {
		t.Fatalf("after resolution: ResolvedContextLimit = %d, want 64000", got)
	}

	// A restored (pre-warmed) limit is resolved by construction.
	m2 := NewManager(&flakyLimitProvider{}, Settings{})
	m2.SetContextLimit(32000)
	if got := m2.ResolvedContextLimit(); got != 32000 {
		t.Fatalf("restored limit: ResolvedContextLimit = %d, want 32000", got)
	}
}

// TestRefreshRestoredLimitKeepsWindowDuringProbe pins the restore contract:
// the persisted window stays visible (and resolved) while the refresh probe
// is in flight, so the session never flashes the provisional 16k budget
// during validation. A probe that cannot resolve a window still clears the
// unconfirmed value once it returns.
func TestRefreshRestoredLimitKeepsWindowDuringProbe(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	p := &blockingLimitProvider{entered: entered, release: release}
	m := NewManager(p, Settings{})
	m.RestoreLimit(64000)
	beforeRev := m.Snapshot(nil, nil).Revision

	done := make(chan struct{})
	go func() {
		defer close(done)
		m.RefreshRestoredLimit(context.Background())
	}()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("refresh probe was not entered")
	}
	s := m.Snapshot(nil, nil)
	if s.Limit != 64000 || !s.LimitResolved || m.ResolvedContextLimit() != 64000 {
		t.Fatalf("restored window disappeared during refresh: %+v", s)
	}
	if s.Revision != beforeRev {
		t.Fatalf("revision changed before the probe resolved: %d -> %d", beforeRev, s.Revision)
	}
	close(release)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("refresh probe did not finish")
	}
	if got := m.ResolvedContextLimit(); got != 64000 {
		t.Fatalf("resolved limit after refresh = %d, want 64000", got)
	}
	if afterRev := m.Snapshot(nil, nil).Revision; afterRev <= beforeRev {
		t.Fatalf("revision did not advance on resolution: %d -> %d", beforeRev, afterRev)
	}
}

// TestRefreshRestoredLimitClearsOnFailure pins the other half: when the
// restore probe cannot resolve a window, the unconfirmed persisted value is
// cleared (and returns to the provisional fallback) instead of masquerading
// as a confirmed limit.
func TestRefreshRestoredLimitClearsOnFailure(t *testing.T) {
	noLimitRetryThrottle(t)
	p := &flakyLimitProvider{} // reports 0 (unknown)
	m := NewManager(p, Settings{})
	m.RestoreLimit(64000)
	m.RefreshRestoredLimit(context.Background())
	if got := m.ResolvedContextLimit(); got != 0 {
		t.Fatalf("ResolvedContextLimit = %d, want 0 after failed refresh", got)
	}
	s := m.Snapshot(nil, nil)
	if s.LimitResolved || s.Limit != provisionalWindow || s.ContextSource != "fallback" {
		t.Fatalf("snapshot after failed refresh = %+v, want provisional fallback", s)
	}
}

// TestRetryDueAfterFailedProbe pins the read-path retry signal: a failed
// probe leaves RetryDue true (once the throttle passes), a successful probe
// clears it, and the retry is throttled in between.
func TestRetryDueAfterFailedProbe(t *testing.T) {
	p := &flakyLimitProvider{}
	m := NewManager(p, Settings{})
	m.EnsureContextLimit(context.Background()) // fails: unknown window
	if got := m.ResolvedContextLimit(); got != 0 {
		t.Fatalf("setup: ResolvedContextLimit = %d, want 0", got)
	}
	// Immediately after the failed attempt the throttle blocks a retry.
	if m.RetryDue() {
		t.Fatal("RetryDue = true inside the retry throttle window")
	}
	noLimitRetryThrottle(t)
	if !m.RetryDue() {
		t.Fatal("RetryDue = false after the throttle elapsed")
	}
	p.setLimit(200000)
	m.EnsureContextLimit(context.Background())
	if got := m.ResolvedContextLimit(); got != 200000 {
		t.Fatalf("resolved limit = %d, want 200000", got)
	}
	if m.RetryDue() {
		t.Fatal("RetryDue = true after a successful resolution")
	}
}

// TestRestoreEstimatePolicy pins the estimate warm-start contract: an
// unresolved estimate pre-warms the snapshot as provisional (no 16k fallback
// while validation runs), a resolved limit/pin takes precedence, and a failed
// probe keeps the estimate rather than clearing it to the fallback.
func TestRestoreEstimatePolicy(t *testing.T) {
	noLimitRetryThrottle(t)
	p := &flakyLimitProvider{} // reports 0
	m := NewManager(p, Settings{})
	m.RestoreLimit(0)
	m.RestoreEstimate(1000000)
	s := m.Snapshot(nil, nil)
	if s.Limit != 1000000 || s.LimitResolved || s.ContextSource == "fallback" {
		t.Fatalf("estimate snapshot = %+v, want provisional 1000000", s)
	}
	m.RefreshRestoredLimit(context.Background())
	if got := m.ContextLimit(); got != 1000000 {
		t.Fatalf("failed restore probe cleared the estimate: limit=%d", got)
	}
	if m.ResolvedContextLimit() != 0 {
		t.Fatal("estimate must stay unresolved")
	}
}
