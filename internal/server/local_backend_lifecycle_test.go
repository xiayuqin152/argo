package server

import (
	"net/http"
	"path/filepath"
	"testing"

	"loom/internal/workspace"
)

// Two installations can use the same project directory. Reopen the store
// and the HTTP handler each time, without a listener or terminal daemon.
func TestLocalBackendReopensOnlyItsOwnWorkspace(t *testing.T) {
	home, project := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("SHELL", "/bin/false")
	serve := func(local bool, check func(*env)) {
		t.Helper()
		root, start := home, New
		if local {
			root, start = filepath.Join(home, "Library", "Application Support", "Argo", "runtime"), NewLocal
		}
		t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "config"))
		t.Setenv("XDG_DATA_HOME", filepath.Join(root, "data"))
		t.Setenv("XDG_STATE_HOME", filepath.Join(root, "state"))
		t.Setenv("XDG_CACHE_HOME", filepath.Join(root, "cache"))
		t.Setenv("XDG_RUNTIME_DIR", filepath.Join(root, "run"))
		store, err := workspace.Open()
		if err != nil {
			t.Fatal(err)
		}
		s, err := start(testToken, store, nil, nil, "/bin/false")
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := s.Close(); err != nil {
				t.Error(err)
			}
		}()
		check(&env{t: t, s: s, host: "127.0.0.1"})
	}

	var local wsView
	serve(true, func(e *env) {
		e.createProject("local", []string{project}, &local)
	})
	serve(false, func(e *env) {
		var list []wsView
		e.api(http.MethodGet, "/api/workspaces", nil, &list)
		if len(list) != 0 {
			t.Fatalf("independent serve saw local workspaces: %+v", list)
		}
		e.createProject("remote", []string{project}, nil)
	})
	serve(true, func(e *env) {
		var list []wsView
		e.api(http.MethodGet, "/api/workspaces", nil, &list)
		if len(list) != 1 || list[0].ID != local.ID || list[0].ProjectID != local.ProjectID || list[0].Name != "local" {
			t.Fatalf("reopened workspaces: %+v, want only %+v", list, local)
		}
	})
}
