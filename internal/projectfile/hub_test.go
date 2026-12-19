package projectfile

import (
	"os"
	"strings"
	"testing"

	"gogen/internal/config"
)

// TestHubMergeFlagAndEnv pins the --hub <key> / GOGEN_HUB merge rules:
//
//   - the key is a settings row (hub_key), so env > file;
//   - giving the key on the command line or in the env turns the tunnel on for
//     THIS run only (HubForced) and never writes that into hub_enabled;
//   - the persisted hub_enabled toggle decides when neither is given.
func TestHubMergeFlagAndEnv(t *testing.T) {
	tests := []struct {
		name       string
		env        string
		flag       string
		file       FileConfig
		wantKey    string
		wantActive bool
		wantLocked bool
	}{
		{
			name:       "nothing set is off",
			wantActive: false,
		},
		{
			name:       "the persisted toggle enables it",
			file:       FileConfig{HubEnabled: "on", HubKey: "gb_file_key"},
			wantKey:    "gb_file_key",
			wantActive: true,
		},
		{
			name:       "a stored key alone does not enable it",
			file:       FileConfig{HubKey: "gb_file_key"},
			wantKey:    "gb_file_key",
			wantActive: false,
		},
		{
			name:       "--hub supplies the key and turns it on for this run",
			flag:       "gb_flag_key",
			file:       FileConfig{HubEnabled: "off"},
			wantKey:    "gb_flag_key",
			wantActive: true,
			wantLocked: true,
		},
		{
			name:       "the flag key overrides a stored one for this run",
			flag:       "gb_flag_key",
			file:       FileConfig{HubKey: "gb_file_key"},
			wantKey:    "gb_flag_key",
			wantActive: true,
			wantLocked: true,
		},
		{
			name:       "bare --hub enables with the stored key",
			flag:       config.HubBareValue,
			file:       FileConfig{HubKey: "gb_file_key"},
			wantKey:    "gb_file_key",
			wantActive: true,
			wantLocked: true,
		},
		{
			name:       "GOGEN_HUB=1 enables with the stored key",
			env:        config.HubBareValue,
			file:       FileConfig{HubKey: "gb_file_key"},
			wantKey:    "gb_file_key",
			wantActive: true,
			wantLocked: true,
		},
		{
			name:       "GOGEN_HUB wins over the flag and the file",
			env:        "gb_env_key",
			flag:       "gb_flag_key",
			file:       FileConfig{HubKey: "gb_file_key", HubEnabled: "off"},
			wantKey:    "gb_env_key",
			wantActive: true,
			wantLocked: true,
		},
		{
			name:       "bare --hub overrides the persisted off toggle",
			flag:       config.HubBareValue,
			file:       FileConfig{HubKey: "gb_file_key", HubEnabled: "off"},
			wantKey:    "gb_file_key",
			wantActive: true,
			wantLocked: true,
		},
		{
			name:       "an off env spelling disables the run",
			env:        "off",
			file:       FileConfig{HubKey: "gb_file_key", HubEnabled: "on"},
			wantKey:    "gb_file_key",
			wantActive: false,
			wantLocked: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// t.Setenv registers the restore; unset first so an inherited
			// GOGEN_HUB cannot leak into a sub-test that does not want one.
			t.Setenv("GOGEN_HUB", "")
			if err := os.Unsetenv("GOGEN_HUB"); err != nil {
				t.Fatalf("unset GOGEN_HUB: %v", err)
			}
			if tt.env != "" {
				t.Setenv("GOGEN_HUB", tt.env)
			}
			pf := &ProjectFile{HasConfig: true, Config: tt.file}
			cfg := Merge(pf, FlagOverrides{Hub: tt.flag})
			if cfg.HubKey != tt.wantKey {
				t.Fatalf("HubKey = %q, want %q", cfg.HubKey, tt.wantKey)
			}
			if got := cfg.HubActive(); got != tt.wantActive {
				t.Fatalf("HubActive() = %v, want %v", got, tt.wantActive)
			}
			if got := cfg.HubLocked(); got != tt.wantLocked {
				t.Fatalf("HubLocked() = %v, want %v", got, tt.wantLocked)
			}
			// The run-level override must never be mistaken for the persisted
			// toggle: --hub must not enable the tunnel on the NEXT run.
			if tt.flag != "" || tt.env != "" {
				if cfg.HubEnabled != tt.file.HubEnabled {
					t.Fatalf("HubEnabled = %q, want the persisted %q (the flag is not persisted)", cfg.HubEnabled, tt.file.HubEnabled)
				}
			}
		})
	}
}

