package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"gogen/internal/agent"
	"gogen/internal/automation"
	"gogen/internal/config"
	"gogen/internal/contextmgr"
	"gogen/internal/debuglog"
	"gogen/internal/llm"
	"gogen/internal/profiling"
	"gogen/internal/projectfile"
	"gogen/internal/session"
	"gogen/internal/spill"
	"gogen/internal/statusdisplay"
	"gogen/internal/treesitter"
)

type cliFlags struct {
	web               bool
	host              string
	verbose           bool
	dir               string
	url               string
	global            bool
	saveConfig        bool
	saveConfigSecrets bool
	prompt            string
	saveConfigPath    string
	// hub is what --hub carried: empty when the flag was not given, the
	// config.HubBareValue marker for a bare `--hub` (enable with the stored
	// key) or the API key itself (--hub <api-key>: enable and store it).
	hub string
}

func parseCLIOptions() (cliFlags, string) {
	opts := cliFlags{}
	flag.BoolVar(&opts.web, "web", false, "Run in Web mode")
	flag.StringVar(&opts.host, "host", "", "Listen host for --web (e.g. 0.0.0.0, default 127.0.0.1)")
	flag.BoolVar(&opts.verbose, "verbose", false, "Show full tool output in CLI mode")
	flag.StringVar(&opts.dir, "dir", "", "Specify the working directory")
	flag.StringVar(&opts.url, "url", "", "OpenAI API base URL (e.g. https://api.openai.com/v1)")
	flag.BoolVar(&opts.global, "global", false, "Run in global mode (ignore project config, use ~/.config/gogen/)")
	flag.BoolVar(&opts.saveConfig, "save-config", false, "Write effective config to .gogen/gogen.conf and guidelines to .gogen/gogen.md, then exit")
	flag.BoolVar(&opts.saveConfigSecrets, "save-config-secrets", false, "Include secrets (API keys, web/status/hub keys, MCP env) when using --save-config")
	flag.StringVar(&opts.prompt, "p", "", "Run a single prompt and exit (non-interactive)")
	flag.StringVar(&opts.saveConfigPath, "save-config-path", "", "Output path for --save-config config file (default .gogen/gogen.conf)")
	flag.StringVar(&opts.hub, "hub", "", "Connect this instance to the hub tunnel (implies --web); --hub uses the stored key, --hub <api-key> stores that key")

	// --hub accepts an optional value. Go's flag package only takes the
	// --hub=<value> form for a string flag (a bool-style flag would not
	// consume the key token), so normalise the two spellings first:
	//   --hub gb_…  ->  --hub=gb_…   (enable + store the key)
	//   --hub       ->  --hub=1      (enable with the stored key)
	os.Args = normalizeHubArgs(os.Args)

	flag.Parse()

	workingDir, resolvedPrompt, err := resolvePositionalArgs(opts.dir, opts.prompt, flag.Args())
	if err != nil {
		log.Fatal(err)
	}
	opts.prompt = resolvedPrompt

	absWD, err := filepath.Abs(workingDir)
	if err != nil {
		log.Fatal(err)
	}
	return opts, absWD
}

// resolvePositionalArgs maps the positional arguments (`[dir] [prompt]`) plus
// the --dir / -p flag values onto a working directory and prompt. The first
// positional argument is the working directory, but --dir overrides it; when
// --dir is set the first positional therefore becomes the prompt instead of
// being silently discarded. A leftover prompt flag wins over a positional
// prompt, and any extra positional argument is a usage error.
func resolvePositionalArgs(dir, prompt string, args []string) (workingDir, resolvedPrompt string, err error) {
	workingDir = "."
	if dir != "" {
		workingDir = dir
	} else if len(args) > 0 {
		workingDir = args[0]
		args = args[1:]
	}
	if len(args) > 0 {
		if prompt == "" {
			prompt = args[0]
		}
		if len(args) > 1 {
			return workingDir, prompt, fmt.Errorf("usage: gogen [flags] [dir] [prompt]")
		}
	}
	return workingDir, prompt, nil
}

