package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/apierr"
	"loom/internal/discover"
	"loom/internal/procid"
	"loom/internal/workspace"
)

// readScreen reads terminal output from the socket until it contains want,
// returning everything read and the text frames seen.
func readScreen(t *testing.T, conn *websocket.Conn, want string) (string, []map[string]any) {
	t.Helper()
	var out strings.Builder
	var control []map[string]any
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	for {
		kind, data, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("waiting for %q: %v; got %q %v", want, err, out.String(), control)
		}
		if kind == websocket.MessageText {
			var m map[string]any
			json.Unmarshal(data, &m)
			control = append(control, m)
			if want == "" && m["type"] == "exit" {
				return out.String(), control
			}
			continue
		}
		out.Write(data)
		if want != "" && strings.Contains(out.String(), want) {
			return out.String(), control
		}
	}
}

func TestTerminalsLifecycleAndReattach(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	a, b := e.repos()
	id := e.workspace(a)
	other := e.workspace(b)
	var term terminalView
	e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": id, "cwd": filepath.Join(a, "src"), "command": []string{"/bin/sh"}, "cols": 90, "rows": 20, "title": "build"}, &term)
	if !term.Alive || term.WS != id || term.CWD != filepath.Join(a, "src") || term.Title != "build" || term.Cols != 90 || term.Agent != nil || term.ExitCode != nil {
		t.Fatalf("created: %+v", term)
	}
	io := "/api/terminals/" + term.ID + "/io"
	conn, _, err := e.dial(io, nil)
	if err != nil {
		t.Fatal(err)
	}
	conn.Write(context.Background(), websocket.MessageBinary, []byte("echo hi-$((1+1)) $(pwd)\n"))
	readScreen(t, conn, "hi-2 "+filepath.Join(a, "src"))
	conn.Write(context.Background(), websocket.MessageText, []byte(`{"type":"resize","cols":120,"rows":33}`))
	conn.Write(context.Background(), websocket.MessageBinary, []byte("stty size\n"))
	readScreen(t, conn, "33 120")
	conn.CloseNow() // the window closes

	// Reopened, the screen comes back first.
	conn, _, err = e.dial(io, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	readScreen(t, conn, "33 120")
	// Input through the API (Mac shell, editor links) reaches the same PTY.
	e.api(http.MethodPost, "/api/terminals/"+term.ID+"/input", map[string]any{"data": "echo via-$((2+3))\n"}, nil)
	readScreen(t, conn, "via-5")
	e.api(http.MethodPut, "/api/terminals/"+term.ID, map[string]any{"title": "renamed"}, &term)
	if term.Title != "renamed" || term.Cols != 120 {
		t.Fatalf("renamed: %+v", term)
	}
	var list []terminalView
	e.api(http.MethodGet, "/api/terminals?ws="+id, nil, &list)
	if len(list) != 1 || list[0].ID != term.ID {
		t.Fatalf("list: %+v", list)
	}
	e.api(http.MethodGet, "/api/terminals?ws="+other, nil, &list)
	if len(list) != 0 {
		t.Fatalf("other workspace lists it: %+v", list)
	}
	e.api(http.MethodDelete, "/api/terminals/"+term.ID, nil, nil)
	readScreen(t, conn, "") // exit arrives
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		e.api(http.MethodGet, "/api/terminals", nil, &list)
		if len(list) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("deleted terminal still listed: %+v", list)
		}
	}
	for _, p := range []string{"/api/terminals/" + term.ID + "/input"} {
		if w := e.do(http.MethodPost, p, map[string]any{"data": "x"}, bearer); w.Code != http.StatusNotFound {
			t.Fatalf("input to deleted: %d", w.Code)
		}
	}
	// The socket of a deleted terminal upgrades and closes with 4004 (gone).
	conn, _, err = e.dial(io, nil)
	if err != nil {
		t.Fatalf("io of deleted: %v", err)
	}
	defer conn.CloseNow()
	if _, _, err := conn.Read(context.Background()); websocket.CloseStatus(err) != 4004 {
		t.Fatalf("io of deleted closed with %d (%v), want 4004", websocket.CloseStatus(err), err)
	}
}

