// Package liveconfig owns the config-key → live-runtime-effect policy shared
// by the web server's runtime-config registry and the TUI settings panel.
//
// The two hosts expose different runtime structures, so they supply their
// workspace, session-agent sweep and host-specific wiring through Target. The
// per-key decisions live here once, so a fix cannot land in one host only.
package liveconfig

import (
	"strings"

	"gogen/internal/agent"
	"gogen/internal/config"
	"gogen/internal/contextmgr"
	"gogen/internal/onoff"
	"gogen/internal/treesitter"
)

// Target is the live runtime surface a config change applies to. Both the web
// server and the TUI implement it through small adapters over their shared
// workspace and live session registry. Workspace-backed methods must tolerate
// a host without a workspace (tests and single-session embeds).
type Target interface {
	// Exec returns the shared command executor, or nil when the host has no
	// live workspace.
	Exec() *agent.Executor
	// EachAgent calls fn for every live session agent.
	EachAgent(fn func(*agent.Agent))
	// UpdateContextSettings merges fn into every live session's context
	// manager settings under that manager's lock.
	UpdateContextSettings(fn func(*contextmgr.Settings))
	// SetContextLimit records an explicit window pin on every live context
	// manager (zero clears it).
	SetContextLimit(limit int)
	// SetSessionRetention updates the session store's retention policy and
	// prunes it using the host's live-session keep set.
	SetSessionRetention(maxCount, maxAgeDays int)
	// SetBoard toggles the board feature and pushes the manager link.
	SetBoard(on bool)
	// SetBoardItemLimit pushes the configured ticket cap to the shared board
	// manager.
	SetBoardItemLimit()
	// SetSkills toggles the skills feature flag.
	SetSkills(on bool)
	// SetTerminal toggles the terminal tool flag.
	SetTerminal(on bool)
	// SetCodeIndex toggles the code-index feature flag.
	SetCodeIndex(on bool)
	// SetReviewAgent toggles the auto-review trigger flag.
	SetReviewAgent(on bool)
	// SetSubagent toggles the subagent feature flag (and the host's spawner
	// wiring when enabling).
	SetSubagent(on bool)
	// SetSubagentMaxDepth sets the maximum nested subagent depth.
	SetSubagentMaxDepth(depth int)
	// SetSubagentMaxConcurrent sets the per-parent concurrent child cap.
	SetSubagentMaxConcurrent(n int)
	// SetAutomations toggles the automations flag and the host scheduler.
	SetAutomations(on bool)
	// SetJoinQueued toggles joining queued user messages into one turn.
	SetJoinQueued(on bool)
	// SyncCodeIndexWatch reconciles the code-index filesystem watch with the
	// current feature and watch switches.
	SyncCodeIndexWatch()
}

// ContextField returns the context-manager settings mutation for one
// context-owned config key, or nil when key is not context-owned. Callers
// apply it under UpdateSettingsFunc so it merges with the live settings
// instead of replacing them. contextLimit is handled separately (it is a pin,
// not a settings field merge).
func ContextField(key string) func(*contextmgr.Settings, *config.Config) {
	switch key {
	case "contextManagement":
		return func(s *contextmgr.Settings, c *config.Config) { s.ContextManagement = c.ContextManagement }
	case "contextOverrides":
		return func(s *contextmgr.Settings, c *config.Config) { s.ContextOverrides = c.ContextOverrides }
	case "compactThreshold":
		return func(s *contextmgr.Settings, c *config.Config) { s.CompactThreshold = c.CompactThreshold }
	case "compactKeepRecentMessages":
		return func(s *contextmgr.Settings, c *config.Config) {
			s.CompactKeepRecentMessages = c.CompactKeepRecentMessages
		}
	case "maxToolResultBytes":
		return func(s *contextmgr.Settings, c *config.Config) { s.MaxToolResultBytes = c.MaxToolResultBytes }
	case "compactReserveTokens":
		return func(s *contextmgr.Settings, c *config.Config) { s.CompactReserveTokens = c.CompactReserveTokens }
	case "compactLastResort":
		return func(s *contextmgr.Settings, c *config.Config) { s.CompactLastResort = c.CompactLastResort }
	case "smartCompact":
		return func(s *contextmgr.Settings, c *config.Config) { s.SmartCompact = onoff.Enabled(c.SmartCompact) }
	case "contextMode":
		return func(s *contextmgr.Settings, c *config.Config) { s.DeepDive = c.DeepDiveContext() }
	}
	return nil
}

