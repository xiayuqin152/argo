package providers

import (
	"os"
	"path/filepath"
	"testing"
)

// Argo-owned config (profiles, roles, queue limits, lead prompt) must follow
// the explicit private XDG_CONFIG_HOME, including on Darwin where
// os.UserConfigDir ignores it. This test only touches its own temp root.
func TestExplicitXDGConfigAuthority(t *testing.T) {
	if isolate(t) {
		return
	}
	base := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", base)
	dir := filepath.Join(base, "loom")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	config := `{
	  "profiles": [{"name":"Explicit","engine":"claude","command":"explicit-cli"}],
	  "tasks": {"limit": 3, "limits": {"claude": 2}}
	}`
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	roles := `{"roles":[{"name":"explicit-role","cli":"Explicit","desc":"x","autonomy":"readonly"}]}`
	if err := os.WriteFile(filepath.Join(dir, "roles.json"), []byte(roles), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "lead.md"), []byte("explicit lead"), 0600); err != nil {
		t.Fatal(err)
	}

	path, err := ConfigPath()
	if err != nil || path != filepath.Join(dir, "config.json") {
		t.Fatalf("ConfigPath = %q %v", path, err)
	}
	profiles, err := configuredProfiles()
	if err != nil || len(profiles) != 1 || profiles[0].Name != "Explicit" || profiles[0].Command != "explicit-cli" {
		t.Fatalf("profiles = %+v %v", profiles, err)
	}
	roleList, custom, err := LoadRoles()
	if err != nil || !custom || len(roleList) != 1 || roleList[0].Name != "explicit-role" {
		t.Fatalf("roles = %+v custom=%v err=%v", roleList, custom, err)
	}
	limits, err := LoadTaskLimits()
	if err != nil || limits.Total != 3 || limits.Per["claude"] != 2 {
		t.Fatalf("limits = %+v %v", limits, err)
	}
	lead, err := LeadPromptPath()
	if err != nil || lead != filepath.Join(dir, "lead.md") {
		t.Fatalf("LeadPromptPath = %q %v", lead, err)
	}
}

func TestExplicitXDGRelativeIsRejected(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("XDG_CONFIG_HOME", "relative/config")
	for name, fn := range map[string]func() error{
		"ConfigPath": func() error { _, err := ConfigPath(); return err },
		"RolesPath":  func() error { _, err := RolesPath(); return err },
		"profiles":   func() error { _, err := configuredProfiles(); return err },
		"roles":      func() error { _, _, err := LoadRoles(); return err },
		"queue":      func() error { _, err := LoadTaskLimits(); return err },
	} {
		if err := fn(); err == nil {
			t.Fatalf("%s accepted relative XDG_CONFIG_HOME", name)
		}
	}
}
