package server

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"loom/internal/agent/ledger"
	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	agentstate "loom/internal/agent/state"
	"loom/internal/agent/store"
	"loom/internal/digest"
	"loom/internal/schedule"
	"loom/internal/workspace"
)

func TestDigestKeepsReadableTasksWhenOneRecordIsCorrupt(t *testing.T) {
	if isolate(t) {
		return
	}
	base := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
	dir, err := providers.TasksDir()
	if err != nil {
		t.Fatal(err)
	}
	finished := time.Date(2026, 11, 2, 12, 0, 0, 0, time.UTC)
	meta := providers.TaskMeta{
		ID: "good", Name: "可读任务", CLI: "claude", Engine: "claude", Autonomy: providers.AutonomyFull,
		Status: providers.TaskDone, Created: finished, Finished: &finished,
	}
	b, err := json.Marshal(meta)
	if err != nil {
		t.Fatal(err)
	}
	for id, body := range map[string][]byte{"good": b, "broken": []byte("{")} {
		d := filepath.Join(dir, id)
		if err := os.MkdirAll(d, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "meta.json"), body, 0600); err != nil {
			t.Fatal(err)
		}
	}
	now := finished.Add(time.Minute)
	w := digest.Window{From: finished.Add(-time.Hour), To: now}
	tasks, warnings := (&Server{}).digestTasks(w, now, func(string) string { return "" })
	if len(tasks) != 1 || tasks[0].ID != "good" {
		t.Fatalf("digest tasks = %+v, want the readable record", tasks)
	}
	if len(warnings) == 0 || !strings.Contains(strings.Join(warnings, "\n"), "broken") {
		t.Fatalf("warnings = %v, want the corrupt id", warnings)
	}
}

func TestDigestTaskStateMapping(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 2, 12, 0, 0, 0, time.UTC)
	started := now.Add(-time.Minute)
	finished := now.Add(-time.Second)
	cases := []struct {
		name string
		meta providers.TaskMeta
		want string
	}{
		{"done", providers.TaskMeta{Status: providers.TaskDone, Outcome: providers.OutcomeReportedDone, Finished: &finished}, digest.StateDone},
		{"failed status", providers.TaskMeta{Status: providers.TaskFailed, Finished: &finished}, digest.StateError},
		{"partial", providers.TaskMeta{Status: providers.TaskDone, Outcome: providers.OutcomePartial, Finished: &finished}, digest.StateError},
		{"blocked", providers.TaskMeta{Status: providers.TaskRunning, Started: &started, BlockedReason: "依赖未完成"}, digest.StateError},
		{"waiting question", providers.TaskMeta{Status: providers.TaskRunning, Started: &started,
			Coordination: &providers.TaskCoordination{Messages: []providers.TaskMessage{
				{TaskFrame: providers.TaskFrame{Kind: "question"}, At: now.Add(-time.Second)},
			}}}, digest.StateWaiting},
		{"running", providers.TaskMeta{Status: providers.TaskRunning, Started: &started}, digest.StateRunning},
		{"stuck silent", providers.TaskMeta{Status: providers.TaskRunning, Started: timePtr(now.Add(-time.Hour)), Created: now.Add(-time.Hour)}, digest.StateStuck},
	}
	for _, tc := range cases {
		if got := digestTaskState(tc.meta, now); got != tc.want {
			t.Fatalf("%s: got %s, want %s", tc.name, got, tc.want)
		}
	}
}

func TestOverallCheck(t *testing.T) {
	t.Parallel()
	cases := []struct {
		configured string
		states     map[string]bool
		want       string
	}{
		{"", nil, "none"},
		{"make test", map[string]bool{"passed": true}, "passed"},
		{"make test", map[string]bool{"passed": true, "failed": true}, "failed"},
		{"make test", map[string]bool{"passed": true, "checking": true}, "running"},
		{"make test", map[string]bool{"skipped": true}, "skipped"},
		{"make test", map[string]bool{"passed": true, "skipped": true}, "partial"},
	}
	for _, tc := range cases {
		if got := overallCheck(tc.configured, tc.states); got != tc.want {
			t.Fatalf("%q %v: got %s, want %s", tc.configured, tc.states, got, tc.want)
		}
	}
}

func timePtr(t time.Time) *time.Time { return &t }

