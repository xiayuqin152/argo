package main

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
)

// fakeCLI writes its argv (one line per argument) and color environment to a
// file named after its run, then stays alive like an agent TUI.
const fakeCLI = `#!/bin/sh
if [ "$1" = "--version" ]; then echo "fake agent"; exit 0; fi
{
  printf 'ARG %s\n' "$@"
  printf 'ENV NO_COLOR=%s TERM=%s COLORTERM=%s\n' "${NO_COLOR-unset}" "$TERM" "$COLORTERM"
} > "$HOME/argv-$LOOM_RUN_ID.txt"
exec sleep 60
`

func launchArgs(t *testing.T, e *e2e, run string) string {
	t.Helper()
	file := filepath.Join(e.base, "home", "argv-"+run+".txt")
	deadline := time.Now().Add(20 * time.Second)
	for {
		if b, err := os.ReadFile(file); err == nil && strings.Contains(string(b), "ENV ") {
			return string(b)
		}
		if time.Now().After(deadline) {
			t.Fatalf("fake CLI did not record argv for %s", run)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestAgentLaunchOrdinaryByDefaultLeaderOnRequest(t *testing.T) {
	// newE2E drops CLAUDE_CONFIG_DIR/CODEX_HOME and uses a private HOME, so
	// the fake CLI never sees the developer's provider config. It has no
	// native trust screen, so no trust input is expected.
	e := newE2E(t)
	if err := os.WriteFile(filepath.Join(e.base, "bin", "fakecc"), []byte(fakeCLI), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(e.base, "bin", "fakeother"), []byte(fakeCLI), 0755); err != nil {
		t.Fatal(err)
	}
	t.Parallel()
	config := `{"gateway":{"listen":"127.0.0.1:0"},"profiles":[
		{"name":"Fake Claude","engine":"claude","command":"fakecc"},
		{"name":"Fake Other","engine":"other","command":"fakeother"}]}`
	if err := os.WriteFile(filepath.Join(e.base, "config", "loom", "config.json"), []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	e.startDaemon()
	out, err := e.loomd("token")
	if err != nil {
		t.Fatal(err)
	}
	e.token = strings.TrimSpace(out)
	claudeConfig := filepath.Join(e.base, "home", ".claude.json")
	claudeBefore := `{"numStartups":1,"sentinel":"unchanged"}`
	if err := os.WriteFile(claudeConfig, []byte(claudeBefore), 0600); err != nil {
		t.Fatal(err)
	}
	a, b := filepath.Join(e.base, "home", "a"), filepath.Join(e.base, "home", "b")
	for _, p := range []string{a, b} {
		if err := os.MkdirAll(p, 0755); err != nil {
			t.Fatal(err)
		}
	}
	var ws struct {
		ID string `json:"id"`
	}
	if c := e.project("launch", []string{a, b}, &ws); c != http.StatusOK {
		t.Fatalf("workspace: %d", c)
	}

	start := func(profile, cwd string, leader any) (term, int) {
		var tm term
		body := map[string]any{"ws": ws.ID, "cwd": cwd, "profile": profile, "context": "root:" + cwd}
		if leader != nil {
			body["leader"] = leader
		}
		code := e.api(http.MethodPost, "/api/agents", body, &tm)
		return tm, code
	}
	manifest := func(run string) model.Manifest {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(e.base, "state", "loom", "sessions", run, "manifest.json"))
		if err != nil {
			t.Fatal(err)
		}
		var m model.Manifest
		if err := json.Unmarshal(b, &m); err != nil {
			t.Fatal(err)
		}
		return m
	}
	readModels := func(run string) (card, team bool) {
		t.Helper()
		var cards []struct {
			Run    string `json:"run"`
			Leader bool   `json:"leader"`
		}
		// The listing skips a run whose first read is still past
		// firstLoadWait (a loaded machine); it shows up on a later read.
		found := false
		for deadline := time.Now().Add(5 * time.Second); !found && time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
			if c := e.api(http.MethodGet, "/api/agents?ws="+ws.ID, nil, &cards); c != http.StatusOK {
				t.Fatalf("agent list: %d", c)
			}
			for _, c := range cards {
				if c.Run == run {
					card, found = c.Leader, true
				}
			}
		}
		if !found {
			t.Fatalf("run %s missing from agent list: %+v", run, cards)
		}
		var detail struct {
			Run    string `json:"run"`
			Leader bool   `json:"leader"`
		}
		if c := e.api(http.MethodGet, "/api/agents/"+run, nil, &detail); c != http.StatusOK || detail.Run != run {
			t.Fatalf("agent detail: %d %+v", c, detail)
		}
		return card, detail.Leader
	}

	plain, code := start("Fake Claude", a, nil)
	if code != http.StatusOK || plain.Agent == nil {
		t.Fatalf("ordinary agent: %d %+v", code, plain)
	}
	args := launchArgs(t, e, plain.Agent.Run)
	if strings.Contains(args, "主 Agent") || strings.Contains(args, "team-start") || !strings.Contains(args, "当前会话运行在 Argo") {
		t.Fatalf("ordinary agent got the team prompt: %s", args)
	}
	if m := manifest(plain.Agent.Run); m.Leader {
		t.Fatalf("ordinary agent manifest has leader=true: %+v", m)
	}
	if plain.Agent.Leader {
		t.Fatal("ordinary terminal metadata has leader=true")
	}
	if card, team := readModels(plain.Agent.Run); card || team {
		t.Fatalf("ordinary read models: list leader=%v detail leader=%v", card, team)
	}

	leader, code := start("Fake Claude", b, true)
	if code != http.StatusOK || leader.Agent == nil {
		t.Fatalf("leader agent: %d %+v", code, leader)
	}
	args = launchArgs(t, e, leader.Agent.Run)
	if !strings.Contains(args, "ARG --append-system-prompt") || !strings.Contains(args, "主 Agent（LD") {
		t.Fatalf("leader agent lacks the team prompt: %s", args)
	}
	if m := manifest(leader.Agent.Run); !m.Leader {
		t.Fatalf("leader manifest did not persist the mode: %+v", m)
	}
	if !leader.Agent.Leader {
		t.Fatal("leader terminal metadata lost the mode")
	}
	if card, team := readModels(leader.Agent.Run); !card || !team {
		t.Fatalf("leader read models: list leader=%v detail leader=%v", card, team)
	}

	if after, err := os.ReadFile(claudeConfig); err != nil || string(after) != claudeBefore {
		t.Fatalf("Claude launch rewrote the global config: %q %v", after, err)
	}
	if _, code := start("Fake Other", a, true); code == http.StatusOK {
		t.Fatal("an engine without a team prompt accepted leader=true")
	}
}

func TestAgentBoundaryDropsNoColorForNewLoomdUnderOldPtyd(t *testing.T) {
	t.Parallel()
	e := newE2E(t)
	cwd := filepath.Join(e.base, "home", "cwd")
	if err := os.MkdirAll(cwd, 0755); err != nil {
		t.Fatal(err)
	}
	run := "manual-run"
	dir := filepath.Join(e.base, "state", "loom", "sessions", run)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	manifest := map[string]any{
		"version": 1, "id": run, "cwd": cwd,
		"profile": map[string]any{"name": "Fake", "engine": "claude", "command": "fakecc"},
	}
	b, _ := json.Marshal(manifest)
	if err := os.WriteFile(filepath.Join(dir, "manifest.json"), b, 0600); err != nil {
		t.Fatal(err)
	}
	// This process has NO_COLOR=1 and TERM=dumb like the real long-lived ptyd.
	// `_agent` is the upgraded loomd child, so its child CLI must not inherit
	// the marker even though ptyd's base environment still has it.
	// An older ptyd also still holds its launcher: loomd's blanks for the
	// Orca pane (hostenv.Overrides), and the Claude session and Codex pager
	// it cannot blank. The child gets all of them unset.
	out, code := e.loomdIn([]string{"NO_COLOR=1", "TERM=dumb", "ORCA_PANE_KEY=", "TERM_PROGRAM_VERSION=", "TERM_PROGRAM=Argo", "CLAUDECODE=1", "GIT_PAGER=cat", "FT64_SECRET=hunter2-value"}, "_agent", run, "--", "/bin/sh", "-c",
		`printf 'child NO_COLOR=%s TERM=%s pane=%s tpv=%s tp=%s cc=%s gp=%s\n' "${NO_COLOR-unset}" "$TERM" "${ORCA_PANE_KEY-unset}" "${TERM_PROGRAM_VERSION-unset}" "$TERM_PROGRAM" "${CLAUDECODE-unset}" "${GIT_PAGER-unset}"`)
	if code != 0 {
		t.Fatalf("_agent exited %d: %s", code, out)
	}
	if !strings.Contains(out, "child NO_COLOR=unset") {
		t.Fatalf("NO_COLOR reached the native child: %s", out)
	}
	if !strings.Contains(out, "pane=unset tpv=unset tp=Argo cc=unset gp=unset") {
		t.Fatalf("the launching terminal reached the native child: %s", out)
	}
	// FT64-04: what it gave the CLI is recorded as hashes, never as values.
	rec, err := os.ReadFile(filepath.Join(dir, "agent-env.json"))
	if err != nil || !strings.Contains(string(rec), `"FT64_SECRET"`) || strings.Contains(string(rec), "hunter2-value") {
		t.Fatalf("agent-env.json: %v %s", err, rec)
	}
}

func TestAgentBoundaryKeepsNativeHome(t *testing.T) {
	e := newE2E(t)
	home := filepath.Join(e.base, "native home")
	stale := filepath.Join(e.base, "stale home")
	alias := filepath.Join(e.base, "home alias")
	if err := os.Mkdir(home, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(home, alias); err != nil {
		t.Fatal(err)
	}
	for _, engine := range []string{"claude", "codex"} {
		key := "CLAUDE_CONFIG_DIR"
		if engine == "codex" {
			key = "CODEX_HOME"
		}
		for _, tc := range []struct {
			name, command, declared, recorded, inherited, want string
		}{
			{"declared wrapper", "wrapper", home, home, stale, home},
			{"legacy declared wrapper", "wrapper", home, "", stale, home},
			{"native resume", engine, "", home, stale, home},
			{"native inherited alias", engine, "", home, alias, alias},
			{"undeclared wrapper", "wrapper", "", home, stale, stale},
			{"wrapper default", "wrapper", "", home, "", "unset"},
			{"native default", engine, "", filepath.Join(e.base, "home", "."+engine), "", "unset"},
		} {
			t.Run(engine+"/"+tc.name, func(t *testing.T) {
				run := store.NewID()
				dir := filepath.Join(e.state, "loom", "sessions", run)
				if err := os.MkdirAll(dir, 0700); err != nil {
					t.Fatal(err)
				}
				m := model.Manifest{Version: 1, ID: run, NativeHome: tc.recorded, CWD: dir,
					Profile: model.Profile{Engine: engine, Command: tc.command, NativeHome: tc.declared}}
				data, err := json.Marshal(m)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, "manifest.json"), data, 0600); err != nil {
					t.Fatal(err)
				}
				var env []string
				if tc.inherited != "" {
					env = []string{key + "=" + tc.inherited}
				}
				out, code := e.loomdIn(env, "_agent", run, "--", "/bin/sh", "-c", `printf 'child=%s\n' "${`+key+`-unset}"`)
				if code != 0 || !strings.Contains(out, "child="+tc.want+"\n") {
					t.Fatalf("_agent exit %d, want child=%q: %s", code, tc.want, out)
				}
			})
		}
	}
}