func TestTerminalExitKeepsScreenAndCode(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	a, _ := e.repos()
	id := e.workspace(a)
	var term terminalView
	e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": id, "cwd": a, "command": []string{"/bin/sh", "-c", "printf '\\033]0;job\\007'; echo finished; exit 3"}}, &term)
	conn, _, err := e.dial("/api/terminals/"+term.ID+"/io", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	out, control := readScreen(t, conn, "")
	last := control[len(control)-1]
	if !strings.Contains(out, "finished") || last["type"] != "exit" || last["code"] != float64(3) {
		t.Fatalf("exit: %q %v", out, control)
	}
	var list []terminalView
	e.api(http.MethodGet, "/api/terminals?ws="+id, nil, &list)
	if len(list) != 1 || list[0].Alive || list[0].ExitCode == nil || *list[0].ExitCode != 3 || list[0].Title != "job" {
		t.Fatalf("after exit: %+v", list)
	}
	if w := e.do(http.MethodPost, "/api/terminals/"+term.ID+"/input", map[string]any{"data": "x"}, bearer); w.Code != http.StatusConflict {
		t.Fatalf("input after exit: %d %s", w.Code, w.Body)
	}
	for _, bad := range []map[string]any{{"ws": id, "cwd": a, "command": []string{"/no/such/binary"}}, {"ws": id, "cwd": filepath.Join(a, "README.md")}, {"ws": "missing", "cwd": a}} {
		if w := e.do(http.MethodPost, "/api/terminals", bad, bearer); w.Code == http.StatusOK {
			t.Errorf("bad terminal %v accepted", bad)
		}
	}
}

// fakeAgent installs a profile whose CLI prints its arguments and waits, and
// a stand-in for the loomd binary that runs `_agent <run> -- argv` directly.
func fakeAgent(t *testing.T, e *env) {
	t.Helper()
	bin := filepath.Join(filepath.Dir(e.home), "bin")
	write(t, filepath.Join(bin, "fakecc"), "#!/bin/sh\necho \"fake-agent run=$LOOM_RUN_ID args=$*\"\nexec sleep 60\n")
	os.Chmod(filepath.Join(bin, "fakecc"), 0755)
	write(t, filepath.Join(bin, "argo"), "#!/bin/sh\n[ \"$1\" = _agent ] || exit 9\nshift 3\nexec \"$@\"\n")
	os.Chmod(filepath.Join(bin, "argo"), 0755)
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	write(t, filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom", "config.json"), `{"profiles":[{"name":"Fake CC","engine":"claude","command":"fakecc","native_home":"`+filepath.Join(e.home, ".claude")+`"}]}`)
	e.s.Exe = filepath.Join(bin, "argo")
}

// waitExec waits until the fake CLI fakeAgent installed has exec'd into its
// `sleep`. Until then the terminal's process is the wrapper script, which looks
// like a running agent CLI (its argv names the CLI and the session): a process
// scan that lands in that window sees a CLI that is about to exit, not the
// idle process the test means to leave behind.
func waitExec(t *testing.T, e *env, id string) {
	t.Helper()
	info, err := e.s.PTY.Get(id)
	if err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if p, ok := procid.Stat(info.PID); ok && p.Name == "sleep" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("terminal %s (pid %d) never started its fake CLI", id, info.PID)
		}
	}
}

