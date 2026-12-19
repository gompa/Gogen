package config

import "testing"

// TestHubActive pins the enable rule: the hub tunnel is ON when --hub /
// GOGEN_HUB set it for this run, else the persisted hub_enabled toggle
// decides. There is no third rule any more — the hub URL is built in, so a
// stored key alone never turns the tunnel on.
func TestHubActive(t *testing.T) {
	tests := []struct {
		name string
		cfg  Config
		want bool
	}{
		{name: "nothing set is off", cfg: Config{}, want: false},
		{name: "the settings toggle turns it on", cfg: Config{HubEnabled: "on"}, want: true},
		{name: "the settings toggle off stays off", cfg: Config{HubEnabled: "off"}, want: false},
		{name: "a stored key alone does not enable it", cfg: Config{HubKey: "gb_key_secret"}, want: false},
		{name: "the flag turns it on", cfg: Config{HubForced: "on"}, want: true},
		{name: "the flag wins over the settings toggle", cfg: Config{HubForced: "on", HubEnabled: "off"}, want: true},
		{name: "the env can force it off for one run", cfg: Config{HubForced: "off", HubEnabled: "on"}, want: false},
		{name: "an unparsable override falls through to the toggle", cfg: Config{HubForced: "maybe", HubEnabled: "on"}, want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.cfg.HubActive(); got != tt.want {
				t.Fatalf("HubActive() = %v, want %v", got, tt.want)
			}
		})
	}
	var nilCfg *Config
	if nilCfg.HubActive() || nilCfg.HubLocked() {
		t.Fatal("a nil config is never active and never locked")
	}
}

// TestHubLocked pins the "the flag owns the switch" signal the settings tab
// uses to grey its toggle out.
func TestHubLocked(t *testing.T) {
	tests := []struct {
		name string
		cfg  Config
		want bool
	}{
		{"no override", Config{HubEnabled: "on"}, false},
		{"flag on", Config{HubForced: "on"}, true},
		{"env off", Config{HubForced: "off"}, true},
		{"unparsable override does not lock", Config{HubForced: "maybe"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.cfg.HubLocked(); got != tt.want {
				t.Fatalf("HubLocked() = %v, want %v", got, tt.want)
			}
		})
	}
}

// TestHubURL pins the built-in endpoint and the developer override: the URL is
// not a user setting, GOGEN_HUB_URL is the escape hatch for tests/smoke runs.
func TestHubURL(t *testing.T) {
	t.Run("built-in default", func(t *testing.T) {
		t.Setenv(HubURLEnv, "")
		if got := HubURL(); got != DefaultHubURL {
			t.Fatalf("HubURL() = %q, want %q", got, DefaultHubURL)
		}
	})
	t.Run("env override", func(t *testing.T) {
		t.Setenv(HubURLEnv, "http://127.0.0.1:9999")
		if got := HubURL(); got != "http://127.0.0.1:9999" {
			t.Fatalf("HubURL() = %q, want the env override", got)
		}
	})
	t.Run("blank env falls back to the default", func(t *testing.T) {
		t.Setenv(HubURLEnv, "   ")
		if got := HubURL(); got != DefaultHubURL {
			t.Fatalf("HubURL() = %q, want %q", got, DefaultHubURL)
		}
	})
}

// TestHubValueIsKey pins what --hub / GOGEN_HUB accept: a bare on/off spelling
// means "enable with the stored key" (not a key), anything else is the key.
func TestHubValueIsKey(t *testing.T) {
	for _, tc := range []struct {
		v    string
		want bool
	}{
		{"", false},
		{"1", false},
		{"on", false},
		{"true", false},
		{"yes", false},
		{"off", false},
		{"  ", false},
		{"gb_keyid_secret", true},
		{"  gb_keyid_secret  ", true},
	} {
		if got := HubValueIsKey(tc.v); got != tc.want {
			t.Errorf("HubValueIsKey(%q) = %v, want %v", tc.v, got, tc.want)
		}
	}
}
