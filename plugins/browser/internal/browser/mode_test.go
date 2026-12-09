package browser

import "testing"

func TestConfigAttachMode(t *testing.T) {
	cases := map[string]string{
		"":           "auto",
		"auto":       "auto",
		"AUTO":       "auto",
		"electron":   "electron",
		"attach":     "electron",
		"dock":       "electron",
		"local":      "local",
		"chrome":     "local",
		"something":  "auto",
		"  Electron": "electron",
	}
	for raw, want := range cases {
		cfg := Config{Mode: raw}
		if got := cfg.AttachMode(); got != want {
			t.Fatalf("AttachMode(%q) = %q, want %q", raw, got, want)
		}
	}
}

func TestConfigAttachDefaults(t *testing.T) {
	cfg := Config{}.withDefaults()
	if cfg.AttachMode() != "auto" {
		t.Fatalf("default mode = %q", cfg.Mode)
	}
	if cfg.Electron.Partition != "persist:goagent-browser" {
		t.Fatalf("default partition = %q", cfg.Electron.Partition)
	}
	if cfg.CloseTabsOnSessionEndEnabled() {
		t.Fatal("closeTabsOnSessionEnd should default to false")
	}
	enabled := true
	cfg.Electron.CloseTabsOnSessionEnd = &enabled
	if !cfg.CloseTabsOnSessionEndEnabled() {
		t.Fatal("closeTabsOnSessionEnd=true not honored")
	}
}