func handleSaveConfigFlag(opts cliFlags, isGlobalMode bool, workingDir string, cfg *config.Config, pf *projectfile.ProjectFile) bool {
	if !opts.saveConfig {
		return false
	}
	if isGlobalMode {
		if err := projectfile.SaveGlobalConfig(cfg, projectfile.WriteOptions{IncludeSecrets: opts.saveConfigSecrets}); err != nil {
			log.Fatal(err)
		}
		fmt.Printf("Wrote global config to %s\n", projectfile.GlobalConfigPath())
		fmt.Println("Note: environment variables still override file values at runtime.")
		return true
	}
	outPath := opts.saveConfigPath
	if outPath == "" {
		outPath = projectfile.DefaultSavePath(workingDir)
	} else if !filepath.IsAbs(outPath) {
		outPath = filepath.Join(workingDir, outPath)
	}
	guidelinesPath := projectfile.DefaultGuidelinesSavePath(workingDir)
	guidelines := cfg.ProjectGuidelines
	if pf != nil && guidelines == "" {
		guidelines = pf.Guidelines
	}
	if err := projectfile.SaveConfig(outPath, guidelinesPath, cfg, guidelines, projectfile.WriteOptions{IncludeSecrets: opts.saveConfigSecrets}); err != nil {
		log.Fatal(err)
	}
	fmt.Printf("Wrote config to %s\n", outPath)
	fmt.Printf("Wrote guidelines to %s\n", guidelinesPath)
	fmt.Println("Note: environment variables still override file values at runtime.")
	return true
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "\nError: %v\n", err)
		os.Exit(1)
	}
}

