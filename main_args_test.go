package main

import (
	"flag"
	"strings"
	"testing"

	"gogen/internal/config"
	"gogen/internal/projectfile"
)

func TestResolvePositionalArgs(t *testing.T) {
	tests := []struct {
		name       string
		dir        string
		prompt     string
		args       []string
		wantDir    string
		wantPrompt string
		wantUseErr bool
	}{
		{
			name:       "no args no flags",
			wantDir:    ".",
			wantPrompt: "",
		},
		{
			name:       "dir positional only",
			args:       []string{"/proj"},
			wantDir:    "/proj",
			wantPrompt: "",
		},
		{
			name:       "dir and prompt positional",
			args:       []string{"/proj", "fix the bug"},
			wantDir:    "/proj",
			wantPrompt: "fix the bug",
		},
		{
			name:       "extra positional is usage error",
			args:       []string{"/proj", "a", "b"},
			wantDir:    "/proj",
			wantUseErr: true,
		},
		{
			name:       "flag dir keeps first positional as prompt",
			dir:        "/proj",
			args:       []string{"fix the bug"},
			wantDir:    "/proj",
			wantPrompt: "fix the bug",
		},
		{
			name:       "flag dir with extra positionals is usage error",
			dir:        "/proj",
			args:       []string{"a", "b"},
			wantDir:    "/proj",
			wantUseErr: true,
		},
		{
			name:       "flag dir with no positionals",
			dir:        "/proj",
			wantDir:    "/proj",
			wantPrompt: "",
		},
		{
			name:       "prompt flag wins over positional prompt",
			prompt:     "from flag",
			args:       []string{"/proj", "from position"},
			wantDir:    "/proj",
			wantPrompt: "from flag",
		},
		{
			name:       "prompt flag with dir flag",
			dir:        "/proj",
			prompt:     "from flag",
			args:       []string{"from position"},
			wantDir:    "/proj",
			wantPrompt: "from flag",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotDir, gotPrompt, err := resolvePositionalArgs(tt.dir, tt.prompt, tt.args)
			if tt.wantUseErr {
				if err == nil {
					t.Fatalf("resolvePositionalArgs(%q, %q, %v) error = nil, want usage error", tt.dir, tt.prompt, tt.args)
				}
				return
			}
			if err != nil {
				t.Fatalf("resolvePositionalArgs(%q, %q, %v) unexpected error: %v", tt.dir, tt.prompt, tt.args, err)
			}
			if gotDir != tt.wantDir {
				t.Errorf("workingDir = %q, want %q", gotDir, tt.wantDir)
			}
			if gotPrompt != tt.wantPrompt {
				t.Errorf("prompt = %q, want %q", gotPrompt, tt.wantPrompt)
			}
		})
	}
}

// TestWebModeForHub pins the one startup rule the hub flag changed: --hub
// implies the web host (the tunnel serves the local web UI, so there is
// nothing to tunnel without it). The persisted hub_enabled toggle does NOT:
// it is a web-UI setting, so it only applies where the web host already runs.
func TestWebModeForHub(t *testing.T) {
	tests := []struct {
		name string
		opts cliFlags
		want bool
	}{
		{"plain TUI run", cliFlags{}, false},
		{"--web", cliFlags{web: true}, true},
		{"--hub <key>", cliFlags{hub: "gb_keyid_secret"}, true},
		{"bare --hub (normalised to the bare marker)", cliFlags{hub: config.HubBareValue}, true},
		{"--web and --hub", cliFlags{web: true, hub: "gb_keyid_secret"}, true},
		{"a prompt run without flags stays headless", cliFlags{prompt: "hi"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := webModeFor(tt.opts); got != tt.want {
				t.Fatalf("webModeFor(%+v) = %v, want %v", tt.opts, got, tt.want)
			}
		})
	}
}

