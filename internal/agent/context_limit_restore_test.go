package agent

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"gogen/internal/contextmgr"
	"gogen/internal/llm"
)

// nCtxServer serves /v1/models with a single model whose provider JSON
// reports n_ctx, like a local llama.cpp / LM Studio endpoint.
func nCtxServer(t *testing.T, nCtx int) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"object":"list","data":[{"id":"m1","object":"model","n_ctx":` + strconv.Itoa(nCtx) + `}]}`))
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestRestoreRefreshesStaleContextLimit pins the restore refresh contract: a
// session snapshot persists the context limit that was resolved when it was
// saved, which may be the 128k display fallback (cold models.dev registry,
// an endpoint that was down, a pre-fix catalog/models.dev lookup). Restoring
// used to pre-warm that value and skip the refresh because it was positive,
// so the session kept the fallback for its whole life while /models already
// resolved the real window. Validation must re-resolve it.
func TestRestoreRefreshesStaleContextLimit(t *testing.T) {
	srv := nCtxServer(t, 262144)
	p := llm.NewOpenAIProvider("", "", srv.URL+"/v1", t.TempDir())
	cm := contextmgr.NewManager(p, contextmgr.Settings{})
	a := NewAgent(p, NewExecutor(t.TempDir()), cm)

	a.RestoreSessionLocal(SessionSnapshot{
		ContextLimit: 128000, // the stale fallback persisted with the session
		Model:        "m1",
		Messages:     []llm.Message{{Role: "user", Content: "hi"}},
	}, "sess-1")
	if got := a.ContextLimit(); got != 128000 {
		t.Fatalf("pre-warm: limit = %d, want 128000", got)
	}

	a.ValidateRestoredModel(t.Context(), "m1")
	if got := a.ContextLimit(); got != 262144 {
		t.Fatalf("after ValidateRestoredModel: limit = %d, want 262144", got)
	}
	if snap := a.ContextStats(t.Context()).Snapshot; !snap.LimitResolved {
		t.Fatal("refreshed limit must be marked resolved")
	}
}

// TestRestoreUnresolvableLimitStaysUnresolved pins the other half: when the
// provider cannot resolve the window (no n_ctx, no models.dev entry), the
// snapshot pre-warm is cleared by the refresh. Budgeting uses the provisional
// window and must NOT report the previous model's number as resolved — wire
// consumers then fall back to the model list instead of showing a stale fact.
func TestRestoreUnresolvableLimitStaysUnresolved(t *testing.T) {
	srv := modelsServer(t, "m1") // no n_ctx in the provider JSON
	p := llm.NewOpenAIProvider("", "", srv.URL+"/v1", t.TempDir())
	cm := contextmgr.NewManager(p, contextmgr.Settings{})
	a := NewAgent(p, NewExecutor(t.TempDir()), cm)

	a.RestoreSessionLocal(SessionSnapshot{
		ContextLimit: 64000,
		Model:        "m1",
		Messages:     []llm.Message{{Role: "user", Content: "hi"}},
	}, "sess-1")
	if got := a.ContextLimit(); got != 64000 {
		t.Fatalf("pre-warm: limit = %d, want 64000", got)
	}

	a.ValidateRestoredModel(t.Context(), "m1")

	if got := a.ContextLimit(); got != 0 {
		t.Fatalf("limit after failed refresh = %d, want 0 (unknown window)", got)
	}
	if got := a.Context.BudgetLimit(); got != 16*1024 {
		t.Fatalf("budget after failed refresh = %d, want the provisional 16384", got)
	}
	snap := a.ContextStats(t.Context()).Snapshot
	if snap.LimitResolved {
		t.Fatal("unresolvable window must not be reported as resolved")
	}
	if snap.Limit != 16*1024 || snap.ContextSource != "fallback" {
		t.Fatalf("snapshot = %+v, want provisional fallback budget", snap)
	}
}

// TestFreshSessionResolvesContextLimit is the control: without a restored
// snapshot the first use resolves the provider's real window.
func TestFreshSessionResolvesContextLimit(t *testing.T) {
	srv := nCtxServer(t, 262144)
	p := llm.NewOpenAIProvider("", "", srv.URL+"/v1", t.TempDir())
	cm := contextmgr.NewManager(p, contextmgr.Settings{})
	a := NewAgent(p, NewExecutor(t.TempDir()), cm)
	if err := p.SetModel("m1"); err != nil {
		t.Fatalf("SetModel: %v", err)
	}
	a.Context.EnsureContextLimit(t.Context())
	if got := a.ContextLimit(); got != 262144 {
		t.Fatalf("fresh session: limit = %d, want 262144", got)
	}
}

// TestUnresolvedLimitIsNotPersisted pins snapshot honesty: the display
// fallback of an unresolved window must not be written as the session's
// context limit, or a later restore pre-warms the guess as a resolved value.
func TestUnresolvedLimitIsNotPersisted(t *testing.T) {
	srv := modelsServer(t, "m1") // provider JSON has no n_ctx
	p := llm.NewOpenAIProvider("", "", srv.URL+"/v1", t.TempDir())
	cm := contextmgr.NewManager(p, contextmgr.Settings{})
	a := NewAgent(p, NewExecutor(t.TempDir()), cm)
	store := &stubSessionStore{}
	a.SessionStore = store
	a.SetSessionID("sess-persist")
	if err := p.SetModel("m1"); err != nil {
		t.Fatalf("SetModel: %v", err)
	}
	a.Context.EnsureContextLimit(t.Context()) // cannot resolve this window
	a.Messages = []llm.Message{{Role: "user", Content: "hi"}}
	a.FlushSession()

	snap, ok := store.sessions["sess-persist"]
	if !ok {
		t.Fatal("session was not persisted")
	}
	if snap.ContextLimit != 0 {
		t.Fatalf("persisted ContextLimit = %d, want 0 (unresolved window)", snap.ContextLimit)
	}
}

// TestValidatedRestoreLimitIsPersisted pins the restore persistence fix: a
// snapshot that carried no resolved context window (e.g. persisted while the
// window was unresolved) gets one from ValidateRestoredModel, and the change
// marks the session dirty so the next flush writes a full snapshot carrying
// the resolved ContextLimit. The next restore can then pre-warm the real
// window instead of starting at the provisional fallback.
func TestValidatedRestoreLimitIsPersisted(t *testing.T) {
	srv := nCtxServer(t, 262144)
	p := llm.NewOpenAIProvider("", "", srv.URL+"/v1", t.TempDir())
	cm := contextmgr.NewManager(p, contextmgr.Settings{})
	a := NewAgent(p, NewExecutor(t.TempDir()), cm)
	store := &stubSessionStore{}
	a.SessionStore = store
	a.SetSessionID("sess-restore-persist")
	a.RestoreSessionLocal(SessionSnapshot{
		Messages: []llm.Message{{Role: "user", Content: "hi"}},
		Model:    "m1",
	}, "sess-restore-persist")
	if got := a.ResolvedContextLimit(); got != 0 {
		t.Fatalf("setup: restored limit = %d, want 0 (snapshot had none)", got)
	}

	a.ValidateRestoredModel(t.Context(), "m1")
	if got := a.ResolvedContextLimit(); got != 262144 {
		t.Fatalf("limit after validation = %d, want 262144", got)
	}
	// The resolved window must mark the session dirty so the next flush
	// writes a full snapshot (deltas do not carry contextLimit).
	a.FlushPending()
	snap, ok := store.sessions["sess-restore-persist"]
	if !ok {
		t.Fatal("session was not persisted")
	}
	if snap.ContextLimit != 262144 {
		t.Fatalf("persisted ContextLimit = %d, want 262144", snap.ContextLimit)
	}
}

// registryWindowProvider reports a models.dev-style registry estimate (an
// unresolved window) so the persistence test can pin the estimate path.
type registryWindowProvider struct {
	statsStubProvider
	limit int
}

func (p *registryWindowProvider) ContextWindow(context.Context) (int, string, error) {
	return p.limit, "registry", nil
}

// TestValidatedRestoreEstimateIsPersisted pins the unconfirmed-estimate warm
// start: a registry-only window is stored as ContextLimitEstimate (never as a
// resolved ContextLimit), so the next restore shows the estimate provisionally
// instead of falling back to 16k while validation runs.
func TestValidatedRestoreEstimateIsPersisted(t *testing.T) {
	p := &registryWindowProvider{statsStubProvider: statsStubProvider{}, limit: 1000000}
	cm := contextmgr.NewManager(p, contextmgr.Settings{})
	a := NewAgent(p, NewExecutor(t.TempDir()), cm)
	store := &stubSessionStore{}
	a.SessionStore = store
	a.SetSessionID("sess-estimate")
	a.RestoreSessionLocal(SessionSnapshot{
		Messages: []llm.Message{{Role: "user", Content: "hi"}},
		Model:    "test-model",
	}, "sess-estimate")
	if got := a.ContextLimitEstimate(); got != 0 {
		t.Fatalf("setup: estimate = %d, want 0", got)
	}

	a.ValidateRestoredModel(t.Context(), "")
	if got := a.ResolvedContextLimit(); got != 0 {
		t.Fatalf("registry estimate must stay unresolved, got %d", got)
	}
	if got := a.ContextLimitEstimate(); got != 1000000 {
		t.Fatalf("estimate after validation = %d, want 1000000", got)
	}
	// The metadata change is persisted on the normal flush path.
	a.FlushPending()
	snap, ok := store.sessions["sess-estimate"]
	if !ok {
		t.Fatal("session was not persisted")
	}
	if snap.ContextLimit != 0 {
		t.Fatalf("resolved ContextLimit = %d, want 0 for a registry estimate", snap.ContextLimit)
	}
	if snap.ContextLimitEstimate != 1000000 {
		t.Fatalf("persisted ContextLimitEstimate = %d, want 1000000", snap.ContextLimitEstimate)
	}
}

// TestValidateRestoredModelNilProviderIsSafe pins the defensive contract of
// the validation entry point: an agent without a provider (the case its
// restoredModel guard anticipates) must skip model validation instead of
// panicking on the provider calls, while a context manager without a provider
// simply finds nothing to probe.
func TestValidateRestoredModelNilProviderIsSafe(t *testing.T) {
	cases := []struct {
		name string
		ctx  *contextmgr.Manager
	}{
		{name: "no context manager", ctx: nil},
		{name: "context manager without provider", ctx: contextmgr.NewManager(nil, contextmgr.Settings{})},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := NewAgent(nil, NewExecutor(t.TempDir()), tc.ctx)
			a.ValidateRestoredModel(t.Context(), "m1")
		})
	}
}