// run executes the selected mode (single prompt, web, or TUI) and returns an
// error for the single-prompt path. All deferred cleanup (agent close,
// session flush, MCP shutdown, profiling stop) is registered here so it runs
// on both the success and error paths; main only translates a returned error
// into a non-zero exit code.
func run() error {
	// The `gogen automation` subcommand tree (internal/automation) talks
	// straight to the file store: no agent, no API key, no mode setup.
	// Dispatched before everything else so its own flags (-json, --daily,
	// ...) never reach the main flag parser.
	if len(os.Args) > 1 && os.Args[1] == "automation" {
		return automation.RunCLI(os.Args[2:])
	}

	opts, workingDir := parseCLIOptions()

	profiling.Start()
	defer profiling.Stop()

	isGlobalMode := opts.global || projectfile.IsGlobalModeEnv()
	// Global mode keeps its state out of the project dir (sessions, board,
	// config, guidelines): spill trees follow the sessions they belong to.
	if isGlobalMode {
		spill.SetGlobalRoot(projectfile.GlobalSpillDir())
	}

	var verboseOverride *bool
	if opts.verbose {
		v := true
		verboseOverride = &v
	}

	var pf *projectfile.ProjectFile
	// startupNotices collects pre-TUI messages (config adoption, API-key
	// warning, agent setup) so they can be surfaced through each mode's
	// proper channel: stderr for non-interactive modes, the TUI's managed
	// render path for interactive mode (a raw line ahead of the inline
	// frame desyncs the renderer).
	var startupNotices []string
	if isGlobalMode {
		pf = projectfile.LoadGlobalConfig()
		if pf != nil {
			startupNotices = append(startupNotices, "Using global config from "+pf.Path)
		} else {
			startupNotices = append(startupNotices, "Global mode: no global config found at "+projectfile.GlobalConfigPath()+", using defaults")
		}
	} else {
		var loadErr error
		pf, loadErr = projectfile.LoadFromWorkingDir(workingDir)
		if loadErr != nil {
			log.Fatalf("project file: %v", loadErr)
		}
	}

	fileFlags := projectfile.FlagOverrides{
		WorkingDir: workingDir,
		OpenAIURL:  opts.url,
		CLIVerbose: verboseOverride,
		WebBind:    opts.host,
		// --hub carries the key (or the bare enable marker); GOGEN_HUB wins.
		Hub: opts.hub,
	}
	cfg := projectfile.Merge(pf, fileFlags)
	if pf != nil {
		cfg.ProjectGuidelines = pf.Guidelines
		cfg.ProjectFilePath = pf.Path
	}
	// A host may append servers for this process only (the VS Code editor
	// bridge). They are not written to the config file.
	cfg.HostMCPServers = config.MergeHostMCPServers(cfg.MCPServers, config.LoadHostMCPServers())

	if handleSaveConfigFlag(opts, isGlobalMode, workingDir, cfg, pf) {
		return nil
	}
	// A key passed as a flag is visible in `ps` to every user on the machine.
	// Warn once (not a refusal): GOGEN_HUB and the Hub settings tab keep the
	// key out of the process list.
	if config.HubValueIsKey(opts.hub) {
		startupNotices = append(startupNotices, "Warning: --hub is visible in the process list; prefer GOGEN_HUB or the Hub settings tab.")
	}
	// --hub <api-key> and GOGEN_HUB=<api-key> both STORE the key, the way the
	// Hub settings tab does (a forced-secret config write), so the next run's
	// bare --hub (or the persisted hub_enabled toggle) finds it. A key that
	// already came from the file is left alone, and a bare --hub /
	// GOGEN_HUB=1 carries no key to store.
	if key := hubKeyToStore(pf, cfg); key != "" {
		persistHubKey(pf, isGlobalMode, workingDir, key)
	}
	// A bare --hub with nothing stored has no key to dial with: say so once
	// here (the settings tab and the log repeat it) instead of failing later
	// with a status the terminal user never sees.
	if notice := hubKeyNotice(opts, cfg); notice != "" {
		startupNotices = append(startupNotices, notice)
	}

	// Workspace instruction files (AGENTS.md / CLAUDE.md) are merged below
	// the project guidelines at VIEW-BUILD time from the agent's current
	// working dir (agent.EffectiveGuidelines), so a /dir or web workspace
	// change re-renders them and the content is never baked into a saved
	// .gogen/gogen.md.

	if cfg.OpenAIKey == "" {
		startupNotices = append(startupNotices, "Warning: OPENAI_API_KEY is not set. Some endpoints may require an API key.")
	}

	applyRuntimeConfig(cfg)

	// Pre-load the cl100k_base tokenizer so the first token-counting call
	// does not block on the ~2.6 MB init overhead.
	contextmgr.WarmTokenizer()

	a, restoredModel, agentNotices := newAgent(cfg, isGlobalMode, opts.prompt == "")
	startupNotices = append(startupNotices, agentNotices...)
	// Background jobs (execute_command background=true) are owned by the
	// session and killed when it closes; this defer covers the TUI, CLI, and
	// web default-session agents at process exit (web session agents are
	// closed by ShutdownSessions). Idempotent.
	defer a.Close()
	// Clear the LAN status-screen row on exit (best effort, bounded) so it
	// cannot linger for its TTL after Gogen is gone.
	defer statusdisplay.Shutdown()

	mcpH := startMCP(a, cfg)
	defer closeMCP(mcpH)

	// Inherited SIG_IGN sticks across Notify unless cleared first. SIGHUP is
	// included because closing the terminal (or a dropped SSH session) sends
	// it: with no handler the runtime terminates the process immediately, so
	// no defer runs — no session flush, no ShutdownSessions — and the last
	// unsaved state is lost. Handling it routes a terminal close through the
	// same graceful shutdown as SIGINT/SIGTERM (context cancellation → the
	// mode's exit sweep). On Windows SIGHUP is defined but never delivered,
	// so this is a no-op there.
	signal.Reset(syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	defer stop()
	defer a.FlushPending()

	// --hub implies the web host: the tunnel serves the local web UI, so
	// there is nothing to tunnel without it. The UI stays on the configured
	// web_bind; only the starting mode changes.
	webMode := webModeFor(opts)
	// The tunnel host lives in the web server. With the tunnel enabled but no
	// web host there is nothing to tunnel and no settings tab to show it in,
	// so say so once instead of leaving a silent no-op.
	if cfg.HubActive() && !webMode {
		log.Printf("hub: enabled but the web host is not running; start gogen with --web to use the tunnel")
	}

	if opts.prompt != "" {
		printStartupNotices(startupNotices)
		// Headless: no OnModelChanged hook — the background validation only
		// refreshes the context limit / auto-selects a sole model.
		a.ValidateRestoredModelAsync(restoredModel, nil)
		return runSinglePrompt(ctx, a, opts.prompt, cfg)
	}

	if webMode {
		printStartupNotices(startupNotices)
		return runWeb(ctx, a, cfg, restoredModel, webTokenStatePath(isGlobalMode, workingDir))
	}

	// Default: TUI mode. Notices are rendered INSIDE the TUI's frame as system
	// transcript lines, never written to the terminal directly — the frame is
	// terminal-height, so any line outside it corrupts the screen (see
	// tui.SetStartupNotices).
	runTUI(ctx, a, cfg, restoredModel, startupNotices)
	return nil
}

// normalizeHubArgs rewrites --hub into the --hub=<value> form so both
// spellings work: `--hub gb_…` carries the key, a bare `--hub` means "enable
// with the stored key" (config.HubBareValue). Go's flag package cannot express
// an optional value on its own: a bool-style flag never consumes the next
// token (so `--hub gb_…` would leave the key as a positional argument), and a
// string flag always consumes it (so a bare `--hub` would eat the next flag).
//
// The consequence: a positional argument directly after a bare --hub is read
// as the key. Put --hub last, use --hub=<key>, or write --hub=1 to say
// "stored key" explicitly.
func normalizeHubArgs(args []string) []string {
	out := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			// Everything after the terminator is positional: never rewritten.
			return append(out, args[i:]...)
		}
		if a == "--hub" || a == "-hub" {
			if i+1 < len(args) && args[i+1] != "" && !strings.HasPrefix(args[i+1], "-") {
				out = append(out, a+"="+args[i+1])
				i++
				continue
			}
			out = append(out, a+"="+config.HubBareValue)
			continue
		}
		if a == "--hub=" || a == "-hub=" {
			// An explicit empty value reads as "no key": same as a bare --hub.
			out = append(out, a+config.HubBareValue)
			continue
		}
		out = append(out, a)
	}
	return out
}

