package server

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"loom/internal/agent/store"
)

// FT8-03: the ＋ menu's per-launch permission level. A refused launch
// records nothing; an accepted lower level replaces the default bypass and
// follows the run into forks and history forks, which never widen it back.
func TestAgentLaunchPermissionLevel(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	fakeAgent(t, e)
	bin := filepath.Join(filepath.Dir(e.home), "bin")
	write(t, filepath.Join(bin, "wrapcc"), "#!/bin/sh\nexec fakecc --dangerously-skip-permissions \"$@\"\n")
	os.Chmod(filepath.Join(bin, "wrapcc"), 0755)
	write(t, filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom", "config.json"), `{"profiles":[`+
		`{"name":"Fake CC","engine":"claude","command":"fakecc"},`+
		`{"name":"Wrap CC","engine":"claude","command":"wrapcc"},`+
		`{"name":"Plain","engine":"other","command":"fakecc"}]}`)
	a, _ := e.repos()
	ws := e.workspace(a)

	var profiles []profileView
	e.api(http.MethodGet, "/api/agents/profiles", nil, &profiles)
	fixed := map[string]string{}
	for _, p := range profiles {
		fixed[p.Name] = p.FixedPermission
	}
	if fixed["Fake CC"] != "" || !strings.Contains(fixed["Wrap CC"], "--dangerously-skip-permissions") || fixed["Plain"] != "" {
		t.Fatalf("fixedPermission: %q", fixed)
	}

	runs := func() int {
		l, err := store.List()
		if err != nil {
			t.Fatal(err)
		}
		return len(l)
	}
	before := runs()
	for _, body := range []map[string]any{
		{"profile": "Fake CC", "autonomy": "root"},
		{"profile": "Fake CC", "autonomy": "readonly", "leader": true},
		{"profile": "Wrap CC", "autonomy": "readonly"},
		{"profile": "Plain", "autonomy": "workspace"},
	} {
		body["ws"], body["cwd"] = ws, a
		if w := e.do(http.MethodPost, "/api/agents", body, bearer); w.Code != http.StatusBadRequest {
			t.Fatalf("%v: %d %s", body, w.Code, w.Body)
		}
	}
	if n := runs(); n != before {
		t.Fatalf("refused launches recorded runs: %d -> %d", before, n)
	}

	launch := func(level string) (terminalView, string) {
		var term terminalView
		e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws, "cwd": a, "profile": "Fake CC", "autonomy": level}, &term)
		m, err := store.Manifest(term.Agent.Run)
		if err != nil {
			t.Fatal(err)
		}
		return term, m.Autonomy
	}
	full, recorded := launch("full")
	if recorded != "" || !strings.Contains(strings.Join(full.Command, " "), "--dangerously-skip-permissions") {
		t.Fatalf("full launch: autonomy=%q argv=%v", recorded, full.Command)
	}
	low, recorded := launch("readonly")
	joined := strings.Join(low.Command, " ")
	if recorded != "readonly" || !strings.Contains(joined, "--permission-mode dontAsk") || strings.Contains(joined, "--dangerously-skip-permissions") {
		t.Fatalf("readonly launch: autonomy=%q argv=%v", recorded, low.Command)
	}

	// Forks of the readonly run: a handoff into a CLI without levels is
	// refused, a native fork and a fork from history keep readonly.
	m, _ := store.Manifest(low.Agent.Run)
	writeClaudeSession(t, e.home, a, m.RootSessionID, "看一下", "只读")
	before = runs()
	if w := e.do(http.MethodPost, "/api/agents/"+low.Agent.Run+"/fork", map[string]any{"cli": "Plain"}, bearer); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "不支持选择权限档") {
		t.Fatalf("handoff fork into Plain: %d %s", w.Code, w.Body)
	}
	if w := e.do(http.MethodPost, "/api/sessions/"+m.RootSessionID+"/fork", map[string]any{"ws": ws, "leader": true}, bearer); w.Code != http.StatusBadRequest {
		t.Fatalf("Leader fork of a readonly session: %d %s", w.Code, w.Body)
	}
	if n := runs(); n != before {
		t.Fatalf("refused forks recorded runs: %d -> %d", before, n)
	}
	for _, path := range []string{"/api/agents/" + low.Agent.Run + "/fork", "/api/sessions/" + m.RootSessionID + "/fork"} {
		var forked struct {
			terminalView
		}
		e.api(http.MethodPost, path, map[string]any{"ws": ws}, &forked)
		fm, err := store.Manifest(forked.Agent.Run)
		if err != nil {
			t.Fatal(err)
		}
		if j := strings.Join(forked.Command, " "); fm.Autonomy != "readonly" || !strings.Contains(j, "--permission-mode dontAsk") || strings.Contains(j, "--dangerously-skip-permissions") {
			t.Fatalf("%s: autonomy=%q argv=%v", path, fm.Autonomy, forked.Command)
		}
	}
}

// A launch that waits for its worktree's initialisation (FT72-02) keeps the
// picked level in its record and starts at it. When the profile gains its
// own permission switches in between, the start is refused (blocked, the
// record kept) instead of starting with full permission.
func TestPendingLaunchKeepsPermissionLevel(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, changed := range []bool{false, true} {
		e, ws, _, wt, gate := launchEnv(t, readyInit)
		waitStarted(t, wt)
		code, out := postPending(t, e, map[string]any{"ws": ws, "cwd": wt, "profile": "Fake CC", "autonomy": "readonly"})
		if code != http.StatusAccepted {
			t.Fatalf("pending: %d %v", code, out)
		}
		id := out["pending"].(string)
		if rec, err := readPending(t, id); err != nil || rec.Request.Autonomy != "readonly" {
			t.Fatalf("record: %+v %v", rec.Request, err)
		}
		if changed {
			write(t, filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom", "config.json"), `{"profiles":[{"name":"Fake CC","engine":"claude","command":"fakecc","args":["--permission-mode","plan"]}]}`)
		}
		gate.Release()
		var got launchView
		eventually(t, "launch settled", func() bool {
			l := e.launches(ws)
			if len(l) == 1 && (l[0].State == launchStarted || l[0].State == launchBlocked) {
				got = l[0]
				return true
			}
			return false
		})
		if changed {
			if got.State != launchBlocked || !strings.Contains(got.Error, "自带权限设置") {
				t.Fatalf("profile changed while waiting: %+v", got)
			}
			if _, err := readPending(t, id); err != nil {
				t.Fatalf("record dropped: %v", err)
			}
			continue
		}
		m, err := store.Manifest(id)
		j := strings.Join(got.Terminal.Command, " ")
		if got.State != launchStarted || err != nil || m.Autonomy != "readonly" || !strings.Contains(j, "--permission-mode dontAsk") || strings.Contains(j, "--dangerously-skip-permissions") {
			t.Fatalf("started: state=%s autonomy=%q err=%v argv=%v", got.State, m.Autonomy, err, got.Terminal.Command)
		}
	}
}