// Apply pushes one committed config key to its live target and reports
// whether the key is part of the shared policy. Host-only keys (web tunnel,
// status display, MCP lifecycle, prompt templates, job notices) return false
// and stay with their host.
//
// The caller must have already validated and stored the value in c (the
// runtime overlay).
func Apply(t Target, key string, c *config.Config) bool {
	if t == nil || c == nil {
		return false
	}
	switch key {
	case "commandSafety", "commandAllowlist":
		if ex := t.Exec(); ex != nil {
			ex.SetCommandGuard(c.CommandSafetyMode, agent.ParseAllowlist(c.CommandAllowlist))
		}
	case "commandApproval":
		if ex := t.Exec(); ex != nil {
			ex.SetCommandApproval(!strings.EqualFold(c.CommandApproval, "off"))
		}
	case "deleteApproval":
		if ex := t.Exec(); ex != nil {
			ex.SetDeleteApproval(!strings.EqualFold(c.DeleteApproval, "off"))
		}
	case "commandSandbox":
		if ex := t.Exec(); ex != nil {
			ex.SetSandbox(c.CommandSandbox)
		}
	case "commandIdleTimeoutSecs":
		if ex := t.Exec(); ex != nil {
			ex.SetIdleTimeout(config.SecondsDuration(c.CommandIdleTimeoutSecs))
		}
	case "commandMaxDurationSecs":
		if ex := t.Exec(); ex != nil {
			ex.SetMaxCommandDuration(config.SecondsDuration(c.CommandMaxDurationSecs))
		}
	case "contextLimit":
		t.SetContextLimit(c.ContextLimit)
	case "contextManagement", "contextOverrides", "compactThreshold", "compactKeepRecentMessages",
		"maxToolResultBytes", "compactReserveTokens", "compactLastResort", "smartCompact", "contextMode":
		if field := ContextField(key); field != nil {
			t.UpdateContextSettings(func(s *contextmgr.Settings) { field(s, c) })
		}
		if key == "contextManagement" || key == "contextOverrides" || key == "maxToolResultBytes" {
			if ex := t.Exec(); ex != nil {
				ex.SetMaxToolOutputBytes(c.ToolOutputCap())
			}
		}
	case "webFetch", "webFetchMode", "webAllowedDomains":
		agent.ConfigureWebFetch(onoff.Enabled(c.WebFetch), c.WebFetchMode, c.WebAllowedDomains)
	case "webSearch":
		agent.ConfigureWebSearchEnabled(onoff.Enabled(c.WebSearch))
	case "webSearchBackend", "webSearchApiKey":
		agent.ConfigureWebSearch(c.WebSearchBackend, c.WebSearchAPIKey)
	case "treesitter", "treesitterLangs":
		treesitter.Configure(onoff.Enabled(c.TreeSitter), c.TreeSitterLangs)
	case "outputSpill":
		agent.ConfigureOutputSpill(onoff.Enabled(c.OutputSpill))
	case "board":
		t.SetBoard(onoff.Enabled(c.Board))
	case "skills":
		t.SetSkills(onoff.Enabled(c.Skills))
	case "terminal":
		t.SetTerminal(onoff.Enabled(c.Terminal))
	case "codeIndex":
		t.SetCodeIndex(onoff.Enabled(c.CodeIndex))
		t.SyncCodeIndexWatch()
	case "reviewAgent":
		t.SetReviewAgent(onoff.Enabled(c.ReviewAgent))
	case "testCommand", "lintCommand":
		testCommand, lintCommand := c.TestCommand, c.LintCommand
		t.EachAgent(func(a *agent.Agent) { a.SetTestLintCommands(testCommand, lintCommand) })
	case "agentInstructions":
		on := onoff.Enabled(c.AgentInstructions)
		t.EachAgent(func(a *agent.Agent) {
			a.SetInstructionsEnabled(on)
			if on {
				// The section only renders while the flag is on, so enabling
				// re-renders from the agent's current working dir.
				a.RefreshWorkspaceInstructions(a.WorkingDirSnapshot())
			}
		})
	case "sessionMaxCount", "sessionMaxAgeDays":
		t.SetSessionRetention(c.SessionMaxCount, c.SessionMaxAgeDays)
	case "preserveReasoning":
		mode := c.PreserveReasoning
		t.EachAgent(func(a *agent.Agent) {
			if p, ok := a.Provider.(interface{ SetPreserveReasoningMode(string) }); ok {
				p.SetPreserveReasoningMode(mode)
			}
		})
	case "boardMaxItems":
		t.SetBoardItemLimit()
	case "subagent":
		t.SetSubagent(onoff.Enabled(c.Subagent))
	case "subagentMaxDepth":
		t.SetSubagentMaxDepth(c.SubagentMaxDepth)
	case "subagentMaxConcurrent":
		t.SetSubagentMaxConcurrent(c.SubagentMaxConcurrent)
	case "automations":
		t.SetAutomations(onoff.Enabled(c.Automations))
	case "joinQueued":
		t.SetJoinQueued(c.JoinQueuedEnabled())
	case "codeIndexProvider", "codeIndexWatch":
		t.SyncCodeIndexWatch()
	default:
		return false
	}
	return true
}
