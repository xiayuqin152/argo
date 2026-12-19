package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/automation"
	"loom/internal/server"
	"loom/internal/workspace"
	"loom/internal/workspace/workspacetest"
)

func TestE2EAutomationSettingsAreOffAndFullyWired(t *testing.T) {
	t.Parallel()
	e := newE2E(t)
	e.startDaemon()
	e.token = strings.TrimSpace(mustLoomd(t, e, "token"))
	var state automation.Status
	if code := e.api("GET", "/api/automation/settings", nil, &state); code != 200 {
		t.Fatal(code)
	}
	if state.CrossReview || state.FailureFeedback {
		t.Fatal("automation must start disabled")
	}
	if state.Unavailable.CrossReview != "" || state.Unavailable.FailureFeedback != "" {
		t.Fatalf("integration gaps: %+v", state)
	}
	if code := e.api("PUT", "/api/automation/settings", map[string]bool{"failureFeedback": true}, &state); code != 200 || !state.FailureFeedback {
		t.Fatal(code)
	}
	if code := e.api("PUT", "/api/automation/settings", map[string]bool{"crossReview": true}, &state); code != 200 || !state.CrossReview {
		t.Fatal(code, state)
	}
	if code := e.api("PUT", "/api/automation/settings", map[string]bool{"failureFeedback": false}, &state); code != 200 {
		t.Fatal(code)
	}
	path := filepath.Join(e.base, "config", "loom", "automation.json")
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("settings not saved privately: %v %v", info, err)
	}
}

func mustLoomd(t *testing.T, e *e2e, args ...string) string {
	t.Helper()
	out, err := e.loomd(args...)
	if err != nil {
		t.Fatalf("argo %v: %v %s", args, err, out)
	}
	return out
}

func TestAutomationBranchOwnerRequiresUniqueExactCheckout(t *testing.T) {
	if isolate(t) {
		return
	}
	base := t.TempDir()
	t.Setenv("HOME", base)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(base, "cache"))
	t.Setenv("XDG_RUNTIME_DIR", filepath.Join(base, "runtime"))
	repo := filepath.Join(base, "repo")
	if err := os.Mkdir(repo, 0700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("git", "init", "-q", "-b", "feature", repo)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, out)
	}
	branch := automation.Branch{WS: "ws", Repo: repo, Name: "feature"}
	view := func(id, cwd string) server.AgentSnapshot {
		return server.AgentSnapshot{Manifest: model.Manifest{ID: id, WorkspaceID: "ws", CWD: cwd}, Snapshot: model.Snapshot{Agents: []model.Agent{{Status: model.Active}}}}
	}
	views := []server.AgentSnapshot{view("outside-nongit-agent", base), view("owner", repo)}
	if owner, err := ownerInSnapshots(context.Background(), repo, branch, views); err != nil || owner != "owner" {
		t.Fatalf("owner: %q %v", owner, err)
	}
	views = append(views, view("another", repo))
	if _, err := ownerInSnapshots(context.Background(), repo, branch, views); err == nil || !strings.Contains(err.Error(), "多个") {
		t.Fatal(err)
	}
	branch.Name = "wrong-branch"
	if _, err := ownerInSnapshots(context.Background(), repo, branch, views[:2]); err == nil {
		t.Fatal("wrong-branch owner selected")
	}
	branch.Name = "feature"
	views[1].Snapshot.Agents[0].Interrupted = true
	if _, err := ownerInSnapshots(context.Background(), repo, branch, views[:2]); err == nil {
		t.Fatal("interrupted owner selected")
	}
}

