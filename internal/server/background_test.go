package server

import (
	"encoding/json"
	"loom/internal/workspace/workspacetest"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/testisolate"
	"loom/internal/workspace"
)

// Both management and attach are fake scripts on PATH. The wrapper has its own
// listing, just as a real wrapper can set a different CLAUDE_CONFIG_DIR.
func (e *env) backgroundCLIs() (string, string) {
	e.t.Helper()
	bin := filepath.Join(e.home, "bin")
	script := `#!/bin/sh
set -eu
case "$1" in
  --version) echo '2.1.289 (Claude Code)';;
  agents)
    printf '%s\n' "$0" "$@" >> "$BG_CALLS"
    /bin/cat "$0.json";;
  logs|stop)
    printf '%s\n' "$0" "$@" >> "$BG_CALLS"
    [ "$#" = 2 ] || { echo "bad argv" >&2; exit 8; }
    /bin/cat "$0.$1.out"; exit "$(/bin/cat "$0.$1.code" 2>/dev/null || echo 0)";;
  rm)
    # Like claude rm: removes only with no argument or exactly the value the
    # current worktree state accepts; otherwise prints its refusal.
    printf '%s\n' "$0" "$@" >> "$BG_CALLS"
    if [ "$#" = 2 ] && [ ! -e "$0.rm.refuse" ] || [ "$#" = 4 ] && [ "$3" = --discard-unpushed ] && [ "$4" = "$(/bin/cat "$0.rm.accept" 2>/dev/null)" ]; then
      echo "removed $2"; exit 0
    fi
    /bin/cat "$0.rm.refuse"; exit 1;;
  attach)
    printf '%s\n' "$0" "$@" "$PWD" "${LOOM_CONTEXT:-}" "${BG_TERMINAL_ENV:-}" > "$BG_ATTACHED"
    echo "attached $2"
    exec /bin/sleep 60;;
  *) echo 'unexpected CLI invocation' >&2; exit 9;;
esac
`
	native, wrapper := filepath.Join(bin, "claude"), filepath.Join(bin, "gemcc")
	for _, path := range []string{native, wrapper, filepath.Join(bin, "codex"), filepath.Join(bin, "gemini")} {
		write(e.t, path, script)
		if err := os.Chmod(path, 0700); err != nil {
			e.t.Fatal(err)
		}
		write(e.t, path+".json", "[]")
	}
	e.t.Setenv("PATH", testisolate.Path(bin))
	e.t.Setenv("LOOM_CLI_PATH", bin)
	e.t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(e.home, ".claude"))
	e.t.Setenv("BG_CALLS", filepath.Join(e.home, "calls"))
	e.t.Setenv("BG_ATTACHED", filepath.Join(e.home, "attached"))
	cfg, err := providers.ConfigPath()
	if err != nil {
		e.t.Fatal(err)
	}
	list := []model.Profile{
		{Name: "Gemini CC", Engine: "claude", Command: "gemcc", Args: []string{"--model", "ignored"}},
		{Name: "Claude Code", Engine: "claude", Command: "claude"},
		{Name: "Codex", Engine: "codex", Command: "codex"},
		{Name: "Gemini", Engine: "other", Command: "gemini"},
		{Name: "Hidden", Engine: "claude", Command: "hidden", Hidden: true},
	}
	b, _ := json.Marshal(map[string]any{"profiles": list, "gateway": map[string]string{"listen": "127.0.0.1:0"}})
	write(e.t, cfg, string(b))
	providers.DetectCLIsNow()
	return native, wrapper
}

func backgroundFixture(t *testing.T, path string, rows ...map[string]any) {
	t.Helper()
	if rows == nil {
		rows = []map[string]any{}
	}
	b, err := json.Marshal(rows)
	if err != nil {
		t.Fatal(err)
	}
	write(t, path+".json.next", string(b))
	if err := os.Rename(path+".json.next", path+".json"); err != nil {
		t.Fatal(err)
	}
}

func bgJob(id, cwd string) map[string]any {
	return map[string]any{"id": id, "cwd": cwd, "kind": "background", "name": "后台任务 " + id, "state": "working", "status": "busy", "sessionId": "session-" + id}
}

