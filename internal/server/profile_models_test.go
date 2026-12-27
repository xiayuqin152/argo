package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"loom/internal/agent/providers"
	"loom/internal/argocli"
)

// POST action=models is the usage page's write endpoint. It returns the
// refreshed profile, reports ownership conflicts as 409, and never treats a
// shared model-name prefix as ownership of another exact model.
func TestAgentProfileModelsEndpoint(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	fakeAgent(t, e)
	bin := filepath.Join(filepath.Dir(e.home), "bin")
	write(t, filepath.Join(bin, "othercc"), "#!/bin/sh\nexec sleep 60\n")
	if err := os.Chmod(filepath.Join(bin, "othercc"), 0755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom", "config.json"), `{"profiles":[`+
		`{"name":"Fake CC","engine":"claude","command":"fakecc"},`+
		`{"name":"Other CC","engine":"claude","command":"othercc"}]}`)
	reloads := 0
	e.s.UsageProfilesChanged = func() { reloads++ }

	var profiles []profileView
	e.api(http.MethodPost, "/api/agents/profiles", map[string]any{"action": "models", "command": "fakecc", "models": []string{"ark/kimi-k3.1-pro"}}, &profiles)
	i := slices.IndexFunc(profiles, func(p profileView) bool { return p.Command == "fakecc" })
	if i < 0 || !slices.Equal(profiles[i].Models, []string{"ark/kimi-k3.1-pro"}) {
		t.Fatalf("saved profiles: %+v", profiles)
	}
	if reloads != 1 {
		t.Fatalf("successful save refreshed usage %d times", reloads)
	}
	if w := e.do(http.MethodPost, "/api/agents/profiles", map[string]any{"action": "models", "command": "othercc", "models": []string{"ark/kimi-k3.1-pro"}}, bearer); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "模型归属冲突") || !strings.Contains(w.Body.String(), "Fake CC") {
		t.Fatalf("conflict: %d %s", w.Code, w.Body)
	}
	if w := e.do(http.MethodPost, "/api/agents/profiles", map[string]any{"action": "models", "command": "othercc", "models": []string{"ark/*"}}, bearer); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "完整模型名") {
		t.Fatalf("wildcard: %d %s", w.Code, w.Body)
	}
	if reloads != 1 {
		t.Fatalf("refused saves refreshed usage: %d", reloads)
	}
	e.api(http.MethodPost, "/api/agents/profiles", map[string]any{"action": "models", "command": "othercc", "models": []string{"ark/kimi-k3.1-pro-preview"}}, &profiles)
	i = slices.IndexFunc(profiles, func(p profileView) bool { return p.Command == "othercc" })
	if i < 0 || !slices.Equal(profiles[i].Models, []string{"ark/kimi-k3.1-pro-preview"}) {
		t.Fatalf("prefix-distinct model: %+v", profiles)
	}
	if reloads != 2 {
		t.Fatalf("second successful save refreshed usage %d times", reloads)
	}
}

