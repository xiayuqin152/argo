package providers

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
)

// ArgoSessions marks an owner active by the resume checks' own rules: a run
// whose wrapper lives or that is still starting, a task that is working.
func TestArgoSessionsActiveOwners(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	self := model.Runtime{PID: os.Getpid(), ProcessStart: ProcessStart(os.Getpid()), Started: time.Now()}
	if self.ProcessStart == "" {
		t.Skip("no /proc here")
	}
	run := func(root string, created time.Time, rt *model.Runtime) {
		t.Helper()
		m := model.Manifest{Version: 1, ID: store.NewID(), Created: created, CWD: dir, RootSessionID: root,
			Profile: model.Profile{Name: "x", Engine: "claude", Command: "claude"}}
		if err := store.Create(m); err != nil {
			t.Fatal(err)
		}
		if rt != nil {
			if err := store.Write(m.ID, "runtime.json", *rt); err != nil {
				t.Fatal(err)
			}
		}
	}
	dead := model.Runtime{PID: os.Getpid(), ProcessStart: "another-incarnation", Started: time.Now()}
	run("run-alive", time.Now().Add(-time.Hour), &self)
	run("run-starting", time.Now(), nil)
	run("run-dead", time.Now().Add(-time.Hour), &dead)
	launchHome, boundHome := t.TempDir(), t.TempDir()
	m := model.Manifest{Version: 1, ID: store.NewID(), Created: time.Now(), CWD: dir, RootSessionID: "launch",
		Profile: model.Profile{Engine: "codex", Command: "codex"}, NativeHome: launchHome}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	if err := store.Write(m.ID, "binding.json", Binding{SessionID: "bound", Transcript: filepath.Join(boundHome, "sessions", "rollout-bound.jsonl")}); err != nil {
		t.Fatal(err)
	}
	writeTaskFixture(t, TaskMeta{ID: "working", Engine: "codex", CLI: "codex", Autonomy: AutonomyFull, SessionID: "task-working", Workdir: dir, Status: TaskRunning, RunnerPID: os.Getpid(), RunnerStart: self.ProcessStart, Created: time.Now()}, "p")
	writeTaskFixture(t, TaskMeta{ID: "stale", Engine: "codex", CLI: "codex-wrapper", NativeHome: filepath.Join(dir, ".codex"), HomeSource: "native-default", Autonomy: AutonomyFull, SessionID: "task-stale", Workdir: dir, Status: TaskRunning, RunnerPID: os.Getpid(), RunnerStart: "another-incarnation", Created: time.Now()}, "p")
	writeTaskFixture(t, TaskMeta{ID: "wrapper-claude", Engine: "claude", CLI: "claude-wrapper", NativeHome: filepath.Join(dir, ".claude"), HomeSource: "native-default", Autonomy: AutonomyFull, SessionID: "task-claude-wrapper", Workdir: dir, Status: TaskRunning, RunnerPID: os.Getpid(), RunnerStart: self.ProcessStart, Created: time.Now()}, "p")
	writeTaskFixture(t, TaskMeta{ID: "queued", Engine: "codex", CLI: "codex", Autonomy: AutonomyFull, SessionID: "task-queued", Workdir: dir, Status: TaskQueued, Created: time.Now()}, "p")
	writeTaskFixture(t, TaskMeta{ID: "nosession", Engine: "codex", CLI: "codex", Autonomy: AutonomyFull, Workdir: dir, Status: TaskRunning, RunnerPID: os.Getpid(), RunnerStart: self.ProcessStart, Created: time.Now()}, "p")
	before, _ := os.ReadFile(filepath.Join(dir, "state", "loom", "tasks", "stale", "meta.json"))

	got, err := ArgoSessions()
	if err != nil {
		t.Fatal(err)
	}
	want := []ArgoSession{
		{Engine: "claude", ID: "run-alive", Active: true},
		{Engine: "claude", ID: "run-starting", Active: true},
		{Engine: "claude", ID: "run-dead"},
		{Engine: "codex", ID: "launch", Active: true, Home: launchHome},
		{Engine: "codex", ID: "bound", Active: true, Home: boundHome, Transcript: filepath.Join(boundHome, "sessions", "rollout-bound.jsonl")},
		{Engine: "codex", ID: "task-working", Active: true, Home: filepath.Join(dir, ".codex")},
		{Engine: "codex", ID: "task-stale", UnknownHome: true},
		{Engine: "claude", ID: "task-claude-wrapper", Active: true, UnknownHome: true},
		{Engine: "codex", ID: "task-queued", Home: filepath.Join(dir, ".codex")},
	}
	for _, w := range want {
		w.CWD = dir
		if !slices.Contains(got, w) {
			t.Errorf("missing %+v in %+v", w, got)
		}
	}
	if len(got) != len(want) {
		t.Errorf("sessions = %+v", got)
	}
	// Read-only: a stale task is reported, not reconciled.
	if after, _ := os.ReadFile(filepath.Join(dir, "state", "loom", "tasks", "stale", "meta.json")); string(after) != string(before) {
		t.Fatal("ArgoSessions changed a task record")
	}
}