func TestBackgroundListsWorkspaceJobsByDeepestRealRoot(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	native, wrapper := e.backgroundCLIs()
	container := filepath.Join(e.home, "work")
	main := filepath.Join(container, "repos", "a", "main")
	wt := filepath.Join(container, "repos", "a", "worktrees", "task")
	outside := filepath.Join(e.home, "outside")
	for _, dir := range []string{filepath.Join(main, "src"), wt, filepath.Join(container, "memory"), outside} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	ws, err := workspacetest.Create(e.s.WS, "container", []workspace.Root{
		{Path: container, Name: "workspace", Kind: "folder"},
		{Path: main, Name: "a", Kind: "main"},
		{Path: wt, Name: "a-task", Kind: "worktree", Worktree: "task"},
	})
	if err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(e.home, "alias")
	if err := os.Symlink(main, alias); err != nil {
		t.Fatal(err)
	}
	escape := filepath.Join(main, "escape")
	if err := os.Symlink(outside, escape); err != nil {
		t.Fatal(err)
	}
	backgroundFixture(t, native, bgJob("job1", filepath.Join(main, "src")), bgJob("job2", wt), bgJob("job3", filepath.Join(container, "memory")),
		bgJob("job4", outside), bgJob("job5", escape), bgJob("job6", filepath.Join(alias, "src")),
		map[string]any{"kind": "interactive", "id": "interactive", "cwd": main})
	backgroundFixture(t, wrapper, bgJob("wrapped", wt))
	var list backgroundList
	e.api("GET", "/api/agents/background?ws="+ws.ID, nil, &list)
	if list.Profile != "Claude Code" || len(list.Sessions) != 4 {
		t.Fatalf("native default and scope: %+v", list)
	}
	want := []string{"root:" + main, "root:" + wt, "root:" + container, "root:" + main}
	for i, row := range list.Sessions {
		if row.Context != want[i] {
			t.Errorf("job %s context = %s, want %s", row.ID, row.Context, want[i])
		}
	}
	if list.Sessions[3].CWD != filepath.Join(main, "src") || list.Sessions[0].SessionID != "session-job1" {
		t.Fatalf("realpath and native session: %+v", list)
	}
	calls, _ := os.ReadFile(os.Getenv("BG_CALLS"))
	if string(calls) != native+"\nagents\n--json\n--all\n" {
		t.Fatalf("default listing ran other CLIs: %q", calls)
	}
	e.api("GET", "/api/agents/background?ws="+ws.ID+"&profile="+url.QueryEscape("Gemini CC")+"&cwd="+url.QueryEscape(wt), nil, &list)
	if list.Profile != "Gemini CC" || len(list.Sessions) != 1 || list.Sessions[0].ID != "wrapped" {
		t.Fatalf("wrapper listing: %+v", list)
	}
	calls, _ = os.ReadFile(os.Getenv("BG_CALLS"))
	if !strings.HasSuffix(string(calls), wrapper+"\nagents\n--json\n--all\n--cwd\n"+wt+"\n") {
		t.Fatalf("wrapper argv: %q", calls)
	}
	terms, err := e.s.PTY.List()
	if err != nil || len(terms) != 0 {
		t.Fatalf("listing started terminals: %+v %v", terms, err)
	}
}

func TestBackgroundAttachUsesWrapperAndContextWithoutLaunchFlags(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	_, wrapper := e.backgroundCLIs()
	root := filepath.Join(e.home, "folder")
	sub := filepath.Join(root, "src")
	if err := os.MkdirAll(sub, 0700); err != nil {
		t.Fatal(err)
	}
	ws := e.workspace(root)
	backgroundFixture(t, wrapper, bgJob("wrap123", sub))
	settings := filepath.Join(os.Getenv("CLAUDE_CONFIG_DIR"), "settings.json")
	write(t, settings, `{"user":"keep me"}`)
	attached := os.Getenv("BG_ATTACHED")
	e.s.TerminalEnv = func() []string { return []string{"BG_TERMINAL_ENV=present", "BG_ATTACHED=" + attached} }
	body := map[string]any{"ws": ws, "profile": "Gemini CC", "id": "wrap123", "context": "root:/foreign", "cols": 95, "rows": 32}
	var term terminalView
	e.api("POST", "/api/agents/background/attach", body, &term)
	if !reflect.DeepEqual(term.Command, []string{wrapper, "attach", "wrap123"}) || term.Context != "root:"+root || term.CWD != sub || term.Agent != nil || term.Cols != 95 || term.Rows != 32 || !term.Alive {
		t.Fatalf("attach terminal: %+v", term)
	}
	eventually(t, "fake attach ran", func() bool {
		b, _ := os.ReadFile(os.Getenv("BG_ATTACHED"))
		return string(b) == wrapper+"\nattach\nwrap123\n"+sub+"\nroot:"+root+"\npresent\n"
	})
	var again terminalView
	e.api("POST", "/api/agents/background/attach", body, &again)
	if again.ID != term.ID {
		t.Fatalf("duplicate attach made another terminal: %s != %s", again.ID, term.ID)
	}
	if b, _ := os.ReadFile(settings); string(b) != `{"user":"keep me"}` {
		t.Fatalf("global settings changed: %q", b)
	}
	e.api("DELETE", "/api/terminals/"+term.ID, nil, nil)
}

