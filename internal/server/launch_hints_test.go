package server

import (
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/state"
	"loom/internal/tpsmeter"
	"loom/internal/usagestats"
)

// FT33-01: a directory belongs to the deepest root containing it, compared
// through symlinks; a nested checkout that is not a root belongs to none.
func TestCheckoutOf(t *testing.T) {
	base := t.TempDir()
	real := filepath.Join(base, "real")
	repo := filepath.Join(real, "repo")
	for _, d := range []string{filepath.Join(repo, "sub"), filepath.Join(repo, "pkg", "x"), filepath.Join(repo, ".claude", "worktrees", "wt", "src"), filepath.Join(real, "repo-other"), filepath.Join(real, "w*?[1]", "a")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write(t, filepath.Join(repo, ".claude", "worktrees", "wt", ".git"), "gitdir: elsewhere\n")
	link := filepath.Join(base, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	viaLink := filepath.Join(link, "repo")
	pkg := filepath.Join(repo, "pkg")
	wild := filepath.Join(real, "w*?[1]")
	c := newCheckouts([]string{viaLink, pkg, wild})
	for _, tc := range []struct{ dir, want string }{
		{filepath.Join(repo, "sub"), viaLink},                          // real path, root given through the link
		{viaLink, viaLink},                                             // the root itself
		{filepath.Join(link, "repo", "sub") + "/", viaLink},            // trailing slash
		{filepath.Join(repo, "pkg", "x"), pkg},                         // deepest root wins
		{filepath.Join(repo, ".claude", "worktrees", "wt", "src"), ""}, // another checkout
		{filepath.Join(real, "repo-other"), ""},                        // a sibling sharing the prefix
		{filepath.Join(wild, "a"), wild},                               // glob characters are plain bytes
		{filepath.Join(base, "gone", "x"), ""},
		{"", ""},
	} {
		if got := c.of(tc.dir); got != tc.want {
			t.Errorf("of(%q) = %q, want %q", tc.dir, got, tc.want)
		}
	}
}

// FT21-01: which Agent cards count as live, working and failed upstream.
func TestCardLoad(t *testing.T) {
	now := time.Now()
	code := 0
	view := func(status model.Status, st state.State, upstream bool, errAgo time.Duration) teamView {
		v := teamView{Status: status, Upstream: upstream}
		v.State = st
		if errAgo > 0 {
			v.ErrorAt = now.Add(-errAgo)
		}
		return v
	}
	exited := view(model.Active, state.Working, false, 0)
	exited.ExitCode = &code
	for _, tc := range []struct {
		name                    string
		v                       teamView
		live, working, upstream bool
	}{
		{"working", view(model.Active, state.Working, false, 0), true, true, false},
		{"idle", view(model.Done, state.Done, false, 0), true, false, false},
		{"upstream, recent", view(model.Failed, state.Error, true, 10*time.Minute), true, false, true},
		{"upstream, old", view(model.Failed, state.Error, true, 2*time.Hour), true, false, false},
		{"other failure", view(model.Failed, state.Error, false, time.Minute), true, false, false},
		{"exited", exited, false, false, false},
		{"complete", view(model.Complete, state.Done, false, 0), false, false, false},
	} {
		live, working, upstream := cardLoad(tc.v, now)
		if live != tc.live || working != tc.working || upstream != tc.upstream {
			t.Errorf("%s: %v %v %v", tc.name, live, working, upstream)
		}
	}
}

// One read for the ＋ menu: the Agent and the writable task in checkout a,
// the working task counted for its profile, and the model and speed of the
// transcript the task's session wrote (another session's is not counted).
func TestLaunchHints(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{LoadEvery: 10 * time.Millisecond, PollEvery: time.Hour})
	fakeAgent(t, e)
	a, b := e.repos()
	ws := e.workspace(a, b)
	var term terminalView
	e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws, "cwd": filepath.Join(a, "src"), "profile": "Fake CC", "context": "root:" + a}, &term)
	// A read-only interactive Agent (FT8-03) in the same checkout does not write.
	var reader terminalView
	e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws, "cwd": a, "profile": "Fake CC", "context": "root:" + a, "autonomy": "readonly"}, &reader)

	now := time.Now().UTC()
	const session = "5f0c2a1e-1111-4222-8333-944455556666"
	task := func(m providers.TaskMeta) {
		m.ProtocolVersion, m.Engine, m.CLI, m.Created = providers.TaskProtocolVersion, "claude", "fakecc", now
		protocolTaskFixture(t, m, "")
	}
	task(providers.TaskMeta{ID: "w", Name: "写任务", Workdir: a, Status: providers.TaskRunning, Autonomy: providers.AutonomyWorkspace, SessionID: session})
	task(providers.TaskMeta{ID: "r", Name: "只读任务", Workdir: a, Status: providers.TaskRunning, Autonomy: providers.AutonomyReadonly})
	task(providers.TaskMeta{ID: "d", Name: "已结束", Workdir: a, Status: providers.TaskDone, Autonomy: providers.AutonomyFull})

	home := filepath.Join(e.home, "claude-home")
	ts := func(ago time.Duration) string { return now.Add(-ago).Format(time.RFC3339Nano) }
	call := func(id, model string, start, end time.Duration, out int) string {
		return `{"type":"user","timestamp":"` + ts(start) + `","cwd":"` + a + `","message":{"role":"user","content":[{"type":"tool_result","content":"x"}]}}` + "\n" +
			`{"type":"assistant","timestamp":"` + ts(end) + `","cwd":"` + a + `","requestId":"q-` + id + `","message":{"id":"` + id + `","model":"` + model + `","usage":{"input_tokens":1,"output_tokens":` + strconv.Itoa(out) + `}}}` + "\n"
	}
	write(t, filepath.Join(home, "projects", "p", session+".jsonl"), call("m1", "model-old", 9*time.Minute, 8*time.Minute, 300)+call("m2", "model-new", 5*time.Minute, 4*time.Minute, 600))
	write(t, filepath.Join(home, "projects", "p", "99999999-0000-4000-8000-000000000000.jsonl"), call("x1", "someone-else", 3*time.Minute, 2*time.Minute, 5000))
	e.s.TPS = tpsmeter.New(tpsmeter.Options{Homes: func() []usagestats.Home {
		return []usagestats.Home{{Path: home, Engine: "claude", Label: "Claude Code"}}
	}})

	var got launchHints
	deadline := time.Now().Add(5 * time.Second)
	for {
		e.api(http.MethodGet, "/api/agents/launch-hints?ws="+ws, nil, &got)
		if len(got.Checkouts[a]) == 2 || time.Now().After(deadline) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	// Both Agents are loaded by now (ensureLoadedBy); read once more so a
	// read-only Agent counted late would show.
	e.api(http.MethodGet, "/api/agents/launch-hints?ws="+ws, nil, &got)
	users := got.Checkouts[a]
	if len(users) != 2 || len(got.Checkouts[b]) != 0 {
		t.Fatalf("checkouts: %+v", got.Checkouts)
	}
	var agent, writer bool
	for _, u := range users {
		agent = agent || u.Run != "" && u.Terminal == term.ID && u.WS == ws
		if u.Terminal == reader.ID {
			t.Fatalf("a read-only Agent is listed as writing: %+v", users)
		}
		writer = writer || u.Task == "w" && u.Title == "写任务"
	}
	if !agent || !writer {
		t.Fatalf("checkout a: %+v", users)
	}
	h := got.CLIs["Fake CC"]
	if h == nil || h.Working != 2 || h.Model != "model-new" || h.Requests != 2 || h.Rate != 7.5 {
		t.Fatalf("Fake CC: %+v (all %+v)", h, got.CLIs)
	}
	if w := e.do(http.MethodGet, "/api/agents/launch-hints", nil, bearer); w.Code != http.StatusBadRequest {
		t.Fatalf("missing ws: %d", w.Code)
	}
}

// FT8-02 「重新检测」: a CLI installed after the last detection pass is not in
// the cached catalog, and GET /api/agents/profiles?rescan=1 lists it.
func TestAgentProfilesRescan(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	bin := filepath.Join(e.home, "clis")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LOOM_CLI_PATH", bin)
	providers.DetectCLIsNow()
	has := func(path string) bool {
		var list []profileView
		e.api(http.MethodGet, path, nil, &list)
		for _, p := range list {
			if p.Command == "opencode" {
				return true
			}
		}
		return false
	}
	write(t, filepath.Join(bin, "opencode"), "#!/bin/sh\necho opencode 1.0\n")
	if err := os.Chmod(filepath.Join(bin, "opencode"), 0o755); err != nil {
		t.Fatal(err)
	}
	if has("/api/agents/profiles") {
		t.Fatal("the cached pass already lists the new CLI; the test no longer shows why rescan exists")
	}
	if !has("/api/agents/profiles?rescan=1") {
		t.Fatal("rescan=1 does not list the CLI installed after the last pass")
	}
}
