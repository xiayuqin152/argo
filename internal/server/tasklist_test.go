package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/workspace"
)

// UT-01: GET /api/tasks?ws= lists the workspace's tasks (by directory or by
// the repository of an Argo worktree), newest first, read-only.
func TestListTasksByWorkspace(t *testing.T) {
	if isolate(t) {
		return
	}
	e := taskMetadataEnv(t)
	root, outside := filepath.Join(e.home, "proj"), filepath.Join(e.home, "outside")
	for _, d := range []string{filepath.Join(root, "sub"), outside} {
		if err := os.MkdirAll(d, 0755); err != nil {
			t.Fatal(err)
		}
	}
	var ws wsView
	e.createProject("tasks", []string{root}, &ws)
	now := time.Now().UTC()
	fixture := func(m providers.TaskMeta) {
		m.ProtocolVersion, m.Engine, m.CLI, m.Autonomy = providers.TaskProtocolVersion, "claude", "claude", providers.AutonomyReadonly
		protocolTaskFixture(t, m, "")
	}
	progress := &providers.TaskCoordination{Progress: &providers.TaskMessage{TaskFrame: providers.TaskFrame{Kind: "progress", Summary: "构建\n" + strings.Repeat("索引", 100)}}}
	fixture(providers.TaskMeta{ID: "in-old", Coordination: progress, Name: "老任务", Workdir: filepath.Join(root, "sub"), Status: providers.TaskDone, Created: now.Add(-time.Hour), Team: "夜间",
		Report: &providers.TaskReport{Status: "done", Summary: "<b>完成</b>"}})
	parent, depth := "", 1
	fixture(providers.TaskMeta{ID: "in-new", Name: "新任务", Workdir: root, Status: providers.TaskQueued, Created: now, QueueReason: providers.QueueLoad, QueueMessage: "负载 30.0/48 超过阈值 0.50", AutoRound: 1, AutoLimit: 2, ParentTaskID: &parent, Level: &depth})
	fixture(providers.TaskMeta{ID: "in-worktree", Coordination: progress, Name: "工作树", Workdir: filepath.Join(e.home, "elsewhere"), Worktree: &providers.TaskWorktree{Repo: root, Branch: "b", Path: filepath.Join(e.home, "elsewhere")}, Status: providers.TaskRunning, Created: now.Add(-time.Minute)})
	fixture(providers.TaskMeta{ID: "out", Name: "外面", Workdir: outside, Status: providers.TaskRunning, Created: now})
	before, _ := os.ReadFile(filepath.Join(mustTasksDir(t), "in-new", "meta.json"))

	var got struct {
		Tasks      []taskRow `json:"tasks"`
		Unreadable []string  `json:"unreadable"`
	}
	e.api(http.MethodGet, "/api/tasks?ws="+ws.ID, nil, &got)
	ids := []string{}
	for _, r := range got.Tasks {
		ids = append(ids, r.ID)
	}
	if len(ids) != 3 || ids[0] != "in-new" || ids[1] != "in-worktree" || ids[2] != "in-old" || len(got.Unreadable) != 0 {
		t.Fatalf("rows: %v %+v", ids, got)
	}
	if r := got.Tasks[0]; r.State != providers.TaskQueued || r.QueueReason != "load" || r.QueueMessage == "" || r.AutoRound != 1 || r.AutoLimit != 2 {
		t.Fatalf("queued row: %+v", r)
	}
	if r := got.Tasks[0]; r.ParentTaskID == nil || *r.ParentTaskID != "" || r.Depth == nil || *r.Depth != 1 {
		t.Fatalf("task row lost recorded hierarchy: %+v", r)
	}
	if r := got.Tasks[1]; r.Progress != model.Clip("构建 "+strings.Repeat("索引", 100), maxMemberSummaryActivity) || got.Tasks[2].Progress != "" {
		t.Fatalf("progress must be one short line only on live rows: active=%q done=%q", r.Progress, got.Tasks[2].Progress)
	}
	if r := got.Tasks[2]; r.ParentTaskID != nil || r.Depth != nil {
		t.Fatalf("historical task row invented hierarchy: %+v", r)
	}
	if r := got.Tasks[2]; r.Team != "夜间" || r.Summary != model.Clean("<b>完成</b>") {
		t.Fatalf("done row: %+v", r)
	}
	// Read-only: the queued record is not drained or rewritten.
	after, _ := os.ReadFile(filepath.Join(mustTasksDir(t), "in-new", "meta.json"))
	if string(after) != string(before) {
		t.Fatal("GET /api/tasks changed a task record")
	}
	// A changed record is read again; an unchanged one comes from the cache.
	fixture(providers.TaskMeta{ID: "in-new", Name: "新任务", Workdir: root, Status: providers.TaskRunning, Created: now})
	got.Tasks = nil
	e.api(http.MethodGet, "/api/tasks?ws="+ws.ID, nil, &got)
	if got.Tasks[0].State != providers.TaskRunning || got.Tasks[0].QueueReason != "" {
		t.Fatalf("changed record not reread: %+v", got.Tasks[0])
	}
	if w := e.do(http.MethodGet, "/api/tasks", nil, bearer); w.Code != http.StatusBadRequest {
		t.Fatalf("no ws: %d", w.Code)
	}
	if w := e.do(http.MethodGet, "/api/tasks?ws="+ws.ID, nil); w.Code != http.StatusUnauthorized {
		t.Fatalf("no token: %d", w.Code)
	}
}