// The batch classifier answers exactly what UnmanagedProcessEngine answers,
// and MayBeAgent never hides a process it would classify.
func TestProcessClassifierMatchesUnmanagedProcessEngine(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	config := `{"profiles":[{"name":"wrap","engine":"claude","command":"/opt/bin/my-claude-wrapper-long"},{"name":"wrap2","engine":"codex","command":"my-claude-wrapper-long"}]}`
	if err := os.WriteFile(filepath.Join(dir, "config", "loom", "config.json"), []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	c := NewProcessClassifier()
	for _, p := range []ForegroundProcess{
		{Name: "claude", Argv: []string{"claude", "-p", "hi"}},
		{Name: "codex", Argv: []string{"/x/codex"}},
		{Name: "node", Argv: []string{"node", "/usr/lib/node_modules/@anthropic-ai/claude-code/cli.js"}},
		{Name: "node", Argv: []string{"node", "/usr/lib/node_modules/@openai/codex/bin/codex.js"}},
		{Name: "sh", Argv: []string{"/bin/sh", "/tmp/x/codex", "rollout"}},
		{Name: "python3", Argv: []string{"python3", "-W", "/tmp/claude", "helper.py"}},
		{Name: "bash", Argv: []string{"bash"}},
		{Name: "my-claude-wrapp", Argv: []string{"/opt/bin/my-claude-wrapper-long"}},
		{Name: "vim", Argv: []string{"vim", "claude"}},
		{Name: "codex-code-mode", Argv: []string{"codex-code-mode"}},
	} {
		want, wantProc := UnmanagedProcessEngine([]ForegroundProcess{p})
		got, gotProc := c.Engine(p)
		if got != want || gotProc != wantProc {
			t.Errorf("%v: classifier %q/%q, UnmanagedProcessEngine %q/%q", p.Argv, got, gotProc, want, wantProc)
		}
		if want != "" && !c.MayBeAgent(p.Name) {
			t.Errorf("%v: MayBeAgent(%q) hides an agent", p.Argv, p.Name)
		}
	}
	if c.MayBeAgent("sleep") || c.MayBeAgent("chrome-headless") {
		t.Error("ordinary processes need their argv read")
	}
}

// BindManualSession proves the same session as DetectManualSession without
// reading the transcript tail for title and usage.
func TestBindManualSessionSkipsTitleAndUsage(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	cwd := t.TempDir()
	id := "01a191b3-fd10-7ea1-8ee9-e6ed61767150"
	path := filepath.Join(home, "sessions", "2026", "11", "05", "rollout-"+id+".jsonl")
	writeLines(t, path,
		object{"type": "session_meta", "payload": object{"id": id, "cwd": cwd}},
		object{"type": "event_msg", "timestamp": "2026-11-05T00:00:01Z", "payload": object{"type": "token_count",
			"info": object{"last_token_usage": object{"total_tokens": 99.0}}}},
	)
	mustWrite(t, filepath.Join(home, "session_index.jsonl"), `{"id":"`+id+`","thread_name":"名字"}`+"\n")
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	procs := []ForegroundProcess{{PID: os.Getpid(), Name: "codex", CWD: cwd}}
	s, ok := BindManualSession("codex", procs)
	if !ok || s.ID != id || s.Transcript != path || s.Binding != "process-fd" || s.Title != "" || s.HasUsage {
		t.Fatalf("bind = %+v %v", s, ok)
	}
	sw, ok := BindManualSessionWithManaged("codex", procs, ArgoSession{Engine: "claude", ID: "other-managed-session"})
	if !ok || sw.ID != id || sw.Transcript != path || sw.Binding != "process-fd" || sw.Title != "" || sw.HasUsage {
		t.Fatalf("bind with managed = %+v %v", sw, ok)
	}
	if d, ok := DetectManualSession("codex", procs); !ok || d.ID != id || d.Title != "名字" || !d.HasUsage {
		t.Fatalf("detect = %+v %v", d, ok)
	}
}

// The 409 says where the session's CLI runs, through any wrapping: in one of
// Argo's terminals it is not "outside Argo" (BG44-01).
func TestExternalSessionMessage(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		where, want string
	}{
		{OwnerArgoTerminal, "这个会话已在 Argo 的某个终端里打开（进程 7），请到那个终端里继续，或改用分叉"},
		{OwnerArgo, "这个会话正被 Argo 启动的进程 7 使用（后台任务或 Agent 的 CLI），请等它结束，或改用分叉"},
		{OwnerExternal, "这个会话正在别的程序里运行（进程 7），请先在那边退出，或改用分叉"},
		{OwnerOrphan, "这个会话还有一个没有终端的 CLI 进程在运行（进程 7，启动它的终端或 Agent 已经结束），请先结束这个进程，或改用分叉"},
		{"", "这个会话正在别的程序里运行（进程 7），请先在那边退出，或改用分叉"},
	} {
		err := fmt.Errorf("launch: %w", ExternalSessionError{PID: 7, Where: tc.where})
		if !errors.Is(err, ErrTaskSessionBusy) || SessionBusyMessage(err) != tc.want {
			t.Errorf("%q: %q", tc.where, SessionBusyMessage(err))
		}
		if tc.where == OwnerArgoTerminal && strings.Contains(err.Error(), "outside Argo") {
			t.Errorf("an Argo terminal called outside Argo: %v", err)
		}
	}
}

