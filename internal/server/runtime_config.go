package server

import (
	"fmt"
	"strings"

	"gogen/internal/config"
	"gogen/internal/contextmgr"
)

// runtimeConfigFields are the config option names the runtime-config branch
// accepts (client→server "config" with ConfigFields). A name in the list
// means the corresponding WSMessage value is applied — including explicit
// empty/zero values. Derived from the field registry (configFields): do not
// maintain a separate literal list.
var runtimeConfigFields = clientSettableFields()

// maxPromptTemplateLen caps the configurable prompt templates (settings
// modal). The RENDERED prompts can exceed this via ticket content; the cap
// bounds the templates themselves.
const maxPromptTemplateLen = 8192

// handleWSRuntimeConfig applies the settings-modal config options: each name
// in msg.ConfigFields names a value to apply (explicit empty/zero values are
// legal). Live-applied options update the runtime target immediately
// (executor, process globals, per-session context managers, session store)
// AND the workspace runtime overlay (source of truth for the push, new
// sessions, and persistence); restart-staged options only update the
// overlay. Any invalid value rejects the whole request; on success the
// effective config is persisted and every tab gets a fresh config push.
func (s *Server) handleWSRuntimeConfig(ws *wsConn, msg WSMessage) {
	if len(msg.ConfigFields) == 0 {
		return
	}
	seen := make(map[string]bool, len(msg.ConfigFields))
	for _, name := range msg.ConfigFields {
		if !runtimeConfigFields[name] {
			writeNoticeError(ws, "settings", fmt.Sprintf("Error: unknown config option %q", name))
			return
		}
		if seen[name] {
			writeNoticeError(ws, "settings", fmt.Sprintf("Error: config option %q listed twice", name))
			return
		}
		seen[name] = true
	}
	r := s.ws.GetRuntimeConfig()
	var restartChanged []string
	var contextFields []func(*contextmgr.Settings, *config.Config)
	for name := range seen {
		f := configFields[name]
		raw := f.fromMsg(&msg)
		var err string
		if f.normalize != nil {
			raw, err = f.normalize(raw)
		}
		if err != "" {
			writeNoticeError(ws, "settings", err)
			return
		}
		f.set(&r, raw)
		if f.setContext != nil {
			contextFields = append(contextFields, f.setContext)
		}
		if f.restartDisplay != "" {
			restartChanged = append(restartChanged, f.restartDisplay)
		}
	}
	s.ws.SetRuntimeConfig(r)

	// Publish budget values and their pin list together. An explicit limit
	// edit then runs under the newly selected mode, regardless of map order.
	if len(contextFields) != 0 {
		s.applyContextFields(&r, contextFields)
	}
	// One applyLive per shared group: the hub tunnel's enable toggle and its
	// API key both restart the host, and a save carrying both must restart it
	// once (a second restart would send another bye frame, dial again and
	// churn the status log).
	appliedGroups := make(map[string]bool, 2)
	for name := range seen {
		f := configFields[name]
		if f.applyLive == nil {
			continue
		}
		if group := sharedLiveApply(name); group != "" {
			if appliedGroups[group] {
				continue
			}
			appliedGroups[group] = true
		}
		f.applyLive(s, &r)
	}

	// Persist + broadcast off the read loop (file write + fan-out). A staged
	// web_auth_token is user-entered in the UI, so the write forces secrets
	// (0600) like provider saves — the token must survive the restart it is
	// staged for. Restart-staged changes get a success notice listing them.
	forceSecrets := false
	for name := range seen {
		if configFields[name].forceSecrets {
			forceSecrets = true
		}
	}
	// A context budget/mode edit may have cleared or reset a resolved window
	// (pin removed, limit 0, mode switched); reconcile every live session
	// through the central component BEFORE the broadcast so clients receive
	// the resolved window instead of the 16k provisional fallback.
	var pre func()
	if seen["contextLimit"] || seen["contextManagement"] {
		pre = s.syncContextsAfterSettings
	}
	s.persistAndBroadcast(pre, forceSecrets)
	if len(restartChanged) > 0 {
		writeNotice(ws, "settings", true, "Saved — restart gogen for these to take effect: "+strings.Join(restartChanged, ", "))
	}
}

// Merge only the requested fields under each manager's lock. Replacing the
// whole settings struct would overwrite that session's detected window.
func (s *Server) applyContextFields(r *config.Config, fields []func(*contextmgr.Settings, *config.Config)) {
	for _, rt := range s.registry.runtimes() {
		if rt.agent.Context == nil {
			continue
		}
		rt.agent.Context.UpdateSettingsFunc(func(cur contextmgr.Settings) contextmgr.Settings {
			for _, set := range fields {
				set(&cur, r)
			}
			return cur
		})
	}
}

// toolOutputCap keeps the local call sites short; the mode rules live on config.
func toolOutputCap(r *config.Config) int {
	return r.ToolOutputCap()
}

// The executor is shared across models. Don't truncate at an inactive
// manual cap before a session can apply its own adaptive result budget.
func (s *Server) applyToolOutputCap(r *config.Config) {
	s.ws.Exec.SetMaxToolOutputBytes(toolOutputCap(r))
}

// applyJobNoticesToAll installs or removes every live session's job-notice
// hook: with the feature on, a background job finishing naturally delivers
// its summary into that session (which starts a turn on it); with it off the
// hook is cleared, so a finished job stays silent. The deliverer itself is
// installed once by NewServer regardless of the flag.
func (s *Server) applyJobNoticesToAll(r *config.Config) {
	on := r.JobNoticesEnabled()
	s.ws.SetJobNotices(on)
	deliverer := s.ws.jobNoticeDeliverer
	for _, rt := range s.registry.runtimes() {
		if !on || deliverer == nil {
			rt.agent.SetJobNoticeHook(nil)
			continue
		}
		sid := rt.agent.SessionID
		rt.agent.SetJobNoticeHook(func(summary string) { deliverer(sid, summary) })
	}
}

// restartPendingFields lists restart-staged settings whose staged value
// differs from the running startup config (the modal's "restart to take
// effect" banner).
func (s *Server) restartPendingFields() []string {
	if s.config == nil {
		return nil
	}
	r := s.ws.GetRuntimeConfig()
	var out []string
	pick := func(name, staged, running string) {
		if staged != running {
			out = append(out, name)
		}
	}
	pick("web_bind", r.WebBind, s.config.WebBind)
	pick("web_allowed_origins", r.WebAllowedOrigins, s.config.WebAllowedOrigins)
	pick("web_auth_token", r.WebAuthToken, s.config.WebAuthToken)
	pick("web_tls_cert_file", r.WebTLSCertFile, s.config.WebTLSCertFile)
	pick("web_tls_key_file", r.WebTLSKeyFile, s.config.WebTLSKeyFile)
	pick("mcp", r.MCP, s.config.MCP)
	if r.WebMaxActiveSessions != s.config.WebMaxActiveSessions {
		out = append(out, "web_max_active_sessions")
	}
	return out
}