// TestNormalizeHubArgs pins the two spellings of the optional-value --hub
// flag: a bare --hub means "enable with the stored key" (--hub=1), and
// --hub <token> carries the key.
func TestNormalizeHubArgs(t *testing.T) {
	tests := []struct {
		name string
		in   []string
		want []string
	}{
		{"bare --hub", []string{"gogen", "--hub"}, []string{"gogen", "--hub=1"}},
		{"--hub with a key", []string{"gogen", "--hub", "gb_abc"}, []string{"gogen", "--hub=gb_abc"}},
		{"bare --hub before another flag", []string{"gogen", "--hub", "--web"}, []string{"gogen", "--hub=1", "--web"}},
		{"--hub=<key> is left alone", []string{"gogen", "--hub=gb_abc"}, []string{"gogen", "--hub=gb_abc"}},
		{"no hub flag", []string{"gogen", "--web"}, []string{"gogen", "--web"}},
		{"single dash", []string{"gogen", "-hub", "k"}, []string{"gogen", "-hub=k"}},
		{"--hub keeps the flags after the key", []string{"gogen", "--hub", "gb_abc", "--web"}, []string{"gogen", "--hub=gb_abc", "--web"}},
		{"an empty --hub= means the stored key", []string{"gogen", "--hub="}, []string{"gogen", "--hub=1"}},
		{"after -- nothing is rewritten", []string{"gogen", "--", "--hub"}, []string{"gogen", "--", "--hub"}},
		// Documented limitation of an optional-value flag: a positional right
		// after a bare --hub is read as the key.
		{"a positional after a bare --hub is the key", []string{"gogen", "--hub", "/proj"}, []string{"gogen", "--hub=/proj"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := normalizeHubArgs(tt.in)
			if strings.Join(got, " ") != strings.Join(tt.want, " ") {
				t.Fatalf("normalizeHubArgs(%v) = %v, want %v", tt.in, got, tt.want)
			}
		})
	}
}

// TestHubKeyNotice pins the clear startup error for a --hub run that has no
// key to dial with: a bare --hub with nothing stored (and no GOGEN_HUB key).
func TestHubKeyNotice(t *testing.T) {
	tests := []struct {
		name string
		opts cliFlags
		cfg  *config.Config
		want bool
	}{
		{
			name: "bare --hub with no stored key is an error",
			opts: cliFlags{hub: config.HubBareValue},
			cfg:  &config.Config{},
			want: true,
		},
		{
			name: "bare --hub with a stored key is fine",
			opts: cliFlags{hub: config.HubBareValue},
			cfg:  &config.Config{HubKey: "gb_stored", HubEnabled: "on"},
			want: false,
		},
		{
			name: "--hub <key> carries its own key",
			opts: cliFlags{hub: "gb_flag_key"},
			cfg:  &config.Config{HubKey: "gb_flag_key"},
			want: false,
		},
		{
			name: "no --hub: the Hub settings tab owns the missing key",
			opts: cliFlags{},
			cfg:  &config.Config{HubEnabled: "on"},
			want: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := hubKeyNotice(tt.opts, tt.cfg)
			if (got != "") != tt.want {
				t.Fatalf("hubKeyNotice(%+v, %+v) = %q, want a notice: %v", tt.opts, tt.cfg, got, tt.want)
			}
			if tt.want && !strings.Contains(got, "--hub <api-key>") {
				t.Fatalf("notice %q does not tell the user to pass --hub <api-key>", got)
			}
		})
	}
}

