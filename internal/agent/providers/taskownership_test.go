package providers

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
)

func TestRuntimeWrapperProcessCache(t *testing.T) {
	taskTestEnvironment(t)
	m := model.Manifest{
		Version: 2,
		ID:      store.NewID(),
		Created: time.Now().UTC(),
		CWD:     t.TempDir(),
		Profile: model.Profile{Name: "codex", Engine: "codex", Command: "codex"},
	}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	dir, err := store.Dir(m.ID)
	if err != nil {
		t.Fatal(err)
	}
	rtPath := filepath.Join(dir, "runtime.json")

	// Missing runtime.json returns ErrNotExist and is not cached.
	if _, err := readWrapperProcessCached(m.ID); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing runtime.json: got err=%v, want ErrNotExist", err)
	}

	selfStart := ProcessStart(os.Getpid())
	if selfStart == "" {
		t.Skip("no process start identity available")
	}
	rt := model.Runtime{PID: os.Getpid(), ProcessStart: selfStart, Started: time.Now().UTC()}
	if err := store.Write(m.ID, "runtime.json", rt); err != nil {
		t.Fatal(err)
	}
	got, err := readWrapperProcessCached(m.ID)
	if err != nil || got.PID != rt.PID || got.ProcessStart != rt.ProcessStart || got.Exited || !got.alive() {
		t.Fatalf("first read: %+v err=%v", got, err)
	}
	wrapperProcessCache.Lock()
	_, cached := wrapperProcessCache.byPath[rtPath]
	wrapperProcessCache.Unlock()
	if !cached {
		t.Fatal("expected runtime.json to be cached after successful read")
	}

	// Second read hits cache with identical value.
	got2, err := readWrapperProcessCached(m.ID)
	if err != nil || got2 != got {
		t.Fatalf("cached read: %+v err=%v, want %+v", got2, err, got)
	}

	// Atomic overwrite updates cache entry cleanly.
	now := time.Now().UTC()
	rt.Exited = &now
	if err := store.Write(m.ID, "runtime.json", rt); err != nil {
		t.Fatal(err)
	}
	got3, err := readWrapperProcessCached(m.ID)
	if err != nil || !got3.Exited || got3.alive() {
		t.Fatalf("after exit write: %+v err=%v", got3, err)
	}

	// Corrupt runtime.json evicts stale cache entry and preserves *store.CorruptError.
	if err := os.WriteFile(rtPath, []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	var corrupt *store.CorruptError
	if _, err := readWrapperProcessCached(m.ID); !errors.As(err, &corrupt) {
		t.Fatalf("corrupt runtime.json: got err=%v, want *store.CorruptError", err)
	}
	wrapperProcessCache.Lock()
	_, cached = wrapperProcessCache.byPath[rtPath]
	wrapperProcessCache.Unlock()
	if cached {
		t.Fatal("corrupt runtime.json must not remain cached")
	}

	// Non-regular file (directory) evicts cache and preserves *store.CorruptError.
	if err := os.Remove(rtPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(rtPath, 0o700); err != nil {
		t.Fatal(err)
	}
	corrupt = nil
	if _, err := readWrapperProcessCached(m.ID); !errors.As(err, &corrupt) {
		t.Fatalf("directory runtime.json: got err=%v, want *store.CorruptError", err)
	}

	// Removal returns ErrNotExist.
	if err := os.Remove(rtPath); err != nil {
		t.Fatal(err)
	}
	if _, err := readWrapperProcessCached(m.ID); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("removed runtime.json: got err=%v, want ErrNotExist", err)
	}
}

