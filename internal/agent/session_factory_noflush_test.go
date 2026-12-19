package agent

import (
	"os"
	"path/filepath"
	"testing"

	"gogen/internal/config"
	"gogen/internal/llm"
	"gogen/internal/llm/llmtest"
	"gogen/internal/session"
)

// TestSessionFactoryConstructionDoesNotFlush pins REVIEW_FINDINGS #10b:
// NewSessionAgent is called BEFORE the runtime is registered
// (loadOrCreateRuntime), so a construction-time flush — the seeded thinking
// level used to call SetThinkingLevel, which flushes — would write over the
// session file even when a concurrent attach builds its own agent for the same
// session. Construction must seed the level in memory and leave persistence to
// the normal flush path.
func TestSessionFactoryConstructionDoesNotFlush(t *testing.T) {
	dir := t.TempDir()
	store := session.NewStoreWithOptions(true, session.StoreOptions{})
	prov := llmtest.NewMockProvider()
	exec := NewExecutor(dir)
	const id = "construct-me"

	// A restored snapshot with content and an EMPTY thinking level: this is the
	// legacy shape whose seeded default used to flush a full snapshot.
	snap := &SessionSnapshot{
		WorkingDir: dir,
		Messages:   []llm.Message{{Role: "user", Content: "restored content"}},
	}
	a := NewSessionAgent(SessionAgentOptions{
		Provider:      prov,
		Executor:      exec,
		Store:         store,
		Config:        &config.Config{ContextLimit: 128000},
		WorkingDir:    dir,
		ThinkingLevel: ThinkingMedium,
	}, snap, id)

	if a.ThinkingLevel != ThinkingMedium {
		t.Fatalf("seeded thinking level = %q, want medium", a.ThinkingLevel)
	}
	if _, err := os.Stat(filepath.Join(dir, ".gogen", "sessions", id+".json")); !os.IsNotExist(err) {
		t.Fatalf("construction persisted the session file (err=%v); it must be side-effect-free", err)
	}
}