// Exercise profile and role handlers through the in-process CLI routes.
// Shell scripts are discovery fixtures only.
func TestProfileConfig(t *testing.T) {
	if isolate(t) {
		return
	}
	bin := t.TempDir()
	t.Setenv("LOOM_CLI_PATH", bin)
	t.Setenv("PATH", bin)
	t.Setenv("SHELL", filepath.Join(bin, "no-shell"))
	for _, key := range []string{"HOME", "XDG_CONFIG_HOME", "XDG_CACHE_HOME", "XDG_STATE_HOME"} {
		t.Setenv(key, t.TempDir())
	}
	t.Cleanup(providers.WaitDetectedCLIs)
	for _, name := range []string{"claude", "codex"} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\nexit 1\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	config, err := providers.ConfigPath()
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{Token: testToken, agents: &agentHub{searches: newSearchLedger()}}
	mux := http.NewServeMux()
	s.registerAgentRoutes(mux)
	s.registerTaskRoutes(mux)
	const profiles = "/api/agents/profiles"
	const rescan = profiles + "?rescan=1"
	call := func(t *testing.T, method, path, body string, status int) string {
		t.Helper()
		r, err := s.cliRequest(t.Context(), mux, argocli.Request{Method: method, Path: path, Body: json.RawMessage(body)}, cliCaller{})
		if err != nil || r.Status != status {
			t.Fatalf("%s %s: got %d, want %d: %s %v", method, path, r.Status, status, r.Body, err)
		}
		return string(r.Body)
	}
	t.Run("cold", func(t *testing.T) {
		saved := fmt.Sprintf(`{"profiles":[
			{"command":%q,"name":"","engine":"","args":[],"alias":false,"hidden":true},
			{"command":"offline","name":"Manual","engine":"other"}
		]}`, filepath.Join(bin, "codex"))
		write(t, config, saved)
		var list []profileView
		if err := json.Unmarshal([]byte(call(t, "GET", profiles, "", 200)), &list); err != nil || len(list) != 1 || list[0].Name != "Manual" || list[0].Available || list[0].Source != "config" {
			t.Fatalf("cold catalog: %+v %v", list, err)
		}
		providers.WaitDetectedCLIs()
		if err := json.Unmarshal([]byte(call(t, "GET", profiles, "", 200)), &list); err != nil || len(list) != 3 || list[0].Command != "codex" || !list[0].Hidden || list[2].Command != "claude" || !list[2].Available {
			t.Fatalf("after discovery: %+v %v", list, err)
		}
		if readFile(t, config) != saved {
			t.Fatal("cold read changed config")
		}
		call(t, "POST", profiles, `{"action":"show","command":"codex"}`, 200)
		if got := readFile(t, config); strings.Contains(got, "codex") || !strings.Contains(got, "Manual") {
			t.Fatalf("show by the listed command left a path override: %s", got)
		}
	})
	t.Run("missing", func(t *testing.T) {
		t.Setenv("XDG_CACHE_HOME", t.TempDir()) // hide can be the first request
		write(t, config, `{"extra":9007199254740993}`)
		call(t, "POST", profiles, `{"action":"hide","command":"codex"}`, 200)
		saved := readFile(t, config)
		if p, err := findProfile("codex"); err != nil || !p.Hidden {
			t.Fatalf("cold hide: %+v %v", p, err)
		}
		codex := filepath.Join(bin, "codex")
		if err := os.Rename(codex, codex+".disabled"); err != nil {
			t.Fatal(err)
		}
		call(t, "GET", rescan, "", 200)
		var roles rolesView
		err := json.Unmarshal([]byte(call(t, "GET", "/api/roles", "", 200)), &roles)
		if err != nil || !slices.ContainsFunc(roles.Roles, func(r roleView) bool { return r.Command == "claude" && r.Available }) {
			t.Fatalf("roles after removal: %+v %v", roles, err)
		}
		p, err := findProfile("claude")
		if err != nil || p.Path != filepath.Join(bin, "claude") || readFile(t, config) != saved {
			t.Fatalf("other CLI or saved override changed: %+v %v", p, err)
		}
		call(t, "POST", profiles, `{"action":"show","command":"codex"}`, 200)
		if got := readFile(t, config); strings.Contains(got, "codex") || !strings.Contains(got, "9007199254740993") {
			t.Fatalf("undo while missing: %s", got)
		}
		if err := os.Rename(codex+".disabled", codex); err != nil {
			t.Fatal(err)
		}
		call(t, "GET", rescan, "", 200)
		if p, err := findProfile("codex"); err != nil || p.Hidden || p.Path != codex {
			t.Fatalf("after undo and rescan: %+v %v", p, err)
		}
	})
	t.Run("preserve override", func(t *testing.T) {
		const saved = `{"profiles":[
			{"command":"custom","hidden":true,"args":["--keep"],"models":["fixture"],"future":9007199254740993},
			{"command":"claude","name":"Local","engine":"claude","extension":true}
		]}`
		const show = `{"action":"show","command":"custom"}`
		write(t, config, saved)
		call(t, "GET", rescan, "", 200)
		if msg := call(t, "POST", profiles, show, 400); !strings.Contains(msg, "custom") || readFile(t, config) != saved {
			t.Fatalf("unsafe undo: %s, config: %s", msg, readFile(t, config))
		}
		if err := os.WriteFile(filepath.Join(bin, "custom"), []byte("#!/bin/sh\nexec claude \"$@\"\n"), 0700); err != nil {
			t.Fatal(err)
		}
		call(t, "GET", rescan, "", 200)
		if p, err := findProfile("custom"); err != nil || !p.Hidden || p.Engine != "claude" || !slices.Equal(p.Args, []string{"--keep"}) || !slices.Equal(p.Models, []string{"fixture"}) {
			t.Fatalf("restored override: %+v %v", p, err)
		}
		call(t, "POST", profiles, show, 200)
		if p, err := findProfile("custom"); err != nil || p.Hidden || !slices.Equal(p.Args, []string{"--keep"}) || !slices.Equal(p.Models, []string{"fixture"}) {
			t.Fatalf("after show: %+v %v", p, err)
		}
		if got := readFile(t, config); !strings.Contains(got, "9007199254740993") || !strings.Contains(got, "extension") {
			t.Fatalf("undo lost profile fields: %s", got)
		}
	})
	t.Run("unknown", func(t *testing.T) {
		const saved = `{"tasks":{"limit":7}}`
		write(t, config, saved)
		call(t, "GET", rescan, "", 200)
		msg := call(t, "POST", profiles, `{"action":"hide","command":"absent-cli"}`, 400)
		if !strings.Contains(msg, "absent-cli") || readFile(t, config) != saved {
			t.Fatalf("refused hide: %s, config: %s", msg, readFile(t, config))
		}
		call(t, "GET", rescan, "", 200)
	})
	t.Run("empty", func(t *testing.T) {
		for _, path := range []string{rescan, "/api/roles"} {
			write(t, config, "{}")
			want := call(t, "GET", path, "", 200)
			for _, empty := range []string{"", " \n\t"} {
				write(t, config, empty)
				if got := call(t, "GET", path, "", 200); got != want || readFile(t, config) != empty {
					t.Fatalf("%s: config %q, got %s, want %s", path, empty, got, want)
				}
			}
		}
	})
	t.Run("corrupt", func(t *testing.T) {
		for _, broken := range []string{`{"profiles":[`, "null", `{"version":"bad"}`, `{"profiles":[{"command":"gone","hidden":true,"engine":"bad"}]}`} {
			write(t, config, broken)
			call(t, "GET", profiles, "", 500)
			call(t, "GET", "/api/roles", "", 500)
			call(t, "POST", profiles, `{"action":"hide","command":"claude"}`, 500)
			if readFile(t, config) != broken {
				t.Fatalf("corrupt config overwritten: %s", broken)
			}
		}
	})
}