// FT136-03: each row carries the task's Argo check in the card's terms (state,
// exitCode); a task without a check has none. Readonly + a repo default is
// unconfirmed (D76), not run.
func TestListTasksCarriesCheck(t *testing.T) {
	if isolate(t) {
		return
	}
	e := taskMetadataEnv(t)
	root := filepath.Join(e.home, "proj")
	if err := os.MkdirAll(root, 0755); err != nil {
		t.Fatal(err)
	}
	var ws wsView
	e.createProject("checks", []string{root}, &ws)
	one, now := 1, time.Now().UTC()
	done := time.Now().UTC()
	for i, c := range []struct {
		id       string
		autonomy string
		spec     *providers.TaskCheckSpec
		check    *providers.TaskCheck
	}{
		{"failed", providers.AutonomyFull, &providers.TaskCheckSpec{Command: "make test", Source: providers.CheckSourceTask}, &providers.TaskCheck{Command: "make test", State: "failed", ExitCode: &one, Started: now, Finished: &done}},
		{"passed", providers.AutonomyFull, &providers.TaskCheckSpec{Command: "make test", Source: providers.CheckSourceTask}, &providers.TaskCheck{Command: "make test", State: "passed", Started: now, Finished: &done}},
		{"unconfirmed", providers.AutonomyReadonly, &providers.TaskCheckSpec{Command: "make test", Source: providers.CheckSourceRepo}, nil},
		{"nocheck", providers.AutonomyFull, nil, nil},
	} {
		protocolTaskFixture(t, providers.TaskMeta{ID: c.id, ProtocolVersion: providers.TaskProtocolVersion, Engine: "claude", CLI: "claude", Autonomy: c.autonomy, Workdir: root,
			Status: providers.TaskDone, Outcome: providers.OutcomeReportedDone, Report: &providers.TaskReport{Status: "done", Summary: "ok", Verified: []providers.VerifiedStep{{Cmd: "make test", OK: true}}}, Coordination: &providers.TaskCoordination{Messages: []providers.TaskMessage{}, NativeComplete: true}, Created: now.Add(time.Duration(-i) * time.Minute), Finished: &done, CheckSpec: c.spec, Check: c.check}, "")
	}
	var got struct {
		Tasks []taskRow `json:"tasks"`
	}
	e.api(http.MethodGet, "/api/tasks?ws="+ws.ID, nil, &got)
	seen := map[string]string{}
	for _, r := range got.Tasks {
		if r.Check == nil {
			seen[r.ID] = ""
			continue
		}
		seen[r.ID] = r.Check.State
		if r.ID == "failed" && (r.Check.ExitCode == nil || *r.Check.ExitCode != 1) {
			t.Fatalf("failed row exit code: %+v", r.Check)
		}
	}
	want := map[string]string{"failed": "failed", "passed": "passed", "unconfirmed": providers.CheckStateUnconfirmed, "nocheck": ""}
	for id, st := range want {
		if v, ok := seen[id]; !ok || v != st {
			t.Fatalf("%s: check %q, want %q (%v)", id, v, st, seen)
		}
	}
}

// The team card carries the queue reason and the automatic continuation.
func TestTaskCardAutoContinue(t *testing.T) {
	if isolate(t) {
		return
	}
	taskMetadataEnv(t)
	protocolTaskFixture(t, providers.TaskMeta{ID: "auto", ProtocolVersion: providers.TaskProtocolVersion, Engine: "claude", CLI: "claude", Status: providers.TaskQueued, Created: time.Now(),
		QueueReason: providers.QueueBackoff, QueueMessage: "上游中断，12:00:00 后自动续跑（第 1/2 次）", AutoRound: 1, AutoLimit: 2}, "")
	c := taskCards(model.Snapshot{Agents: []model.Agent{{ID: "task:auto"}}})["auto"]
	if c == nil || c.QueueMessage == "" || c.AutoRound != 1 || c.AutoLimit != 2 {
		t.Fatalf("card: %+v", c)
	}
}