// hubNoKeyNotice is the loud startup line for a `--hub` run with no key to
// dial with: a bare --hub and nothing stored (and no GOGEN_HUB key).
const hubNoKeyNotice = "Error: --hub needs an API key: run gogen --hub <api-key> or paste one in Settings → Hub"

// hubKeyNotice returns the startup notice for a --hub run that cannot
// authenticate, or "" when there is nothing to say. Only a --hub run gets it:
// without the flag the Hub settings tab owns the enable switch and reports a
// missing key itself (the server's status and log line).
func hubKeyNotice(opts cliFlags, cfg *config.Config) string {
	if opts.hub == "" || (cfg != nil && strings.TrimSpace(cfg.HubKey) != "") {
		return ""
	}
	return hubNoKeyNotice
}

// hubKeyToStore returns the hub API key this run should persist: the key the
// merge picked up from --hub <api-key> or GOGEN_HUB=<api-key> when it differs
// from the one the config file already stores. Empty means nothing to store —
// the key came from the file itself, or the run carried no key at all (bare
// --hub / GOGEN_HUB=1).
func hubKeyToStore(pf *projectfile.ProjectFile, cfg *config.Config) string {
	if cfg == nil {
		return ""
	}
	key := strings.TrimSpace(cfg.HubKey)
	if key == "" {
		return ""
	}
	stored := ""
	if pf != nil {
		stored = strings.TrimSpace(pf.Config.HubKey)
	}
	if key == stored {
		return ""
	}
	return key
}

// persistHubKey stores the key from --hub <api-key> / GOGEN_HUB=<api-key> in
// the config file — the same place the Hub settings tab keeps it — so the next
// run's bare --hub works. The write is forced-secret (0600) and built from the
// FILE's own settings plus the key (projectfile.ConfigFromFile), not from the
// merged run config: this run's environment (an OPENAI_API_KEY, say) and its
// command line (--host, --url) must not be baked into the file by a flag that
// only meant to store a hub key.
func persistHubKey(pf *projectfile.ProjectFile, isGlobalMode bool, workingDir, key string) {
	cfg := projectfile.ConfigFromFile(pf)
	cfg.HubKey = key
	var err error
	if isGlobalMode {
		err = projectfile.SaveGlobalConfig(cfg, projectfile.WriteOptions{IncludeSecrets: true})
	} else {
		err = projectfile.SaveConfig(projectfile.DefaultSavePath(workingDir), "", cfg, "", projectfile.WriteOptions{IncludeSecrets: true})
	}
	if err != nil {
		log.Printf("hub: could not store the API key: %v", err)
	}
}

// webModeFor reports whether this run starts the web host: --web, or --hub
// (the hub tunnel serves the local web UI, so it needs the web host). The
// persisted hub_enabled toggle does NOT imply it — the toggle is a web-UI
// setting, so it only ever applies where the web host already runs.
func webModeFor(opts cliFlags) bool {
	return opts.web || opts.hub != ""
}

// printStartupNotices writes startup notices to stderr for the non-TUI
// modes: they have no managed render surface, so direct stderr output is
// correct there and preserves the historical behavior.
func printStartupNotices(notices []string) {
	for _, n := range notices {
		fmt.Fprintln(os.Stderr, n)
	}
}