// TestHubKeyIsASecretSetting pins the secret contract for hub_key: the row
// exists under the new name, it is written only with IncludeSecrets, and a
// file that stores it counts as secret-bearing so an unforced save keeps it.
func TestHubKeyIsASecretSetting(t *testing.T) {
	rows := map[string]bool{}
	for _, s := range settings {
		if s.key == "hub_key" {
			rows["hub_key"] = s.secret
		}
		if s.key == "hub_enabled" {
			rows["hub_enabled"] = !s.secret
		}
	}
	if !rows["hub_key"] {
		t.Fatal("hub_key has no secret settings row")
	}
	if !rows["hub_enabled"] {
		t.Fatal("hub_enabled has no non-secret settings row")
	}

	dir := t.TempDir()
	path := DefaultSavePath(dir)
	stored := &config.Config{HubEnabled: "on", HubKey: "gb_keyid_secret"}
	if err := SaveConfig(path, "", stored, "", WriteOptions{IncludeSecrets: false}); err != nil {
		t.Fatalf("save without secrets: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "gb_keyid_secret") {
		t.Fatalf("hub_key was written without IncludeSecrets:\n%s", data)
	}
	if !strings.Contains(string(data), "hub_enabled") {
		t.Fatalf("hub_enabled missing from the saved file:\n%s", data)
	}

	if err := SaveConfig(path, "", stored, "", WriteOptions{IncludeSecrets: true}); err != nil {
		t.Fatalf("save with secrets: %v", err)
	}
	data, err = os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "gb_keyid_secret") {
		t.Fatalf("hub_key missing from a --save-config-secrets file:\n%s", data)
	}
	if !ConfigFileHasSecrets(path) {
		t.Fatal("a config file storing hub_key must count as secret-bearing")
	}

	// The pre-simplification keys are gone: an old file must not resurrect a
	// URL or a concentrator_* setting.
	for _, dead := range []string{"concentrator_url", "concentrator_api_key", "concentrator_enabled"} {
		for _, s := range settings {
			if s.key == dead {
				t.Fatalf("settings table still declares %q", dead)
			}
		}
	}
}

// TestHubEmptyEnvKeepsStoredKey pins that GOGEN_HUB is read as "unset" when it
// is empty: an exported-but-blank GOGEN_HUB= must not wipe the key stored in
// the config file (which a plain settings-table env copy would do).
func TestHubEmptyEnvKeepsStoredKey(t *testing.T) {
	t.Setenv("GOGEN_HUB", "")
	pf := &ProjectFile{HasConfig: true, Config: FileConfig{HubKey: "gb_file_key", HubEnabled: "on"}}
	cfg := Merge(pf, FlagOverrides{})
	if cfg.HubKey != "gb_file_key" {
		t.Fatalf("HubKey = %q, want the stored key", cfg.HubKey)
	}
	if !cfg.HubActive() || cfg.HubLocked() {
		t.Fatalf("cfg = %+v, want the persisted toggle in charge", cfg)
	}
}

// TestHubBareFlagWithoutStoredKey pins the empty case: a bare --hub with
// nothing stored still turns the tunnel on for the run (so the server reports
// the missing key loudly) and no key is invented.
func TestHubBareFlagWithoutStoredKey(t *testing.T) {
	t.Setenv("GOGEN_HUB", "")
	cfg := Merge(nil, FlagOverrides{Hub: config.HubBareValue})
	if cfg.HubKey != "" {
		t.Fatalf("HubKey = %q, want empty", cfg.HubKey)
	}
	if !cfg.HubActive() || !cfg.HubLocked() {
		t.Fatalf("cfg = %+v, want the tunnel on and locked by the flag", cfg)
	}
}
