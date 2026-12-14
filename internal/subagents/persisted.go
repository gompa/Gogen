package subagents

import (
	"fmt"

	"gogen/internal/agent"
	"gogen/internal/session"
)

// PersistedChildrenFromStore is the one implementation of
// Host.PersistedChildren: the caller's SAVED nested (subagent) sessions,
// newest first, read from the session store.
//
// Both hosts (web and TUI) call it. The ParentID filter it applies is an
// authorization boundary — a model must never see another parent's children —
// so it lives once instead of in two host copies that could drift.
//
// Best effort: a store error yields no saved section rather than failing the
// tool call (the live listing is still useful), and the store's own 1-second
// list cache keeps a repeated call cheap. nil when there is no store.
func PersistedChildrenFromStore(store *session.Store, workingDir string, caller *agent.Agent) []PersistedChild {
	if store == nil || caller == nil {
		return nil
	}
	list, err := store.List(workingDir)
	if err != nil {
		return nil
	}
	var out []PersistedChild
	for _, info := range list {
		if info.ParentID == "" || info.ParentID != caller.SessionID {
			continue
		}
		label := info.Label
		if label == "" {
			label = info.ID
		}
		out = append(out, PersistedChild{
			ID:       info.ID,
			Label:    label,
			Status:   info.SubagentStatus,
			Messages: info.MessageCount,
			Updated:  info.UpdatedTime(),
		})
	}
	return out
}

// PersistedResultFromStore is the one implementation of
// Host.PersistedResult: resolve a released child from the session store.
//
// The ParentID check is the authorization boundary — a model must not
// retrieve a nested session belonging to another parent — and it is the same
// one PersistedChildrenFromStore applies, which is why both live here.
func PersistedResultFromStore(store *session.Store, workingDir string, caller *agent.Agent, childID string) (string, bool) {
	if store == nil || caller == nil || childID == "" {
		return "", false
	}
	info := store.Info(workingDir, childID)
	if info == nil || info.ParentID != caller.SessionID {
		return "", false
	}
	switch info.SubagentStatus {
	case "success":
		return fmt.Sprintf("Subagent %s finished.\n\n%s", childID, info.SubagentSummary), true
	case "failed":
		return fmt.Sprintf("Subagent %s failed.\n\n%s", childID, info.SubagentSummary), true
	default:
		return fmt.Sprintf("Subagent %s has no persisted terminal result yet; it may have been interrupted before completion.", childID), true
	}
}
