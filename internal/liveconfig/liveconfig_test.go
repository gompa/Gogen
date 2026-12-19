package liveconfig

import (
	"fmt"
	"testing"
	"time"

	"gogen/internal/agent"
	"gogen/internal/config"
	"gogen/internal/contextmgr"
)

// recordTarget is a minimal Target that records the calls the shared policy
// makes. It applies UpdateContextSettings to a Settings value so field
// mappings can be asserted too.
type recordTarget struct {
	exec       *agent.Executor
	calls      []string
	agentCalls int
	ctxCalls   int
	settings   contextmgr.Settings
}

func (r *recordTarget) add(s string) { r.calls = append(r.calls, s) }

func (r *recordTarget) hasCall(want string) bool {
	for _, c := range r.calls {
		if c == want {
			return true
		}
	}
	return false
}

func (r *recordTarget) Exec() *agent.Executor { return r.exec }

func (r *recordTarget) EachAgent(func(*agent.Agent)) {
	r.agentCalls++
	r.add("EachAgent")
}

func (r *recordTarget) UpdateContextSettings(fn func(*contextmgr.Settings)) {
	r.ctxCalls++
	r.add("UpdateContextSettings")
	fn(&r.settings)
}

func (r *recordTarget) SetContextLimit(limit int) {
	r.add(fmt.Sprintf("SetContextLimit=%d", limit))
}

func (r *recordTarget) SetSessionRetention(maxCount, maxAgeDays int) {
	r.add(fmt.Sprintf("SetSessionRetention=%d/%d", maxCount, maxAgeDays))
}

func (r *recordTarget) SetBoard(on bool) { r.add(fmt.Sprintf("SetBoard=%v", on)) }
func (r *recordTarget) SetBoardItemLimit() {
	r.add("SetBoardItemLimit")
}
func (r *recordTarget) SetSkills(on bool) { r.add(fmt.Sprintf("SetSkills=%v", on)) }
func (r *recordTarget) SetTerminal(on bool) {
	r.add(fmt.Sprintf("SetTerminal=%v", on))
}
func (r *recordTarget) SetCodeIndex(on bool) {
	r.add(fmt.Sprintf("SetCodeIndex=%v", on))
}
func (r *recordTarget) SetReviewAgent(on bool) {
	r.add(fmt.Sprintf("SetReviewAgent=%v", on))
}
func (r *recordTarget) SetSubagent(on bool) {
	r.add(fmt.Sprintf("SetSubagent=%v", on))
}
func (r *recordTarget) SetSubagentMaxDepth(depth int) {
	r.add(fmt.Sprintf("SetSubagentMaxDepth=%d", depth))
}
func (r *recordTarget) SetSubagentMaxConcurrent(n int) {
	r.add(fmt.Sprintf("SetSubagentMaxConcurrent=%d", n))
}
func (r *recordTarget) SetAutomations(on bool) {
	r.add(fmt.Sprintf("SetAutomations=%v", on))
}
func (r *recordTarget) SetJoinQueued(on bool) {
	r.add(fmt.Sprintf("SetJoinQueued=%v", on))
}
func (r *recordTarget) SyncCodeIndexWatch() {
	r.add("SyncCodeIndexWatch")
}

func TestContextField(t *testing.T) {
	cases := []struct {
		name string
		key  string
		cfg  config.Config
		want contextmgr.Settings
	}{
		{"contextManagement", "contextManagement", config.Config{ContextManagement: "custom"}, contextmgr.Settings{ContextManagement: "custom"}},
		{"contextOverrides", "contextOverrides", config.Config{ContextOverrides: "compact_threshold"}, contextmgr.Settings{ContextOverrides: "compact_threshold"}},
		{"compactThreshold", "compactThreshold", config.Config{CompactThreshold: 0.75}, contextmgr.Settings{CompactThreshold: 0.75}},
		{"compactKeepRecentMessages", "compactKeepRecentMessages", config.Config{CompactKeepRecentMessages: 5}, contextmgr.Settings{CompactKeepRecentMessages: 5}},
		{"maxToolResultBytes", "maxToolResultBytes", config.Config{MaxToolResultBytes: 65536}, contextmgr.Settings{MaxToolResultBytes: 65536}},
		{"compactReserveTokens", "compactReserveTokens", config.Config{CompactReserveTokens: 2048}, contextmgr.Settings{CompactReserveTokens: 2048}},
		{"compactLastResort", "compactLastResort", config.Config{CompactLastResort: "error"}, contextmgr.Settings{CompactLastResort: "error"}},
		{"smartCompact", "smartCompact", config.Config{SmartCompact: "on"}, contextmgr.Settings{SmartCompact: true}},
		{"contextMode", "contextMode", config.Config{ContextMode: config.ContextModeDeepDive}, contextmgr.Settings{DeepDive: true}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			field := ContextField(tc.key)
			if field == nil {
				t.Fatalf("ContextField(%q) = nil", tc.key)
			}
			var got contextmgr.Settings
			field(&got, &tc.cfg)
			if got != tc.want {
				t.Fatalf("field(%q) = %+v, want %+v", tc.key, got, tc.want)
			}
		})
	}

	for _, key := range []string{"", "contextLimit", "unknown"} {
		if field := ContextField(key); field != nil {
			t.Fatalf("ContextField(%q) = non-nil, want nil", key)
		}
	}
}