func TestAgentsLaunchAndTeamViews(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{LoadEvery: 10 * time.Millisecond, PollEvery: 50 * time.Millisecond})
	fakeAgent(t, e)
	a, _ := e.repos()
	id := e.workspace(a)
	var profiles []profileView
	e.api(http.MethodGet, "/api/agents/profiles", nil, &profiles)
	found := false
	for _, p := range profiles {
		if p.Name == "Fake CC" {
			found = p.Available && p.Engine == "claude" && p.Command == "fakecc"
		}
	}
	if !found {
		t.Fatalf("profiles: %+v", profiles)
	}
	if w := e.do(http.MethodPost, "/api/agents", map[string]any{"ws": id, "cwd": a, "profile": "nobody"}, bearer); w.Code != http.StatusBadRequest {
		t.Fatalf("unknown profile: %d", w.Code)
	}
	events, _, err := e.dial("/api/agents/events?ws="+id, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer events.CloseNow()
	var term terminalView
	e.api(http.MethodPost, "/api/agents", map[string]any{"ws": id, "cwd": a, "profile": "Fake CC"}, &term)
	if term.Agent == nil || term.Agent.Profile != "Fake CC" || term.Agent.Engine != "claude" || term.Pinned {
		t.Fatalf("agent terminal: %+v", term)
	}
	run := term.Agent.Run
	m, err := store.Manifest(run)
	if err != nil || m.WorkspaceID != id || m.CWD != a || m.RootSessionID == "" {
		t.Fatalf("manifest: %+v %v", m, err)
	}
	conn, _, err := e.dial("/api/terminals/"+term.ID+"/io", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	screen, _ := readScreen(t, conn, "fake-agent run="+run+" args=")
	if !strings.Contains(screen, "--session-id "+m.RootSessionID) {
		t.Fatalf("fake agent launch lacks the native session id: %q", screen)
	}
	var ev agentEvent
	readJSON(t, events, &ev)
	if ev.Run != run || ev.WS != id || ev.Revision == "" {
		t.Fatalf("event: %+v", ev)
	}
	var cards []agentCard
	e.api(http.MethodGet, "/api/agents?ws="+id, nil, &cards)
	if len(cards) != 1 || cards[0].Run != run || cards[0].Terminal != term.ID || cards[0].Profile != "Fake CC" || cards[0].Members == nil {
		t.Fatalf("cards: %+v", cards)
	}
	// OR-006: the summary carries the run manifest's creation time, the
	// sidebar's stable order key; the terminal's embedded agent state carries
	// the same value before the summary socket connects.
	if !cards[0].Created.Equal(m.Created) || cards[0].Created.IsZero() {
		t.Fatalf("card created %v, manifest created %v", cards[0].Created, m.Created)
	}
	if term.Agent.Created.IsZero() || !term.Agent.Created.Equal(m.Created) {
		t.Fatalf("terminal agent created %v, manifest created %v", term.Agent.Created, m.Created)
	}
	var team teamView
	e.api(http.MethodGet, "/api/agents/"+run, nil, &team)
	if team.Run != run || team.ID != m.RootSessionID || team.WS != id || team.Title == "" {
		t.Fatalf("team: %+v", team)
	}
	if !team.Created.Equal(m.Created) {
		t.Fatalf("team created %v, manifest created %v", team.Created, m.Created)
	}
	var member memberDetail
	e.api(http.MethodGet, "/api/agents/"+run+"/members/"+m.RootSessionID, nil, &member)
	if !member.Lead || member.Run != run {
		t.Fatalf("member: %+v", member)
	}
	if w := e.do(http.MethodGet, "/api/agents/"+run+"/members/nobody", nil, bearer); w.Code != http.StatusNotFound {
		t.Fatalf("unknown member: %d", w.Code)
	}
	for _, bad := range []string{"..%2F..%2Fetc", "20990101-000000-deadbeef"} {
		if w := e.do(http.MethodGet, "/api/agents/"+bad, nil, bearer); w.Code != http.StatusNotFound {
			t.Fatalf("run %s: %d", bad, w.Code)
		}
	}
	// A hook event changes the revision and is pushed.
	dir, _ := store.Dir(run)
	os.WriteFile(filepath.Join(dir, "events.jsonl"), []byte(`{"received":"2026-10-31T00:00:00Z","hook_event_name":"UserPromptSubmit","session_id":"`+m.RootSessionID+`"}`+"\n"), 0600)
	var next agentEvent
	readJSON(t, events, &next)
	if next.Run != run || next.Revision == ev.Revision {
		t.Fatalf("changed event: %+v (before %+v)", next, ev)
	}
	// Closing the agent's tab removes it.
	e.api(http.MethodDelete, "/api/terminals/"+term.ID, nil, nil)
	for {
		var gone agentEvent
		readJSON(t, events, &gone)
		if gone.Removed {
			if gone.Run != run {
				t.Fatalf("removed: %+v", gone)
			}
			break
		}
	}
	e.api(http.MethodGet, "/api/agents?ws="+id, nil, &cards)
	if len(cards) != 0 {
		t.Fatalf("cards after close: %+v", cards)
	}
}

func TestResolveAgentUsesContextWhenCwdIsOmitted(t *testing.T) {
	s, action, _, _, profile := savedLaunchFixture(t, "codex")
	ws, err := s.workspaceOf(action.WS)
	if err != nil {
		t.Fatal(err)
	}
	otherRoot := t.TempDir()
	fixture := (&env{t: t, home: t.TempDir()}).container()
	firstTaskRoot := filepath.Join(fixture, "repos/a/worktrees/feat")
	secondTaskRoot := filepath.Join(fixture, "repos/b/worktrees/feat")
	secondTaskDir := filepath.Join(secondTaskRoot, "src")
	write(t, filepath.Join(secondTaskDir, "file.txt"), "fixture\n")
	if _, _, err := s.WS.AddProjectRoots(ws.ProjectID, []string{otherRoot, firstTaskRoot, secondTaskRoot}); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name, context, cwd, want string
	}{
		{name: "RootContext", context: "root:" + otherRoot, want: otherRoot},
		{name: "ExplicitCwd", context: "root:" + otherRoot, cwd: ws.Path, want: ws.Path},
		{name: "TaskContext", context: "task:feat", want: firstTaskRoot},
		{name: "TaskSecondRoot", context: "task:feat", cwd: secondTaskDir, want: secondTaskDir},
		{name: "DefaultCwd", want: ws.Path},
		{name: "OpaqueContext", context: "custom:group", want: ws.Path},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := agentRequest{WS: ws.ID, CWD: tc.cwd, Context: tc.context, Profile: profile.Name}
			if _, err := s.resolveAgent(t.Context(), &req); err != nil {
				t.Fatal(err)
			}
			if req.CWD != tc.want {
				t.Errorf("agent launch cwd = %q, want %q", req.CWD, tc.want)
			}
		})
	}
}