// TestHubFlagStoresKeyForNextRun is the end-to-end consequence of --hub
// <api-key>: the key is written to the project config (forced-secret write,
// like pasting it in Settings → Hub), and the next run's bare --hub enables
// the tunnel with it. Independently of that, hub_enabled stays untouched, so a
// run without any --hub is still driven by the persisted toggle alone.
func TestHubFlagStoresKeyForNextRun(t *testing.T) {
	t.Setenv("GOGEN_HUB", "")
	dir := t.TempDir()

	// Run 1: `gogen --hub gb_flag_key` (the merged config carries the key).
	cfg := projectfile.Merge(nil, projectfile.FlagOverrides{Hub: "gb_flag_key"})
	if cfg.HubKey != "gb_flag_key" || !cfg.HubActive() {
		t.Fatalf("merged cfg = %+v, want the flag key and the tunnel on", cfg)
	}
	if cfg.HubEnabled != "" {
		t.Fatalf("HubEnabled = %q, want the persisted toggle untouched by the flag", cfg.HubEnabled)
	}
	persistHubKey(nil, false, dir, cfg.HubKey)

	// The key is on disk (0600, secret included) and nothing else turned the
	// persisted toggle on.
	path := projectfile.DefaultSavePath(dir)
	if !projectfile.ConfigFileHasSecrets(path) {
		t.Fatalf("stored hub key is not recognised as a secret in %s", path)
	}
	pf, err := projectfile.LoadFromWorkingDir(dir)
	if err != nil {
		t.Fatalf("reload stored config: %v", err)
	}
	if got := pf.Config.HubKey; got != "gb_flag_key" {
		t.Fatalf("stored hub key = %q, want the flag key", got)
	}
	if got := pf.Config.HubEnabled; got != "" {
		t.Fatalf("stored hub_enabled = %q, want it untouched (empty = off)", got)
	}

	// Run 2a: bare --hub enables the tunnel with the stored key.
	bare := projectfile.Merge(pf, projectfile.FlagOverrides{Hub: config.HubBareValue})
	if !bare.HubActive() || !bare.HubLocked() {
		t.Fatalf("bare --hub cfg = %+v, want the tunnel on and locked", bare)
	}
	if bare.HubKey != "gb_flag_key" {
		t.Fatalf("bare --hub key = %q, want the stored key", bare.HubKey)
	}
	if hubKeyNotice(cliFlags{hub: config.HubBareValue}, bare) != "" {
		t.Fatal("bare --hub with a stored key must not print the missing-key error")
	}

	// Run 2b: with no --hub at all the persisted hub_enabled toggle decides —
	// still off, so a one-off --hub does not leave the tunnel on.
	plain := projectfile.Merge(pf, projectfile.FlagOverrides{})
	if plain.HubActive() || plain.HubLocked() {
		t.Fatalf("plain cfg = %+v, want off and unlocked", plain)
	}

	// Run 2c: the settings toggle turns it on independently of any flag.
	toggled := *pf
	toggled.Config.HubEnabled = "on"
	on := projectfile.Merge(&toggled, projectfile.FlagOverrides{})
	if !on.HubActive() || on.HubLocked() {
		t.Fatalf("hub_enabled cfg = %+v, want the tunnel on and unlocked", on)
	}
	if on.HubKey != "gb_flag_key" {
		t.Fatalf("hub_enabled run key = %q, want the stored key", on.HubKey)
	}
}