// BG20-01: task send and auto-continue resume a task's session, so they ask
// the outside-owner check; a fresh task does not. A refusal leaves no task,
// and once the outside CLI exits the send goes ahead.
func TestTaskResumesAskTheExternalOwner(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	runner := autoFake(t, dir, "text", "done")
	var asked []string
	held := true
	old := RegisterExternalSessionOwner(func(engine, home, session string, _ func(int) bool) (ExternalSessionError, bool) {
		asked = append(asked, engine+" "+home+" "+session)
		return ExternalSessionError{PID: 4242, Where: OwnerExternal, Evidence: "claude-registry"}, held
	})
	t.Cleanup(func() { RegisterExternalSessionOwner(old) })

	first := startAuto(t, dir, runner, 0)
	got, err := WaitTaskResults([]string{first.ID}, 20*time.Second)
	if err != nil || len(got) != 1 || len(asked) != 0 {
		t.Fatalf("fresh task: %+v %v asked=%v", got, err, asked)
	}
	ended := got[0]
	want := "claude " + ended.NativeHome + " " + ended.SessionID

	before, _ := ListTasks()
	if _, err := SendTask(ended.ID, "继续", runner); !errors.As(err, new(ExternalSessionError)) || !strings.Contains(err.Error(), "fork") {
		t.Fatalf("send to an outside-held session: %v", err)
	}
	if after, _ := ListTasks(); len(after) != len(before) || len(asked) != 1 || asked[0] != want {
		t.Fatalf("refused send left %d→%d tasks, asked %v (want %q)", len(before), len(after), asked, want)
	}

	// The runner's auto-continue takes the same path and records why.
	ended.AutoPending, ended.AutoContinue, ended.AutoLimit = true, 1, 1
	if err := writeTask(ended); err != nil {
		t.Fatal(err)
	}
	autoContinueTask(ended.ID)
	cur, _ := ReadTask(ended.ID)
	if cur.AutoNext != "" || cur.AutoError != "自动续跑失败：这个会话正在别的程序里运行（进程 4242），请先在那边退出，或改用分叉" {
		t.Fatalf("auto-continue of an outside-held session: next=%q error=%q", cur.AutoNext, cur.AutoError)
	}

	held = false
	next, err := SendTask(ended.ID, "继续", runner)
	if err != nil {
		t.Fatalf("send after the outside CLI exited: %v", err)
	}
	_, _ = WaitTaskResults([]string{next.ID}, 20*time.Second)
}

// Known matches a command of the given engine only.
func TestProcessClassifierKnown(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	if err := os.WriteFile(filepath.Join(dir, "config", "loom", "config.json"), []byte(`{"profiles":[{"name":"My CC","engine":"claude","command":"mycc"}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	c := NewProcessClassifier()
	for _, tc := range []struct {
		name, engine string
		want         bool
	}{{"mycc", "claude", true}, {"mycc", "codex", false}, {"codex", "codex", true}, {"bash", "claude", false}, {"", "claude", false}} {
		if got := c.Known(tc.name, tc.engine); got != tc.want {
			t.Errorf("Known(%q, %q) = %v", tc.name, tc.engine, got)
		}
	}
}