func mustTasksDir(t *testing.T) string {
	t.Helper()
	dir, err := providers.TasksDir()
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

// BG1-19: the list is bounded: ended tasks older than a day are left out
// before any path is resolved, at most maxTaskRows rows come back (the rest is
// a count), and a second request checks at most one entry per recent task.
func TestListTasksIsBounded(t *testing.T) {
	if isolate(t) {
		return
	}
	e := taskMetadataEnv(t)
	root := filepath.Join(e.home, "proj")
	if err := os.MkdirAll(root, 0755); err != nil {
		t.Fatal(err)
	}
	var ws wsView
	e.createProject("bounded", []string{root}, &ws)
	resolved, stats := 0, 0
	old, oldStat := taskLocation, statTaskMeta
	t.Cleanup(func() { taskLocation, statTaskMeta = old, oldStat })
	statTaskMeta = func(p string) (os.FileInfo, error) { stats++; return oldStat(p) }
	taskLocation = func(dir string) (os.FileInfo, error) { resolved++; return old(dir) }
	now := time.Now().UTC()
	longAgo := now.Add(-48 * time.Hour)
	// Each task has its own directory, so the count is per task.
	add := func(id string, status string, created time.Time, finished *time.Time) {
		dir := filepath.Join(root, id)
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
		protocolTaskFixture(t, providers.TaskMeta{ID: id, ProtocolVersion: providers.TaskProtocolVersion, Engine: "claude", CLI: "claude", Autonomy: providers.AutonomyReadonly,
			Workdir: dir, Status: status, Created: created, Finished: finished}, "")
	}
	for i := 0; i < maxTaskRows+5; i++ {
		add(fmt.Sprintf("live-%03d", i), providers.TaskRunning, now.Add(-time.Duration(i)*time.Second), nil)
	}
	for i := 0; i < 20; i++ {
		add(fmt.Sprintf("old-%03d", i), providers.TaskDone, longAgo, &longAgo)
	}
	var got struct {
		Tasks []taskRow `json:"tasks"`
		More  int       `json:"more"`
	}
	e.api(http.MethodGet, "/api/tasks?ws="+ws.ID, nil, &got)
	if len(got.Tasks) != maxTaskRows || got.More != 5 || got.Tasks[0].ID != "live-000" {
		t.Fatalf("%d rows, more %d, first %s", len(got.Tasks), got.More, got.Tasks[0].ID)
	}
	for _, r := range got.Tasks {
		if strings.HasPrefix(r.ID, "old-") {
			t.Fatalf("an ended task from two days ago was listed: %s", r.ID)
		}
	}
	if resolved != maxTaskRows+5 {
		t.Fatalf("first request resolved %d directories, want only the %d recent ones", resolved, maxTaskRows+5)
	}
	resolved, stats = 0, 0
	e.api(http.MethodGet, "/api/tasks?ws="+ws.ID, nil, &got)
	if resolved > maxTaskRows+5 || stats != maxTaskRows+5 {
		t.Fatalf("an unchanged list checked %d locations and read %d records, want at most %d location checks and exactly %d records", resolved, stats, maxTaskRows+5, maxTaskRows+5)
	}
}

func TestTaskLocationsObserveLinkChanges(t *testing.T) {
	dir := t.TempDir()
	root, outside := filepath.Join(dir, "root"), filepath.Join(dir, "outside")
	leaf := filepath.Join(root, "leaf")
	foreign := filepath.Join(outside, "leaf")
	for _, path := range []string{leaf, foreign} {
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	link := func(path, target string) {
		t.Helper()
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		if err := os.Symlink(target, path); err != nil {
			t.Fatal(err)
		}
	}
	rootAlias, ancestor := filepath.Join(dir, "workspace"), filepath.Join(dir, "ancestor")
	link(rootAlias, root)
	link(ancestor, root)
	ws := workspace.Workspace{Roots: []workspace.Root{{Path: rootAlias}}}
	var index taskIndex
	expect := func(workdir string, want bool) {
		t.Helper()
		locations := index.locations(ws)
		if got := locations.includes(&providers.TaskMeta{Workdir: workdir}); got != want {
			t.Fatalf("includes(%q) = %v, want %v", workdir, got, want)
		}
	}
	expect(leaf, true)
	expect(filepath.Join(ancestor, "leaf"), true)
	link(ancestor, outside)
	expect(filepath.Join(ancestor, "leaf"), false)
	link(leaf, foreign)
	expect(leaf, false)
	link(leaf, filepath.Join(dir, "missing"))
	expect(leaf, false)
	link(rootAlias, outside)
	expect(foreign, true)
	link(rootAlias, root)
	expect(foreign, false)
	link(leaf, ".")
	expect(leaf, true)
}

// BG1-18: an ended execution whose runner died before continuing it is not
// shown as「即将自动续跑」: the list and the card report it as an error.
func TestStaleAutoPendingIsAnError(t *testing.T) {
	if isolate(t) {
		return
	}
	e := taskMetadataEnv(t)
	root := filepath.Join(e.home, "proj")
	if err := os.MkdirAll(root, 0755); err != nil {
		t.Fatal(err)
	}
	var ws wsView
	e.createProject("stale", []string{root}, &ws)
	gone := exec.Command("true")
	if err := gone.Run(); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	protocolTaskFixture(t, providers.TaskMeta{ID: "stale", ProtocolVersion: providers.TaskProtocolVersion, Engine: "claude", CLI: "claude", Autonomy: providers.AutonomyReadonly,
		Workdir: root, Status: providers.TaskDone, Created: now, Finished: &now, AutoPending: true, AutoLimit: 1, AutoContinue: 1,
		RunnerPID: gone.Process.Pid, RunnerStart: "gone"}, "")
	var got struct {
		Tasks []taskRow `json:"tasks"`
	}
	e.api(http.MethodGet, "/api/tasks?ws="+ws.ID, nil, &got)
	if len(got.Tasks) != 1 || got.Tasks[0].AutoPending || !strings.Contains(got.Tasks[0].AutoError, "没有自动续跑") {
		t.Fatalf("list row: %+v", got.Tasks)
	}
	c := taskCards(model.Snapshot{Agents: []model.Agent{{ID: "task:stale"}}})["stale"]
	if c == nil || c.AutoPending || !strings.Contains(c.AutoError, "没有自动续跑") {
		t.Fatalf("card: %+v", c)
	}
}

// FT30-03: a worktree task has no upstream, so ahead/behind come from its
// base: the branch made from integrate/x is 3 behind and 2 ahead, in the
// sidebar row and on the team card, through a symlinked repository whose
// path has glob characters. The base moving on (a ref-only change) is seen
// at once; a base that is gone says so; a task on its own base has none.
func TestTaskBaseDistance(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	real := filepath.Join(e.home, "re[po]*?")
	write(t, filepath.Join(real, "f"), "0\n")
	git(t, real, "init", "-q")
	git(t, real, "add", ".")
	git(t, real, "commit", "-qm", "base")
	git(t, real, "checkout", "-qb", "integrate/x")
	git(t, real, "branch", "task/a")
	files := 0
	commit := func(branch string, n int) {
		git(t, real, "checkout", "-q", branch)
		for i := 0; i < n; i++ {
			files++
			write(t, filepath.Join(real, fmt.Sprint("f", files)), "x\n")
			git(t, real, "add", ".")
			git(t, real, "commit", "-qm", branch)
		}
	}
	commit("integrate/x", 3)
	commit("task/a", 2)
	git(t, real, "checkout", "-q", "master")
	root := filepath.Join(e.home, "link")
	if err := os.Symlink(real, root); err != nil {
		t.Fatal(err)
	}
	var ws wsView
	e.createProject("tasks", []string{root}, &ws)
	fixture := func(id, base string) {
		protocolTaskFixture(t, providers.TaskMeta{ID: id, ProtocolVersion: providers.TaskProtocolVersion, Engine: "claude", CLI: "claude", Autonomy: providers.AutonomyReadonly,
			Workdir: filepath.Join(e.home, id), Status: providers.TaskRunning, Created: time.Now(),
			Worktree: &providers.TaskWorktree{Repo: root, Branch: "task/a", Base: base, Path: filepath.Join(e.home, id)}}, "")
	}
	fixture("t1", "integrate/x")
	fixture("own", "task/a")
	distances := func() (row, card map[string]*taskDistance) {
		var got struct {
			Tasks []taskRow `json:"tasks"`
		}
		e.api(http.MethodGet, "/api/tasks?ws="+ws.ID, nil, &got)
		row, card = map[string]*taskDistance{}, map[string]*taskDistance{}
		for _, r := range got.Tasks {
			if r.Worktree != nil {
				row[r.ID] = r.Worktree.Distance
			}
		}
		for id, c := range taskCards(model.Snapshot{Agents: []model.Agent{{ID: "task:t1"}, {ID: "task:own"}}}) {
			card[id] = c.Worktree.Distance
		}
		return row, card
	}
	want := func(behind, ahead int, msg string) {
		t.Helper()
		row, card := distances()
		for _, d := range []*taskDistance{row["t1"], card["t1"]} {
			if d == nil || d.Behind != behind || d.Ahead != ahead || d.Error != "" {
				t.Fatalf("%s: row %+v card %+v", msg, row["t1"], card["t1"])
			}
		}
		if row["own"] != nil || card["own"] != nil {
			t.Fatalf("a task on its own base has no distance: %+v %+v", row["own"], card["own"])
		}
	}
	want(3, 2, "initial")
	commit("integrate/x", 1)
	want(4, 2, "the base moved on")
	git(t, real, "checkout", "-q", "master")
	git(t, real, "branch", "-D", "integrate/x")
	if row, card := distances(); row["t1"] == nil || row["t1"].Error == "" || card["t1"] == nil || card["t1"].Error == "" {
		t.Fatalf("a deleted base must say so: %+v %+v", row["t1"], card["t1"])
	}
}

// FT89-01: /api/tasks carries the machine-wide capacity (a task outside the
// workspace counts too); PUT /api/tasks/capacity saves 「保持满员」 and
// refuses a CLI without a limit.
func TestTaskCapacityEndpoints(t *testing.T) {
	if isolate(t) {
		return
	}
	e := taskMetadataEnv(t)
	root := filepath.Join(e.home, "proj")
	os.MkdirAll(root, 0755)
	var ws wsView
	e.createProject("cap", []string{root}, &ws)
	cfg, _ := providers.ConfigPath()
	os.MkdirAll(filepath.Dir(cfg), 0700)
	if err := os.WriteFile(cfg, []byte(`{"tasks":{"limit":40,"limits":{"mycc":30}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	protocolTaskFixture(t, providers.TaskMeta{ID: "elsewhere", ProtocolVersion: providers.TaskProtocolVersion, Engine: "claude", CLI: "mycc", Autonomy: providers.AutonomyFull,
		Workdir: filepath.Join(e.home, "outside"), Status: providers.TaskRunning, PID: os.Getpid(), Created: time.Now().UTC()}, "")
	var set providers.TaskCapacity
	e.api(http.MethodPut, "/api/tasks/capacity", map[string]any{"keepFull": []string{"MYCC"}, "fillText": "补满 {cli}"}, &set)
	if len(set.Rows) != 1 || !set.Rows[0].KeepFull || set.Text != "补满 {cli}" {
		t.Fatalf("put: %+v", set)
	}
	var got struct {
		Tasks    []taskRow              `json:"tasks"`
		Capacity providers.TaskCapacity `json:"capacity"`
	}
	e.api(http.MethodGet, "/api/tasks?ws="+ws.ID, nil, &got)
	if r := got.Capacity.Rows; len(got.Tasks) != 0 || len(r) != 1 || r[0].Key != "mycc" || r[0].Running != 1 || r[0].Free != 29 || !r[0].KeepFull {
		t.Fatalf("capacity: %+v", got)
	}
	if w := e.do(http.MethodPut, "/api/tasks/capacity", map[string]any{"keepFull": []string{"gemini"}}, bearer); w.Code != http.StatusBadRequest {
		t.Fatalf("unknown key: %d %s", w.Code, w.Body)
	}
}

// FT176-01: PUT /api/tasks/limits saves the form, asks the queue to admit
// and answers with the new capacity; a form opened on older values gets 409
// with the current ones, a bad value 400; a failed admission pass is named.
func TestTaskLimitsEndpoint(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	cfg, _ := providers.ConfigPath()
	os.MkdirAll(filepath.Dir(cfg), 0700)
	if err := os.WriteFile(cfg, []byte(`{"tasks":{"limit":40,"limits":{"mycc":20}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	drains := 0
	drainErr := error(nil)
	old := drainTaskQueue
	drainTaskQueue = func() error { drains++; return drainErr }
	t.Cleanup(func() { drainTaskQueue = old })
	base := map[string]any{"limit": 40, "limits": map[string]int{"mycc": 20}, "maxCPU": 0.75, "maxMem": 0.5}
	next := map[string]any{"limit": 40, "limits": map[string]int{"mycc": 30}, "maxLoad": 0.75, "maxCPU": 0.8, "maxMem": 0.5}
	var got struct {
		Changes  []string               `json:"changes"`
		Backup   string                 `json:"backup"`
		Capacity providers.TaskCapacity `json:"capacity"`
	}
	e.api(http.MethodPut, "/api/tasks/limits", map[string]any{"base": base, "next": next}, &got)
	if strings.Join(got.Changes, "；") != "mycc 20 → 30；负载门槛 关 → 75%；CPU 派活上限 75% → 80%" || got.Backup == "" || drains != 1 ||
		len(got.Capacity.Rows) != 1 || got.Capacity.Rows[0].Limit != 30 || got.Capacity.MaxLoad != 0.75 || got.Capacity.MaxCPU != 0.8 || got.Capacity.MaxMem != 0.5 {
		t.Fatalf("save: %+v drains=%d", got, drains)
	}
	// The same form again: its base is stale now.
	w := e.do(http.MethodPut, "/api/tasks/limits", map[string]any{"base": base, "next": next}, bearer)
	var conflict struct {
		Error   string               `json:"error"`
		Current providers.LimitsEdit `json:"current"`
	}
	json.Unmarshal(w.Body.Bytes(), &conflict)
	if w.Code != http.StatusConflict || conflict.Current.Limits["mycc"] != 30 || conflict.Current.MaxLoad != 0.75 || conflict.Current.MaxCPU != 0.8 || drains != 1 {
		t.Fatalf("stale form: %d %s", w.Code, w.Body)
	}
	cur := map[string]any{"limit": 40, "limits": map[string]int{"mycc": 30}, "maxLoad": 0.75, "maxCPU": 0.8, "maxMem": 0.5}
	if w := e.do(http.MethodPut, "/api/tasks/limits", map[string]any{"base": cur, "next": map[string]any{"limit": 0, "limits": map[string]int{"mycc": 30}}}, bearer); w.Code != http.StatusBadRequest {
		t.Fatalf("total 0: %d %s", w.Code, w.Body)
	}
	if w := e.do(http.MethodPut, "/api/tasks/limits", map[string]any{"base": cur, "next": map[string]any{"limit": 40, "limits": map[string]int{"mycc": 30}, "maxCPU": 0, "maxMem": 0.5}}, bearer); w.Code != http.StatusBadRequest {
		t.Fatalf("cpu 0: %d %s", w.Code, w.Body)
	}
	drainErr = errors.New("queue lock: busy")
	var saved map[string]any
	e.api(http.MethodPut, "/api/tasks/limits", map[string]any{"base": cur, "next": map[string]any{"limit": 50, "limits": map[string]int{"mycc": 30}, "maxLoad": 0.75, "maxCPU": 0.8, "maxMem": 0.5}}, &saved)
	if saved["drainError"] != "queue lock: busy" || drains != 2 {
		t.Fatalf("drain failure: %v drains=%d", saved, drains)
	}
}

// BG64-01: a lead-less task that ended days ago waiting on the user's answer
// is not old (the status bar must keep it), and the row cap keeps unfinished
// and waiting tasks before newer ended ones.
func TestListTasksKeepsTasksWaitingOnTheUser(t *testing.T) {
	if isolate(t) {
		return
	}
	e := taskMetadataEnv(t)
	root := filepath.Join(e.home, "proj")
	if err := os.MkdirAll(root, 0755); err != nil {
		t.Fatal(err)
	}
	var ws wsView
	e.createProject("waiting", []string{root}, &ws)
	now := time.Now().UTC()
	longAgo := now.Add(-72 * time.Hour)
	ask := &providers.TaskCoordination{Messages: []providers.TaskMessage{{TaskFrame: providers.TaskFrame{Kind: "question", Question: &providers.TaskQuestion{Text: "改不改？", Blocking: true}}}}}
	add := func(m providers.TaskMeta) {
		m.ProtocolVersion, m.Engine, m.CLI, m.Autonomy, m.Workdir = providers.TaskProtocolVersion, "claude", "claude", providers.AutonomyReadonly, root
		protocolTaskFixture(t, m, "")
	}
	add(providers.TaskMeta{ID: "asked", Status: providers.TaskDone, Outcome: providers.OutcomeBlocked, Coordination: ask, Created: longAgo, Finished: &longAgo})
	add(providers.TaskMeta{ID: "asked-led", Run: "lead", Status: providers.TaskDone, Outcome: providers.OutcomeBlocked, Coordination: ask, Created: longAgo, Finished: &longAgo})
	// An answered question must not return when its successor ages out.
	add(providers.TaskMeta{ID: "answered", Status: providers.TaskDone, Coordination: ask, Created: longAgo, Finished: &longAgo})
	later := longAgo.Add(time.Minute)
	add(providers.TaskMeta{ID: "reply", TaskID: "answered", Prev: "answered", Status: providers.TaskDone, Created: later, Finished: &later})
	add(providers.TaskMeta{ID: "recent", Status: providers.TaskDone, Coordination: ask, Created: now, Finished: &now})
	add(providers.TaskMeta{ID: "recent-reply", TaskID: "recent", Prev: "recent", Status: providers.TaskQueued, Created: now.Add(time.Second)})
	add(providers.TaskMeta{ID: "running-old", Status: providers.TaskRunning, Created: longAgo})
	for i := 0; i < maxTaskRows+3; i++ {
		f := now.Add(-time.Duration(i) * time.Second)
		add(providers.TaskMeta{ID: fmt.Sprintf("done-%03d", i), Status: providers.TaskDone, Outcome: providers.OutcomeReportedDone, Created: f, Finished: &f})
	}
	var got struct {
		Tasks []taskRow `json:"tasks"`
		More  int       `json:"more"`
	}
	for range 2 { // cold read, then the cached window
		e.api(http.MethodGet, "/api/tasks?ws="+ws.ID, nil, &got)
		rows := map[string]taskRow{}
		for _, r := range got.Tasks {
			rows[r.ID] = r
		}
		if rows["asked"].Ask == "" || rows["asked-led"].ID != "" || rows["answered"].ID != "" || rows["running-old"].ID == "" {
			t.Fatalf("wrong pinned rows: asked=%q led=%q answered=%q running=%q", rows["asked"].Ask, rows["asked-led"].ID, rows["answered"].ID, rows["running-old"].ID)
		}
		if rows["recent"].ID == "" || rows["recent"].Ask != "" || rows["recent-reply"].State != providers.TaskQueued || len(got.Tasks) != maxTaskRows || got.More != 7 {
			t.Fatalf("recent reply: ask=%q reply=%q rows=%d more=%d", rows["recent"].Ask, rows["recent-reply"].State, len(got.Tasks), got.More)
		}
	}
}

func TestTaskIndexEvictsOldMetaAndSkipsUnchangedReadDir(t *testing.T) {
	if isolate(t) {
		return
	}
	base := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "config"))
	root := filepath.Join(base, "repo")
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC()
	longAgo := now.Add(-48 * time.Hour)
	for i := 0; i < 10; i++ {
		id := fmt.Sprintf("old-%02d", i)
		protocolTaskFixture(t, providers.TaskMeta{
			ID:              id,
			ProtocolVersion: providers.TaskProtocolVersion,
			Engine:          "claude",
			CLI:             "claude",
			Autonomy:        providers.AutonomyReadonly,
			Workdir:         root,
			Status:          providers.TaskDone,
			Created:         longAgo,
			Finished:        &longAgo,
			Report:          &providers.TaskReport{Status: "done", Summary: strings.Repeat("x", 4096)},
		}, "")
	}
	for i := 0; i < 2; i++ {
		id := fmt.Sprintf("live-%02d", i)
		protocolTaskFixture(t, providers.TaskMeta{
			ID:              id,
			ProtocolVersion: providers.TaskProtocolVersion,
			Engine:          "claude",
			CLI:             "claude",
			Autonomy:        providers.AutonomyReadonly,
			Workdir:         root,
			Status:          providers.TaskRunning,
			Created:         now,
		}, "")
	}
	tasksDir := mustTasksDir(t)
	brokenPath := filepath.Join(tasksDir, "broken-00", "meta.json")
	write(t, brokenPath, "{truncated")

	// Backdate TasksDir mtime past taskListDirMtimeGuard so ReadDir can be skipped on unchanged polls.
	past := now.Add(-10 * time.Second)
	if err := os.Chtimes(tasksDir, past, past); err != nil {
		t.Fatal(err)
	}

	var readDirCalls, statCalls int
	heldDuringIO := false
	origReadDir, origStat := readTaskDir, statTaskMeta
	t.Cleanup(func() { readTaskDir, statTaskMeta = origReadDir, origStat })

	var idx taskIndex
	readTaskDir = func(name string) ([]os.DirEntry, error) {
		readDirCalls++
		if !idx.mu.TryLock() {
			heldDuringIO = true
		} else {
			idx.mu.Unlock()
		}
		return origReadDir(name)
	}
	statTaskMeta = func(name string) (os.FileInfo, error) {
		statCalls++
		if !idx.mu.TryLock() {
			heldDuringIO = true
		} else {
			idx.mu.Unlock()
		}
		return origStat(name)
	}

	// First scan populates known (2 active), oldIDs (10 evicted), pendingIDs (1 broken).
	out, broken, err := idx.list()
	if err != nil || len(out) != 2 || len(broken) != 1 || broken[0] != "broken-00" {
		t.Fatalf("first list: out=%d broken=%v err=%v", len(out), broken, err)
	}
	if readDirCalls != 1 {
		t.Fatalf("first list readDirCalls = %d, want 1", readDirCalls)
	}
	idx.mu.Lock()
	knownN, oldN, pendingN := len(idx.known), len(idx.oldIDs), len(idx.pendingIDs)
	idx.mu.Unlock()
	if knownN != 2 || oldN != 10 || pendingN != 1 {
		t.Fatalf("after first list: known=%d oldIDs=%d pendingIDs=%d, want 2/10/1", knownN, oldN, pendingN)
	}

	// Second scan with unchanged TasksDir must skip ReadDir and re-stat ONLY 2 active + 1 broken (0 old).
	readDirCalls, statCalls = 0, 0
	out, broken, err = idx.list()
	if err != nil || len(out) != 2 || len(broken) != 1 {
		t.Fatalf("second list: out=%d broken=%v err=%v", len(out), broken, err)
	}
	if readDirCalls != 0 || statCalls != 3 {
		t.Fatalf("unchanged list: readDirCalls=%d statCalls=%d, want 0/3", readDirCalls, statCalls)
	}
	if heldDuringIO {
		t.Fatal("taskIndex.list held x.mu across disk I/O")
	}

	// Recovering the broken task without touching TasksDir mtime must be observed via pendingIDs.
	protocolTaskFixture(t, providers.TaskMeta{
		ID:              "broken-00",
		ProtocolVersion: providers.TaskProtocolVersion,
		Engine:          "claude",
		CLI:             "claude",
		Autonomy:        providers.AutonomyReadonly,
		Workdir:         root,
		Status:          providers.TaskRunning,
		Created:         now,
	}, "")
	readDirCalls = 0
	out, broken, err = idx.list()
	if err != nil || len(out) != 3 || len(broken) != 0 || readDirCalls != 0 {
		t.Fatalf("broken recovery: out=%d broken=%v readDirCalls=%d err=%v", len(out), broken, readDirCalls, err)
	}

	// Aging live-00 past 24h must evict its full TaskMeta from x.known into x.oldIDs.
	protocolTaskFixture(t, providers.TaskMeta{
		ID:              "live-00",
		ProtocolVersion: providers.TaskProtocolVersion,
		Engine:          "claude",
		CLI:             "claude",
		Autonomy:        providers.AutonomyReadonly,
		Workdir:         root,
		Status:          providers.TaskDone,
		Created:         longAgo,
		Finished:        &longAgo,
	}, "")
	out, broken, err = idx.list()
	if err != nil || len(out) != 2 || len(broken) != 0 {
		t.Fatalf("after aging live-00: out=%d broken=%v err=%v", len(out), broken, err)
	}
	idx.mu.Lock()
	_, stillKnown := idx.known["live-00"]
	_, nowOld := idx.oldIDs["live-00"]
	idx.mu.Unlock()
	if stillKnown || !nowOld {
		t.Fatalf("aged task was not evicted from known into oldIDs: known=%v old=%v", stillKnown, nowOld)
	}

	// An edit under an existing task directory leaves TasksDir unchanged.
	protocolTaskFixture(t, providers.TaskMeta{
		ID: "old-01", ProtocolVersion: providers.TaskProtocolVersion,
		Engine: "claude", CLI: "claude", Autonomy: providers.AutonomyReadonly,
		Workdir: root, Status: providers.TaskRunning, Created: longAgo,
	}, "")
	readDirCalls, statCalls = 0, 0
	if out, broken, err = idx.list(); err != nil || len(out) != 2 || len(broken) != 0 || readDirCalls != 0 || statCalls != 2 {
		t.Fatalf("before history refresh: out=%d broken=%v readDirCalls=%d statCalls=%d err=%v", len(out), broken, readDirCalls, statCalls, err)
	}
	idx.oldRefreshAt = time.Time{}
	out, broken, err = idx.list()
	foundRunning := false
	for _, meta := range out {
		if meta.ID == "old-01" && meta.Status == providers.TaskRunning {
			foundRunning = true
		}
	}
	if err != nil || len(out) != 3 || len(broken) != 0 || !foundRunning || readDirCalls != 0 {
		t.Fatalf("history refresh: out=%d foundRunning=%v broken=%v readDirCalls=%d err=%v", len(out), foundRunning, broken, readDirCalls, err)
	}
	readDirCalls, statCalls = 0, 0
	if out, broken, err = idx.list(); err != nil || len(out) != 3 || len(broken) != 0 || readDirCalls != 0 || statCalls != 3 {
		t.Fatalf("after history refresh: out=%d broken=%v readDirCalls=%d statCalls=%d err=%v", len(out), broken, readDirCalls, statCalls, err)
	}

	// Removing an old task directory triggers ReadDir and prunes it from oldIDs.
	if err := os.RemoveAll(filepath.Join(tasksDir, "old-00")); err != nil {
		t.Fatal(err)
	}
	readDirCalls = 0
	if _, _, err := idx.list(); err != nil {
		t.Fatal(err)
	}
	idx.mu.Lock()
	_, deletedOldStillPresent := idx.oldIDs["old-00"]
	idx.mu.Unlock()
	if readDirCalls != 1 || deletedOldStillPresent {
		t.Fatalf("deleted old task: readDirCalls=%d stillInOldIDs=%v, want 1/false", readDirCalls, deletedOldStillPresent)
	}
}

func TestTaskIndexRediscoversConfirmedCheckAfterEviction(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	root := t.TempDir()
	finished := time.Now().Add(-48 * time.Hour)
	meta := providers.TaskMeta{
		ID: "interrupted", ProtocolVersion: providers.TaskProtocolVersion,
		Engine: "claude", CLI: "claude", Autonomy: providers.AutonomyReadonly,
		Workdir: root, Status: providers.TaskDone, Created: finished, Finished: &finished,
		Coordination: &providers.TaskCoordination{NativeComplete: true},
		Report:       &providers.TaskReport{Status: "done", Verified: []providers.VerifiedStep{{Cmd: "fixture", OK: true}}},
		CheckSpec:    &providers.TaskCheckSpec{Source: providers.CheckSourceRepo, Command: "true", ConfirmedAt: &finished},
		Check:        &providers.TaskCheck{State: providers.CheckStateRunning, Started: finished},
	}
	protocolTaskFixture(t, meta, "")
	unlockWt, err := providers.LockWorktreeMutation(root)
	if err != nil {
		t.Fatal(err)
	}
	unlockWt()
	_ = providers.DrainQueue()
	tasksDir := mustTasksDir(t)
	past := time.Now().Add(-10 * time.Second)
	if err := os.Chtimes(tasksDir, past, past); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(tasksDir)
	if err != nil {
		t.Fatal(err)
	}
	var idx taskIndex
	if out, broken, err := idx.list(); len(out) != 0 || len(broken) != 0 || err != nil {
		t.Fatalf("aged task: out=%d broken=%v err=%v", len(out), broken, err)
	}
	if _, ok := idx.oldIDs[meta.ID]; !ok {
		t.Fatal("aged task was not evicted")
	}

	runner := filepath.Join(root, "check-runner")
	writeExec(t, runner, "#!/bin/sh\nwhile [ -d \"$PWD\" ]; do sleep 0.05; done\n")
	confirmed, err := providers.ConfirmTaskCheck(meta.ID, meta.CheckSpec.Command, runner)
	if err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(tasksDir)
	if err != nil {
		t.Fatal(err)
	}
	if taskDirStampOf(before) != taskDirStampOf(after) {
		t.Fatal("confirming check changed the tasks directory stamp")
	}
	if !providers.CheckInProgress(confirmed) {
		t.Fatal("confirmed check runner is not active")
	}
	out, broken, err := idx.list()
	if len(out) != 1 || len(broken) != 0 || err != nil || out[0].ID != meta.ID || out[0].RunnerPID != confirmed.RunnerPID {
		t.Fatalf("restarted check missing from warm index: out=%v broken=%v err=%v", out, broken, err)
	}
}
