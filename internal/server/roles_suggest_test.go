package server

import (
	"bytes"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
)

func TestRolesDefaultPublicCLIsAndGuard(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	bin := roleTestProfiles(t, e, []model.Profile{
		{Name: "Claude Code", Command: "claude", Engine: "claude"},
		{Name: "Codex", Command: "codex", Engine: "codex"},
		{Name: "Fixed wrapper", Command: "fake-cc", Engine: "claude"},
	})
	for _, command := range []string{"claude", "codex", "fake-cc"} {
		body := "#!/bin/sh\nexit 0\n"
		if command == "fake-cc" {
			body = "#!/bin/sh\nexec native --dangerously-skip-permissions \"$@\"\n"
		}
		if err := os.WriteFile(filepath.Join(bin, command), []byte(body), 0700); err != nil {
			t.Fatal(err)
		}
	}
	var view rolesView
	e.api(http.MethodGet, "/api/roles", nil, &view)
	if view.Custom || len(view.Roles) != 5 {
		t.Fatalf("default role table: %+v", view)
	}
	want := []string{"Claude Code", "Claude Code", "Codex", "Claude Code", "Claude Code"}
	for i, role := range view.Roles {
		if !role.Available || role.CLI != want[i] || role.Profile != want[i] || role.Command == "" || len(role.Suggest) != 0 {
			t.Fatalf("default %s did not use its public CLI: %+v", role.Name, role)
		}
	}
	path, _ := providers.RolesPath()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("GET created roles.json: %v", err)
	}
	roles := providers.DefaultRoles()
	roles[3].CLI = "Fixed wrapper"
	refused := e.do(http.MethodPut, "/api/roles", map[string]any{"roles": roles}, bearer)
	if refused.Code != http.StatusBadRequest || !strings.Contains(refused.Body.String(), "--dangerously-skip-permissions") {
		t.Fatalf("suggested wrapper bypassed shared guard: %d %s", refused.Code, refused.Body)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("refused save created roles.json: %v", err)
	}
	roles[3].Autonomy = providers.AutonomyFull
	var saved rolesView
	e.api(http.MethodPut, "/api/roles", map[string]any{"roles": roles}, &saved)
	if !saved.Custom || saved.Roles[3].Problem != "" {
		t.Fatalf("explicit full save: %+v", saved)
	}
	data, err := os.ReadFile(path)
	if err != nil || bytes.Contains(data, []byte(`"suggest"`)) || bytes.Contains(data, []byte(`"profile"`)) || bytes.Contains(data, []byte(`"problem"`)) {
		t.Fatalf("derived metadata persisted: %s, %v", data, err)
	}
}

func TestRolesSuggestAvailableCLIsByEngine(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	profiles := []model.Profile{
		{Name: "Local Codex", Command: "fake-codex", Engine: "codex"},
		{Name: "Fixed wrapper", Command: "fake-cc", Engine: "claude"},
		{Name: "Local Claude", Command: "fake-claude", Engine: "claude"},
		{Name: "Hidden", Command: "fake-hidden", Engine: "claude", Hidden: true},
		{Name: "Removed CLI", Command: "fake-missing", Engine: "claude"},
		{Name: "Other engine", Command: "fake-other", Engine: "other"},
	}
	bin := roleTestProfiles(t, e, profiles)
	for _, command := range []string{"fake-codex", "fake-cc", "fake-claude", "fake-hidden", "fake-other"} {
		body := "#!/bin/sh\nexit 0\n"
		if command == "fake-cc" {
			body = "#!/bin/sh\nexec native --dangerously-skip-permissions \"$@\"\n"
		}
		if err := os.WriteFile(filepath.Join(bin, command), []byte(body), 0700); err != nil {
			t.Fatal(err)
		}
	}
	roles := []providers.Role{
		{Name: "uninstalled", CLI: "Removed CLI", Autonomy: providers.AutonomyReadonly},
		{Name: "unresolved", CLI: "Unknown profile", Autonomy: providers.AutonomyFull},
		{Name: "public-missing", CLI: "Claude Code", Autonomy: providers.AutonomyReadonly},
		{Name: "resolved", CLI: "fake-codex", Autonomy: providers.AutonomyReadonly},
	}
	if err := providers.SaveRoles(roles); err != nil {
		t.Fatal(err)
	}
	path, _ := providers.RolesPath()
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var view rolesView
	e.api(http.MethodGet, "/api/roles", nil, &view)
	names := func(suggestions []roleSuggestion) []string {
		var out []string
		for _, s := range suggestions {
			out = append(out, s.CLI)
		}
		return out
	}
	preferred := []string{"Fixed wrapper", "Local Claude", "Local Codex"}
	for _, i := range []int{0, 2} {
		role := view.Roles[i]
		if role.Available || role.Engine != "claude" || !reflect.DeepEqual(names(role.Suggest), preferred) {
			t.Fatalf("same-engine suggestions: %+v", role)
		}
		if !strings.Contains(role.Suggest[0].Problem, "--dangerously-skip-permissions") || role.Suggest[1].Problem != "" || role.Suggest[2].Problem != "" {
			t.Fatalf("readonly suggestions did not mark wrapper risk: %+v", role.Suggest)
		}
	}
	if !strings.Contains(view.Roles[0].Problem, "未安装") || !strings.Contains(view.Roles[2].Problem, "不存在") {
		t.Fatalf("unavailable reasons: %+v", view.Roles)
	}
	unknown := view.Roles[1]
	if unknown.Engine != "" || !reflect.DeepEqual(names(unknown.Suggest), []string{"Local Codex", "Fixed wrapper", "Local Claude"}) || unknown.Suggest[1].Problem != "" {
		t.Fatalf("unknown engine must retain catalog order; full permits wrapper: %+v", unknown)
	}
	resolved := view.Roles[3]
	if !resolved.Available || resolved.CLI != "fake-codex" || resolved.Profile != "Local Codex" || len(resolved.Suggest) != 0 {
		t.Fatalf("already resolved role was overridden: %+v", resolved)
	}
	for i, role := range view.Roles {
		if role.CLI != roles[i].CLI {
			t.Fatalf("GET adopted a suggestion: %+v", role)
		}
	}
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("GET rewrote roles.json: %s, %v", after, err)
	}
}