func TestLaunchInMultiRepoTaskUsesAnAvailableRoot(t *testing.T) {
	s := &Server{WS: workspace.OpenAt(filepath.Join(t.TempDir(), "workspaces.json"))}
	_, ws, err := s.WS.CreateProject("launch", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	missing, available := filepath.Join(t.TempDir(), "missing"), t.TempDir()
	s.WS.SetLinked(func(p workspace.Project) []workspace.Root {
		return append(p.Roots,
			workspace.Root{Path: missing, Name: "api", Kind: discover.KindWorktree, Worktree: "fix"},
			workspace.Root{Path: available, Name: "app", Kind: discover.KindWorktree, Worktree: "fix"})
	})
	if got, err := s.terminalLaunchCWD(ws.ID, "", "task:fix"); err != nil || got != available {
		t.Fatalf("task cwd = %q, %v", got, err)
	}
	if _, err := s.terminalLaunchCWD(ws.ID, missing, "task:fix"); err == nil {
		t.Fatal("explicit missing cwd should fail")
	}
	if err := os.Remove(available); err != nil {
		t.Fatal(err)
	}
	if _, err := s.terminalLaunchCWD(ws.ID, "", "task:fix"); err == nil {
		t.Fatal("must not launch an offline task in an unrelated repository")
	}
}

func TestTerminalLaunchCwdFromContext(t *testing.T) {
	s := &Server{WS: workspace.OpenAt(filepath.Join(t.TempDir(), "workspaces.json"))}
	defaultRoot, otherRoot := t.TempDir(), t.TempDir()
	project, ws, err := s.WS.CreateProject("launch context", defaultRoot)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.WS.AddProjectRoot(project.ID, otherRoot); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(defaultRoot); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, context string
		status        int
		code, message string
	}{
		{"default", "", http.StatusNotFound, "not_found", "文件不存在"},
		{"missing context root", "root:" + defaultRoot, http.StatusNotFound, "not_found", "文件不存在"},
		{"available context root", "root:" + otherRoot, http.StatusBadRequest, "", "command 不能为空"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// An empty command stops creation after cwd resolution and before the PTY.
			body, err := json.Marshal(terminalRequest{WS: ws.ID, Context: tc.context, Command: []string{""}})
			if err != nil {
				t.Fatal(err)
			}
			w := httptest.NewRecorder()
			s.createTerminal(w, httptest.NewRequest(http.MethodPost, "/api/terminals", strings.NewReader(string(body))))
			var response apierr.Body
			if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
				t.Fatal(err)
			}
			if w.Code != tc.status || response.Code != tc.code || !strings.Contains(response.Error, tc.message) {
				t.Fatalf("POST /api/terminals: got %d %s, want %d %q %q", w.Code, w.Body, tc.status, tc.code, tc.message)
			}
		})
	}
}

