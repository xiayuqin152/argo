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