// FT24-01: the review reads every run's ledger as it is (no sync, no lock
// file), links a completing task only when its record exists, and a corrupt
// ledger does not hide the readable ones.
func TestDigestRequirementsReadLedgersReadOnly(t *testing.T) {
	if isolate(t) {
		return
	}
	base := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
	tasks, err := providers.TasksDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(tasks, "t-live"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tasks, "t-live", "meta.json"), []byte(`{"id":"t-live","status":"done"}`), 0600); err != nil {
		t.Fatal(err)
	}
	ledgerRun(t, "run-good")
	ledgerRun(t, "run-bad")
	// The readable ledger is written the way the CLI writes it (current
	// format), the corrupt one by hand.
	at := time.Date(2026, 11, 2, 10, 0, 0, 0, time.UTC)
	if _, err := ledger.Sync("run-good", []model.Entry{{NativeID: "u1", Text: "导出", Time: at}, {NativeID: "u2", Text: "报表", Time: at}}); err != nil {
		t.Fatal(err)
	}
	for id, task := range map[string]string{"1": "t-live", "2": "t-gone"} {
		if _, err := ledger.Update("run-good", id, ledger.Change{Status: ledger.StatusDone, Task: task}); err != nil {
			t.Fatal(err)
		}
	}
	goodPath, err := ledger.Path("run-good")
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(goodPath)
	if err != nil {
		t.Fatal(err)
	}
	badPath, err := ledger.Path("run-bad")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(badPath, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	names := func() map[string]bool {
		entries, _ := os.ReadDir(filepath.Dir(goodPath))
		m := map[string]bool{}
		for _, e := range entries {
			m[e.Name()] = true
		}
		return m
	}
	before := names()
	reqs, warnings := digestRequirements()
	if len(reqs) != 2 || reqs[0].Run != "run-good" {
		t.Fatalf("requirements = %+v", reqs)
	}
	if reqs[0].Task != "t-live" || reqs[1].Task != "" || reqs[1].Evidence != "任务 t-gone（记录已不存在）" {
		t.Fatalf("task links = %+v", reqs)
	}
	// A corrupt ledger is set aside by the D68 state framework on read and
	// reads as empty; the readable ledger is neither synced nor rewritten.
	if len(warnings) != 0 {
		t.Fatalf("warnings = %v", warnings)
	}
	for name := range names() {
		if !before[name] && !strings.HasPrefix(name, "run-bad.json.invalid-") {
			t.Fatalf("the review added %s to the ledger dir", name)
		}
	}
	if after, _ := os.ReadFile(goodPath); string(after) != string(b) {
		t.Fatal("ledger rewritten by the review")
	}
}

// FT24-02: the 合入 input is every git checkout of the kept workspaces;
// plain folders and other workspaces under a filter are left out.
func TestDigestInputReposAreTheCheckouts(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	c := t.TempDir()
	e.projectFixture(c, "proj")
	now := time.Now()
	w := digest.Window{From: now.Add(-48 * time.Hour), To: now}
	for _, tc := range []struct {
		filter string
		want   int
	}{{"", 5}, {"fixture-ws", 5}, {"other-ws", 0}} {
		in, err := e.s.DigestInput(w, tc.filter, now)
		if err != nil {
			t.Fatal(err)
		}
		if len(in.Repos) != tc.want {
			t.Fatalf("filter %q: repos = %+v, want %d", tc.filter, in.Repos, tc.want)
		}
		for _, r := range in.Repos {
			if r.Path == c || r.Name == "" || filepath.IsAbs(r.Name) {
				t.Fatalf("filter %q: unexpected root %+v", tc.filter, r)
			}
		}
	}
}

