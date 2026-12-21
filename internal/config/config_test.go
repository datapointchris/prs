package config

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// A config file can carry a key for a newer release before this machine installs it, so Load
// reads the keys it knows and names the rest, while a known key's bad value still fails.
func TestLoadIgnoresAKeyANewerReleaseReadsAndRefusesABadValue(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", home)
	t.Setenv("PRS_REPOS_REGISTRY", "")
	path := filepath.Join(home, "prs", "config.yml")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(body string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	write("refresh_every_seconds: 90\nfrom_a_newer_release: true\n")
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load refused a file holding a key it does not read: %v", err)
	}
	if cfg.RefreshEvery.Seconds() != 90 {
		t.Errorf("refresh_every_seconds read as %v, want 90s", cfg.RefreshEvery)
	}
	if want := []string{"line 2: from_a_newer_release"}; !slices.Equal(cfg.UnknownKeys, want) {
		t.Errorf("UnknownKeys is %q, want %q", cfg.UnknownKeys, want)
	}

	write("refresh_every_seconds: soon\n")
	if _, err := Load(); err == nil {
		t.Error("Load took refresh_every_seconds: soon, a value it cannot read")
	}
}