// runSinglePrompt processes one user prompt. It returns the error so the
// caller can exit non-zero after the deferred cleanup in run has executed.
// It uses the already-initialized agent and config but skips the TUI/web.
func runSinglePrompt(ctx context.Context, a *agent.Agent, prompt string, cfg *config.Config) error {
	// In single-prompt mode there is no interactive approval modal, so a
	// delete that requires approval would be blocked (safely) by the
	// ErrDeleteApprovalRequired error. Only skip the approval check when the
	// user explicitly opted out via delete_approval: off; otherwise warn so
	// the block is not surprising.
	if strings.EqualFold(cfg.DeleteApproval, "off") {
		a.Executor.SetDeleteApproval(false)
	} else if a.Executor.DeleteApprovalRequired() {
		fmt.Fprintf(os.Stderr, "Note: delete requires approval (delete_approval: %s) and is blocked in single-prompt mode; set GOGEN_DELETE_APPROVAL=off to allow deletes.\n", cfg.DeleteApproval)
	}

	// Start a fresh session: clear any restored conversation state.
	a.ResetSessionState()
	a.SetSessionID(session.NewID())
	a.SetSessionOneshot(true)
	// A one-shot run is a NEW session and must not inherit a plan mode left
	// in the auto-restored session (restore happens in newAgent, before this
	// function). Without this, `gogen -p "..."` in a directory whose last
	// session was /plan'd silently runs with the read-only tool set: the
	// model loses write_file/patch_file/execute_command and nobody sees a
	// mode indicator in a headless run. SetMode flushes, so the fresh id is
	// assigned first.
	a.SetMode(agent.ModeAct)
	a.FlushSession()

	// Automation runs report their session id through this file so the
	// scheduler can link the fired session into the run history (the
	// SessionIDFileEnv contract, see internal/automation/fire.go).
	// Best-effort: a failed write never breaks the headless run.
	if p := os.Getenv(automation.SessionIDFileEnv); p != "" {
		_ = os.WriteFile(p, []byte(a.SessionID), 0o644)
	}

	var final strings.Builder
	handlers := &llm.StreamHandlers{
		OnStart: func() {
			if cfg.CLIVerbose {
				fmt.Fprintln(os.Stderr, "─── prompt ───")
			}
		},
		OnToken: func(token string) {
			final.WriteString(token)
			if cfg.CLIVerbose {
				fmt.Print(token)
			}
		},
		OnStreamEnd: func() {
			if cfg.CLIVerbose {
				fmt.Fprintln(os.Stderr, "")
			}
		},
	}

	_, err := a.StreamProcessInput(ctx, prompt, handlers)
	if err != nil {
		return err
	}
	if !cfg.CLIVerbose {
		fmt.Println(final.String())
	}
	return nil
}

// generateToken returns a cryptographically random 32-byte hex string.
func generateToken() (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

func applyRuntimeConfig(cfg *config.Config) {
	// The status-screen reporter is a passive turn observer: install it
	// unconditionally (the on/off gate lives in the reporter) so a runtime
	// toggle in the web settings modal takes effect without re-wiring
	// anything.
	agent.ConfigureTurnObserver(statusdisplay.Notify)
	switch cfg.StatusDisplayMode() {
	case config.StatusDisplayOn:
		statusdisplay.Configure(true, cfg.StatusDisplayHost, cfg.StatusDisplayToken, cfg.StatusDisplaySource, cfg.WorkingDir)
	case config.StatusDisplayBrowser:
		// Browser mode is a web-mode feature: there the server probes first
		// and the web UI is the fallback sender. The TUI/CLI has no browser
		// to fall back to, so it just probes and reports directly when the
		// display answers (the web server's own startup re-applies the full
		// browser-mode behavior when it runs).
		statusdisplay.Probe(cfg.StatusDisplayHost, cfg.StatusDisplayToken, cfg.StatusDisplaySource, cfg.WorkingDir)
	case config.StatusDisplayOff:
		statusdisplay.Configure(false, cfg.StatusDisplayHost, cfg.StatusDisplayToken, cfg.StatusDisplaySource, cfg.WorkingDir)
	default: // auto: probe for the screen, enable reporting when it answers
		statusdisplay.Probe(cfg.StatusDisplayHost, cfg.StatusDisplayToken, cfg.StatusDisplaySource, cfg.WorkingDir)
	}
	treesitter.Configure(cfg.TreeSitterEnabled(), cfg.TreeSitterLangs)
	agent.ConfigureWebFetch(cfg.WebFetchEnabled(), cfg.WebFetchMode, cfg.WebAllowedDomains)
	agent.ConfigureWebSearchEnabled(cfg.WebSearchEnabled())
	agent.ConfigureOutputSpill(cfg.OutputSpillEnabled())
	agent.ConfigureWebSearch(cfg.WebSearchBackend, cfg.WebSearchAPIKey)
	agent.ConfigureSystemPrompt(cfg.SystemPrompt)
	agent.ConfigureSubagentPrompt(cfg.SubagentPrompt)
	if cfg.DebugLog != "" || cfg.DebugSession != "" {
		debuglog.Configure(cfg.DebugLog, cfg.DebugSession)
	}
}