func TestOwnershipCheckTaskSessionBusySkipsUnrelated(t *testing.T) {
	taskTestEnvironment(t)
	homeA := filepath.Join(t.TempDir(), "home-a")
	homeB := filepath.Join(t.TempDir(), "home-b")
	if err := os.MkdirAll(homeA, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(homeB, 0o700); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Add(-time.Minute)

	// Dead-PID tasks that would be reconciled to ended if RefreshTask ran on them.
	otherEngine := TaskMeta{
		ID:         "task-other-engine",
		Engine:     "claude",
		Status:     TaskRunning,
		NativeHome: homeA,
		SessionID:  "sess-target",
		Created:    now,
		PID:        999999,
		RunnerPID:  999999,
	}
	otherSession := TaskMeta{
		ID:         "task-other-session",
		Engine:     "codex",
		Status:     TaskRunning,
		NativeHome: homeA,
		SessionID:  "sess-other",
		Created:    now,
		PID:        999999,
		RunnerPID:  999999,
	}
	otherHome := TaskMeta{
		ID:         "task-other-home",
		Engine:     "codex",
		Status:     TaskRunning,
		NativeHome: homeB,
		SessionID:  "sess-target",
		Created:    now,
		PID:        999999,
		RunnerPID:  999999,
	}
	// Empty SessionID on matching engine+home must NOT be skipped so starting
	// Codex tasks are still refreshed.
	startingEmpty := TaskMeta{
		ID:         "task-starting-empty",
		Engine:     "codex",
		Status:     TaskRunning,
		NativeHome: homeA,
		SessionID:  "",
		Created:    now,
		PID:        999999,
		RunnerPID:  999999,
	}
	for _, meta := range []TaskMeta{otherEngine, otherSession, otherHome, startingEmpty} {
		if err := os.MkdirAll(mustTaskDir(t, meta.ID), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := writeTask(meta); err != nil {
			t.Fatal(err)
		}
	}

	if err := CheckTaskSessionBusy("codex", homeA, "sess-target"); err != nil {
		t.Fatalf("unexpected busy error: %v", err)
	}

	// Unrelated tasks were skipped and not reconciled by RefreshTask.
	for _, id := range []string{otherEngine.ID, otherSession.ID, otherHome.ID} {
		got, err := ReadTask(id)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != TaskRunning {
			t.Fatalf("unrelated task %s was unexpectedly refreshed to status %s", id, got.Status)
		}
	}
	// Starting task with empty SessionID on same engine+home WAS refreshed.
	gotEmpty, err := ReadTask(startingEmpty.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !gotEmpty.Ended() {
		t.Fatalf("expected empty-session matching task to be refreshed and reconciled, got status=%s", gotEmpty.Status)
	}

	// Queued task holding target session still triggers ErrTaskSessionBusy.
	queued := TaskMeta{
		ID:         "task-queued-match",
		Engine:     "codex",
		Status:     TaskQueued,
		NativeHome: homeA,
		SessionID:  "sess-target",
		Created:    now,
	}
	if err := os.MkdirAll(mustTaskDir(t, queued.ID), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writeTask(queued); err != nil {
		t.Fatal(err)
	}
	if err := CheckTaskSessionBusy("codex", homeA, "sess-target"); !errors.Is(err, ErrTaskSessionBusy) {
		t.Fatalf("queued matching task: got err=%v, want ErrTaskSessionBusy", err)
	}
}

func TestOwnershipCheckInteractiveWritersAndLiveWritersIn(t *testing.T) {
	taskTestEnvironment(t)
	selfStart := ProcessStart(os.Getpid())
	if selfStart == "" {
		t.Skip("no process start identity available")
	}
	base := t.TempDir()
	realRepo := filepath.Join(base, "real-repo")
	if err := os.MkdirAll(realRepo, 0o700); err != nil {
		t.Fatal(err)
	}
	linkRepo := filepath.Join(base, "link-repo")
	if err := os.Symlink(realRepo, linkRepo); err != nil {
		t.Fatal(err)
	}
	resolvedRepo, err := filepath.EvalSymlinks(realRepo)
	if err != nil {
		t.Fatal(err)
	}

	// Two runs sharing the same symlinked CWD: one live, one exited.
	live := model.Manifest{
		Version: 2,
		ID:      store.NewID(),
		Title:   "LiveAgent",
		Created: time.Now().UTC(),
		CWD:     linkRepo,
		Profile: model.Profile{Name: "codex", Engine: "codex", Command: "codex"},
	}
	exited := model.Manifest{
		Version: 2,
		ID:      store.NewID(),
		Title:   "DoneAgent",
		Created: time.Now().UTC().Add(-time.Hour),
		CWD:     linkRepo,
		Profile: model.Profile{Name: "codex", Engine: "codex", Command: "codex"},
	}
	for _, m := range []model.Manifest{live, exited} {
		if err := store.Create(m); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.Write(live.ID, "runtime.json", model.Runtime{PID: os.Getpid(), ProcessStart: selfStart, Started: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	doneAt := time.Now().UTC()
	if err := store.Write(exited.ID, "runtime.json", model.Runtime{PID: os.Getpid(), ProcessStart: selfStart, Started: doneAt, Exited: &doneAt}); err != nil {
		t.Fatal(err)
	}

	// checkInteractiveWriters with empty next.Run catches the live writer.
	if err := checkInteractiveWriters(TaskMeta{WriteRoot: resolvedRepo}); !errors.Is(err, ErrInteractiveWriter) || !strings.Contains(err.Error(), live.ID) {
		t.Fatalf("expected ErrInteractiveWriter naming %s, got: %v", live.ID, err)
	}
	// Exact-run exemption passes.
	if err := checkInteractiveWriters(TaskMeta{WriteRoot: resolvedRepo, Run: live.ID}); err != nil {
		t.Fatalf("exact-run exemption failed: %v", err)
	}

	// LiveWritersIn shares symlink resolution across runs and tasks.
	activeTask := TaskMeta{
		ID:           "task-live-writer",
		Name:         "LiveTask",
		Engine:       "codex",
		Status:       TaskRunning,
		Workdir:      linkRepo,
		Created:      time.Now().UTC(),
		PID:          os.Getpid(),
		ProcessStart: selfStart,
	}
	if err := os.MkdirAll(mustTaskDir(t, activeTask.ID), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writeTask(activeTask); err != nil {
		t.Fatal(err)
	}
	writers, err := LiveWritersIn(linkRepo)
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(writers, "|")
	if !strings.Contains(joined, live.ID) || !strings.Contains(joined, "LiveTask") || strings.Contains(joined, exited.ID) {
		t.Fatalf("unexpected LiveWritersIn: %v", writers)
	}
}

func TestTaskLimitsCacheCoarseClockSafety(t *testing.T) {
	taskTestEnvironment(t)
	cfgPath, err := ConfigPath()
	if err != nil {
		t.Fatal(err)
	}

	// Back-to-back equal-length in-place writes within a single coarse clock
	// jiffy must never return stale values.
	for i := 0; i < 20; i++ {
		want := 0.5
		body := `{"tasks":{"maxCPU":0.5}}`
		if i%2 == 1 {
			want = 0.8
			body = `{"tasks":{"maxCPU":0.8}}`
		}
		writeTaskConfig(t, body)
		got, err := LoadTaskLimits()
		if err != nil || got.MaxCPU != want {
			t.Fatalf("iter %d: got MaxCPU=%v err=%v, want %v", i, got.MaxCPU, err, want)
		}
	}

	// Once mtime and ctime are older than taskLimitsStatStableAge, LoadTaskLimits
	// caches the parsed limits and clones Per on every return.
	writeTaskConfig(t, `{"tasks":{"limit":7,"limits":{"codex":3}}}`)
	time.Sleep(taskLimitsStatStableAge + 25*time.Millisecond)
	l1, err := LoadTaskLimits()
	if err != nil || l1.Total != 7 || l1.Per["codex"] != 3 {
		t.Fatalf("first stable load: %+v err=%v", l1, err)
	}
	taskLimitsCache.Lock()
	_, cached := taskLimitsCache.byPath[cfgPath]
	taskLimitsCache.Unlock()
	if !cached {
		t.Fatal("expected config.json to be cached after stable age")
	}
	// Mutate returned Per map and verify cached entry is isolated.
	l1.Per["codex"] = 999
	l1.Per["injected"] = 1
	l2, err := LoadTaskLimits()
	if err != nil || l2.Total != 7 || l2.Per["codex"] != 3 || l2.Per["injected"] != 0 {
		t.Fatalf("cached clone isolation broken: %+v err=%v", l2, err)
	}

	// Rewriting in place updates ctime (< 100ms) and immediately invalidates cache.
	writeTaskConfig(t, `{"tasks":{"limit":9,"limits":{"codex":4}}}`)
	l3, err := LoadTaskLimits()
	if err != nil || l3.Total != 9 || l3.Per["codex"] != 4 {
		t.Fatalf("after rewrite: %+v err=%v", l3, err)
	}

	// Empty Per map stays non-nil on cached hit.
	writeTaskConfig(t, `{"tasks":{"limit":5}}`)
	time.Sleep(taskLimitsStatStableAge + 25*time.Millisecond)
	if _, err := LoadTaskLimits(); err != nil {
		t.Fatal(err)
	}
	l4, err := LoadTaskLimits()
	if err != nil || l4.Total != 5 || l4.Per == nil {
		t.Fatalf("cached empty Per must be non-nil: %+v err=%v", l4, err)
	}

	// Removing config.json evicts cache and returns defaults.
	if err := os.Remove(cfgPath); err != nil {
		t.Fatal(err)
	}
	l5, err := LoadTaskLimits()
	if err != nil || l5.Total != defaultTaskLimit {
		t.Fatalf("after remove: %+v err=%v", l5, err)
	}
	taskLimitsCache.Lock()
	_, cached = taskLimitsCache.byPath[cfgPath]
	taskLimitsCache.Unlock()
	if cached {
		t.Fatal("expected removed config.json to be evicted from cache")
	}
}

func TestTaskMetadataCtime(t *testing.T) {
	t.Parallel()
	p := filepath.Join(t.TempDir(), "probe.json")
	before := time.Now().Add(-2 * time.Second)
	if err := os.WriteFile(p, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	ct := taskMetaCtime(info)
	if ct.IsZero() || ct.Before(before) || ct.After(time.Now().Add(2*time.Second)) {
		t.Fatalf("unexpected taskMetaCtime: %v", ct)
	}
}

func TestCheckInteractiveWritersRespectsAddDirsAndParentExemption(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	wsRoot := t.TempDir()
	if real, err := filepath.EvalSymlinks(wsRoot); err == nil {
		wsRoot = real
	}
	initRepo := func(dir string) string {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		gitFixture(t, dir, "init", "-q")
		gitFixture(t, dir, "config", "user.email", "test@example.invalid")
		gitFixture(t, dir, "config", "user.name", "Test")
		if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("x\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		gitFixture(t, dir, "add", "a.txt")
		gitFixture(t, dir, "commit", "-qm", "init")
		return dir
	}
	repoA := initRepo(filepath.Join(wsRoot, "repoA"))
	repoB := initRepo(filepath.Join(wsRoot, "repoB"))
	repoAPkg := filepath.Join(repoA, "pkg")
	if err := os.MkdirAll(repoAPkg, 0o700); err != nil {
		t.Fatal(err)
	}
	nestedWT := filepath.Join(repoA, ".worktrees", "wt1")
	gitFixture(t, repoA, "worktree", "add", "-q", "-b", "feat/nested", nestedWT)

	selfPID := os.Getpid()
	selfStart := ProcessStart(selfPID)
	mkLiveAgent := func(id, title, cwd string) model.Manifest {
		m := model.Manifest{
			Version: 2, ID: id, Title: title, Created: time.Now().UTC(), CWD: cwd,
			Profile: model.Profile{Name: "codex", Engine: "codex", Command: "codex"},
		}
		if err := store.Create(m); err != nil {
			t.Fatal(err)
		}
		if err := store.Write(m.ID, "runtime.json", model.Runtime{PID: selfPID, ProcessStart: selfStart, Started: time.Now().UTC()}); err != nil {
			t.Fatal(err)
		}
		return m
	}

	// 1. Live Agent in repoA blocks writer in repoB with --add-dir repoA,
	// --add-dir repoA/pkg (same checkout), or --add-dir wsRoot (parent), and
	// reports the matched checkout/add-dir rather than only WriteRoot.
	agentA := mkLiveAgent("agent-a", "AgentA", repoA)
	for _, tc := range []struct {
		name       string
		addDir     string
		wantTarget string
	}{
		{"exact-add-dir", repoA, repoA},
		{"subdir-add-dir", repoAPkg, repoA},
		{"parent-add-dir", wsRoot, wsRoot},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := checkInteractiveWriters(TaskMeta{WriteRoot: repoB, Autonomy: AutonomyShell, AddDirs: []string{tc.addDir}})
			if !errors.Is(err, ErrInteractiveWriter) {
				t.Fatalf("expected ErrInteractiveWriter, got %v", err)
			}
			if !strings.Contains(err.Error(), agentA.ID) || !strings.Contains(err.Error(), "--force-shared") || !strings.Contains(err.Error(), tc.wantTarget) {
				t.Fatalf("unexpected error text: %v", err)
			}
			if strings.Contains(err.Error(), repoB) {
				t.Fatalf("error misreported WriteRoot %s instead of matched add-dir %s: %v", repoB, tc.wantTarget, err)
			}
		})
	}

	// Readonly task (WriteRoot == "") with --add-dir repoA remains exempt.
	if err := checkInteractiveWriters(TaskMeta{WriteRoot: "", Autonomy: AutonomyReadonly, AddDirs: []string{repoA}}); err != nil {
		t.Fatalf("readonly --add-dir falsely blocked: %v", err)
	}
	// Exact-run exemption works across both WriteRoot and AddDirs without double-counting.
	if err := checkInteractiveWriters(TaskMeta{WriteRoot: repoA, Run: agentA.ID, Autonomy: AutonomyFull, AddDirs: []string{repoA}}); err != nil {
		t.Fatalf("exact-run exemption failed: %v", err)
	}

	// Remove agentA runtime so we can test non-blocking exemptions cleanly.
	ended := time.Now().UTC()
	if err := store.Write(agentA.ID, "runtime.json", model.Runtime{PID: selfPID, ProcessStart: selfStart, Started: ended, Exited: &ended}); err != nil {
		t.Fatal(err)
	}

	// 2. Parent-directory Agent in non-git wsRoot MUST remain exempt for --add-dir wsRoot/repoA.
	parentAgent := mkLiveAgent("agent-parent", "ParentAgent", wsRoot)
	if err := checkInteractiveWriters(TaskMeta{WriteRoot: repoB, Autonomy: AutonomyShell, AddDirs: []string{repoA}}); err != nil {
		t.Fatalf("parent-directory Agent falsely blocked --add-dir %s: %v", repoA, err)
	}
	if err := store.Write(parentAgent.ID, "runtime.json", model.Runtime{PID: selfPID, ProcessStart: selfStart, Started: ended, Exited: &ended}); err != nil {
		t.Fatal(err)
	}

	// 3. Nested worktree Agent in repoA/.worktrees/wt1 MUST NOT be falsely blocked by --add-dir repoA/pkg.
	nestedAgent := mkLiveAgent("agent-nested", "NestedAgent", nestedWT)
	if err := checkInteractiveWriters(TaskMeta{WriteRoot: repoB, Autonomy: AutonomyShell, AddDirs: []string{repoAPkg}}); err != nil {
		t.Fatalf("nested worktree Agent falsely blocked by sibling --add-dir %s: %v", repoAPkg, err)
	}
	if err := store.Write(nestedAgent.ID, "runtime.json", model.Runtime{PID: selfPID, ProcessStart: selfStart, Started: ended, Exited: &ended}); err != nil {
		t.Fatal(err)
	}
}

func TestLiveWritersInRespectsAddDirsAndActiveChecks(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	wsRoot := t.TempDir()
	if real, err := filepath.EvalSymlinks(wsRoot); err == nil {
		wsRoot = real
	}
	initRepo := func(dir string) string {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		gitFixture(t, dir, "init", "-q")
		gitFixture(t, dir, "config", "user.email", "test@example.invalid")
		gitFixture(t, dir, "config", "user.name", "Test")
		if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("x\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		gitFixture(t, dir, "add", "a.txt")
		gitFixture(t, dir, "commit", "-qm", "init")
		return dir
	}
	mainRepo := initRepo(filepath.Join(wsRoot, "main-repo"))
	otherRepo := initRepo(filepath.Join(wsRoot, "other-repo"))
	mainSub := filepath.Join(mainRepo, "sub")
	if err := os.MkdirAll(mainSub, 0o700); err != nil {
		t.Fatal(err)
	}
	nestedWT := filepath.Join(mainRepo, ".worktrees", "nested")
	gitFixture(t, mainRepo, "worktree", "add", "-q", "-b", "feat/nested", nestedWT)
	mainLink := filepath.Join(wsRoot, "main-link")
	if err := os.Symlink(mainRepo, mainLink); err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC()
	selfPID := os.Getpid()
	selfStart := ProcessStart(selfPID)
	deadPID := deadTestPID(t)
	put := func(m TaskMeta) {
		t.Helper()
		writeTaskFixture(t, m, "p")
	}

	// 1. Live writer with --add-dir pointing to mainRepo (via symlink).
	put(TaskMeta{
		ID: "t-adddir-writer", Name: "AddDirWriter", Status: TaskRunning, Autonomy: AutonomyShell,
		Workdir: otherRepo, WriteRoot: otherRepo, AddDirs: []string{mainLink},
		PID: selfPID, ProcessStart: selfStart, Created: now,
	})
	// 2. Live writer with --add-dir pointing to mainRepo/sub (must hit mainRepo, must NOT hit nestedWT).
	put(TaskMeta{
		ID: "t-sub-adddir", Name: "SubAddDirWriter", Status: TaskRunning, Autonomy: AutonomyFull,
		Workdir: otherRepo, WriteRoot: otherRepo, AddDirs: []string{mainSub},
		PID: selfPID, ProcessStart: selfStart, Created: now,
	})
	// 3. Ancestor readonly task at wsRoot with AddDirs=[wsRoot] (must NOT block mainRepo).
	put(TaskMeta{
		ID: "t-ro-ancestor", Name: "AncestorReadonly", Status: TaskRunning, Autonomy: AutonomyReadonly,
		Workdir: wsRoot, AddDirs: []string{wsRoot},
		PID: selfPID, ProcessStart: selfStart, Created: now,
	})
	// 4. Ended task with active --check in mainRepo/sub (must hit mainRepo, must NOT hit nestedWT).
	put(TaskMeta{
		ID: "t-active-check", Name: "ActiveCheck", Status: TaskDone, Outcome: OutcomeReportedDone,
		Workdir: mainSub, WriteRoot: mainRepo, Created: now, Finished: &now,
		RunnerPID: selfPID, RunnerStart: selfStart,
		CheckSpec: &TaskCheckSpec{Command: "make test", Source: CheckSourceTask},
		Check:     &TaskCheck{Command: "make test", State: checkRunning, Started: now},
	})
	// 5. Ended task with active --check in otherRepo + AddDirs=[mainRepo] (must NOT hit mainRepo).
	put(TaskMeta{
		ID: "t-adddir-check", Name: "AddDirCheck", Status: TaskDone, Outcome: OutcomeReportedDone,
		Workdir: otherRepo, WriteRoot: otherRepo, AddDirs: []string{mainRepo}, Created: now, Finished: &now,
		RunnerPID: selfPID, RunnerStart: selfStart,
		CheckSpec: &TaskCheckSpec{Command: "make test", Source: CheckSourceTask},
		Check:     &TaskCheck{Command: "make test", State: checkRunning, Started: now},
	})
	// 6. Ended task with dead check runner, removed worktree, or awaiting confirmation (must NOT hit mainRepo).
	put(TaskMeta{
		ID: "t-dead-check", Name: "DeadCheck", Status: TaskDone, Outcome: OutcomeReportedDone,
		Workdir: mainRepo, Created: now, Finished: &now,
		RunnerPID: deadPID, RunnerStart: "dead",
		CheckSpec: &TaskCheckSpec{Command: "make test", Source: CheckSourceTask},
		Check:     &TaskCheck{Command: "make test", State: checkRunning, Started: now},
	})
	put(TaskMeta{
		ID: "t-removed-wt-check", Name: "RemovedWTCheck", Status: TaskDone, Outcome: OutcomeReportedDone,
		Workdir: mainRepo, Worktree: &TaskWorktree{Path: mainRepo, RemovedAt: &now}, Created: now, Finished: &now,
		RunnerPID: selfPID, RunnerStart: selfStart,
		CheckSpec: &TaskCheckSpec{Command: "make test", Source: CheckSourceTask},
		Check:     &TaskCheck{Command: "make test", State: checkRunning, Started: now},
	})
	put(TaskMeta{
		ID: "t-unconfirmed-check", Name: "UnconfirmedCheck", Engine: "claude", Autonomy: AutonomyWorkspace,
		Status: TaskDone, Outcome: OutcomeReportedDone,
		Workdir: mainRepo, Created: now, Finished: &now,
		RunnerPID: selfPID, RunnerStart: selfStart,
		CheckSpec: &TaskCheckSpec{Command: "make test", Source: CheckSourceRepo},
	})

	writers, err := LiveWritersIn(mainRepo)
	if err != nil {
		t.Fatal(err)
	}
	has := func(list []string, want string) bool {
		for _, s := range list {
			if s == want {
				return true
			}
		}
		return false
	}
	for _, want := range []string{"AddDirWriter", "SubAddDirWriter", "ActiveCheck"} {
		if !has(writers, want) {
			t.Errorf("LiveWritersIn(mainRepo) missing %q: %v", want, writers)
		}
	}
	for _, unwanted := range []string{"AncestorReadonly", "AddDirCheck", "DeadCheck", "RemovedWTCheck", "UnconfirmedCheck"} {
		if has(writers, unwanted) {
			t.Errorf("LiveWritersIn(mainRepo) falsely included %q: %v", unwanted, writers)
		}
	}

	nestedWriters, err := LiveWritersIn(nestedWT)
	if err != nil {
		t.Fatal(err)
	}
	if has(nestedWriters, "SubAddDirWriter") || has(nestedWriters, "ActiveCheck") {
		t.Errorf("LiveWritersIn(nestedWT) falsely included main-repo/sub tasks: %v", nestedWriters)
	}
	if !has(nestedWriters, "AddDirWriter") {
		t.Errorf("LiveWritersIn(nestedWT) should include AddDirWriter whose --add-dir covers mainRepo ancestor: %v", nestedWriters)
	}
}
