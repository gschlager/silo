package agents

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/gschlager/silo/internal/config"
)

// CleanupContainerDirs must wipe the ephemeral per-container state but keep the
// mode selection, so `silo rm` followed by `silo up` restores the same auth mode
// instead of silently reverting to the config default.
func TestCleanupContainerDirsPreservesModeState(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())

	const container = "silo-test-project"
	if err := config.SaveModeState(container, map[string]string{"claude": "bedrock"}); err != nil {
		t.Fatalf("SaveModeState: %v", err)
	}
	if err := config.SaveContainerShell(container, "zsh"); err != nil {
		t.Fatalf("SaveContainerShell: %v", err)
	}
	// An unrelated ephemeral file that should not survive.
	base := filepath.Join(config.GlobalConfigDir(), "containers", container)
	if err := os.WriteFile(filepath.Join(base, "scratch"), []byte("x"), 0600); err != nil {
		t.Fatalf("writing scratch file: %v", err)
	}

	if err := CleanupContainerDirs(container, false); err != nil {
		t.Fatalf("CleanupContainerDirs: %v", err)
	}

	modes, err := config.LoadModeState(container)
	if err != nil {
		t.Fatalf("LoadModeState: %v", err)
	}
	if modes["claude"] != "bedrock" {
		t.Errorf("mode selection not preserved: got %q, want %q", modes["claude"], "bedrock")
	}

	if got := config.LoadContainerShell(container); got != "" {
		t.Errorf("shell marker should have been removed, got %q", got)
	}
	if _, err := os.Stat(filepath.Join(base, "scratch")); !os.IsNotExist(err) {
		t.Errorf("scratch file should have been removed, stat err = %v", err)
	}
}

// With purge set, CleanupContainerDirs wipes everything, mode.yml included.
func TestCleanupContainerDirsPurge(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())

	const container = "silo-test-project"
	if err := config.SaveModeState(container, map[string]string{"claude": "bedrock"}); err != nil {
		t.Fatalf("SaveModeState: %v", err)
	}

	if err := CleanupContainerDirs(container, true); err != nil {
		t.Fatalf("CleanupContainerDirs: %v", err)
	}

	modes, err := config.LoadModeState(container)
	if err != nil {
		t.Fatalf("LoadModeState: %v", err)
	}
	if len(modes) != 0 {
		t.Errorf("purge should have removed the mode selection, got %v", modes)
	}
	base := filepath.Join(config.GlobalConfigDir(), "containers", container)
	if _, err := os.Stat(base); !os.IsNotExist(err) {
		t.Errorf("purge should have removed the container dir, stat err = %v", err)
	}
}

// A missing container dir is not an error (nothing to clean up).
func TestCleanupContainerDirsMissing(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if err := CleanupContainerDirs("never-created", false); err != nil {
		t.Errorf("expected nil for missing dir, got %v", err)
	}
}

// A fresh mode dir is empty, so the link sources must be created before the
// container's symlinks point at them, and existing ones must stay untouched.
func TestEnsureLinkSource(t *testing.T) {
	modeDir := t.TempDir()

	if err := ensureLinkSource(modeDir, ".claude/"); err != nil {
		t.Fatalf("dir source: %v", err)
	}
	if info, err := os.Stat(filepath.Join(modeDir, ".claude")); err != nil || !info.IsDir() {
		t.Errorf(".claude/ should be a directory, got %v, %v", info, err)
	}

	if err := ensureLinkSource(modeDir, ".claude.json"); err != nil {
		t.Fatalf("json source: %v", err)
	}
	if got, _ := os.ReadFile(filepath.Join(modeDir, ".claude.json")); string(got) != "{}\n" {
		t.Errorf(".claude.json = %q, want %q", got, "{}\n")
	}

	if err := ensureLinkSource(modeDir, "conf/settings.toml"); err != nil {
		t.Fatalf("nested file source: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(modeDir, "conf", "settings.toml")); err != nil || len(got) != 0 {
		t.Errorf("settings.toml = %q, %v, want an empty file", got, err)
	}

	existing := filepath.Join(modeDir, "state.json")
	if err := os.WriteFile(existing, []byte(`{"logged_in":true}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := ensureLinkSource(modeDir, "state.json"); err != nil {
		t.Fatalf("existing source: %v", err)
	}
	if got, _ := os.ReadFile(existing); string(got) != `{"logged_in":true}` {
		t.Errorf("existing file was changed to %q", got)
	}

	for _, bad := range []string{"../escape/", "/etc/passwd", ""} {
		if err := ensureLinkSource(modeDir, bad); err == nil {
			t.Errorf("ensureLinkSource(%q) should fail", bad)
		}
	}
}