// TestHubKeyPersistKeepsRunStateOutOfTheFile pins what `--hub <api-key>` may
// write: the hub key, plus whatever the project FILE already stored. The run's
// environment (an OPENAI_API_KEY) and its transient flags (--host, --url) must
// not be baked into the config file — the user only asked to store a hub key.
func TestHubKeyPersistKeepsRunStateOutOfTheFile(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("GOGEN_HUB", "")
	t.Setenv("OPENAI_API_KEY", "sk-env-secret")
	t.Setenv("OPENAI_BASE_URL", "https://env.example/v1")

	pf := &projectfile.ProjectFile{
		HasConfig: true,
		Config:    projectfile.FileConfig{OpenAIModel: "stored-model", WebBind: "127.0.0.1:9999"},
	}
	// The merged run config carries the env key and the CLI flags.
	cfg := projectfile.Merge(pf, projectfile.FlagOverrides{
		Hub:       "gb_flag_key",
		WebBind:   "0.0.0.0:1234",
		OpenAIURL: "https://cli.example/v1",
	})
	if cfg.OpenAIKey != "sk-env-secret" || cfg.WebBind != "0.0.0.0:1234" {
		t.Fatalf("merged cfg = %+v, want the env key and the flag host", cfg)
	}
	persistHubKey(pf, false, dir, hubKeyToStore(pf, cfg))

	stored, err := projectfile.LoadFromWorkingDir(dir)
	if err != nil {
		t.Fatalf("reload stored config: %v", err)
	}
	if stored.Config.HubKey != "gb_flag_key" {
		t.Fatalf("stored hub key = %q, want gb_flag_key", stored.Config.HubKey)
	}
	if stored.Config.OpenAIModel != "stored-model" {
		t.Fatalf("stored model = %q, want the file's own value", stored.Config.OpenAIModel)
	}
	if stored.Config.WebBind != "127.0.0.1:9999" {
		t.Fatalf("stored web_bind = %q, want the file's own value (not --host)", stored.Config.WebBind)
	}
	if stored.Config.OpenAIAPIKey != "" {
		t.Fatalf("stored openai_api_key = %q, want empty (it only came from the environment)", stored.Config.OpenAIAPIKey)
	}
	if stored.Config.OpenAIBaseURL == "https://cli.example/v1" || stored.Config.OpenAIBaseURL == "https://env.example/v1" {
		t.Fatalf("stored openai_base_url = %q, want neither the flag nor the env value", stored.Config.OpenAIBaseURL)
	}
}

// TestHubOptionalValueParsesThroughFlagSet runs the normalised argv through a
// flag set shaped like the real one. It is the property the pre-scan exists
// for: for a plain string flag the token after --hub becomes the flag's value
// (not a positional argument), and a bare --hub leaves no leftover positional
// behind.
func TestHubOptionalValueParsesThroughFlagSet(t *testing.T) {
	tests := []struct {
		name     string
		args     []string
		wantHub  string
		wantWeb  bool
		wantArgs []string
	}{
		{name: "--hub <key>", args: []string{"--hub", "gb_keyid_secret"}, wantHub: "gb_keyid_secret"},
		{name: "bare --hub", args: []string{"--hub"}, wantHub: config.HubBareValue},
		{name: "bare --hub before another flag", args: []string{"--hub", "--web"}, wantHub: config.HubBareValue, wantWeb: true},
		{name: "--hub <key> keeps trailing positionals", args: []string{"--hub", "gb_key", "/proj"}, wantHub: "gb_key", wantArgs: []string{"/proj"}},
		{name: "no --hub", args: []string{"--web", "/proj"}, wantHub: "", wantWeb: true, wantArgs: []string{"/proj"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fs := flag.NewFlagSet("gogen", flag.ContinueOnError)
			fs.SetOutput(new(strings.Builder))
			var hub string
			var web bool
			fs.StringVar(&hub, "hub", "", "")
			fs.BoolVar(&web, "web", false, "")
			if err := fs.Parse(normalizeHubArgs(tt.args)); err != nil {
				t.Fatalf("parse %v: %v", tt.args, err)
			}
			if hub != tt.wantHub {
				t.Fatalf("--hub = %q, want %q", hub, tt.wantHub)
			}
			if web != tt.wantWeb {
				t.Fatalf("--web = %v, want %v", web, tt.wantWeb)
			}
			if got := strings.Join(fs.Args(), " "); got != strings.Join(tt.wantArgs, " ") {
				t.Fatalf("positional args = %q, want %q", got, strings.Join(tt.wantArgs, " "))
			}
		})
	}
}