func TestBackgroundScopeEngineErrorsAndAuth(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	native, _ := e.backgroundCLIs()
	root := filepath.Join(e.home, "folder")
	outside := filepath.Join(e.home, "outside")
	for _, path := range []string{root, outside} {
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	ws := e.workspace(root)
	backgroundFixture(t, native, bgJob("inside", root), bgJob("outside", outside))
	for _, tc := range []struct {
		query  string
		status int
	}{
		{"", 400}, {"?ws=missing", 404}, {"?ws=" + ws + "&profile=Codex", 400}, {"?ws=" + ws + "&profile=Gemini", 400},
		{"?ws=" + ws + "&profile=Hidden", 400}, {"?ws=" + ws + "&cwd=" + url.QueryEscape(outside), 403},
	} {
		if w := e.do("GET", "/api/agents/background"+tc.query, nil, bearer); w.Code != tc.status {
			t.Errorf("list %s: %d %s", tc.query, w.Code, w.Body)
		}
	}
	for _, tc := range []struct {
		id, profile string
		status      int
	}{
		{"--help", "Claude Code", 400}, {"a b", "Claude Code", 400}, {"../job", "Claude Code", 400},
		{"outside", "Claude Code", 404}, {"missing", "Claude Code", 404}, {"inside", "Codex", 400}, {"inside", "Gemini", 400},
	} {
		body := map[string]any{"ws": ws, "profile": tc.profile, "id": tc.id}
		if w := e.do("POST", "/api/agents/background/attach", body, bearer); w.Code != tc.status {
			t.Errorf("attach %+v: %d %s", tc, w.Code, w.Body)
		}
	}
	for _, tc := range []struct{ method, path string }{
		{"GET", "/api/agents/background?ws=" + ws},
		{"POST", "/api/agents/background/attach"},
	} {
		if w := e.do(tc.method, tc.path, nil); w.Code != http.StatusUnauthorized {
			t.Errorf("unguarded %s: %d", tc.path, w.Code)
		}
		if w := e.do(tc.method, tc.path, nil, bearer, origin("https://foreign.example")); w.Code != http.StatusForbidden {
			t.Errorf("foreign origin %s: %d", tc.path, w.Code)
		}
	}
	write(t, native+".json", "not JSON")
	if w := e.do("GET", "/api/agents/background?ws="+ws, nil, bearer); w.Code != 500 || !strings.Contains(w.Body.String(), "JSON 数组") {
		t.Fatalf("CLI failure hidden: %d %s", w.Code, w.Body)
	}
	if w := e.do("POST", "/api/agents/background/attach", map[string]any{"ws": ws, "id": "inside"}, bearer); w.Code != 500 {
		t.Fatalf("attached with failed listing: %d %s", w.Code, w.Body)
	}
	terms, err := e.s.PTY.List()
	if err != nil || len(terms) != 0 {
		t.Fatalf("rejected request started a terminal: %+v %v", terms, err)
	}
	calls, _ := os.ReadFile(os.Getenv("BG_CALLS"))
	if strings.Contains(string(calls), "/codex\n") || strings.Contains(string(calls), "/gemini\n") || strings.Contains(string(calls), "attach\n") {
		t.Fatalf("rejected engine or attach was executed: %q", calls)
	}
}

func TestBackgroundEventsPushChangesErrorsAndRecovery(t *testing.T) {
	if isolate(t) {
		return
	}
	old := backgroundEvery
	backgroundEvery = 30 * time.Millisecond
	t.Cleanup(func() { backgroundEvery = old })
	e := newEnv(t)
	native, _ := e.backgroundCLIs()
	root := filepath.Join(e.home, "folder")
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	ws := e.workspace(root)
	backgroundFixture(t, native, bgJob("job123", root))
	conn := e.feed(t, "background", ws, nil)
	defer conn.CloseNow()
	var list backgroundList
	readJSON(t, conn, &list)
	if list.Error != "" || len(list.Sessions) != 1 || list.Sessions[0].ID != "job123" {
		t.Fatalf("initial push: %+v", list)
	}
	job := bgJob("job123", root)
	job["state"], job["status"] = "blocked", "waiting"
	backgroundFixture(t, native, job)
	readJSON(t, conn, &list)
	if len(list.Sessions) != 1 || list.Sessions[0].State != "blocked" {
		t.Fatalf("changed state: %+v", list)
	}
	write(t, native+".json", "unsupported JSON")
	readJSON(t, conn, &list)
	if !strings.Contains(list.Error, "JSON 数组") {
		t.Fatalf("failure push: %+v", list)
	}
	backgroundFixture(t, native)
	list = backgroundList{}
	readJSON(t, conn, &list)
	if list.Error != "" || list.Sessions == nil || len(list.Sessions) != 0 {
		t.Fatalf("empty after recovery: %+v", list)
	}
	terms, err := e.s.PTY.List()
	if err != nil || len(terms) != 0 {
		t.Fatalf("pushed state created a terminal: %+v %v", terms, err)
	}
}

// logs/stop/rm run as fixed argv against a job of the workspace. The CLI
// texts are the real Claude Code 2.1.289 outputs in providers/testdata.
func TestBackgroundActionsLogsStopAndConfirmedRemove(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	native, _ := e.backgroundCLIs()
	root, outside := filepath.Join(e.home, "folder"), filepath.Join(e.home, "outside")
	for _, dir := range []string{root, outside} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	ws := e.workspace(root)
	const id = "65d5d71b" // the job the recorded refusal names
	backgroundFixture(t, native, bgJob(id, root), bgJob("elsewhere", outside))
	fixture := func(name string) string {
		b, err := os.ReadFile(filepath.Join("..", "agent", "providers", "testdata", "background", name))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	calls := func() string {
		b, _ := os.ReadFile(os.Getenv("BG_CALLS"))
		os.Remove(os.Getenv("BG_CALLS"))
		return string(b)
	}
	act := func(action string, extra map[string]any) (int, map[string]string) {
		body := map[string]any{"ws": ws, "profile": "Claude Code", "id": id}
		for k, v := range extra {
			body[k] = v
		}
		w := e.do("POST", "/api/agents/background/"+action, body, bearer)
		var out map[string]string
		json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, out
	}

	write(t, native+".logs.out", fixture("logs-blocked-2.1.289.bin"))
	code, out := act("logs", nil)
	if code != 200 || !strings.Contains(out["text"], "你更喜欢红色还是蓝色？") || !strings.Contains(out["text"], "❯ 1. 红色") || strings.ContainsRune(out["text"], 0x1b) {
		t.Fatalf("logs: %d %q", code, out["text"])
	}
	if got := calls(); got != native+"\nagents\n--json\n--all\n"+native+"\nlogs\n"+id+"\n" {
		t.Fatalf("logs argv: %q", got)
	}
	write(t, native+".stop.out", "stopped "+id+"\n")
	if code, out = act("stop", nil); code != 200 || out["output"] != "stopped "+id+"\n" {
		t.Fatalf("stop: %d %+v", code, out)
	}
	if !strings.HasSuffix(calls(), native+"\nstop\n"+id+"\n") {
		t.Fatal("stop argv")
	}

	// rm refused: the CLI's text and its own value come back, nothing is
	// retried. A commit landing between the user's confirmation and the
	// retry makes the CLI refuse the stale value and report a new one.
	unpushed := fixture("rm-unpushed-2.1.289.txt")
	first := "96b6fb8463048bd60b71385b24fe57095ef27a5f@43b37600dfefe8858486be45e3430eb5"
	write(t, native+".rm.refuse", unpushed)
	code, out = act("rm", nil)
	if code != 409 || out["discard"] != first || out["forceRemove"] != "" || !strings.Contains(out["output"], "2 unpushed commits") {
		t.Fatalf("refusal: %d %+v", code, out)
	}
	if got := calls(); strings.Count(got, "\nrm\n") != 1 || strings.Contains(got, "--discard") {
		t.Fatalf("refusal retried by itself: %q", got)
	}
	second := "20dbc82b35421b3ad06b7afad83e883b52cee306@43b37600dfefe8858486be45e3430eb5"
	write(t, native+".rm.refuse", strings.ReplaceAll(unpushed, first, second))
	write(t, native+".rm.accept", second)
	if code, out = act("rm", map[string]any{"discard": first}); code != 409 || out["discard"] != second {
		t.Fatalf("stale confirmation: %d %+v", code, out)
	}
	if code, out = act("rm", map[string]any{"discard": second}); code != 200 || !strings.Contains(out["output"], "removed "+id) {
		t.Fatalf("confirmed remove: %d %+v", code, out)
	}
	if !strings.HasSuffix(calls(), native+"\nrm\n"+id+"\n--discard-unpushed\n"+second+"\n") {
		t.Fatal("confirmed rm argv")
	}
	// Uncommitted changes: the CLI offers no value, so there is nothing to
	// confirm. Advice naming another job is never taken for this one.
	for _, text := range []string{fixture("rm-uncommitted-2.1.289.txt"), strings.ReplaceAll(unpushed, "rm "+id+" --discard", "rm other --discard")} {
		write(t, native+".rm.refuse", text)
		os.Remove(native + ".rm.accept")
		if code, out = act("rm", nil); code != 409 || out["discard"] != "" || out["output"] == "" {
			t.Fatalf("no value offered: %d %+v", code, out)
		}
	}
	calls()

	for _, tc := range []struct {
		action string
		extra  map[string]any
		status int
	}{
		{"rm", map[string]any{"discard": "HEAD@x; rm -rf /"}, 400},
		{"rm", map[string]any{"forceRemove": "../x"}, 400},
		{"stop", map[string]any{"discard": first}, 400},
		{"rm", map[string]any{"id": "elsewhere"}, 404},
		{"rm", map[string]any{"id": "--help"}, 400},
		{"attach-all", nil, 404},
	} {
		if code, out := act(tc.action, tc.extra); code != tc.status {
			t.Errorf("%s %+v: %d %+v", tc.action, tc.extra, code, out)
		}
	}
	if got := calls(); strings.Contains(got, "\nrm\n") || strings.Contains(got, "\nstop\n") {
		t.Fatalf("rejected request reached the CLI: %q", got)
	}
	if w := e.do("POST", "/api/agents/background/rm", nil); w.Code != http.StatusUnauthorized {
		t.Fatalf("unguarded rm: %d", w.Code)
	}
}

// FT149-02: the Mac's unscoped event stream observes every workspace's jobs;
// a home without jobs/ never runs the CLI, a failed listing keeps the last
// state and is retried, and the observer stops with its last viewer.
func TestBackgroundWatchFeedsAttentionAcrossWorkspaces(t *testing.T) {
	if isolate(t) {
		return
	}
	oldStat, oldList := backgroundStatEvery, backgroundListEvery
	backgroundStatEvery, backgroundListEvery = 20*time.Millisecond, time.Hour
	t.Cleanup(func() { backgroundStatEvery, backgroundListEvery = oldStat, oldList })
	e := newEnv(t)
	native, _ := e.backgroundCLIs()
	rootA, rootB := filepath.Join(e.home, "a"), filepath.Join(e.home, "b")
	for _, dir := range []string{rootA, rootB} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	wsA, wsB := e.workspace(rootA), e.workspace(rootB)
	ask := bgJob("ask1", rootA)
	ask["state"], ask["status"], ask["waitingFor"] = "blocked", "waiting", "input needed"
	backgroundFixture(t, native, ask, bgJob("run1", rootB))
	listings := func() int { b, _ := os.ReadFile(os.Getenv("BG_CALLS")); return strings.Count(string(b), "\nagents\n") }
	jobs := filepath.Join(os.Getenv("CLAUDE_CONFIG_DIR"), "jobs")
	touch := func(state string) {
		write(t, filepath.Join(jobs, "ask1", "state.json"), `{"state":"`+state+`"}`)
		at := time.Now().Add(time.Duration(listings()+1) * time.Second)
		os.Chtimes(filepath.Join(jobs, "ask1", "state.json"), at, at)
	}
	type snapshot struct {
		Waiting []attentionQuestion `json:"waiting"`
		Errors  int                 `json:"errors"`
		Working int                 `json:"working"`
		Agents  []attentionAgent    `json:"agents"`
	}
	attention := func() (s snapshot) { e.api("GET", "/api/attention", nil, &s); return }
	data, err := os.ReadFile("../../mac/Tests/LoomKitTests/Fixtures/attention-background.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct{ Blocked, Failed map[string]any }
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatal(err)
	}
	roles := map[string]string{`background:["Claude Code","ask1"]`: "bg-ask", `background:["Claude Code","run1"]`: "bg-run"}
	matchShell := func(name string, want map[string]any) {
		var live map[string]any
		e.api("GET", "/api/attention", nil, &live)
		matchAttentionFixture(t, name, live, want, roles)
	}

	// A page's streams do not start the host observer: its window "agents"
	// feed (unscoped, OR-014) and a workspace-scoped socket.
	page, _, err := e.dial("/api/agents/events?ws="+wsA+"&t="+testToken, nil)
	if err != nil {
		t.Fatal(err)
	}
	win := e.window(t)
	win.Subscribe("agents", "", nil)
	touch("working")
	time.Sleep(10 * backgroundStatEvery)
	page.CloseNow()
	win.Conn.CloseNow()
	if listings() != 0 {
		t.Fatal("page stream ran agents --json")
	}
	if err := os.RemoveAll(jobs); err != nil {
		t.Fatal(err)
	}
	mac, _, err := e.dial("/api/agents/events?t="+testToken, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer mac.CloseNow()
	time.Sleep(10 * backgroundStatEvery)
	if listings() != 0 {
		t.Fatal("a home without jobs ran the CLI")
	}
	touch("blocked")
	var signal map[string]bool
	readJSON(t, mac, &signal)
	if !signal["background"] {
		t.Fatalf("signal: %+v", signal)
	}
	matchShell("blocked", fixture.Blocked)
	got := attention()
	if len(got.Waiting) != 1 || len(got.Agents) != 2 {
		t.Fatalf("attention: %+v", got)
	}
	q := got.Waiting[0]
	run := `background:["Claude Code","ask1"]`
	if q.Kind != "background" || q.WS != wsA || q.Run != run || q.Terminal != run || q.QuestionID == "" || !strings.Contains(q.Question, "input needed") || q.Options == nil {
		t.Fatalf("question: %+v", q)
	}
	if a := byRunOf(got.Agents)[`background:["Claude Code","run1"]`]; a.WS != wsB || a.State != "working" || a.Context != "root:"+rootB {
		t.Fatalf("other workspace job: %+v", a)
	}
	// A working job is local work like a working Agent (FT5-03 keeps a Mac
	// with a local loomd awake); the waiting one is not.
	if got.Working != 1 {
		t.Fatalf("working = %d, want the one working job", got.Working)
	}

	// A failed listing (one bad read) keeps the waiting job and its identity.
	write(t, native+".json", "not JSON")
	before := listings()
	touch("blocked")
	eventually(t, "failed listing ran", func() bool { return listings() > before })
	time.Sleep(5 * backgroundStatEvery)
	if again := attention(); len(again.Waiting) != 1 || again.Waiting[0].QuestionID != q.QuestionID {
		t.Fatalf("failure dropped or renewed the question: %+v", again)
	}
	ask["state"], ask["status"] = "failed", "idle"
	backgroundFixture(t, native, ask, bgJob("run1", rootB))
	touch("failed")
	readJSON(t, mac, &signal)
	matchShell("failed", fixture.Failed)
	got = attention()
	if len(got.Waiting) != 0 || got.Errors != 1 || byRunOf(got.Agents)[run].State != "error" {
		t.Fatalf("after retry: %+v", got)
	}
	if err := os.RemoveAll(jobs); err != nil {
		t.Fatal(err)
	}
	readJSON(t, mac, &signal)
	if got = attention(); len(got.Agents) != 0 || got.Errors != 0 {
		t.Fatalf("removed jobs still shown: %+v", got)
	}
	mac.CloseNow()
	eventually(t, "observer stopped", func() bool {
		e.s.bgWatch.mu.Lock()
		defer e.s.bgWatch.mu.Unlock()
		return e.s.bgWatch.stop == nil
	})
	before = listings()
	touch("blocked")
	time.Sleep(10 * backgroundStatEvery)
	if listings() != before {
		t.Fatal("observer kept running without a viewer")
	}
}

func byRunOf(list []attentionAgent) map[string]attentionAgent {
	out := map[string]attentionAgent{}
	for _, a := range list {
		out[a.Run] = a
	}
	return out
}

func TestBackgroundFeedSharedPollerCachedSwitchRetryAndCleanup(t *testing.T) {
	if isolate(t) {
		return
	}
	old := backgroundEvery
	backgroundEvery = time.Hour
	t.Cleanup(func() { backgroundEvery = old })

	e := newEnv(t)
	native, _ := e.backgroundCLIs()
	rootA, rootB := filepath.Join(e.home, "ws-a"), filepath.Join(e.home, "ws-b")
	for _, dir := range []string{rootA, rootB} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	wsA, wsB := e.workspace(rootA), e.workspace(rootB)
	backgroundFixture(t, native, bgJob("jobA", rootA), bgJob("jobB", rootB))
	listings := func() int {
		b, _ := os.ReadFile(os.Getenv("BG_CALLS"))
		return strings.Count(string(b), "\nagents\n")
	}

	// 1. Two workspaces watching the same profile share one CLI invocation, and
	// the second subscriber receives an instant cached projection.
	params := map[string]any{"profile": "Claude Code"}
	connA := e.feed(t, "background", wsA, params)
	var listA backgroundList
	readJSON(t, connA, &listA)
	if listA.Error != "" || len(listA.Sessions) != 1 || listA.Sessions[0].ID != "jobA" {
		t.Fatalf("wsA initial: %+v", listA)
	}
	if got := listings(); got != 1 {
		t.Fatalf("expected 1 CLI call after wsA, got %d", got)
	}

	connB := e.feed(t, "background", wsB, params)
	var listB backgroundList
	readJSON(t, connB, &listB)
	if listB.Error != "" || len(listB.Sessions) != 1 || listB.Sessions[0].ID != "jobB" {
		t.Fatalf("wsB cached projection: %+v", listB)
	}
	if got := listings(); got != 1 {
		t.Fatalf("expected shared cached projection (still 1 CLI call), got %d", got)
	}

	// Closing both subscribers removes the poller and stops its goroutine.
	connA.CloseNow()
	connB.CloseNow()
	eventually(t, "poller removed after last subscriber closed", func() bool {
		e.s.bgFeed.mu.Lock()
		defer e.s.bgFeed.mu.Unlock()
		return len(e.s.bgFeed.pollers) == 0
	})

	// 2. Retry after error (1 -> 2 -> 1 replacement sub) must trigger immediate
	// re-poll instead of replaying stale error.
	write(t, native+".json", "not JSON")
	connErr := e.feed(t, "background", wsA, params)
	var errList backgroundList
	readJSON(t, connErr, &errList)
	if errList.Error == "" || errList.Sessions == nil || len(errList.Sessions) != 0 {
		t.Fatalf("expected error frame with non-nil empty sessions: %+v", errList)
	}
	callsAtErr := listings()

	// Recover the CLI output, then open replacement sub BEFORE closing connErr.
	backgroundFixture(t, native, bgJob("jobA", rootA))
	connRetry := e.feed(t, "background", wsA, params)
	connErr.CloseNow()
	var recovered backgroundList
	readJSON(t, connRetry, &recovered)
	if recovered.Error != "" || len(recovered.Sessions) != 1 || recovered.Sessions[0].ID != "jobA" {
		t.Fatalf("retry did not re-poll immediately after error: %+v", recovered)
	}
	if listings() != callsAtErr+1 {
		t.Fatalf("expected 1 retry CLI call, got %d -> %d", callsAtErr, listings())
	}

	// 3. Zero goroutine leak on close.
	connRetry.CloseNow()
	eventually(t, "retry poller cleaned up", func() bool {
		e.s.bgFeed.mu.Lock()
		defer e.s.bgFeed.mu.Unlock()
		return len(e.s.bgFeed.pollers) == 0
	})
}
