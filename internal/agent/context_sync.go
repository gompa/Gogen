package agent

import (
	"context"
	"sync"
	"time"
)

// ContextSyncReason selects the policy for a context-window reconciliation.
type ContextSyncReason int

const (
	// ContextSyncRetry re-probes an unresolved window from a read path
	// (ContextStats) after a previous probe failed.
	ContextSyncRetry ContextSyncReason = iota
	// ContextSyncTurn resolves/refreshes the window before a turn or manual
	// compaction, and when the first turn needs the provider's model
	// auto-select.
	ContextSyncTurn
	// ContextSyncSettings reconciles the window after context budget/mode
	// settings changed: probes only when no resolved window remains.
	ContextSyncSettings
	// ContextSyncRestore validates a restored session: the persisted window
	// stays visible while the probe runs (if the restored model is unchanged).
	ContextSyncRestore
	// ContextSyncModel drops the previous model's window and resolves the new
	// model's window.
	ContextSyncModel
	// ContextSyncRoute handles an endpoint/provider change: clear the previous
	// route's usage baseline and window, then resolve the new route.
	ContextSyncRoute
)

// contextSyncTimeout bounds one reconciliation pass launched by
// RequestContextSync. Provider probes carry their own tighter bounds; this
// also keeps a third-party provider from running a background pass unbounded.
const contextSyncTimeout = 15 * time.Second

// contextSync groups the per-session context-window reconciliation state:
// coalescing of background passes and the host notification hook. It is the
// single entry point (SyncContextWindow / RequestContextSync) every host and
// setter uses to check the context window.
type contextSync struct {
	// syncMu guards syncRunning/syncPending. Leaf lock: never call out while
	// held.
	syncMu      sync.Mutex
	syncRunning bool
	syncPending map[ContextSyncReason]bool

	// contextHookMu serializes install/read of contextHook (same contract as
	// OnModelChanged: the hook fires from background goroutines and must not
	// block).
	contextHookMu sync.RWMutex
	contextHook   func()
}

// SetContextChangedHook installs the callback the context-sync component
// fires when a background reconciliation changes the session's window state.
// It is separate from OnModelChanged so a fresh session with no model
// validation can still receive context-window refreshes. Passing nil clears
// the hook. Thread-safe.
func (a *Agent) SetContextChangedHook(fn func()) {
	a.contextHookMu.Lock()
	a.contextHook = fn
	a.contextHookMu.Unlock()
}

// contextChangedHook returns the installed context-sync callback, or nil.
func (a *Agent) contextChangedHook() func() {
	a.contextHookMu.RLock()
	defer a.contextHookMu.RUnlock()
	return a.contextHook
}

// notifyContextChanged tells the host UI that model/context state may have
// changed. Prefers the dedicated context hook and falls back to the
// model-change hook so existing host wiring keeps working.
func (a *Agent) notifyContextChanged() {
	if h := a.contextChangedHook(); h != nil {
		h()
		return
	}
	if h := a.modelChangedHook(); h != nil {
		h()
	}
}

// ContextLimitEstimate exposes the manager's best-known unconfirmed window
// (see contextmgr.Manager.ContextLimitEstimate) for persistence.
func (a *Agent) ContextLimitEstimate() int {
	if a == nil || a.Context == nil {
		return 0
	}
	return a.Context.ContextLimitEstimate()
}

// SyncContextWindow is the single entry point for context-window checks. It
// applies the policy for reason, runs synchronously bounded by ctx, and
// reports whether the snapshot-visible window state changed.
//
// Hosts should call this (or RequestContextSync for a coalesced background
// pass) instead of calling the context manager's refresh methods directly, so
// restore validation, model switches, provider/settings sweeps, and retries
// all share one policy and one notification path.
func (a *Agent) SyncContextWindow(ctx context.Context, reason ContextSyncReason) bool {
	if a == nil || a.Context == nil {
		return false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	before := a.Context.Revision()
	switch reason {
	case ContextSyncModel:
		a.Context.RefreshAfterModelChange(ctx)
	case ContextSyncRoute:
		a.InvalidateProviderContext()
		a.Context.EnsureContextLimit(ctx)
	case ContextSyncRestore:
		a.Context.RefreshRestoredLimit(ctx)
	case ContextSyncSettings:
		if a.Context.ResolvedContextLimit() == 0 {
			a.Context.EnsureContextLimit(ctx)
		}
	case ContextSyncRetry, ContextSyncTurn:
		a.Context.EnsureContextLimit(ctx)
	default:
		a.Context.EnsureContextLimit(ctx)
	}
	return a.Context.Revision() != before
}

// RequestContextSync schedules SyncContextWindow on a coalesced background
// goroutine with its own bounded timeout, then notifies the host hook when the
// window state changed. It never blocks the caller and never runs provider I/O
// on the caller's goroutine. Requests that arrive while a pass is running are
// coalesced into one follow-up pass; whichever host setter/read path asks, the
// same component performs the check.
func (a *Agent) RequestContextSync(reason ContextSyncReason) {
	if a == nil || a.Context == nil {
		return
	}
	a.syncMu.Lock()
	if a.syncRunning {
		if a.syncPending == nil {
			a.syncPending = make(map[ContextSyncReason]bool)
		}
		a.syncPending[reason] = true
		a.syncMu.Unlock()
		return
	}
	a.syncRunning = true
	a.syncMu.Unlock()

	go func(first ContextSyncReason) {
		current := first
		for {
			ctx, cancel := context.WithTimeout(context.Background(), contextSyncTimeout)
			changed := a.SyncContextWindow(ctx, current)
			cancel()
			if changed {
				a.notifyContextChanged()
			}
			a.syncMu.Lock()
			if len(a.syncPending) == 0 {
				a.syncRunning = false
				a.syncMu.Unlock()
				return
			}
			current = takeContextSyncReason(a.syncPending)
			a.syncMu.Unlock()
		}
	}(reason)
}

// takeContextSyncReason removes and returns the highest-priority queued reason.
// Caller holds syncMu. Priority runs strongest invalidation first so a queued
// route/model change is not lost behind a lighter settings/retry pass.
func takeContextSyncReason(pending map[ContextSyncReason]bool) ContextSyncReason {
	order := []ContextSyncReason{
		ContextSyncRoute,
		ContextSyncModel,
		ContextSyncRestore,
		ContextSyncSettings,
		ContextSyncTurn,
		ContextSyncRetry,
	}
	for _, r := range order {
		if pending[r] {
			delete(pending, r)
			return r
		}
	}
	// Defensive fallback for an unknown reason value.
	for r := range pending {
		delete(pending, r)
		return r
	}
	return ContextSyncRetry
}
