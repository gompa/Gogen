package subagents

import (
	"strings"
	"testing"

	"gogen/internal/agent"
	"gogen/internal/llm"
	"gogen/internal/session"
)

// savedChild writes one nested (subagent) session record under its parent.
func savedChild(t *testing.T, store *session.Store, dir, id, parentID, status, summary string) {
	t.Helper()
	snap := session.SessionSnapshot{
		WorkingDir:      dir,
		Model:           "m",
		Messages:        []llm.Message{{Role: "user", Content: "job"}},
		ParentID:        parentID,
		SubagentStatus:  status,
		SubagentSummary: summary,
	}
	if err := store.Save(id, snap); err != nil {
		t.Fatal(err)
	}
}

// TestPersistedHostHelpersAreParentScoped pins the authorization boundary the
// two hosts share: a caller sees and resolves only its own children.
func TestPersistedHostHelpersAreParentScoped(t *testing.T) {
	dir := t.TempDir()
	store := session.NewStoreWithOptions(true, session.StoreOptions{})
	savedChild(t, store, dir, "child-a", "parent-1", "success", "report A")
	savedChild(t, store, dir, "child-b", "parent-1", "failed", "boom")
	savedChild(t, store, dir, "child-other", "parent-2", "success", "not yours")

	caller := &agent.Agent{SessionID: "parent-1"}

	got := PersistedChildrenFromStore(store, dir, caller)
	if len(got) != 2 {
		t.Fatalf("children = %+v, want the caller's two", got)
	}
	seen := map[string]PersistedChild{}
	for _, c := range got {
		seen[c.ID] = c
	}
	if _, ok := seen["child-other"]; ok {
		t.Fatal("another parent's child is listed")
	}
	if c := seen["child-a"]; c.Status != "success" || c.Messages != 1 || c.Label == "" {
		t.Fatalf("child-a = %+v", c)
	}
	if c := seen["child-b"]; c.Status != "failed" {
		t.Fatalf("child-b = %+v", c)
	}

	if msg, ok := PersistedResultFromStore(store, dir, caller, "child-a"); !ok || !strings.Contains(msg, "report A") {
		t.Fatalf("child-a result = %q ok=%v", msg, ok)
	}
	if msg, ok := PersistedResultFromStore(store, dir, caller, "child-b"); !ok || !strings.Contains(msg, "failed") || !strings.Contains(msg, "boom") {
		t.Fatalf("child-b result = %q ok=%v", msg, ok)
	}
	if _, ok := PersistedResultFromStore(store, dir, caller, "child-other"); ok {
		t.Fatal("another parent's child resolved")
	}
	if _, ok := PersistedResultFromStore(store, dir, caller, "missing"); ok {
		t.Fatal("unknown child resolved")
	}
	// No store or no caller is a quiet miss, never a panic.
	if got := PersistedChildrenFromStore(nil, dir, caller); got != nil {
		t.Fatalf("nil store listed %+v", got)
	}
	if got := PersistedChildrenFromStore(store, dir, nil); got != nil {
		t.Fatalf("nil caller listed %+v", got)
	}
	if _, ok := PersistedResultFromStore(nil, dir, caller, "child-a"); ok {
		t.Fatal("nil store resolved a child")
	}
}