func TestTerminalContextAndCwdNow(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	a, b := e.repos()
	id := e.workspace(a, b)
	var t1, t2 terminalView
	e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": id, "cwd": a, "command": []string{"/bin/sh"}, "context": "root:" + a}, &t1)
	var selected terminalView
	e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": id, "command": []string{"/bin/sh", "-c", "pwd"}, "context": "root:" + b}, &selected)
	if selected.CWD != b {
		t.Fatalf("context launch did not start in %q: %+v", b, selected)
	}
	eventually(t, "pwd in selected root", func() bool {
		r, _, err := e.s.readReplay(context.Background(), selected.ID, nil, false)
		return err == nil && strings.Contains(string(r.raw), b)
	})
	e.api(http.MethodDelete, "/api/terminals/"+selected.ID, nil, nil)
	e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": id, "cwd": b, "command": []string{"/bin/sh"}, "context": "task:feat"}, &t2)
	if t1.Context != "root:"+a || t1.CwdNow != a || t2.Context != "task:feat" {
		t.Fatalf("created: %+v %+v", t1, t2)
	}
	var list []terminalView
	e.api(http.MethodGet, "/api/terminals?ws="+id+"&context="+url.QueryEscape("task:feat"), nil, &list)
	if len(list) != 1 || list[0].ID != t2.ID {
		t.Fatalf("by context: %+v", list)
	}
	e.api(http.MethodGet, "/api/terminals?ws="+id+"&context=", nil, &list)
	if len(list) != 0 {
		t.Fatalf("empty context matches only terminals without one: %+v", list)
	}
	e.api(http.MethodGet, "/api/terminals?ws="+id, nil, &list)
	if len(list) != 2 {
		t.Fatalf("all: %+v", list)
	}
	// The shell cd's; GET /api/terminals/{id} follows, cwd stays.
	e.api(http.MethodPost, "/api/terminals/"+t1.ID+"/input", map[string]any{"data": "cd src\n"}, nil)
	var got terminalView
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		e.api(http.MethodGet, "/api/terminals/"+t1.ID, nil, &got)
		if got.CwdNow == filepath.Join(a, "src") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("cwdNow: %+v", got)
		}
	}
	if got.CWD != a || got.Context != "root:"+a || got.ID != t1.ID {
		t.Fatalf("terminal: %+v", got)
	}
	// Split resolves the current directory in the creation request, even if
	// the caller's last observed directory is still the starting directory.
	var split terminalView
	e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": id, "cwd": a, "sourceTerminal": t1.ID, "context": "root:" + b}, &split)
	if split.CWD != filepath.Join(a, "src") {
		t.Fatalf("split cwd: got %q", split.CWD)
	}
	e.api(http.MethodDelete, "/api/terminals/"+split.ID, nil, nil)
	// cwdNow outside the roots is reported, but a new terminal there is refused.
	outside := filepath.Join(e.home, "outside")
	os.MkdirAll(outside, 0755)
	e.api(http.MethodPost, "/api/terminals/"+t1.ID+"/input", map[string]any{"data": "cd " + outside + "\n"}, nil)
	for deadline := time.Now().Add(10 * time.Second); got.CwdNow != outside; time.Sleep(20 * time.Millisecond) {
		e.api(http.MethodGet, "/api/terminals/"+t1.ID, nil, &got)
		if time.Now().After(deadline) {
			t.Fatalf("cwdNow outside: %+v", got)
		}
	}
	if w := e.do(http.MethodPost, "/api/terminals", map[string]any{"ws": id, "cwd": got.CwdNow}, bearer); w.Code != http.StatusForbidden {
		t.Fatalf("terminal at an outside cwdNow: %d", w.Code)
	}
	e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": id, "sourceTerminal": t1.ID, "context": "root:" + b}, &split)
	if split.CWD != a {
		t.Fatalf("outside source should use starting cwd: %q", split.CWD)
	}
	e.api(http.MethodDelete, "/api/terminals/"+split.ID, nil, nil)
	if w := e.do(http.MethodGet, "/api/terminals/tnope", nil, bearer); w.Code != http.StatusNotFound {
		t.Fatalf("unknown terminal: %d %s", w.Code, w.Body)
	}
	for _, bad := range []string{"a\nb", "x\x1b[31m", strings.Repeat("x", 4097)} {
		if w := e.do(http.MethodPost, "/api/terminals", map[string]any{"ws": id, "cwd": a, "context": bad}, bearer); w.Code != http.StatusBadRequest {
			t.Errorf("context %q: %d", bad[:min(len(bad), 10)], w.Code)
		}
	}
}

