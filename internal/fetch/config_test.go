package fetch

import (
	"path/filepath"
	"testing"
)

func TestConfigPathHonoursExplicitXDG(t *testing.T) {
	base := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", base)
	got, err := ConfigPath()
	if err != nil || got != filepath.Join(base, "loom", "config.json") {
		t.Fatalf("ConfigPath = %q %v", got, err)
	}
	t.Setenv("XDG_CONFIG_HOME", "relative")
	if _, err := ConfigPath(); err == nil {
		t.Fatal("relative XDG_CONFIG_HOME accepted")
	}
}
