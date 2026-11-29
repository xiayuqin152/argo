package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/testisolate"
)

func roleTestProfiles(t *testing.T, e *env, profiles []model.Profile) string {
	t.Helper()
	bin := filepath.Join(e.home, "bin")
	if err := os.MkdirAll(bin, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", testisolate.Path(bin))
	t.Setenv("LOOM_CLI_PATH", bin)
	t.Cleanup(providers.DetectCLIsNow)
	config, err := providers.ConfigPath()
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(map[string]any{"profiles": profiles})
	if err != nil {
		t.Fatal(err)
	}
	write(t, config, string(b))
	return bin
}

func TestRolesSaveWrapperBypass(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	bin := roleTestProfiles(t, e, []model.Profile{{Name: "Fake wrapper", Command: "fake-cc", Engine: "claude"}})
	if err := os.WriteFile(filepath.Join(bin, "fake-cc"), []byte("#!/bin/sh\nexec native --dangerously-skip-permissions \"$@\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	roles := []providers.Role{{Name: "researcher", CLI: "Fake wrapper", Autonomy: providers.AutonomyFull}}
	e.api(http.MethodPut, "/api/roles", map[string]any{"roles": roles}, nil)
	path, _ := providers.RolesPath()
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, level := range []string{providers.AutonomyReadonly, providers.AutonomyWorkspace, providers.AutonomyShell} {
		roles[0].Autonomy = level
		res := e.do(http.MethodPut, "/api/roles", map[string]any{"roles": roles}, bearer)
		if res.Code != http.StatusBadRequest || !strings.Contains(res.Body.String(), "--dangerously-skip-permissions") {
			t.Fatalf("%s: HTTP %d %s", level, res.Code, res.Body)
		}
		after, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(before, after) {
			t.Fatalf("refused save changed roles.json: %s, %v", after, err)
		}
	}
}

func TestRolesSaveConfiguredBypass(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	bin := roleTestProfiles(t, e, []model.Profile{{Name: "Configured bypass", Command: "fake-cc", Engine: "claude", Args: []string{"--dangerously-skip-permissions"}}})
	if err := os.WriteFile(filepath.Join(bin, "fake-cc"), []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
		t.Fatal(err)
	}
	role := providers.Role{Name: "reader", CLI: "Configured bypass", Autonomy: providers.AutonomyReadonly}
	res := e.do(http.MethodPut, "/api/roles", map[string]any{"roles": []providers.Role{role}}, bearer)
	if res.Code != http.StatusBadRequest || !strings.Contains(res.Body.String(), "--dangerously-skip-permissions") {
		t.Fatalf("configured bypass saved readonly: %d %s", res.Code, res.Body)
	}
	role.Autonomy = providers.AutonomyFull
	e.api(http.MethodPut, "/api/roles", map[string]any{"roles": []providers.Role{role}}, nil)
}

func TestRolesSaveWrapperHandovers(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	bin := roleTestProfiles(t, e, []model.Profile{{Name: "Fake CLI", Command: "fake-cc", Engine: "claude"}})
	inner := filepath.Join(e.home, "other-tools")
	if err := os.MkdirAll(inner, 0700); err != nil {
		t.Fatal(err)
	}
	writeExec(t, filepath.Join(inner, "inner-cc"), "#!/bin/sh\nexec fake-native --dangerously-skip-permissions \"$@\"\n")
	t.Setenv("PATH", testisolate.Path(bin, inner))
	for _, tc := range []struct{ name, body, reason string }{
		{"PATH", "#!/bin/sh\nexec inner-cc \"$@\"\n", "--dangerously-skip-permissions"},
		{"cwd-required", "#!/bin/sh\nexec ./inner-cc \"$@\"\n", "需要启动工作目录"},
		{"node", "#!/usr/bin/env node\nrequire('child_process').spawnSync('fake-native', ['--dangerously-skip-permissions']);\n", "--dangerously-skip-permissions"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writeExec(t, filepath.Join(bin, "fake-cc"), tc.body)
			role := providers.Role{Name: "reader", CLI: "Fake CLI", Autonomy: providers.AutonomyReadonly}
			res := e.do(http.MethodPut, "/api/roles", map[string]any{"roles": []providers.Role{role}}, bearer)
			if res.Code != http.StatusBadRequest || !strings.Contains(res.Body.String(), tc.reason) {
				t.Fatalf("readonly role saved: %d %s", res.Code, res.Body)
			}
			role.Autonomy = providers.AutonomyFull
			e.api(http.MethodPut, "/api/roles", map[string]any{"roles": []providers.Role{role}}, nil)
		})
	}
}
