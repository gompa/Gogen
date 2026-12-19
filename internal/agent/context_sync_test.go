package agent

import (
	"context"
	"sync"
	"testing"
	"time"

	"gogen/internal/contextmgr"
	"gogen/internal/llm"
)

// syncProvider is a race-safe provider whose window can change between checks.
type syncProvider struct {
	statsStubProvider
	mu    sync.Mutex
	limit int
}

func (p *syncProvider) ModelContextLimit(context.Context) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.limit, nil
}

func (p *syncProvider) setLimit(n int) {
	p.mu.Lock()
	p.limit = n
	p.mu.Unlock()
}

// TestRequestContextSyncNotifiesHost pins the central component contract:
// RequestContextSync runs the check off the caller goroutine, resolves the
// window, and fires the context-changed hook so hosts refresh their UI.
func TestRequestContextSyncNotifiesHost(t *testing.T) {
	p := &syncProvider{}
	p.setLimit(64000)
	cm := contextmgr.NewManager(p, contextmgr.Settings{})
	a := NewAgent(p, &Executor{WorkingDir: "."}, cm)
	notified := make(chan struct{}, 1)
	a.SetContextChangedHook(func() {
		select {
		case notified <- struct{}{}:
		default:
		}
	})
	a.RequestContextSync(ContextSyncTurn)
	deadline := time.Now().Add(3 * time.Second)
	for cm.ResolvedContextLimit() != 64000 {
		if time.Now().After(deadline) {
			t.Fatalf("request sync did not resolve the window: limit=%d", cm.ResolvedContextLimit())
		}
		time.Sleep(5 * time.Millisecond)
	}
	select {
	case <-notified:
	case <-time.After(2 * time.Second):
		t.Fatal("context-changed hook was not notified after a resolving sync")
	}
}

// TestSyncContextWindowRouteClearsUsageAndResolves verifies the route-change
// policy clears the previous endpoint's window/usage baseline and probes the
// new route in one component call.
func TestSyncContextWindowRouteClearsUsageAndResolves(t *testing.T) {
	p := &syncProvider{}
	p.setLimit(32000)
	cm := contextmgr.NewManager(p, contextmgr.Settings{})
	a := NewAgent(p, &Executor{WorkingDir: "."}, cm)
	a.SyncContextWindow(context.Background(), ContextSyncTurn)
	if a.ResolvedContextLimit() != 32000 {
		t.Fatalf("setup limit = %d, want 32000", a.ResolvedContextLimit())
	}
	a.recordTurnUsage(&llm.Usage{PromptTokens: 100, CompletionTokens: 1, TotalTokens: 101})
	p.setLimit(48000)
	if !a.SyncContextWindow(context.Background(), ContextSyncRoute) {
		t.Fatal("route sync reported no change")
	}
	if got := a.ResolvedContextLimit(); got != 48000 {
		t.Fatalf("route sync limit = %d, want 48000", got)
	}
	if a.ContextStats(context.Background()).LastUsage != nil {
		t.Fatal("route sync must clear the previous route's usage baseline")
	}
}