// TestHubKeyToStore pins which runs persist a key: the key the merge picked up
// from --hub <api-key> or GOGEN_HUB=<api-key> when it differs from what the
// config file already stores. A key that came from the file is left alone and
// a bare --hub / GOGEN_HUB=1 carries no key at all.
func TestHubKeyToStore(t *testing.T) {
	tests := []struct {
		name string
		pf   *projectfile.ProjectFile
		cfg  *config.Config
		want string
	}{
		{
			name: "no key anywhere",
			cfg:  &config.Config{HubForced: "on"},
			want: "",
		},
		{
			name: "key from the file is already stored",
			pf:   &projectfile.ProjectFile{Config: projectfile.FileConfig{HubKey: "gb_stored"}},
			cfg:  &config.Config{HubKey: "gb_stored"},
			want: "",
		},
		{
			name: "key from --hub / GOGEN_HUB beats the stored one",
			pf:   &projectfile.ProjectFile{Config: projectfile.FileConfig{HubKey: "gb_stored"}},
			cfg:  &config.Config{HubKey: "gb_new", HubForced: "on"},
			want: "gb_new",
		},
		{
			name: "key with no config file yet",
			cfg:  &config.Config{HubKey: "gb_new", HubForced: "on"},
			want: "gb_new",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := hubKeyToStore(tt.pf, tt.cfg); got != tt.want {
				t.Fatalf("hubKeyToStore = %q, want %q", got, tt.want)
			}
		})
	}
	if got := hubKeyToStore(nil, nil); got != "" {
		t.Fatalf("hubKeyToStore(nil, nil) = %q, want empty", got)
	}
}

// TestHubEnvKeyIsStoredLikeTheFlag pins the GOGEN_HUB mirror end to end: a key
// value stores the key exactly like --hub <api-key>, and GOGEN_HUB=1 then
// enables the tunnel with that stored key instead of treating "1" as the key.
func TestHubEnvKeyIsStoredLikeTheFlag(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("GOGEN_HUB", "gb_env_key")

	// Run 1: GOGEN_HUB=<key> — the merged config carries it and it is stored.
	cfg := projectfile.Merge(nil, projectfile.FlagOverrides{})
	if cfg.HubKey != "gb_env_key" || !cfg.HubActive() || !cfg.HubLocked() {
		t.Fatalf("merged cfg = %+v, want the env key and the tunnel on", cfg)
	}
	key := hubKeyToStore(nil, cfg)
	if key != "gb_env_key" {
		t.Fatalf("hubKeyToStore = %q, want the env key", key)
	}
	persistHubKey(nil, false, dir, key)
	pf, err := projectfile.LoadFromWorkingDir(dir)
	if err != nil {
		t.Fatalf("reload stored config: %v", err)
	}
	if pf.Config.HubKey != "gb_env_key" {
		t.Fatalf("stored hub key = %q, want the env key", pf.Config.HubKey)
	}

	// Run 2: GOGEN_HUB=1 enables with the stored key; "1" is not taken as a
	// key and nothing is rewritten.
	t.Setenv("GOGEN_HUB", config.HubBareValue)
	bare := projectfile.Merge(pf, projectfile.FlagOverrides{})
	if bare.HubKey != "gb_env_key" {
		t.Fatalf("HubKey = %q, want the stored key (not the marker)", bare.HubKey)
	}
	if !bare.HubActive() || !bare.HubLocked() {
		t.Fatalf("bare env cfg = %+v, want the tunnel on and locked", bare)
	}
	if got := hubKeyToStore(pf, bare); got != "" {
		t.Fatalf("hubKeyToStore = %q, want nothing to rewrite", got)
	}
	if hubKeyNotice(cliFlags{}, bare) != "" {
		t.Fatal("no --hub flag: the missing-key notice is not this path's job")
	}

	// Run 3: GOGEN_HUB=off disables the run even with a stored key.
	t.Setenv("GOGEN_HUB", "off")
	off := projectfile.Merge(pf, projectfile.FlagOverrides{})
	if off.HubActive() {
		t.Fatalf("cfg = %+v, want the run disabled by GOGEN_HUB=off", off)
	}
}
