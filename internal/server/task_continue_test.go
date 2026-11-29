package server

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
)

func putTaskMeta(t *testing.T, meta providers.TaskMeta) {
	t.Helper()
	dir, err := providers.TasksDir()
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(meta)
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(dir, meta.ID, "meta.json"), string(b))
}

// FT55-03: 「在新 Agent 里接着问」 on an ended background task forks its
// native session in its directory, with its CLI, at its permission level
// (never wider than a later run of the session left it). Running, about to
// auto-continue, sessionless or out-of-workspace tasks are refused before
// anything is recorded; the transcript says which ones offer it.
func TestContinueTaskForksItsSessionAtItsLevel(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	fakeAgent(t, e)
	root := sessionRoot(t, e, "sched")
	ws := e.workspace(root)
	other := e.workspace(sessionRoot(t, e, "elsewhere"))
	ended := time.Now().UTC().Add(-time.Minute)
	task := func(id, session, level string, status string) providers.TaskMeta {
		if session != "" {
			writeClaudeSession(t, e.home, root, session, "汇总昨天的告警", "告警汇总")
		}
		return providers.TaskMeta{ID: id, Name: "每日告警汇总", CLI: "fakecc", Engine: "claude", Profile: "Fake CC", Autonomy: level,
			Origin: "schedule", SessionID: session, Workdir: root, Status: status, Created: ended, Finished: &ended}
	}
	const ro, full, carried = "5f0c6a7e-5503-4000-8000-000000000001", "5f0c6a7e-5503-4000-8000-000000000002", "5f0c6a7e-5503-4000-8000-000000000003"
	putTaskMeta(t, task("t-ro", ro, providers.AutonomyReadonly, providers.TaskDone))
	putTaskMeta(t, task("t-full", full, providers.AutonomyFull, providers.TaskFailed))
	putTaskMeta(t, task("t-carried", carried, providers.AutonomyFull, providers.TaskDone))
	putTaskMeta(t, task("t-none", "", providers.AutonomyReadonly, providers.TaskDone))
	queued := task("t-queued", "", providers.AutonomyReadonly, providers.TaskQueued)
	queued.Finished = nil
	putTaskMeta(t, queued)
	// A later Loom run resumed t-carried's session at readonly.
	if err := store.Create(model.Manifest{Version: 1, ID: store.NewID(), Created: time.Now().UTC(), CWD: root, RootSessionID: carried,
		WorkspaceID: ws, NativeHome: filepath.Join(e.home, ".claude"),
		Autonomy: providers.AutonomyReadonly, Profile: model.Profile{Name: "Fake CC", Engine: "claude", Command: "fakecc"}}); err != nil {
		t.Fatal(err)
	}

	for id, want := range map[string]string{"t-ro": "continue", "t-none": "没有记下原生会话", "t-queued": ""} {
		var v transcriptView
		e.api(http.MethodGet, "/api/tasks/"+id+"/transcript", nil, &v)
		if got := map[bool]string{true: "continue"}[v.Continue] + v.NoContinue; !strings.Contains(got, want) || (want == "" && got != "") {
			t.Fatalf("%s transcript: continue=%v noContinue=%q", id, v.Continue, v.NoContinue)
		}
	}

	runs := func() int {
		l, err := store.List()
		if err != nil {
			t.Fatal(err)
		}
		return len(l)
	}
	before := runs()
	// The button was shown on t-ro; its runner is about to continue it when
	// the click arrives.
	pending := task("t-ro", ro, providers.AutonomyReadonly, providers.TaskDone)
	pending.AutoPending = true
	putTaskMeta(t, pending)
	for _, c := range []struct {
		id, ws string
		code   int
		text   string
	}{
		{"t-ro", ws, http.StatusConflict, "还在运行"},
		{"t-queued", ws, http.StatusConflict, "还在运行"},
		{"t-none", ws, http.StatusConflict, "没有记下原生会话"},
		{"t-full", other, http.StatusNotFound, "不在当前工作区"},
		{"nope", ws, http.StatusNotFound, "没有这个后台任务"},
	} {
		if w := e.do(http.MethodPost, "/api/tasks/"+c.id+"/continue", map[string]any{"ws": c.ws}, bearer); w.Code != c.code || !strings.Contains(w.Body.String(), c.text) {
			t.Fatalf("%s in %s: %d %s", c.id, c.ws, w.Code, w.Body)
		}
	}
	if n := runs(); n != before {
		t.Fatalf("refused continues recorded runs: %d -> %d", before, n)
	}
	putTaskMeta(t, task("t-ro", ro, providers.AutonomyReadonly, providers.TaskDone))

	for _, c := range []struct {
		id, session, level string
		low                bool
	}{
		{"t-ro", ro, providers.AutonomyReadonly, true},
		{"t-full", full, "", false},
		{"t-carried", carried, providers.AutonomyReadonly, true},
	} {
		var term terminalView
		e.api(http.MethodPost, "/api/tasks/"+c.id+"/continue", map[string]any{"ws": ws}, &term)
		m, err := store.Manifest(term.Agent.Run)
		if err != nil {
			t.Fatal(err)
		}
		argv := strings.Join(term.Command, " ")
		if m.ForkSourceID != c.session || m.Resume || m.CWD != root || m.Profile.Name != "Fake CC" || m.Autonomy != c.level || m.Leader ||
			!strings.Contains(argv, "--resume "+c.session+" --fork-session") ||
			strings.Contains(argv, "--permission-mode dontAsk") != c.low || strings.Contains(argv, "--dangerously-skip-permissions") == c.low {
			t.Fatalf("%s: manifest=%+v argv=%s", c.id, m, argv)
		}
	}
}