func TestAutomationSameNamedTagDoesNotShadowBranch(t *testing.T) {
	if isolate(t) {
		return
	}
	base := t.TempDir()
	base, _ = filepath.EvalSymlinks(base)
	t.Setenv("HOME", base)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(base, "cache"))
	t.Setenv("XDG_RUNTIME_DIR", filepath.Join(base, "runtime"))

	repo := filepath.Join(base, "repo")
	if err := os.Mkdir(repo, 0700); err != nil {
		t.Fatal(err)
	}
	gitRun := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		cmd.Env = append(os.Environ(),
			"GIT_CONFIG_GLOBAL=/dev/null",
			"GIT_CONFIG_NOSYSTEM=1",
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.invalid",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.invalid",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	gitRun("init", "-q", "-b", "v1")
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("hello\n"), 0644); err != nil {
		t.Fatal(err)
	}
	gitRun("add", "a.txt")
	gitRun("commit", "-q", "-m", "init")
	gitRun("tag", "v1")
	if short := gitRun("symbolic-ref", "--quiet", "--short", "HEAD"); short != "heads/v1" {
		t.Fatalf("precondition: symbolic-ref --short HEAD = %q, want heads/v1", short)
	}

	store := workspace.OpenAt(filepath.Join(base, "workspaces.json"))
	ws, err := workspacetest.Create(store, "auto-tag", []workspace.Root{{Path: repo, Name: "repo", Kind: "repo"}})
	if err != nil {
		t.Fatal(err)
	}
	f := &features{}
	f.srv.Store(&server.Server{WS: store})
	ctx := context.Background()

	got, err := f.branchAt(ctx, ws.ID, repo, "v1")
	if err != nil {
		t.Fatalf("branchAt with same-named tag: %v", err)
	}
	if got != (automation.Branch{WS: ws.ID, Repo: repo, Name: "v1"}) {
		t.Fatalf("branchAt = %+v, want Name=v1", got)
	}
	gotEmptyWant, err := f.branchAt(ctx, ws.ID, repo, "")
	if err != nil || gotEmptyWant.Name != "v1" {
		t.Fatalf("branchAt(want=\"\") = %+v err=%v, want Name=v1", gotEmptyWant, err)
	}
	if _, err := f.branchAt(ctx, ws.ID, repo, "other"); err == nil || !strings.Contains(err.Error(), "当前分支 v1 与失败来源分支 other 不一致") {
		t.Fatalf("branchAt mismatch err = %v", err)
	}

	views := []server.AgentSnapshot{{
		Manifest: model.Manifest{ID: "owner-v1", WorkspaceID: ws.ID, CWD: repo},
		Snapshot: model.Snapshot{Agents: []model.Agent{{Status: model.Active}}},
	}}
	if owner, err := ownerInSnapshots(ctx, repo, got, views); err != nil || owner != "owner-v1" {
		t.Fatalf("ownerInSnapshots on branch v1 with tag v1 = (%q, %v), want owner-v1", owner, err)
	}

	// Slash branch with same-named tag.
	gitRun("checkout", "-q", "-b", "release/v1")
	gitRun("tag", "release/v1")
	gotSlash, err := f.branchAt(ctx, ws.ID, repo, "release/v1")
	if err != nil || gotSlash.Name != "release/v1" {
		t.Fatalf("branchAt(release/v1) = %+v err=%v", gotSlash, err)
	}
	if owner, err := ownerInSnapshots(ctx, repo, gotSlash, views); err != nil || owner != "owner-v1" {
		t.Fatalf("ownerInSnapshots(release/v1) = (%q, %v), want owner-v1", owner, err)
	}

	// Literal branch named "heads/v1" retains its exact name.
	gitRun("checkout", "-q", "-b", "heads/v1")
	gotHeads, err := f.branchAt(ctx, ws.ID, repo, "heads/v1")
	if err != nil || gotHeads.Name != "heads/v1" {
		t.Fatalf("branchAt(heads/v1) = %+v err=%v", gotHeads, err)
	}

	// Detached HEAD and non-branch symbolic ref must fail in both branchAt and ownerInSnapshots.
	gitRun("checkout", "-q", "--detach", "HEAD")
	if _, err := f.branchAt(ctx, ws.ID, repo, ""); err == nil {
		t.Fatal("branchAt succeeded on detached HEAD")
	}
	if _, err := ownerInSnapshots(ctx, repo, got, views); err == nil {
		t.Fatal("ownerInSnapshots succeeded on detached HEAD")
	}
	gitRun("symbolic-ref", "HEAD", "refs/tags/v1")
	if _, err := f.branchAt(ctx, ws.ID, repo, ""); err == nil || !strings.Contains(err.Error(), "未检出本地分支") {
		t.Fatalf("branchAt(refs/tags/v1) err = %v, want non-branch ref error", err)
	}
	if _, err := ownerInSnapshots(ctx, repo, automation.Branch{WS: ws.ID, Repo: repo, Name: "refs/tags/v1"}, views); err == nil || !strings.Contains(err.Error(), "未检出本地分支") {
		t.Fatalf("ownerInSnapshots(refs/tags/v1) err = %v, want non-branch ref error", err)
	}
}

