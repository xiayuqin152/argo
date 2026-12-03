package providers

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
	"loom/internal/statefile"
)

func TestTaskCapIndexIncrementalReprobeCgroupAndFailClosed(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	taskCapIdx.clear()

	origGuard := taskDirMtimeGuard
	origMetaGuard := taskMetaMtimeGuard
	origReadDir := readTaskCapDir
	var readDirCalls atomic.Int32
	readTaskCapDir = func(name string) ([]os.DirEntry, error) {
		readDirCalls.Add(1)
		return origReadDir(name)
	}
	t.Cleanup(func() {
		taskDirMtimeGuard = origGuard
		taskMetaMtimeGuard = origMetaGuard
		readTaskCapDir = origReadDir
		taskCapIdx.clear()
	})

	now := time.Now().UTC().Truncate(time.Second)
	for i := 0; i < 40; i++ {
		id := fmt.Sprintf("ended-%02d", i)
		writeTaskFixture(t, TaskMeta{
			ID:       id,
			Name:     id,
			Autonomy: AutonomyFull,
			Status:   TaskDone,
			Created:  now.Add(-time.Hour),
			Workdir:  dir,
		}, "ended")
	}
	writeTaskFixture(t, TaskMeta{
		ID:       "cgroup-ended",
		Name:     "cgroup-ended",
		Autonomy: AutonomyReadonly,
		Run:      "cg-run",
		Status:   TaskFailed,
		Created:  now.Add(-time.Hour),
		Workdir:  dir,
	}, "cgroup ended")

	me := os.Getpid()
	activeDir := writeTaskFixture(t, TaskMeta{
		ID:           "active-worker",
		Name:         "active-worker",
		Autonomy:     AutonomyShell,
		Run:          "active-run",
		Status:       TaskRunning,
		PID:          me,
		ProcessStart: ProcessStart(me),
		Created:      now,
		Workdir:      dir,
	}, "active")

	// Move past the timestamp granularity windows deterministically without sleeping 2s.
	taskDirMtimeGuard = 0
	taskMetaMtimeGuard = 0

	level, from, err := TaskCapOf(me, "")
	if err != nil || level != AutonomyShell || from != "active-worker" {
		t.Fatalf("initial TaskCapOf = (%q, %q, %v), want (workspace-shell, active-worker, nil)", level, from, err)
	}
	if calls := readDirCalls.Load(); calls != 1 {
		t.Fatalf("initial ReadDir calls = %d, want 1", calls)
	}

	// Settled ended tasks must NOT stay in reprobe; only the active non-ended task stays.
	taskCapIdx.mu.Lock()
	totalEntries := len(taskCapIdx.entries)
	reprobeCount := len(taskCapIdx.reprobe)
	_, activeInReprobe := taskCapIdx.reprobe["active-worker"]
	taskCapIdx.mu.Unlock()
	if totalEntries != 42 || reprobeCount != 1 || !activeInReprobe {
		t.Fatalf("index state: entries=%d reprobe=%d activeInReprobe=%v, want 42/1/true", totalEntries, reprobeCount, activeInReprobe)
	}

	// Second call with unchanged TasksDir must skip ReadDir completely.
	level, from, err = TaskCapOf(me, "")
	if err != nil || level != AutonomyShell || from != "active-worker" {
		t.Fatalf("warm TaskCapOf = (%q, %q, %v)", level, from, err)
	}
	if calls := readDirCalls.Load(); calls != 1 {
		t.Fatalf("warm TaskCapOf unexpectedly called ReadDir: %d calls", calls)
	}

	// In-place meta.json overwrite on active task must be observed immediately even without ReadDir.
	time.Sleep(15 * time.Millisecond)
	updated := TaskMeta{
		ID:           "active-worker",
		Name:         "active-worker",
		Autonomy:     AutonomyReadonly,
		Run:          "active-run",
		Status:       TaskRunning,
		PID:          me,
		ProcessStart: ProcessStart(me),
		Created:      now,
		Workdir:      dir,
	}
	raw, _ := json.Marshal(updated)
	if err := os.WriteFile(filepath.Join(activeDir, "meta.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	level, from, err = TaskCapOf(me, "")
	if err != nil || level != AutonomyReadonly || from != "active-worker" {
		t.Fatalf("in-place active overwrite not observed: (%q, %q, %v)", level, from, err)
	}
	if calls := readDirCalls.Load(); calls != 1 {
		t.Fatalf("in-place active update triggered unnecessary ReadDir: %d", calls)
	}

	// Cgroup-matched ended task is loaded directly even when settled and ReadDir is skipped.
	// With active-worker also owning me, same-pid ambiguity must fail CallerErr cleanly.
	standInCgroups(t, map[int]string{me: cgroupV2(taskScopeUnit("cgroup-ended", "r0"))})
	ambig := ResolveTaskPeer(me, "", true)
	if ambig.CallerErr == nil || !strings.Contains(ambig.CallerErr.Error(), "ambiguous") || ambig.CapErr != nil || ambig.CapLevel != AutonomyReadonly {
		t.Fatalf("same-pid cgroup+active ResolveTaskPeer = %+v", ambig)
	}
	// Mark active-worker ended so only the cgroup-matched ended task owns me.
	updated.Status = TaskDone
	updated.PID, updated.ProcessStart = 0, ""
	rawDone, _ := json.Marshal(updated)
	if err := os.WriteFile(filepath.Join(activeDir, "meta.json"), rawDone, 0600); err != nil {
		t.Fatal(err)
	}
	resolved := ResolveTaskPeer(me, "", true)
	if resolved.CallerErr != nil || resolved.CapErr != nil || !resolved.HasCaller || resolved.CallerID != "cgroup-ended" || resolved.CallerRun != "cg-run" || resolved.CapLevel != AutonomyReadonly {
		t.Fatalf("cgroup-ended ResolveTaskPeer = %+v", resolved)
	}
	standInCgroups(t, map[int]string{})

	// chmod 0 on TasksDir and on a non-ended TaskStarting subdir must fail closed.
	if os.Geteuid() != 0 {
		tasksRoot, err := TasksDir()
		if err != nil {
			t.Fatal(err)
		}
		startingDir := writeTaskFixture(t, TaskMeta{
			ID:       "starting-task",
			Name:     "starting-task",
			Autonomy: AutonomyReadonly,
			Status:   TaskStarting,
			Created:  now,
			Workdir:  dir,
		}, "starting")
		t.Cleanup(func() {
			_ = os.Chmod(tasksRoot, 0700)
			_ = os.Chmod(startingDir, 0700)
		})
		// Warm index with starting-task.
		if _, _, err := TaskCapOf(me, ""); err != nil {
			t.Fatalf("TaskCapOf before chmod: %v", err)
		}

		for _, bad := range []string{tasksRoot, startingDir} {
			if err := os.Chmod(bad, 0); err != nil {
				t.Fatal(err)
			}
			_, _, err := TaskCapOf(me, "")
			if err == nil || !errors.Is(err, fs.ErrPermission) || !strings.Contains(err.Error(), "permission denied") {
				_ = os.Chmod(bad, 0700)
				t.Fatalf("chmod 0 on %s did not fail closed with permission denied: %v", bad, err)
			}
			if err := os.Chmod(bad, 0700); err != nil {
				t.Fatal(err)
			}
			if _, _, err := TaskCapOf(me, ""); err != nil {
				t.Fatalf("TaskCapOf did not recover after restoring %s: %v", bad, err)
			}
		}
	}

	// Future-version record with ResolveTaskPeer(..., readOnly=true) must publish zero warnings.
	tasksRoot, _ := TasksDir()
	futureDir := filepath.Join(tasksRoot, "future-cap")
	if err := os.MkdirAll(futureDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(futureDir, "meta.json"), []byte(`{"version":999,"id":"future-cap","autonomy":"readonly","status":"running","created":"2026-11-02T00:00:00Z"}`+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	warnsBefore := len(statefile.Warnings())
	if r := ResolveTaskPeer(me, "", true); r.CapErr != nil {
		t.Fatalf("readOnly ResolveTaskPeer failed on future-version task: %+v", r)
	}
	if len(statefile.Warnings()) != warnsBefore {
		t.Fatalf("readOnly ResolveTaskPeer published statefile warnings: %d -> %d", warnsBefore, len(statefile.Warnings()))
	}
}

func TestTaskRunIndexSharedAcrossLoadersPendingAndMetaRunUpdates(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	taskRunIdx.clear()
	taskListedCache.clear()

	origGuard := taskDirMtimeGuard
	origReadDir := readTaskRunDir
	var readDirCalls atomic.Int32
	readTaskRunDir = func(name string) ([]os.DirEntry, error) {
		readDirCalls.Add(1)
		return origReadDir(name)
	}
	t.Cleanup(func() {
		taskDirMtimeGuard = origGuard
		readTaskRunDir = origReadDir
		taskRunIdx.clear()
	})
	taskDirMtimeGuard = 0

	makeRun := func(id string) model.Manifest {
		transcript := filepath.Join(dir, "codex", id+".jsonl")
		writeLines(t, transcript, object{"type": "session_meta", "timestamp": "2026-11-14T00:00:00Z", "payload": object{"id": id, "cwd": dir}})
		m := model.Manifest{
			Version:       1,
			ID:            id,
			Created:       time.Date(2026, 11, 14, 0, 0, 0, 0, time.UTC),
			CWD:           dir,
			Profile:       model.Profile{Engine: "codex", NativeHome: filepath.Join(dir, "codex")},
			RootSessionID: id,
			NativeHome:    filepath.Join(dir, "codex"),
			Transcript:    transcript,
		}
		if err := store.Create(m); err != nil {
			t.Fatal(err)
		}
		return m
	}

	mA := makeRun("run-a")
	mB := makeRun("run-b")

	for i := 0; i < 15; i++ {
		id := fmt.Sprintf("other-%02d", i)
		writeTaskFixture(t, TaskMeta{ID: id, Run: "run-other", CLI: "claude", Engine: "claude", Status: TaskDone, Workdir: dir, Created: mA.Created}, "other")
	}
	writeTaskFixture(t, TaskMeta{ID: "task-a1", Run: mA.ID, CLI: "claude", Engine: "claude", Status: TaskDone, Workdir: dir, Created: mA.Created}, "a1")
	writeTaskFixture(t, TaskMeta{ID: "task-b1", Run: mB.ID, CLI: "claude", Engine: "claude", Status: TaskDone, Workdir: dir, Created: mB.Created}, "b1")

	// Mid-creation task dir (no meta.json yet) must stay in pending and be discovered once published.
	tasksRoot, err := TasksDir()
	if err != nil {
		t.Fatal(err)
	}
	pendingDir := filepath.Join(tasksRoot, "task-pending")
	if err := os.MkdirAll(pendingDir, 0700); err != nil {
		t.Fatal(err)
	}

	var loaderA, loaderB Loader
	snapA := loaderA.Load(mA)
	if len(snapA.Agents) != 2 || snapA.Agents[1].ID != TaskMemberID("task-a1") {
		t.Fatalf("loaderA agents = %+v, want lead + task:task-a1", snapA.Agents)
	}
	if calls := readDirCalls.Load(); calls != 1 {
		t.Fatalf("loaderA ReadDir calls = %d, want 1", calls)
	}

	// Second Loader for run-b reuses the shared dir index without re-running ReadDir!
	snapB := loaderB.Load(mB)
	if len(snapB.Agents) != 2 || snapB.Agents[1].ID != TaskMemberID("task-b1") {
		t.Fatalf("loaderB agents = %+v, want lead + task:task-b1", snapB.Agents)
	}
	if calls := readDirCalls.Load(); calls != 1 {
		t.Fatalf("loaderB did not share taskRunIdx ReadDir: calls=%d, want 1", calls)
	}

	// Publish meta.json into task-pending for run-b (TasksDir mtime unchanged).
	// Pending re-probe discovers it immediately on loaderB.Refresh.
	if err := writeTask(TaskMeta{ID: "task-pending", Run: mB.ID, CLI: "claude", Engine: "claude", Status: TaskDone, Workdir: dir, Created: mB.Created}); err != nil {
		t.Fatal(err)
	}
	snapB, ok := loaderB.Refresh(mB)
	if !ok || len(snapB.Agents) != 3 {
		t.Fatalf("loaderB did not pick up published pending task: ok=%v agents=%+v", ok, snapB.Agents)
	}

	// Moving task-a1's meta.Run from run-a to run-b via writeTask updates both Loaders.
	metaA1, err := ReadTask("task-a1")
	if err != nil {
		t.Fatal(err)
	}
	metaA1.Run = mB.ID
	if err := writeTask(metaA1); err != nil {
		t.Fatal(err)
	}
	snapA, ok = loaderA.Refresh(mA)
	if !ok || len(snapA.Agents) != 1 || len(loaderA.TaskMetadata()) != 0 {
		t.Fatalf("loaderA retained task moved to run-b: agents=%d meta=%d", len(snapA.Agents), len(loaderA.TaskMetadata()))
	}
	snapB, ok = loaderB.Refresh(mB)
	if !ok || len(snapB.Agents) != 4 {
		t.Fatalf("loaderB did not adopt moved task-a1: agents=%d", len(snapB.Agents))
	}

	// statefile.TextRewritten clears taskRunIdx, taskCapIdx, and taskListedCache.
	statefile.TextRewritten()
	taskRunIdx.mu.Lock()
	runDirs := len(taskRunIdx.dirs)
	taskRunIdx.mu.Unlock()
	taskCapIdx.mu.Lock()
	capEntries := len(taskCapIdx.entries)
	taskCapIdx.mu.Unlock()
	if runDirs != 0 || capEntries != 0 {
		t.Fatalf("TextRewritten did not clear indices: runDirs=%d capEntries=%d", runDirs, capEntries)
	}
}
