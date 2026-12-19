package server

import (
	"gogen/internal/agent"
	"gogen/internal/config"
	"gogen/internal/contextmgr"
	"gogen/internal/liveconfig"
)

// serverLiveTarget adapts *Server to liveconfig.Target so the shared policy
// can drive the web host's runtime surface. Workspace-backed operations
// tolerate a nil workspace (tests and hand-built runtimes).
type serverLiveTarget struct{ s *Server }

var _ liveconfig.Target = serverLiveTarget{}

// applyLiveKey returns a fieldSpec applyLive callback running the shared
// live-config policy for key. The TUI calls the same liveconfig.Apply with
// its own Target, so the two hosts cannot drift on a shared setting.
func applyLiveKey(key string) func(*Server, *config.Config) {
	return func(s *Server, r *config.Config) {
		liveconfig.Apply(serverLiveTarget{s: s}, key, r)
	}
}

func (t serverLiveTarget) ws() *Workspace {
	if t.s == nil {
		return nil
	}
	return t.s.ws
}

func (t serverLiveTarget) Exec() *agent.Executor {
	if ws := t.ws(); ws != nil {
		return ws.Exec
	}
	return nil
}

func (t serverLiveTarget) EachAgent(fn func(*agent.Agent)) {
	if t.s == nil || t.s.registry == nil {
		return
	}
	for _, rt := range t.s.registry.runtimes() {
		if rt != nil && rt.agent != nil {
			fn(rt.agent)
		}
	}
}

func (t serverLiveTarget) UpdateContextSettings(fn func(*contextmgr.Settings)) {
	if t.s == nil || t.s.registry == nil {
		return
	}
	for _, rt := range t.s.registry.runtimes() {
		if rt == nil || rt.agent == nil || rt.agent.Context == nil {
			continue
		}
		rt.agent.Context.UpdateSettingsFunc(func(cur contextmgr.Settings) contextmgr.Settings {
			fn(&cur)
			return cur
		})
	}
}

func (t serverLiveTarget) SetContextLimit(limit int) {
	if t.s == nil || t.s.registry == nil {
		return
	}
	for _, rt := range t.s.registry.runtimes() {
		if rt != nil && rt.agent != nil && rt.agent.Context != nil {
			rt.agent.Context.SetConfiguredLimit(limit)
		}
	}
}

func (t serverLiveTarget) SetSessionRetention(maxCount, maxAgeDays int) {
	ws := t.ws()
	if ws == nil || ws.Store == nil {
		return
	}
	ws.Store.SetRetention(maxCount, maxAgeDays)
	t.s.pruneSessions()
}

func (t serverLiveTarget) SetBoard(on bool) {
	ws := t.ws()
	if ws == nil {
		return
	}
	ws.SetBoardEnabled(on)
	t.s.applyBoardManagerToAll()
}

func (t serverLiveTarget) SetBoardItemLimit() {
	if ws := t.ws(); ws != nil {
		ws.ApplyBoardItemLimit()
	}
}

func (t serverLiveTarget) SetSkills(on bool) {
	if ws := t.ws(); ws != nil {
		ws.SetSkillsEnabled(on)
	}
}

func (t serverLiveTarget) SetTerminal(on bool) {
	if ws := t.ws(); ws != nil {
		ws.SetTerminalEnabled(on)
	}
}

func (t serverLiveTarget) SetCodeIndex(on bool) {
	if ws := t.ws(); ws != nil {
		ws.SetCodeIndexEnabled(on)
	}
}

func (t serverLiveTarget) SetReviewAgent(on bool) {
	if ws := t.ws(); ws != nil {
		ws.SetReviewAgentEnabled(on)
	}
}

func (t serverLiveTarget) SetSubagent(on bool) {
	if ws := t.ws(); ws != nil {
		ws.SetSubagentEnabled(on)
	}
}

func (t serverLiveTarget) SetSubagentMaxDepth(depth int) {
	if ws := t.ws(); ws != nil {
		ws.SetSubagentMaxDepth(depth)
	}
}

func (t serverLiveTarget) SetSubagentMaxConcurrent(n int) {
	if ws := t.ws(); ws != nil {
		ws.SetSubagentMaxConcurrent(n)
	}
}

func (t serverLiveTarget) SetAutomations(on bool) {
	ws := t.ws()
	if ws != nil {
		ws.SetAutomationsEnabled(on)
	}
	if t.s == nil {
		return
	}
	if on {
		t.s.startAutomations()
	} else {
		t.s.stopAutomations()
	}
}

func (t serverLiveTarget) SetJoinQueued(on bool) {
	if ws := t.ws(); ws != nil {
		ws.SetJoinQueued(on)
	}
}

func (t serverLiveTarget) SyncCodeIndexWatch() {
	if ws := t.ws(); ws != nil {
		ws.SyncCodeIndexWatch()
	}
}