// Regression for automation-owner-aborts-on-unrelated-agent-missing-cwd:
// An unrelated live agent whose worktree/CWD was deleted (or is empty, ENOTDIR,
// or non-worktree .git dir) must not abort owner lookup for the active branch,
// while ambiguity ("多个") and real context/permission errors remain fail-closed.
func TestAutomationOwnerSkipsMissingOrNonWorktreeUnrelatedAgentCWD(t *testing.T) {
	if isolate(t) {
		return
	}
	base := t.TempDir()
	base, _ = filepath.EvalSymlinks(base)
	repo := filepath.Join(base, "repo")
	if err := os.Mkdir(repo, 0700); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "init", "-q", "-b", "feat/live", repo).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, out)
	}
	regularFile := filepath.Join(base, "not-a-dir")
	if err := os.WriteFile(regularFile, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	branch := automation.Branch{WS: "ws", Repo: repo, Name: "feat/live"}
	view := func(id, cwd string) server.AgentSnapshot {
		return server.AgentSnapshot{
			Manifest: model.Manifest{ID: id, WorkspaceID: "ws", CWD: cwd},
			Snapshot: model.Snapshot{Agents: []model.Agent{{Status: model.Active}}},
		}
	}

	deletedBefore := filepath.Join(base, "wt-deleted-before")
	deletedAfter := filepath.Join(base, "wt-deleted-after")
	views := []server.AgentSnapshot{
		view("stale-before", deletedBefore),
		view("empty-cwd", ""),
		view("enotdir-cwd", filepath.Join(regularFile, "child")),
		view("dotgit-cwd", filepath.Join(repo, ".git")),
		view("live-owner", repo),
		view("stale-after", deletedAfter),
	}
	owner, err := ownerInSnapshots(context.Background(), repo, branch, views)
	if err != nil || owner != "live-owner" {
		t.Fatalf("ownerInSnapshots with deleted/non-worktree unrelated agents = (%q, %v), want (live-owner, nil)", owner, err)
	}

	// Ambiguity check stays fail-closed even alongside deleted unrelated agents.
	ambigViews := append(views, view("second-owner", repo))
	if _, err := ownerInSnapshots(context.Background(), repo, branch, ambigViews); err == nil || !strings.Contains(err.Error(), "多个") {
		t.Fatalf("expected ambiguity error, got %v", err)
	}

	// Canceled context must fail closed rather than reporting "no online owner".
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := ownerInSnapshots(canceledCtx, repo, branch, []server.AgentSnapshot{view("live-owner", repo)}); err == nil || strings.Contains(err.Error(), "没有在线的负责 Agent") {
		t.Fatalf("canceled context should fail closed, got %v", err)
	}

	// Permission error on an existing unreadable parent dir must fail closed (when not running as root).
	if os.Geteuid() != 0 {
		noPerm := filepath.Join(base, "no-perm")
		if err := os.Mkdir(noPerm, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(noPerm, 0000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(noPerm, 0700) })
		permViews := []server.AgentSnapshot{view("unreadable", filepath.Join(noPerm, "sub")), view("live-owner", repo)}
		if _, err := ownerInSnapshots(context.Background(), repo, branch, permViews); err == nil {
			t.Fatal("permission error on CWD must fail closed, not be swallowed")
		}
	}
}

type stubReviewChanges struct{ cs automation.ChangeSet }

func (s stubReviewChanges) Changes(context.Context, automation.AgentEvent) (automation.ChangeSet, error) {
	return s.cs, nil
}