// WF-22: an Agent's commit count is the commits on HEAD of its directory by
// the repository's user, committed while it ran inside the window.
func TestDigestCountsAnAgentsCommits(t *testing.T) {
	if isolate(t) {
		return
	}
	repo := t.TempDir()
	run := func(env []string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		cmd.Env = append(os.Environ(), append([]string{"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1"}, env...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	run(nil, "init", "-q", "-b", "main")
	run(nil, "config", "user.email", "me@example.com")
	run(nil, "config", "user.name", "me")
	start := time.Date(2026, 11, 5, 9, 0, 0, 0, time.UTC)
	commit := func(at time.Time, email string) {
		date := at.Format(time.RFC3339)
		run([]string{"GIT_AUTHOR_DATE=" + date, "GIT_COMMITTER_DATE=" + date, "GIT_AUTHOR_EMAIL=" + email, "GIT_COMMITTER_EMAIL=" + email},
			"commit", "-q", "--allow-empty", "-m", "c "+date)
	}
	commit(start.Add(-time.Hour), "me@example.com")        // before the Agent started
	commit(start.Add(10*time.Minute), "me@example.com")    // counted
	commit(start.Add(20*time.Minute), "other@example.com") // someone else
	commit(start.Add(30*time.Minute), "me@example.com")    // counted
	commit(start.Add(3*time.Hour), "me@example.com")       // after it ended
	w := digest.Window{From: start.Add(-2 * time.Hour), To: start.Add(5 * time.Hour)}
	agents := []digest.Agent{
		{ID: "a", Started: start, Ended: start.Add(time.Hour)},
		{ID: "outside-git", Started: start, Ended: start.Add(time.Hour)},
		{ID: "running", Started: start.Add(2 * time.Hour)},
	}
	countAgentCommits(agents, []string{repo, t.TempDir(), repo}, w, start.Add(4*time.Hour))
	if agents[0].Commits == nil || *agents[0].Commits != 2 {
		t.Fatalf("commits while it ran: %v", agents[0].Commits)
	}
	if agents[1].Commits != nil {
		t.Fatalf("a directory outside git has a count: %v", *agents[1].Commits)
	}
	if agents[2].Commits == nil || *agents[2].Commits != 1 {
		t.Fatalf("a running Agent counts up to now: %v", agents[2].Commits)
	}
}

// TestDigestWorkspaceOfMatchesSymlinkedRoot covers US-02: a root saved as
// /home/u/... (a symlink) owns the resolved /srv/data/home/u/... paths the
// CLIs record, and still owns its own spelling.
func TestDigestWorkspaceOfMatchesSymlinkedRoot(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	real := filepath.Join(base, "srv", "data", "home", "u")
	if err := os.MkdirAll(filepath.Join(real, "repo"), 0700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(base, "home-u")
	if err := os.Symlink(real, alias); err != nil {
		t.Fatal(err)
	}
	of := digestWorkspaceOf([]workspace.Workspace{{ID: "w1", Roots: []workspace.Root{{Path: filepath.Join(alias, "repo")}}}})
	for _, path := range []string{filepath.Join(real, "repo"), filepath.Join(real, "repo", "sub"), filepath.Join(alias, "repo", "sub")} {
		if got := of(path); got != "w1" {
			t.Fatalf("%s: got %q, want w1", path, got)
		}
	}
	if got := of(filepath.Join(real, "other")); got != "" {
		t.Fatalf("outside path: got %q", got)
	}
}

// TestDigestAgentStateIdleWhileTheCLIRuns covers US-05 and FT148-01: a
// finished turn of a live CLI is 「等你看结果」 (idle) only while its result is
// unread; read, it is 空闲 (open); once the process exited it is done.
func TestDigestAgentStateIdleWhileTheCLIRuns(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		state         agentstate.State
		alive, unread bool
		want          string
	}{
		{agentstate.Done, true, true, digest.StateIdle},
		{agentstate.Done, true, false, digest.StateOpen},
		{agentstate.Done, false, true, digest.StateDone},
		{agentstate.Done, false, false, digest.StateDone},
		{agentstate.Waiting, true, false, digest.StateWaiting},
	} {
		if got := digestAgentState(tc.state, false, tc.alive, tc.unread); got != tc.want {
			t.Fatalf("%s alive=%v unread=%v: %s, want %s", tc.state, tc.alive, tc.unread, got, tc.want)
		}
	}
}

// BG61-03: a task row carries where it ran, its worktree included after
// the worktree was removed, so a workspace's usage still counts it.
func TestDigestTaskDirsKeepARemovedWorktree(t *testing.T) {
	if isolate(t) {
		return
	}
	base := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
	dir, err := providers.TasksDir()
	if err != nil {
		t.Fatal(err)
	}
	finished := time.Date(2026, 11, 2, 12, 0, 0, 0, time.UTC)
	wt := filepath.Join(base, "repo-worktrees", "gone") // never created: removed
	meta := providers.TaskMeta{
		ID: "t1", Name: "任务", CLI: "claude", Engine: "claude", Autonomy: providers.AutonomyFull,
		Status: providers.TaskDone, Created: finished, Finished: &finished, Workdir: wt,
		Worktree: &providers.TaskWorktree{Repo: filepath.Join(base, "repo"), Path: wt, RemovedAt: &finished},
	}
	b, err := json.Marshal(meta)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "t1"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "t1", "meta.json"), b, 0600); err != nil {
		t.Fatal(err)
	}
	w := digest.Window{From: finished.Add(-time.Hour), To: finished.Add(time.Hour)}
	tasks, _ := (&Server{}).digestTasks(w, finished, func(string) string { return "w1" })
	if len(tasks) != 1 || !reflect.DeepEqual(tasks[0].Dirs, []string{wt, wt}) || tasks[0].WorkspaceID != "w1" {
		t.Fatalf("tasks = %+v", tasks)
	}
}

// FT148-03: each workspace's Agent checkouts report what is still local —
// uncommitted files and commits on no remote — once per repository top
// level; a directory outside git is skipped and a clean one is left out.
func TestDigestLocalChanges(t *testing.T) {
	if isolate(t) {
		return
	}
	base := t.TempDir()
	git := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@x", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@x")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	remote, repo, clean := filepath.Join(base, "remote.git"), filepath.Join(base, "app"), filepath.Join(base, "clean")
	git(base, "init", "-q", "--bare", remote)
	git(base, "clone", "-q", remote, repo)
	git(repo, "commit", "-q", "--allow-empty", "-m", "base")
	git(repo, "push", "-q", "origin", "HEAD:main")
	git(base, "clone", "-q", "--branch", "main", remote, clean)
	git(repo, "commit", "-q", "--allow-empty", "-m", "local 1")
	git(repo, "commit", "-q", "--allow-empty", "-m", "local 2")
	if err := os.MkdirAll(filepath.Join(repo, "sub"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"a.txt", "sub/b.txt", "sub/c*.txt"} {
		if err := os.WriteFile(filepath.Join(repo, f), []byte("x"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	agents := []digest.Agent{
		{ID: "1", WorkspaceID: "w1", Dirs: []string{repo}},
		{ID: "2", WorkspaceID: "w1", Dirs: []string{filepath.Join(repo, "sub")}}, // same repository
		{ID: "3", WorkspaceID: "w1", Dirs: []string{clean}},
		{ID: "4", WorkspaceID: "w2", Dirs: []string{t.TempDir()}}, // not git
	}
	got := digestLocal(agents)
	if len(got) != 1 || got[0].WorkspaceID != "w1" || got[0].Name != "app" ||
		got[0].Uncommitted == nil || *got[0].Uncommitted != 3 || got[0].Unpushed == nil || *got[0].Unpushed != 2 {
		t.Fatalf("local = %+v", got)
	}
}

// FT24-01 × WF-21: resuming a Lead's session carries its ledger into the new
// run. The review shows that conversation's requirements once, from the
// newest run; a different session keeps its own.
func TestDigestRequirementsCountACarriedLedgerOnce(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("XDG_STATE_HOME", filepath.Join(t.TempDir(), "state"))
	at := time.Date(2026, 11, 2, 10, 0, 0, 0, time.UTC)
	for i, r := range []struct{ id, session string }{{"run-old", "s1"}, {"run-new", "s1"}, {"run-other", "s2"}} {
		m := model.Manifest{Version: 1, ID: r.id, Created: at.Add(time.Duration(i) * time.Minute), CWD: t.TempDir(), Leader: true,
			RootSessionID: r.session, Profile: model.Profile{Name: "faux", Engine: "claude", Command: "claude"}}
		if err := store.Create(m); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := ledger.Sync("run-old", []model.Entry{{NativeID: "u1", Text: "导出", Time: at}}); err != nil {
		t.Fatal(err)
	}
	if err := ledger.Carry("run-old", "run-new"); err != nil {
		t.Fatal(err)
	}
	if _, err := ledger.Sync("run-other", []model.Entry{{NativeID: "u9", Text: "别的", Time: at}}); err != nil {
		t.Fatal(err)
	}
	reqs, _ := digestRequirements()
	got := []string{}
	for _, q := range reqs {
		got = append(got, q.Run+":"+q.Summary)
	}
	sort.Strings(got)
	if want := []string{"run-new:导出", "run-other:别的"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("requirements = %v, want %v", got, want)
	}
}

// The digest reads the scheduler's own ledger; a catch-up round keeps its
// trigger so the report can mark it.
func TestDigestSchedulesKeepCatchUpTrigger(t *testing.T) {
	path := filepath.Join(t.TempDir(), "scheduled_tasks.json")
	state := `{"version":2,"items":[{"id":"i1","name":"每日 CI 巡检","cron":"0 9 * * *","projectId":"p","workspaceId":"w1","dir":"/tmp","mode":"shell","command":"true","notify":"failure","catchUp":true,"enabled":true,"created":"2026-11-01T00:00:00Z","updated":"2026-11-01T00:00:00Z"}],` +
		`"runs":[{"id":"r1","itemId":"i1","plan":"2026-11-02T09:00:00Z","trigger":"catchup","status":"done","started":"2026-11-02T09:10:00Z","finished":"2026-11-02T09:11:00Z"}],"cursors":{},"notices":[]}`
	if err := os.WriteFile(path, []byte(state), 0600); err != nil {
		t.Fatal(err)
	}
	sched, err := schedule.New(schedule.Options{StateFile: path})
	if err != nil {
		t.Fatal(err)
	}
	defer sched.Close()
	s := &Server{Sched: sched}
	got := s.digestSchedules(digest.Window{From: time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC), To: time.Date(2026, 11, 3, 0, 0, 0, 0, time.UTC)})
	if len(got) != 1 || got[0].Trigger != "catchup" || got[0].WorkspaceID != "w1" {
		t.Fatalf("schedules = %+v", got)
	}
}

// FT143-03: a run's digest row knows its worktree (the workspace root
// holding its cwd) and its launch profile, which feed the same-title suffix.
func TestDigestAgentsCarryPlaceAndProfile(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	root := sessionRoot(t, e, "feat-a")
	ws := e.workspace(root)
	sid := "5f0c6a7e-2222-4000-8000-000000000143"
	sub := filepath.Join(root, "web")
	if err := os.MkdirAll(sub, 0755); err != nil {
		t.Fatal(err)
	}
	writeClaudeSession(t, e.home, sub, sid, "fix-card", "fix")
	now := time.Now()
	if err := store.Create(model.Manifest{Version: 1, ID: "tag-run", Created: now.Add(-time.Hour), CWD: sub, WorkspaceID: ws, Title: "fix-card",
		RootSessionID: sid, Profile: model.Profile{Name: "dscc", Engine: "claude", Command: "claude"}}); err != nil {
		t.Fatal(err)
	}
	agents, _ := e.s.digestAgents(digest.Window{From: now.Add(-2 * time.Hour), To: now}, now)
	if len(agents) != 1 || agents[0].Place != "feat-a" || agents[0].Profile != "dscc" {
		t.Fatalf("digest agents: %+v", agents)
	}
}

// FT4-05: a run's FT4-03 effects reach its review row from the run's own
// transcript (a real Claude record shape, not a hand-built view).
func TestDigestAgentsCarryTheRunsEffects(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	root := sessionRoot(t, e, "feat-a")
	ws := e.workspace(root)
	sid := "5f0c6a7e-3333-4000-8000-000000000405"
	now := time.Now()
	stamp := now.Add(-time.Minute).UTC().Format(time.RFC3339Nano)
	write(t, filepath.Join(e.home, ".claude", "projects", providers.ClaudeProjectPath(root), sid+".jsonl"),
		`{"type":"user","sessionId":"`+sid+`","cwd":"`+root+`","timestamp":"`+stamp+`","message":{"role":"user","content":"发版"}}`+"\n"+
			`{"type":"assistant","sessionId":"`+sid+`","cwd":"`+root+`","timestamp":"`+stamp+`","message":{"role":"assistant","content":[{"type":"tool_use","id":"push-1","name":"Bash","input":{"command":"git push origin feat-a"}}]}}`+"\n")
	if err := store.Create(model.Manifest{Version: 1, ID: "push-run", Created: now.Add(-time.Hour), CWD: root, WorkspaceID: ws,
		RootSessionID: sid, Profile: model.Profile{Name: "cc", Engine: "claude", Command: "claude"}}); err != nil {
		t.Fatal(err)
	}
	agents, _ := e.s.digestAgents(digest.Window{From: now.Add(-2 * time.Hour), To: now}, now)
	if len(agents) != 1 || len(agents[0].Effects) != 1 || agents[0].EffectsCapped {
		t.Fatalf("digest agents: %+v", agents)
	}
	if fx := agents[0].Effects[0]; fx.Kind != "external" || fx.What != "推送到远端" || fx.Command != "git push origin feat-a" || fx.Member != "" {
		t.Fatalf("effect: %+v", fx)
	}
}

// FT4-05: a run keeps its latest teamEffectLimit effects; a full list whose
// oldest one is inside the window may have lost earlier ones of it.
func TestDigestEffectsSayWhenTheListIsCapped(t *testing.T) {
	t.Parallel()
	from := time.Date(2026, 11, 6, 0, 0, 0, 0, time.UTC)
	list := func(n int, oldest time.Time) []effectView {
		out := make([]effectView, n)
		for i := range out {
			out[i] = effectView{At: from.Add(time.Hour), Kind: "external", What: "推送到远端"}
		}
		out[n-1].At = oldest // newest first, as runEffects returns them
		return out
	}
	w := digest.Window{From: from, To: from.Add(24 * time.Hour)}
	for _, c := range []struct {
		name string
		in   []effectView
		want bool
	}{
		{"full, oldest inside", list(teamEffectLimit, from), true},
		{"full, oldest before the window", list(teamEffectLimit, from.Add(-time.Second)), false},
		{"not full", list(teamEffectLimit-1, from), false},
	} {
		if got, capped := digestEffects(c.in, w); capped != c.want || len(got) != len(c.in) {
			t.Errorf("%s: capped %v (%d effects), want %v", c.name, capped, len(got), c.want)
		}
	}
	if got, capped := digestEffects(nil, w); len(got) != 0 || capped {
		t.Errorf("no effects: %v %v", got, capped)
	}
}

// FT24-03: an Agent whose terminal the user closed is 「被关」 in the
// review; one whose CLI exited by itself is not.
func TestDigestAgentsMarkAUserClosedRun(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	root := sessionRoot(t, e, "closed")
	ws := e.workspace(root)
	now := time.Now()
	ended := now.Add(-10 * time.Minute)
	code := 0
	for i, reason := range []string{model.EndUserClose, model.EndExit} {
		sid := fmt.Sprintf("5f0c6a7e-2222-4000-8000-00000000024%d", i)
		writeClaudeSession(t, e.home, root, sid, "run-"+reason, "x")
		id := "run-" + reason
		if err := store.Create(model.Manifest{Version: 1, ID: id, Created: now.Add(-time.Hour), CWD: root, WorkspaceID: ws, RootSessionID: sid,
			Profile: model.Profile{Name: "claude", Engine: "claude", Command: "claude"}}); err != nil {
			t.Fatal(err)
		}
		if err := store.Write(id, "runtime.json", model.Runtime{PID: 1, Started: now.Add(-time.Hour), Exited: &ended, ExitCode: &code, EndReason: reason}); err != nil {
			t.Fatal(err)
		}
	}
	agents, _ := e.s.digestAgents(digest.Window{From: now.Add(-2 * time.Hour), To: now}, now)
	closed := map[string]bool{}
	for _, a := range agents {
		closed[a.ID] = a.Closed
	}
	if len(agents) != 2 || !closed["run-"+model.EndUserClose] || closed["run-"+model.EndExit] {
		t.Fatalf("closed marks: %v (%d rows)", closed, len(agents))
	}
}

func TestDigestAgentsTransientHistoricalAndResidentParity(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	root := sessionRoot(t, e, "digest-iso")
	ws := e.workspace(root)
	now := time.Now()
	sharedFile := filepath.Join(root, "shared.go")

	// Live resident run editing shared.go.
	liveSID := "5f0c6a7e-4444-4000-8000-000000000001"
	liveStamp := now.Add(-2 * time.Minute).UTC().Format(time.RFC3339Nano)
	write(t, filepath.Join(e.home, ".claude", "projects", providers.ClaudeProjectPath(root), liveSID+".jsonl"),
		`{"type":"user","sessionId":"`+liveSID+`","cwd":"`+root+`","timestamp":"`+liveStamp+`","message":{"role":"user","content":"edit live"}}`+"\n"+
			`{"type":"assistant","sessionId":"`+liveSID+`","cwd":"`+root+`","timestamp":"`+liveStamp+`","message":{"role":"assistant","content":[{"type":"tool_use","id":"e-live","name":"Edit","input":{"file_path":"`+sharedFile+`","old_string":"a","new_string":"b"}}]}}`+"\n"+
			`{"type":"user","sessionId":"`+liveSID+`","cwd":"`+root+`","timestamp":"`+liveStamp+`","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"e-live","is_error":false,"content":"ok"}]}}`+"\n")
	liveID := "live-run"
	if err := store.Create(model.Manifest{
		Version: 1, ID: liveID, Created: now.Add(-10 * time.Minute), CWD: root, WorkspaceID: ws,
		RootSessionID: liveSID, Profile: model.Profile{Name: "cc", Engine: "claude", Command: "claude"},
	}); err != nil {
		t.Fatal(err)
	}
	// Load live run into the hub so it is resident.
	liveViewBefore, err := e.s.agents.team(liveID, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(liveViewBefore.Changes) != 1 || len(liveViewBefore.Overlaps) != 0 {
		t.Fatalf("expected 1 change and 0 overlaps before digest, got changes=%d overlaps=%+v", len(liveViewBefore.Changes), liveViewBefore.Overlaps)
	}

	// Closed historical run editing the SAME shared.go, with Plan, Effects, HandedTo, Closed, and attention.json.
	closedSID := "5f0c6a7e-4444-4000-8000-000000000002"
	closedStamp := now.Add(-5 * time.Minute).UTC().Format(time.RFC3339Nano)
	write(t, filepath.Join(e.home, ".claude", "projects", providers.ClaudeProjectPath(root), closedSID+".jsonl"),
		`{"type":"user","sessionId":"`+closedSID+`","cwd":"`+root+`","timestamp":"`+closedStamp+`","message":{"role":"user","content":"historical work"}}`+"\n"+
			`{"type":"assistant","sessionId":"`+closedSID+`","cwd":"`+root+`","timestamp":"`+closedStamp+`","message":{"role":"assistant","content":[`+
			`{"type":"tool_use","id":"e-hist","name":"Edit","input":{"file_path":"`+sharedFile+`","old_string":"a","new_string":"c"}},`+
			`{"type":"tool_use","id":"t-hist","name":"TodoWrite","input":{"todos":[{"id":"1","content":"done step","status":"completed"},{"id":"2","content":"next step","status":"pending"}]}},`+
			`{"type":"tool_use","id":"b-hist","name":"Bash","input":{"command":"git push origin main"}}`+
			`]}}`+"\n"+
			`{"type":"user","sessionId":"`+closedSID+`","cwd":"`+root+`","timestamp":"`+closedStamp+`","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"e-hist","is_error":false,"content":"ok"}]}}`+"\n")
	closedID := "hist-closed-run"
	ended := now.Add(-3 * time.Minute)
	code := 0
	if err := store.Create(model.Manifest{
		Version: 1, ID: closedID, Created: now.Add(-30 * time.Minute), CWD: root, WorkspaceID: ws,
		RootSessionID: closedSID, HandedTo: &model.HandOff{Run: "fork-target", At: ended},
		Profile: model.Profile{Name: "cc", Engine: "claude", Command: "claude"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.Write(closedID, "runtime.json", model.Runtime{
		PID: 999999, Started: now.Add(-30 * time.Minute), Exited: &ended, ExitCode: &code, EndReason: model.EndUserClose,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.Write(closedID, marksFile, agentMarks{SeenAt: ended}); err != nil {
		t.Fatal(err)
	}

	// Historical run with unread vs seen attention.json check (using ResetAt to turn failed/active into done).
	resetSID := "5f0c6a7e-4444-4000-8000-000000000003"
	resetStamp := now.Add(-6 * time.Minute).UTC().Format(time.RFC3339Nano)
	write(t, filepath.Join(e.home, ".claude", "projects", providers.ClaudeProjectPath(root), resetSID+".jsonl"),
		`{"type":"user","sessionId":"`+resetSID+`","cwd":"`+root+`","timestamp":"`+resetStamp+`","message":{"role":"user","content":"active then reset"}}`+"\n")
	resetID := "hist-reset-run"
	if err := store.Create(model.Manifest{
		Version: 1, ID: resetID, Created: now.Add(-20 * time.Minute), CWD: root, WorkspaceID: ws,
		RootSessionID: resetSID, Profile: model.Profile{Name: "cc", Engine: "claude", Command: "claude"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.Write(resetID, marksFile, agentMarks{ResetAt: now.Add(-time.Minute), SeenAt: now.Add(-time.Minute)}); err != nil {
		t.Fatal(err)
	}

	e.s.agents.mu.Lock()
	runsBefore := len(e.s.agents.runs)
	e.s.agents.mu.Unlock()
	genBefore := e.s.agents.filesGen.Load()

	var liveWholeLoads atomic.Int32
	oldWhole := wholeLoad.Load()
	spy := func(l *providers.Loader, m model.Manifest) model.Snapshot {
		if m.ID == liveID {
			liveWholeLoads.Add(1)
		}
		return defaultWholeLoad(l, m)
	}
	wholeLoad.Store(&spy)
	t.Cleanup(func() { wholeLoad.Store(oldWhole) })

	agents, _ := e.s.digestAgents(digest.Window{From: now.Add(-time.Hour), To: now.Add(time.Minute)}, now)

	if liveWholeLoads.Load() != 0 {
		t.Fatalf("resident live run triggered %d extra wholeLoads during digestAgents", liveWholeLoads.Load())
	}
	e.s.agents.mu.Lock()
	runsAfter := len(e.s.agents.runs)
	_, histInHub := e.s.agents.runs[closedID]
	_, resetInHub := e.s.agents.runs[resetID]
	e.s.agents.mu.Unlock()
	if runsAfter != runsBefore || histInHub || resetInHub {
		t.Fatalf("digestAgents mutated hub runs: before=%d after=%d hist=%v reset=%v", runsBefore, runsAfter, histInHub, resetInHub)
	}
	if genAfter := e.s.agents.filesGen.Load(); genAfter != genBefore {
		t.Fatalf("digestAgents bumped filesGen from %d to %d", genBefore, genAfter)
	}

	// Verify live run receives zero phantom overlaps from closed historical run.
	liveViewAfter, err := e.s.agents.team(liveID, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(liveViewAfter.Overlaps) != 0 {
		t.Fatalf("phantom overlaps injected into live run: %+v", liveViewAfter.Overlaps)
	}

	// Verify parity of fields on the closed historical run and attention.json on reset run.
	byID := map[string]digest.Agent{}
	for _, a := range agents {
		byID[a.ID] = a
	}
	hist, ok := byID[closedID]
	if !ok {
		t.Fatalf("missing %s in digest agents: %+v", closedID, agents)
	}
	if !hist.Closed {
		t.Fatalf("hist.Closed = false, want true")
	}
	if !hist.HasPlan || hist.PlanDone != 1 || hist.PlanTotal != 2 {
		t.Fatalf("hist plan = (%v, %d/%d), want (true, 1/2)", hist.HasPlan, hist.PlanDone, hist.PlanTotal)
	}
	if hist.Files == nil || *hist.Files != 1 {
		t.Fatalf("hist.Files = %v, want 1", hist.Files)
	}
	if len(hist.Effects) != 1 || hist.Effects[0].What != "推送到远端" {
		t.Fatalf("hist.Effects = %+v, want git push effect", hist.Effects)
	}
	// Verify HandedTo clears Unread when teamForDigest is called directly.
	histManifest, err := store.Manifest(closedID)
	if err != nil {
		t.Fatal(err)
	}
	vHist, err := e.s.agents.teamForDigest(histManifest, now)
	if err != nil {
		t.Fatal(err)
	}
	if vHist.Unread {
		t.Fatalf("handed-off run should have Unread=false")
	}
	// Verify attention.json ResetAt turned the active historical run to Done.
	resetRow, ok := byID[resetID]
	if !ok || resetRow.State != digest.StateDone {
		t.Fatalf("reset run digest row = %+v (found=%v), want state=%s", resetRow, ok, digest.StateDone)
	}
}
