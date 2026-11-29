package sessions

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"loom/internal/agent/providers"
	"loom/internal/testisolate"
)

func TestExternalOwnerUsesSnapshotCatalog(t *testing.T) {
	if testisolate.Run(t) {
		return
	}
	fakeProcesses(t) // No host process or native transcript is inspected.
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, "cache"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "config"))
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("CODEX_HOME", "")
	t.Setenv("LOOM_CLI_PATH", filepath.Join(home, "no-cli-directory"))
	t.Setenv("SHELL", filepath.Join(home, "no-shell"))
	native := filepath.Join(home, "wrapper-home")
	path, _ := providers.ConfigPath()
	data, err := json.Marshal(map[string]any{"profiles": []map[string]string{{"name": "Fixture", "engine": "codex", "command": "fixture-cli", "native_home": native}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, ok := externalOwner("codex", native, "synthetic-session", nil); ok {
			t.Fatal("empty synthetic process table acquired an owner")
		}
	}
	if _, err := os.Stat(filepath.Join(home, "cache")); !os.IsNotExist(err) {
		t.Fatalf("ownership observation wrote a derived cache: %v", err)
	}
}
