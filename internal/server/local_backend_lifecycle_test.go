package server

import (
	"errors"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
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

func TestLocalLaunchUsesRefreshedLoginPath(t *testing.T) {
	home, old, login := t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("SHELL", "/bin/false")
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, "state"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, "cache"))
	t.Setenv("LOOM_CLI_PATH", "")
	t.Setenv("PATH", old)
	writeExec(t, filepath.Join(old, "opencode"), "#!/bin/sh\necho old\n")
	writeExec(t, filepath.Join(login, "opencode"), "#!/bin/sh\necho login\n")
	writeAdoptProfiles(t, model.Profile{Name: "Local", Engine: "other", Command: "opencode"})
	providers.DetectCLIsNow()
	defer providers.WaitDetectedCLIs()

	workspaces := workspace.OpenAt(filepath.Join(home, "workspaces.json"))
	_, ws, err := workspaces.CreateProject("local", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s, err := NewLocal(testToken, workspaces, nil, nil, "/bin/false")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	}()
	// Snapshot.Get applies an rc change to the process PATH before returning.
	s.LoginEnv = func() ([]string, error) {
		t.Setenv("PATH", login+":"+old)
		return []string{"PATH=" + login}, nil
	}
	stop := errors.New("stop before terminal creation")
	var selected string
	s.AgentEnv = func(m model.Manifest) ([]string, error) {
		selected = m.Profile.Path
		return nil, stop
	}
	e := &env{t: t, s: s, host: "127.0.0.1"}
	w := e.do(http.MethodPost, "/api/agents", agentRequest{WS: ws.ID, Profile: "Local"}, bearer)
	if w.Code != http.StatusInternalServerError || !strings.Contains(w.Body.String(), stop.Error()) {
		t.Fatalf("launch did not reach terminal preparation: %d %s", w.Code, w.Body)
	}
	if want := filepath.Join(login, "opencode"); selected != want {
		t.Fatalf("first launch after login refresh selected %q, want %q", selected, want)
	}
}
