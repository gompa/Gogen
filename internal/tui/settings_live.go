package tui

import (
	"gogen/internal/agent"
	"gogen/internal/contextmgr"
)

// tuiLiveTarget adapts the TUI settings host to liveconfig.Target. It shares
// the workspace and live-agent sweep the settings panel already uses;
// workspace-backed operations tolerate a nil workspace (tests and
// single-session embeds), falling through to the in-memory overlay only.
type tuiLiveTarget struct{ h *settingsHost }

func (t tuiLiveTarget) Exec() *agent.Executor {
	if ws := t.h.ws(); ws != nil {
		return ws.Exec
	}
	return nil
}

func (t tuiLiveTarget) EachAgent(fn func(*agent.Agent)) { t.h.eachAgent(fn) }

func (t tuiLiveTarget) UpdateContextSettings(fn func(*contextmgr.Settings)) { t.h.eachContext(fn) }

func (t tuiLiveTarget) SetContextLimit(limit int) {
	t.h.eachAgent(func(a *agent.Agent) {
		if a.Context != nil {
			a.Context.SetConfiguredLimit(limit)
		}
	})
}

func (t tuiLiveTarget) SetSessionRetention(maxCount, maxAgeDays int) {
	ws := t.h.ws()
	if ws == nil || ws.Store == nil {
		return
	}
	ws.Store.SetRetention(maxCount, maxAgeDays)
	if t.h.m == nil || t.h.m.lives == nil {
		return
	}
	keep := make([]string, 0, len(t.h.m.lives.sessions))
	for _, s := range t.h.m.lives.sessions {
		if s != nil && s.agent != nil && s.agent.SessionID != "" {
			keep = append(keep, s.agent.SessionID)
		}
	}
	ws.Store.Prune(ws.GetWorkingDir(), keep...)
}

func (t tuiLiveTarget) SetBoard(on bool) {
	if t.h.ws() != nil {
		t.h.applyBoard(on)
	}
}

func (t tuiLiveTarget) SetBoardItemLimit() {
	if ws := t.h.ws(); ws != nil {
		ws.ApplyBoardItemLimit()
	}
}

func (t tuiLiveTarget) SetSkills(on bool) {
	if ws := t.h.ws(); ws != nil {
		ws.SetSkillsEnabled(on)
	}
}

func (t tuiLiveTarget) SetTerminal(on bool) {
	if ws := t.h.ws(); ws != nil {
		ws.SetTerminalEnabled(on)
	}
}

func (t tuiLiveTarget) SetCodeIndex(on bool) {
	if ws := t.h.ws(); ws != nil {
		ws.SetCodeIndexEnabled(on)
	}
}

func (t tuiLiveTarget) SetReviewAgent(on bool) {
	if ws := t.h.ws(); ws != nil {
		ws.SetReviewAgentEnabled(on)
	}
}

func (t tuiLiveTarget) SetSubagent(on bool) {
	if ws := t.h.ws(); ws != nil {
		ws.SetSubagentEnabled(on)
	}
	if on && t.h.m != nil {
		// The flag alone cannot expose the tool: featureTools also requires
		// a non-nil spawner. Enabling installs the host spawner on the
		// workspace and every live session agent; disabling only clears the
		// flag, so running children keep their host.
		t.h.m.installLiveSubagentSpawner()
	}
}

func (t tuiLiveTarget) SetSubagentMaxDepth(depth int) {
	if ws := t.h.ws(); ws != nil {
		ws.SetSubagentMaxDepth(depth)
	}
}

func (t tuiLiveTarget) SetSubagentMaxConcurrent(n int) {
	if ws := t.h.ws(); ws != nil {
		ws.SetSubagentMaxConcurrent(n)
	}
}

func (t tuiLiveTarget) SetAutomations(on bool) {
	if ws := t.h.ws(); ws != nil {
		ws.SetAutomationsEnabled(on)
	}
	// The scheduler is a host resource, not an agent flag: drive the host
	// handle too (nil in tests, where only the flag changes).
	if t.h.m != nil {
		t.h.m.automations.Sync(on)
	}
}

func (t tuiLiveTarget) SetJoinQueued(on bool) {
	if ws := t.h.ws(); ws != nil {
		ws.SetJoinQueued(on)
	}
}

func (t tuiLiveTarget) SyncCodeIndexWatch() {
	if ws := t.h.ws(); ws != nil {
		ws.SyncCodeIndexWatch()
	}
}