// v1.10 「未托管 Agent」: a plain terminal whose foreground process is an
// agent CLI typed by hand reports unmanaged.engine; back at the prompt it
// does not.
func TestTerminalUnmanagedAgent(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	bin := filepath.Join(filepath.Dir(e.home), "bin")
	write(t, filepath.Join(bin, "codex"), "#!/bin/sh\necho fake-codex-up\nsleep 30\n")
	os.Chmod(filepath.Join(bin, "codex"), 0755)
	a, _ := e.repos()
	id := e.workspace(a)
	var term terminalView
	e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": id, "cwd": a}, &term)
	engine := func() string {
		var v terminalView
		e.api(http.MethodGet, "/api/terminals/"+term.ID, nil, &v)
		if v.Unmanaged == nil {
			return ""
		}
		return v.Unmanaged.Engine
	}
	if got := engine(); got != "" {
		t.Fatalf("shell at the prompt is unmanaged %q", got)
	}
	// By path: ptyd's shells keep the PATH ptyd started with.
	e.api(http.MethodPost, "/api/terminals/"+term.ID+"/input", map[string]any{"data": filepath.Join(bin, "codex") + "\r"}, nil)
	deadline := time.Now().Add(10 * time.Second)
	for engine() != "codex" {
		if time.Now().After(deadline) {
			var v terminalView
			e.api(http.MethodGet, "/api/terminals/"+term.ID, nil, &v)
			infos, _ := e.s.PTY.List()
			for _, i := range infos {
				t.Logf("terminal pid=%d foreground=%+v cmd=%v", i.PID, providers.ForegroundProcesses(i.PID), i.Command)
			}
			t.Fatal("codex in the foreground not recognised")
		}
		time.Sleep(50 * time.Millisecond)
	}
	// Ctrl-C ends the CLI. Under heavy load one ^C was once seen to leave the
	// CLI running with the tty's foreground group still on it; the cause was
	// not established (test_parallel round 5). What this test checks is that
	// the view clears once the CLI ends, so press again while it is still
	// there, as a user would.
	e.api(http.MethodPost, "/api/terminals/"+term.ID+"/input", map[string]any{"data": "\x03"}, nil)
	deadline = time.Now().Add(10 * time.Second)
	lastPress := time.Now()
	for engine() != "" {
		if time.Since(lastPress) >= 500*time.Millisecond {
			e.api(http.MethodPost, "/api/terminals/"+term.ID+"/input", map[string]any{"data": "\x03"}, nil)
			lastPress = time.Now()
		}
		if time.Now().After(deadline) {
			t.Fatal("still unmanaged after the CLI ended")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// api.md v1.21: CLIs found on PATH are profiles; a claude-engine wrapper is
// an agent with a run, and so is another engine since cli_more 缺口 6.
func TestDetectedProfilesAndPlainEngines(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	fakeAgent(t, e)
	bin := filepath.Dir(e.s.Exe)
	t.Setenv("LOOM_CLI_PATH", bin)
	write(t, filepath.Join(bin, "claude"), "#!/bin/sh\necho '2.1.0 (Claude Code)'\n")
	write(t, filepath.Join(bin, "gemcc"), "#!/bin/sh\n[ \"$1\" = --version ] && exec claude \"$@\"\necho \"gem-agent args=$*\"\nexec sleep 60\n")
	write(t, filepath.Join(bin, "opencode"), "#!/bin/sh\n[ \"$1\" = --version ] && { echo 'opencode 1.0'; exit 0; }\necho \"plain-other args=[$*] run=[$LOOM_RUN_ID]\"\nprintf '\\033]0;OpenCode native\\007'\nexec sleep 60\n")
	for _, n := range []string{"claude", "gemcc", "opencode"} {
		os.Chmod(filepath.Join(bin, n), 0755)
	}
	a, _ := e.repos()
	id := e.workspace(a)
	var profiles []profileView
	deadline := time.Now().Add(10 * time.Second)
	got := map[string]profileView{}
	for len(got) < 4 && time.Now().Before(deadline) {
		e.api(http.MethodGet, "/api/agents/profiles", nil, &profiles)
		got = map[string]profileView{}
		for _, p := range profiles {
			got[p.Name] = p
		}
		time.Sleep(50 * time.Millisecond)
	}
	if p := got["gemcc"]; p.Engine != "claude" || p.Command != "gemcc" || p.Path != filepath.Join(bin, "gemcc") || p.Version != "" || !p.Available || p.Source != "wrapper" { // a wrapper is never run
		t.Fatalf("profiles %+v", profiles)
	}
	if p := got["OpenCode"]; p.Engine != "other" || p.Version != "" || !p.Available || p.Source != "path" { // other engines are never run
		t.Fatalf("profiles %+v", profiles)
	}
	if p := got["Fake CC"]; p.Source != "config" || p.Path != filepath.Join(bin, "fakecc") {
		t.Fatalf("profiles %+v", profiles)
	}
	cache := filepath.Join(os.Getenv("XDG_CACHE_HOME"), "loom", "clis.json")
	if info, err := os.Stat(cache); err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("cache: %v %v", info, err)
	}

	var term terminalView
	e.api(http.MethodPost, "/api/agents", map[string]any{"ws": id, "cwd": a, "profile": "gemcc"}, &term)
	if term.Agent == nil || term.Agent.Engine != "claude" {
		t.Fatalf("wrapper terminal: %+v", term)
	}
	m, _ := store.Manifest(term.Agent.Run)
	if m.Profile.Path != filepath.Join(bin, "gemcc") {
		t.Fatalf("manifest profile %+v", m.Profile)
	}
	conn, _, err := e.dial("/api/terminals/"+term.ID+"/io", nil)
	if err != nil {
		t.Fatal(err)
	}
	screen, _ := readScreen(t, conn, "gem-agent args=")
	if !strings.Contains(screen, "--session-id "+m.RootSessionID) {
		t.Fatalf("wrapper launch lacks the native session id: %q", screen)
	}
	conn.CloseNow()

	// cli_more 缺口 6: another engine is an Agent run too (drawer, review,
	// fork source, restore), launched with its own arguments only.
	var other terminalView
	e.api(http.MethodPost, "/api/agents", map[string]any{"ws": id, "cwd": a, "profile": "opencode"}, &other)
	if other.Agent == nil || other.Agent.Engine != "other" || other.Agent.Profile != "OpenCode" || other.Pinned {
		t.Fatalf("other-engine Agent: %+v", other)
	}
	if other.Agent.Run == "" || other.Agent.Run == term.Agent.Run || other.Agent.Session != "" || other.Agent.Leader || other.WS != id || other.CWD != a {
		t.Fatalf("other-engine identity: %+v %+v", other, other.Agent)
	}
	otherManifest, err := store.Manifest(other.Agent.Run)
	if err != nil || otherManifest.Profile.Engine != "other" || otherManifest.Profile.Name != "OpenCode" || otherManifest.Profile.Path != filepath.Join(bin, "opencode") || otherManifest.RootSessionID != "" || otherManifest.Leader || otherManifest.WorkspaceID != id || otherManifest.CWD != a {
		t.Fatalf("other-engine manifest: %+v %v", otherManifest, err)
	}
	// Managed display titles use the Agent's resolved theme, not the raw
	// PTY profile/OSC title. Without a native record or prompt it is 新会话.
	wantTitle := "新会话 " + otherManifest.Created.In(time.Local).Format("15:04")
	wantInitial := wantTitle
	if other.Agent.Text == agentLoadingText {
		wantInitial = "OpenCode" // the raw creation title while the first read is pending
	}
	if other.Title != wantInitial {
		t.Fatalf("other-engine resolved initial title: got %q, want %q", other.Title, wantInitial)
	}
	conn, _, err = e.dial("/api/terminals/"+other.ID+"/io", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	readScreen(t, conn, "plain-other args=[] run=["+other.Agent.Run+"]")
	eventually(t, "other-engine raw PTY automatic title", func() bool {
		info, err := e.s.PTY.Get(other.ID)
		return err == nil && info.Title == "OpenCode native" && !info.Pinned
	})
	c := waitCard(t, e, id, other.Agent.Run, func(c agentCard) bool {
		return c.Profile == "OpenCode" && c.CLI == "opencode" && c.Title == wantTitle
	})
	if c.Terminal != other.ID || c.WS != id || c.Leader {
		t.Fatalf("card: %+v", c)
	}
	var current terminalView
	e.api(http.MethodGet, "/api/terminals/"+other.ID, nil, &current)
	if current.Title != wantTitle || current.Pinned || current.Agent == nil || current.Agent.Run != other.Agent.Run || current.Agent.Session != "" || current.Agent.Leader {
		t.Fatalf("other-engine resolved title after OSC: %+v %+v; want %q", current, current.Agent, wantTitle)
	}
}

// The events socket sends the current revision on connect, and the poll can
// publish that same state right after (it starts at subscribe and does not
// know what the snapshot carried). A page must not re-render an unchanged
// revision.
func TestAgentEventsDoNotRepeatAnUnchangedRevision(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{LoadEvery: 10 * time.Millisecond, PollEvery: 50 * time.Millisecond})
	fakeAgent(t, e)
	a, _ := e.repos()
	id := e.workspace(a)
	var term terminalView
	e.api(http.MethodPost, "/api/agents", map[string]any{"ws": id, "cwd": a, "profile": "Fake CC"}, &term)
	if term.Agent == nil {
		t.Fatalf("agent: %+v", term)
	}
	waitExec(t, e, term.ID)
	cardOf(t, e, id, term.Agent.Run)
	passes := e.s.agents.pollPasses.Load()
	events, _, err := e.dial("/api/agents/events?ws="+id, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer events.CloseNow()
	var first agentEvent
	readJSON(t, events, &first)
	if first.Run != term.Agent.Run || first.Revision == "" {
		t.Fatalf("initial event: %+v", first)
	}
	// Let the initial poll cycle seed its last map (and deduplicate against the
	// initial snapshot) before injecting synthetic revisions; otherwise under
	// CPU load the initial poll pass can publish the real on-disk revision
	// after the subscriber already advanced to "next-revision".
	eventually(t, "agent poll initial pass", func() bool {
		return e.s.agents.pollPasses.Load() > passes
	})
	// The wire does not carry the launch. A poll for the same launch
	// must not repeat the snapshot, even if it races with subscription.
	m, err := e.s.agents.manifest(first.Run)
	if err != nil {
		t.Fatal(err)
	}
	first.launch = launchOf(m)
	e.s.agents.publish(first)
	changed := agentEvent{Run: first.Run, WS: first.WS, Revision: "next-revision", State: "working"}
	changed.launch = first.launch
	e.s.agents.publish(changed)
	changed.launch = agentLaunch{} // expected wire value
	var got agentEvent
	readJSON(t, events, &got)
	if got != changed {
		t.Fatalf("next event repeated the unchanged revision: %+v (first %+v)", got, first)
	}
	// The new process may start with the same visible revision.
	relaunched := changed
	relaunched.launch = agentLaunch{id: "another-launch", engine: first.launch.engine}
	e.s.agents.publish(relaunched)
	var next agentEvent
	readJSON(t, events, &next)
	if next != changed {
		t.Fatalf("relaunch lost its first event: %+v", next)
	}
}