type stubReviewer struct {
	reqs []automation.ReviewRequest
}

func (r *stubReviewer) Review(_ context.Context, req automation.ReviewRequest) (automation.ReviewResult, error) {
	r.reqs = append(r.reqs, req)
	return automation.ReviewResult{TaskID: "rev-1", Findings: []automation.Finding{}}, nil
}

type stubNotes struct{}

func (stubNotes) CreateFinding(context.Context, automation.FindingNote) (string, error) {
	return "note-1", nil
}

type stubDelivery struct{ delivered []string }

func (d *stubDelivery) Deliver(_ context.Context, run, _ string, _ automation.Origin) error {
	d.delivered = append(d.delivered, run)
	return nil
}

type stubRolesWithReviewer struct{ taskRoles }

func (stubRolesWithReviewer) Reviewer(context.Context) (automation.Role, error) {
	return automation.Role{Name: "reviewer", CLI: "codex", ReadOnly: true}, nil
}

type stubAgentSource struct{}

func (stubAgentSource) SubscribeAgents(ctx context.Context) (<-chan automation.AgentEvent, error) {
	ch := make(chan automation.AgentEvent)
	go func() {
		<-ctx.Done()
		close(ch)
	}()
	return ch, nil
}

// Regression for automation-foragent-exact-run-breaks-resumed-teams:
// taskRoles.ForAgent must recognize team membership across resumed Lead runs
// (explicit TeamID and historical session resume) so pre-resume tasks and their
// send/--again continuations complete automated cross-review without error
// notices, while rejecting standalone tasks, empty runs, forks, foreign
// workspaces/engines, and corrupt bindings.
func TestTaskRolesForAgentResumedTeamsAndHandleAgent(t *testing.T) {
	if isolate(t) {
		return
	}
	base := t.TempDir()
	t.Setenv("HOME", base)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(base, "cache"))
	t.Setenv("XDG_RUNTIME_DIR", filepath.Join(base, "runtime"))

	nativeA := filepath.Join(base, "native-a")
	if err := os.MkdirAll(nativeA, 0700); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	runA := model.Manifest{
		ID: "run-a", WorkspaceID: "ws-a", Created: now.Add(-2 * time.Hour),
		Profile: model.Profile{Engine: "claude", Command: "claude"}, NativeHome: nativeA,
		RootSessionID: "sess-a", Transcript: filepath.Join(nativeA, "sess-a.jsonl"),
	}
	runBExplicit := model.Manifest{
		ID: "run-b-explicit", WorkspaceID: "ws-a", Created: now.Add(-time.Hour),
		Profile: model.Profile{Engine: "claude", Command: "claude"}, NativeHome: nativeA,
		Resume: true, TeamID: runA.ID,
		RootSessionID: "sess-a", Transcript: filepath.Join(nativeA, "sess-a.jsonl"),
	}
	runCHist := model.Manifest{
		ID: "run-c-hist", WorkspaceID: "ws-a", Created: now.Add(-30 * time.Minute),
		Profile: model.Profile{Engine: "claude", Command: "claude"}, NativeHome: nativeA,
		Resume: true,
		RootSessionID: "sess-a", Transcript: filepath.Join(nativeA, "sess-a.jsonl"),
	}
	runFork := model.Manifest{
		ID: "run-fork", WorkspaceID: "ws-a", Created: now,
		Profile: model.Profile{Engine: "claude", Command: "claude"}, NativeHome: nativeA,
		Resume: false,
		RootSessionID: "sess-a", Transcript: filepath.Join(nativeA, "sess-a.jsonl"),
	}
	runOtherWS := model.Manifest{
		ID: "run-other-ws", WorkspaceID: "ws-b", Created: now,
		Profile: model.Profile{Engine: "claude", Command: "claude"}, NativeHome: nativeA,
		Resume: true, TeamID: runA.ID,
		RootSessionID: "sess-a", Transcript: filepath.Join(nativeA, "sess-a.jsonl"),
	}
	runOtherEng := model.Manifest{
		ID: "run-other-eng", WorkspaceID: "ws-a", Created: now,
		Profile: model.Profile{Engine: "codex", Command: "codex"}, NativeHome: nativeA,
		Resume: true, TeamID: runA.ID,
		RootSessionID: "sess-a", Transcript: filepath.Join(nativeA, "sess-a.jsonl"),
	}
	runCorrupt := model.Manifest{
		ID: "run-corrupt", WorkspaceID: "ws-a", Created: now,
		Profile: model.Profile{Engine: "claude", Command: "claude"}, NativeHome: nativeA,
		Resume: true, TeamID: runA.ID,
	}
	for _, m := range []model.Manifest{runA, runBExplicit, runCHist, runFork, runOtherWS, runOtherEng, runCorrupt} {
		if err := store.Create(m); err != nil {
			t.Fatal(err)
		}
	}
	// Corrupt binding.json on runCorrupt so TeamRuns fails closed for it.
	corruptDir, err := store.Dir(runCorrupt.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(corruptDir, "binding.json"), []byte("{not json"), 0600); err != nil {
		t.Fatal(err)
	}

	tasksDir, err := providers.TasksDir()
	if err != nil {
		t.Fatal(err)
	}
	writeTask := func(m providers.TaskMeta) {
		t.Helper()
		dir := filepath.Join(tasksDir, m.ID)
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(struct {
			Version int `json:"version"`
			providers.TaskMeta
		}{Version: 2, TaskMeta: m})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "meta.json"), raw, 0600); err != nil {
			t.Fatal(err)
		}
	}
	writeTask(providers.TaskMeta{ID: "t-coder", Run: runA.ID, Role: "coder", CLI: "claude", Engine: "claude", Autonomy: providers.AutonomyFull, Status: providers.TaskDone})
	writeTask(providers.TaskMeta{ID: "t-cont", Prev: "t-coder", Run: runA.ID, Role: "coder", CLI: "claude", Engine: "claude", Autonomy: providers.AutonomyFull, Status: providers.TaskDone})
	writeTask(providers.TaskMeta{ID: "t-scout", Run: runA.ID, Role: "scout", CLI: "claude", Engine: "claude", Autonomy: providers.AutonomyReadonly, Status: providers.TaskDone})
	writeTask(providers.TaskMeta{ID: "t-standalone", Run: "", Role: "coder", CLI: "claude", Engine: "claude", Autonomy: providers.AutonomyFull, Status: providers.TaskDone})
	writeTask(providers.TaskMeta{ID: "t-fork", Run: runFork.ID, Role: "coder", CLI: "claude", Engine: "claude", Autonomy: providers.AutonomyFull, Status: providers.TaskDone})
	writeTask(providers.TaskMeta{ID: "t-other-ws", Run: runOtherWS.ID, Role: "coder", CLI: "claude", Engine: "claude", Autonomy: providers.AutonomyFull, Status: providers.TaskDone})
	writeTask(providers.TaskMeta{ID: "t-other-eng", Run: runOtherEng.ID, Role: "coder", CLI: "codex", Engine: "codex", Autonomy: providers.AutonomyFull, Status: providers.TaskDone})

	ctx := context.Background()
	roles := taskRoles{}

	// Native terminal member returns empty role, nil err.
	if r, err := roles.ForAgent(ctx, runBExplicit.ID, "lead"); err != nil || r != (automation.Role{}) {
		t.Fatalf("non-task member: (%+v, %v)", r, err)
	}
	// Exact match (fast path), explicit resume, continued round, non-coder, and historical resume succeed.
	for _, tc := range []struct {
		run, member, wantName string
		wantRO                bool
	}{
		{runA.ID, "task:t-coder", "coder", false},
		{runBExplicit.ID, "task:t-coder", "coder", false},
		{runBExplicit.ID, "task:t-cont", "coder", false},
		{runBExplicit.ID, "task:t-scout", "scout", true},
		{runCHist.ID, "task:t-coder", "coder", false},
	} {
		got, err := roles.ForAgent(ctx, tc.run, tc.member)
		if err != nil || got.Name != tc.wantName || got.ReadOnly != tc.wantRO {
			t.Fatalf("ForAgent(%q, %q) = (%+v, %v), want name=%q ro=%v", tc.run, tc.member, got, err, tc.wantName, tc.wantRO)
		}
	}
	// Standalone, empty run, fork, foreign workspace, foreign engine, and corrupt binding are rejected.
	for _, tc := range []struct{ run, member string }{
		{"", "task:t-standalone"},
		{"", "task:t-coder"},
		{runBExplicit.ID, "task:t-standalone"},
		{runBExplicit.ID, "task:t-fork"},
		{runBExplicit.ID, "task:t-other-ws"},
		{runBExplicit.ID, "task:t-other-eng"},
		{runCorrupt.ID, "task:t-coder"},
	} {
		if got, err := roles.ForAgent(ctx, tc.run, tc.member); err == nil {
			t.Fatalf("ForAgent(%q, %q) unexpectedly succeeded: %+v", tc.run, tc.member, got)
		}
	}
	// Cancelled context fails closed on cross-run team lookup.
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := roles.ForAgent(canceled, runBExplicit.ID, "task:t-coder"); !errors.Is(err, context.Canceled) {
		t.Fatalf("ForAgent with canceled ctx got %v, want context.Canceled", err)
	}

	// End-to-end HandleAgent on resumed Lead runBExplicit:
	// pre-resume continued coder task succeeds cross-review targeting runBExplicit,
	// and pre-resume non-coder task with file edits emits zero errors/notices.
	rev := &stubReviewer{}
	del := &stubDelivery{}
	svc, err := automation.New(automation.Options{
		Agents: stubAgentSource{},
		Roles:  stubRolesWithReviewer{},
		Changes: stubReviewChanges{cs: automation.ChangeSet{
			Repo: base, Branch: "feat/x", Base: "abc", Revision: "def",
			Patch: "+hello\n", Paths: []string{"main.go"},
		}},
		Reviewer: rev,
		Notes:    stubNotes{},
		Delivery: del,
	})
	if err != nil {
		t.Fatal(err)
	}
	svc.Start()
	t.Cleanup(svc.Close)
	on := true
	if _, err := svc.UpdateSettings(automation.SettingsPatch{CrossReview: &on}); err != nil {
		t.Fatal(err)
	}
	// Non-coder task from runA completing under resumed runBExplicit must not emit errors.
	if err := svc.HandleAgent(ctx, automation.AgentEvent{
		Run: runBExplicit.ID, Member: "task:t-scout", Chain: "task:t-scout",
		WS: "ws-a", CWD: base, CLI: "claude", Status: "done",
		At: now, Started: now.Add(-time.Minute), Paths: []string{"notes.md"},
	}); err != nil {
		t.Fatalf("HandleAgent(non-coder) returned error: %v", err)
	}
	if len(rev.reqs) != 0 {
		t.Fatalf("non-coder triggered review: %+v", rev.reqs)
	}
	if notices := svc.Status().Notices; len(notices) != 0 {
		t.Fatalf("non-coder emitted error notices: %+v", notices)
	}
	// Continued coder task from runA completing under resumed runBExplicit triggers review targeting runBExplicit.
	if err := svc.HandleAgent(ctx, automation.AgentEvent{
		Run: runBExplicit.ID, Member: "task:t-cont", Chain: "task:t-coder",
		WS: "ws-a", CWD: base, CLI: "claude", Status: "done",
		At: now.Add(time.Second), Started: now.Add(-time.Minute), Paths: []string{"main.go"},
	}); err != nil {
		t.Fatalf("HandleAgent(resumed coder) returned error: %v", err)
	}
	if len(rev.reqs) != 1 || rev.reqs[0].Agent.Run != runBExplicit.ID {
		t.Fatalf("expected 1 review targeting resumed run %s, got %+v", runBExplicit.ID, rev.reqs)
	}
	notices := svc.Status().Notices
	if len(notices) != 1 || notices[0].Level != "info" || notices[0].Kind != "review" {
		t.Fatalf("resumed team cross-review notices = %+v, want single info review notice", notices)
	}
}