func TestApplyExecutorKeys(t *testing.T) {
	cases := []struct {
		name  string
		key   string
		cfg   config.Config
		check func(*testing.T, *agent.Executor)
	}{
		{
			name: "commandSafety",
			key:  "commandSafety",
			cfg:  config.Config{CommandSafetyMode: "allowlist", CommandAllowlist: "ls, cat"},
			check: func(t *testing.T, ex *agent.Executor) {
				if got := ex.CommandGuardMode(); got != "allowlist" {
					t.Fatalf("guard mode = %q, want allowlist", got)
				}
			},
		},
		{
			name: "commandAllowlist",
			key:  "commandAllowlist",
			cfg:  config.Config{CommandSafetyMode: "allowlist", CommandAllowlist: "ls"},
			check: func(t *testing.T, ex *agent.Executor) {
				if got := ex.CommandGuardMode(); got != "allowlist" {
					t.Fatalf("guard mode = %q, want allowlist", got)
				}
			},
		},
		{
			name: "commandApproval",
			key:  "commandApproval",
			cfg:  config.Config{CommandApproval: "off"},
			check: func(t *testing.T, ex *agent.Executor) {
				if ex.CommandApprovalRequired() {
					t.Fatal("command approval still required")
				}
			},
		},
		{
			name: "deleteApproval",
			key:  "deleteApproval",
			cfg:  config.Config{DeleteApproval: "off"},
			check: func(t *testing.T, ex *agent.Executor) {
				if ex.DeleteApprovalRequired() {
					t.Fatal("delete approval still required")
				}
			},
		},
		{
			name: "commandSandbox",
			key:  "commandSandbox",
			cfg:  config.Config{CommandSandbox: "bwrap"},
			check: func(t *testing.T, ex *agent.Executor) {
				if got := ex.SandboxMode(); got != "bwrap" {
					t.Fatalf("sandbox = %q, want bwrap", got)
				}
			},
		},
		{
			name: "commandIdleTimeoutSecs",
			key:  "commandIdleTimeoutSecs",
			cfg:  config.Config{CommandIdleTimeoutSecs: 45},
			check: func(t *testing.T, ex *agent.Executor) {
				if got := ex.IdleTimeoutDuration(); got != 45*time.Second {
					t.Fatalf("idle timeout = %v, want 45s", got)
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			target := &recordTarget{exec: agent.NewExecutor(t.TempDir())}
			if !Apply(target, tc.key, &tc.cfg) {
				t.Fatalf("Apply(%q) = false, want handled", tc.key)
			}
			tc.check(t, target.exec)
		})
	}

	// A host without an executor/workspace still recognizes the keys and
	// must not panic.
	for _, tc := range cases {
		target := &recordTarget{}
		if !Apply(target, tc.key, &tc.cfg) {
			t.Fatalf("nil-exec Apply(%q) = false, want handled", tc.key)
		}
	}
}

func TestApplyTargetDispatch(t *testing.T) {
	cases := []struct {
		name     string
		key      string
		cfg      config.Config
		wantCall string
	}{
		{"contextLimit", "contextLimit", config.Config{ContextLimit: 12345}, "SetContextLimit=12345"},
		{"sessionMaxCount", "sessionMaxCount", config.Config{SessionMaxCount: 4, SessionMaxAgeDays: 9}, "SetSessionRetention=4/9"},
		{"sessionMaxAgeDays", "sessionMaxAgeDays", config.Config{SessionMaxCount: 2, SessionMaxAgeDays: 7}, "SetSessionRetention=2/7"},
		{"board", "board", config.Config{Board: "off"}, "SetBoard=false"},
		{"boardMaxItems", "boardMaxItems", config.Config{}, "SetBoardItemLimit"},
		{"skills", "skills", config.Config{Skills: "on"}, "SetSkills=true"},
		{"terminal", "terminal", config.Config{Terminal: "off"}, "SetTerminal=false"},
		{"codeIndex", "codeIndex", config.Config{CodeIndex: "on"}, "SyncCodeIndexWatch"},
		{"reviewAgent", "reviewAgent", config.Config{ReviewAgent: "on"}, "SetReviewAgent=true"},
		{"subagent", "subagent", config.Config{Subagent: "on"}, "SetSubagent=true"},
		{"subagentMaxDepth", "subagentMaxDepth", config.Config{SubagentMaxDepth: 3}, "SetSubagentMaxDepth=3"},
		{"subagentMaxConcurrent", "subagentMaxConcurrent", config.Config{SubagentMaxConcurrent: 5}, "SetSubagentMaxConcurrent=5"},
		{"automations", "automations", config.Config{Automations: "on"}, "SetAutomations=true"},
		{"joinQueued", "joinQueued", config.Config{JoinQueued: "on"}, "SetJoinQueued=true"},
		{"codeIndexProvider", "codeIndexProvider", config.Config{}, "SyncCodeIndexWatch"},
		{"codeIndexWatch", "codeIndexWatch", config.Config{}, "SyncCodeIndexWatch"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			target := &recordTarget{}
			if !Apply(target, tc.key, &tc.cfg) {
				t.Fatalf("Apply(%q) = false, want handled", tc.key)
			}
			if !target.hasCall(tc.wantCall) {
				t.Fatalf("Apply(%q) calls = %v, want %q", tc.key, target.calls, tc.wantCall)
			}
		})
	}

	// Agent-sweep keys dispatch through EachAgent.
	for _, key := range []string{"testCommand", "lintCommand", "agentInstructions", "preserveReasoning"} {
		t.Run(key, func(t *testing.T) {
			target := &recordTarget{}
			cfg := &config.Config{
				TestCommand: "make test", LintCommand: "make lint",
				AgentInstructions: "on", PreserveReasoning: "on",
			}
			if !Apply(target, key, cfg) {
				t.Fatalf("Apply(%q) = false, want handled", key)
			}
			if target.agentCalls != 1 {
				t.Fatalf("Apply(%q) agent sweeps = %d, want 1", key, target.agentCalls)
			}
		})
	}

	// Context keys dispatch through UpdateContextSettings and mutate the
	// merged settings.
	for _, tc := range []struct {
		key  string
		cfg  config.Config
		want contextmgr.Settings
	}{
		{"contextManagement", config.Config{ContextManagement: "auto"}, contextmgr.Settings{ContextManagement: "auto"}},
		{"contextOverrides", config.Config{ContextOverrides: "compact_threshold"}, contextmgr.Settings{ContextOverrides: "compact_threshold"}},
		{"compactThreshold", config.Config{CompactThreshold: 0.6}, contextmgr.Settings{CompactThreshold: 0.6}},
		{"compactKeepRecentMessages", config.Config{CompactKeepRecentMessages: 4}, contextmgr.Settings{CompactKeepRecentMessages: 4}},
		{"maxToolResultBytes", config.Config{MaxToolResultBytes: 4096}, contextmgr.Settings{MaxToolResultBytes: 4096}},
		{"compactReserveTokens", config.Config{CompactReserveTokens: 512}, contextmgr.Settings{CompactReserveTokens: 512}},
		{"compactLastResort", config.Config{CompactLastResort: "error"}, contextmgr.Settings{CompactLastResort: "error"}},
		{"smartCompact", config.Config{SmartCompact: "on"}, contextmgr.Settings{SmartCompact: true}},
		{"contextMode", config.Config{ContextMode: config.ContextModeDeepDive}, contextmgr.Settings{DeepDive: true}},
	} {
		t.Run(tc.key, func(t *testing.T) {
			target := &recordTarget{}
			if !Apply(target, tc.key, &tc.cfg) {
				t.Fatalf("Apply(%q) = false, want handled", tc.key)
			}
			if target.ctxCalls != 1 {
				t.Fatalf("Apply(%q) context sweeps = %d, want 1", tc.key, target.ctxCalls)
			}
			if target.settings != tc.want {
				t.Fatalf("Apply(%q) settings = %+v, want %+v", tc.key, target.settings, tc.want)
			}
		})
	}
}

func TestApplyGlobalKeysAndUnknown(t *testing.T) {
	// Package-global effects need no target state; they must still report
	// handled so neither host falls through to host-only handling.
	for _, key := range []string{
		"webFetch", "webFetchMode", "webAllowedDomains",
		"webSearch", "webSearchBackend", "webSearchApiKey",
		"treesitter", "treesitterLangs", "outputSpill",
	} {
		target := &recordTarget{}
		if !Apply(target, key, &config.Config{}) {
			t.Fatalf("Apply(%q) = false, want handled", key)
		}
	}

	target := &recordTarget{}
	for _, key := range []string{"", "unknown", "systemPrompt", "jobNotices", "statusDisplay", "hubEnabled"} {
		if Apply(target, key, &config.Config{}) {
			t.Fatalf("Apply(%q) = true, want host-only/unhandled", key)
		}
	}
	if len(target.calls) != 0 {
		t.Fatalf("unhandled keys made target calls: %v", target.calls)
	}

	if Apply(nil, "commandSafety", &config.Config{}) {
		t.Fatal("Apply(nil target) = true, want false")
	}
	if Apply(&recordTarget{}, "commandSafety", nil) {
		t.Fatal("Apply(nil config) = true, want false")
	}
}
