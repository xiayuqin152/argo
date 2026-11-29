package server

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/providers"
)

// A GET must never wait for a CLI detection pass. The live role table names
// CLIs the detector does not know (the built-in defaults refer to configured
// profile names), so every miss used to run a full PATH/login-shell probe;
// with three misses GET /api/roles took 4.6-5.6 s on the live machine.
//
// Mutation: put providers.TaskProfile back in rolesResponse and this test
// blocks for at least one probe timeout (3 s per miss, two misses here),
// failing the 2 s bound.
func TestRolesResponseDoesNotWaitForCLIDetection(t *testing.T) {
	if isolate(t) {
		return
	}
	home := t.TempDir()
	for key, dir := range map[string]string{
		"HOME": home, "XDG_CONFIG_HOME": filepath.Join(home, "config"),
		"XDG_CACHE_HOME": filepath.Join(home, "cache"), "XDG_STATE_HOME": filepath.Join(home, "state"),
		"XDG_DATA_HOME": filepath.Join(home, "data"),
	} {
		t.Setenv(key, dir)
	}
	clis := filepath.Join(home, "bin")
	if err := os.MkdirAll(clis, 0o700); err != nil {
		t.Fatal(err)
	}
	// An npm-style official CLI (node shebang, catalog name) is probed with
	// --version; this one never answers, so a detection pass costs one
	// probeTimeout (3 s).
	slow := filepath.Join(clis, "claude")
	if err := os.WriteFile(slow, []byte("#!/usr/bin/env node\nsetTimeout(() => {}, 30000)\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LOOM_CLI_PATH", clis)
	// The lookup starts a background detection pass that writes the CLI cache
	// under home after the probe timeout; wait for it before TempDir removes
	// home (cleanups run last-in first-out), or the removal races the write.
	t.Cleanup(providers.DetectCLIsNow)

	// Scope availability is a separate, once-per-process systemd probe.
	// This bound measures whether the role lookup waits for CLI detection.
	providers.ScopeUnavailable()
	start := time.Now()
	view, err := rolesResponse(providers.DefaultRoles(), false)
	if err != nil {
		t.Fatal(err)
	}
	elapsed := time.Since(start)
	if len(view.Roles) != len(providers.DefaultRoles()) {
		t.Fatalf("roles: got %d, want %d", len(view.Roles), len(providers.DefaultRoles()))
	}
	if elapsed > 2*time.Second {
		t.Fatalf("rolesResponse took %v: it waited for CLI detection (a GET must not)", elapsed)
	}
}

// FT46-03: GET /api/roles?default=1 shows the built-in table and leaves the
// saved one alone.
func TestRolesDefaultPreviewChangesNothing(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	mine := []providers.Role{{Name: "mine", CLI: "claude", Autonomy: providers.AutonomyReadonly}}
	if err := providers.SaveRoles(mine); err != nil {
		t.Fatal(err)
	}
	var preview, after rolesView
	e.api(http.MethodGet, "/api/roles?default=1", nil, &preview)
	e.api(http.MethodGet, "/api/roles", nil, &after)
	if preview.Custom || len(preview.Roles) != len(providers.DefaultRoles()) || preview.Roles[0].Name != providers.DefaultRoles()[0].Name {
		t.Fatalf("preview: %+v", preview)
	}
	if !after.Custom || len(after.Roles) != 1 || after.Roles[0].Name != "mine" {
		t.Fatalf("the saved table changed: %+v", after)
	}
}

// BG106-01: DELETE /api/roles answers with the backup of the table it
// replaced; the backup holds that table.
func TestRolesResetAnswersWithItsBackup(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	if err := providers.SaveRoles([]providers.Role{{Name: "mine", CLI: "claude", Autonomy: providers.AutonomyReadonly}}); err != nil {
		t.Fatal(err)
	}
	var v rolesView
	e.api(http.MethodDelete, "/api/roles", nil, &v)
	b, err := os.ReadFile(v.Backup)
	if v.Custom || v.Backup == "" || err != nil || !strings.Contains(string(b), `"mine"`) {
		t.Fatalf("reset: %+v backup %q %v", v, b, err)
	}
}
