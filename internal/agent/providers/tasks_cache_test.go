package providers

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"loom/internal/statefile"
	"loom/internal/workspace"
)

func TestTaskListCacheHitInvalidationAndEviction(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	taskListedCache.clear()

	now := time.Now().UTC().Truncate(time.Second)
	t1 := TaskMeta{
		ID:      "t1",
		Name:    "aaaa",
		Status:  TaskDone,
		Created: now,
		After:   []string{"dep-a"},
	}
	t2 := TaskMeta{
		ID:      "t2",
		Name:    "task-two",
		Status:  TaskDone,
		Created: now.Add(time.Second),
	}
	dir1 := writeTaskFixture(t, t1, "task one")
	dir2 := writeTaskFixture(t, t2, "task two")
	path1 := filepath.Join(dir1, "meta.json")
	path2 := filepath.Join(dir2, "meta.json")

	got, err := ListTasks()
	if err != nil || len(got) != 2 {
		t.Fatalf("initial ListTasks = %d, %v", len(got), err)
	}
	taskListedCache.mu.Lock()
	cachedCount := len(taskListedCache.tasks)
	taskListedCache.mu.Unlock()
	if cachedCount != 2 {
		t.Fatalf("cache count after ListTasks = %d, want 2", cachedCount)
	}

	// Mutating a returned TaskMeta must not mutate the cached copy.
	for i := range got {
		if got[i].ID == "t1" {
			got[i].After[0] = "mutated"
		}
	}
	again, err := ListTasks()
	if err != nil || len(again) != 2 {
		t.Fatalf("second ListTasks = %d, %v", len(again), err)
	}
	for _, item := range again {
		if item.ID == "t1" && (len(item.After) != 1 || item.After[0] != "dep-a") {
			t.Fatalf("cache leaked mutated slice: %+v", item.After)
		}
	}

	// Same-inode, same-size, same-mtime in-place edit must invalidate via ctime.
	// Sleep past one coarse kernel timer tick so ctime advances deterministically.
	time.Sleep(15 * time.Millisecond)
	before, err := os.Stat(path1)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path1)
	if err != nil {
		t.Fatal(err)
	}
	updated := bytes.ReplaceAll(raw, []byte(`"aaaa"`), []byte(`"bbbb"`))
	if bytes.Equal(raw, updated) || len(updated) != len(raw) {
		t.Fatal("fixture did not make a same-size edit")
	}
	if err := os.WriteFile(path1, updated, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path1, before.ModTime(), before.ModTime()); err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(path1)
	if err != nil || !os.SameFile(before, after) || after.Size() != before.Size() || !after.ModTime().Equal(before.ModTime()) {
		t.Fatalf("fixture changed more than ctime: %v", err)
	}
	reloaded, err := ListTasks()
	if err != nil {
		t.Fatalf("ListTasks after in-place edit: %v", err)
	}
	foundB := false
	for _, item := range reloaded {
		if item.ID == "t1" && item.Name == "bbbb" {
			foundB = true
		}
	}
	if !foundB {
		t.Fatalf("same-inode/same-size/same-mtime edit was not observed: %+v", reloaded)
	}

	// chmod 0000 invalidates via ctime, deletes the broken entry, and early error
	// must NOT evict untouched entries (no deferred forget).
	if os.Geteuid() != 0 {
		if err := os.Chmod(path1, 0000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(path1, 0600) })
		if _, err := ListTasks(); err == nil {
			t.Fatal("chmod 0000 meta.json unexpectedly succeeded")
		}
		taskListedCache.mu.Lock()
		_, has1 := taskListedCache.tasks[path1]
		_, has2 := taskListedCache.tasks[path2]
		taskListedCache.mu.Unlock()
		if has1 {
			t.Fatal("unreadable task stayed cached after chmod 0000")
		}
		if !has2 {
			t.Fatal("early error in ListTasks evicted untouched task from cache")
		}
		if err := os.Chmod(path1, 0600); err != nil {
			t.Fatal(err)
		}
		if got, err := ListTasks(); err != nil || len(got) != 2 {
			t.Fatalf("ListTasks did not recover after chmod restore: %d, %v", len(got), err)
		}
	}

	// Deleting a task directory evicts it on the next completed scan.
	if err := os.RemoveAll(dir2); err != nil {
		t.Fatal(err)
	}
	got, err = ListTasks()
	if err != nil || len(got) != 1 || got[0].ID != "t1" {
		t.Fatalf("ListTasks after delete = %+v, %v", got, err)
	}
	taskListedCache.mu.Lock()
	_, still2 := taskListedCache.tasks[path2]
	taskListedCache.mu.Unlock()
	if still2 {
		t.Fatal("deleted task remained in cache after ListTasks")
	}

	// statefile.TextRewritten clears the shared cache.
	if _, err := ListTasksReadOnly(); err != nil {
		t.Fatal(err)
	}
	statefile.TextRewritten()
	taskListedCache.mu.Lock()
	afterCount := len(taskListedCache.tasks)
	taskListedCache.mu.Unlock()
	if afterCount != 0 {
		t.Fatalf("TextRewritten did not clear cache: %d", afterCount)
	}

	// Removing TasksDir clears cache on os.ErrNotExist.
	if _, err := ListTasks(); err != nil {
		t.Fatal(err)
	}
	tasksRoot, err := TasksDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(tasksRoot); err != nil {
		t.Fatal(err)
	}
	if got, err := ListTasks(); err != nil || len(got) != 0 {
		t.Fatalf("ListTasks with absent TasksDir = %+v, %v", got, err)
	}
	taskListedCache.mu.Lock()
	rwEmpty := len(taskListedCache.tasks)
	taskListedCache.mu.Unlock()
	if rwEmpty != 0 {
		t.Fatalf("absent TasksDir left %d stale cache entries", rwEmpty)
	}
}

func TestTaskListReadOnlyCacheSharingAndFutureVersion(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	taskListedCache.clear()

	now := time.Now().UTC().Truncate(time.Second)
	cleanDir := writeTaskFixture(t, TaskMeta{ID: "clean", Name: "clean", Status: TaskDone, Created: now}, "clean")
	cleanPath := filepath.Join(cleanDir, "meta.json")

	// Legacy v0 record: clean upgrade in memory (no warning, !ReadOnly) -> cacheable.
	tasksRoot, err := TasksDir()
	if err != nil {
		t.Fatal(err)
	}
	legacyDir := filepath.Join(tasksRoot, "legacy0")
	if err := os.MkdirAll(legacyDir, 0700); err != nil {
		t.Fatal(err)
	}
	legacyPath := filepath.Join(legacyDir, "meta.json")
	if err := os.WriteFile(legacyPath, []byte(`{"id":"legacy0","name":"old","status":"completed","created":"2026-11-01T00:00:00Z"}`+"\n"), 0600); err != nil {
		t.Fatal(err)
	}

	// Future version record: ReadOnly + Warning -> MUST NOT be cached, and
	// ListTasksReadOnly must NOT publish warnings.
	futureDir := filepath.Join(tasksRoot, "future99")
	if err := os.MkdirAll(futureDir, 0700); err != nil {
		t.Fatal(err)
	}
	futurePath := filepath.Join(futureDir, "meta.json")
	if err := os.WriteFile(futurePath, []byte(`{"version":999,"id":"future99","name":"future","status":"done","created":"2026-11-02T00:00:00Z"}`+"\n"), 0600); err != nil {
		t.Fatal(err)
	}

	warningsBefore := len(statefile.Warnings())
	roTasks, err := ListTasksReadOnly()
	if err != nil || len(roTasks) != 3 {
		t.Fatalf("ListTasksReadOnly = %d, %v", len(roTasks), err)
	}
	if len(statefile.Warnings()) != warningsBefore {
		t.Fatalf("ListTasksReadOnly published statefile warnings: %+v", statefile.Warnings())
	}
	if rows, err := TaskBoard(BoardFilter{IDs: []string{"clean"}}, false); err != nil || len(rows) != 1 || len(statefile.Warnings()) != warningsBefore {
		t.Fatalf("read-only board published unrelated warnings: rows=%d err=%v warnings=%v", len(rows), err, statefile.Warnings())
	}
	if _, n, err := ReadTaskLimited("future99", 1024); err != nil || n == 0 || len(statefile.Warnings()) != warningsBefore {
		t.Fatalf("bounded read published warnings: n=%d err=%v warnings=%v", n, err, statefile.Warnings())
	}

	// Clean + legacy records populate the single shared cache; future99 is never cached.
	taskListedCache.mu.Lock()
	_, hasClean := taskListedCache.tasks[cleanPath]
	_, hasLegacy := taskListedCache.tasks[legacyPath]
	_, hasFuture := taskListedCache.tasks[futurePath]
	taskListedCache.mu.Unlock()
	if !hasClean || !hasLegacy || hasFuture {
		t.Fatalf("shared cache membership after ListTasksReadOnly: clean=%v legacy=%v future=%v, want true/true/false", hasClean, hasLegacy, hasFuture)
	}

	// Read-write listing reuses clean/legacy from the shared cache, publishes the
	// warning for uncached future99, and still never caches future99.
	rwTasks, err := ListTasks()
	if err != nil || len(rwTasks) != 3 {
		t.Fatalf("ListTasks = %d, %v", len(rwTasks), err)
	}
	if len(statefile.Warnings()) <= warningsBefore {
		t.Fatal("ListTasks did not publish newer-version warning")
	}
	taskListedCache.mu.Lock()
	_, rwHasClean := taskListedCache.tasks[cleanPath]
	_, rwHasLegacy := taskListedCache.tasks[legacyPath]
	_, rwHasFuture := taskListedCache.tasks[futurePath]
	taskListedCache.mu.Unlock()
	if !rwHasClean || !rwHasLegacy || rwHasFuture {
		t.Fatalf("shared cache membership after ListTasks: clean=%v legacy=%v future=%v, want true/true/false", rwHasClean, rwHasLegacy, rwHasFuture)
	}

	// Subsequent ListTasksReadOnly must STILL publish no additional warnings.
	warningsAfterRW := len(statefile.Warnings())
	if roAgain, err := ListTasksReadOnly(); err != nil || len(roAgain) != 3 {
		t.Fatalf("second ListTasksReadOnly = %d, %v", len(roAgain), err)
	}
	if len(statefile.Warnings()) != warningsAfterRW {
		t.Fatalf("second ListTasksReadOnly published warnings: %d -> %d", warningsAfterRW, len(statefile.Warnings()))
	}

	// ReadTaskLimited always bypasses cache and enforces the byte bound.
	if _, _, err := ReadTaskLimited("clean", 8); err == nil {
		t.Fatal("ReadTaskLimited bypassed byte limit via cache")
	}
}

func TestTaskCloneMetaDeepCopyAllFields(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	t1 := now.Add(time.Second)
	t2 := now.Add(2 * time.Second)
	t3 := now.Add(3 * time.Second)
	t4 := now.Add(4 * time.Second)
	t5 := now.Add(5 * time.Second)
	t6 := now.Add(6 * time.Second)
	t7 := now.Add(7 * time.Second)
	t8 := now.Add(8 * time.Second)
	t9 := now.Add(9 * time.Second)
	t10 := now.Add(10 * time.Second)
	t11 := now.Add(11 * time.Second)
	t12 := now.Add(12 * time.Second)
	parent := "parent-task"
	level := 2
	ec0, ec1, ec2, ec3, ec4 := 0, 1, 2, 3, 4

	makeReport := func(tag string) *TaskReport {
		return &TaskReport{
			Status:      "done",
			Summary:     tag,
			Changed:     []string{"a.go"},
			Commits:     []string{"abc123"},
			Verified:    []VerifiedStep{{Cmd: "go test", OK: true}},
			Assumptions: []string{"none"},
			Blockers:    []string{"b1"},
		}
	}
	makeMsg := func(id string) TaskMessage {
		return TaskMessage{
			TaskFrame: TaskFrame{
				Version:    1,
				Kind:       "result",
				Summary:    "summary-" + id,
				Question:   &TaskQuestion{Text: "q-" + id, Blocking: true},
				Blockers:   []string{"blk-" + id},
				Report:     makeReport("rep-" + id),
				Artifacts:  []TaskArtifact{{Path: "p-" + id, Label: "l-" + id}},
				ReportFile: "report.md",
			},
			ID:     id,
			Seq:    1,
			At:     now,
			Source: TaskSource{Retry: 1, Offset: 10, Part: 2, NativeID: "nid"},
		}
	}
	prog := makeMsg("prog")
	alias := true
	orig := TaskMeta{
		ProfileAlias:    &alias,
		ID:              "full-task",
		TaskID:          "family-1",
		ProtocolVersion: 1,
		Outcome:         OutcomeReportedDone,
		Coordination: &TaskCoordination{
			Sequence:       3,
			AckedThrough:   2,
			Progress:       &prog,
			Messages:       []TaskMessage{makeMsg("m1")},
			Error:          "err",
			NativeComplete: true,
		},
		ParentTaskID:   &parent,
		Level:          &level,
		ActiveChildren: []string{"child-1"},
		Worktree: &TaskWorktree{
			Repo:       "/repo",
			Branch:     "br",
			Base:       "main",
			BaseCommit: "deadbeef",
			Path:       "/wt",
			RemovedAt:  &t1,
			Sparse:     []string{"dir1"},
			Adopted:    true,
		},
		FastForward: &workspace.FastForward{Updated: true, Branch: "main", From: "a", To: "b", Text: "ff"},
		With:         []TaskWithFile{{Path: "rule.md", SHA256: "sha"}},
		ContextFiles: []TaskContextFile{{Source: "/src/spec.md", Snapshot: "/snap/01-spec.md", SHA256: "sha", Bytes: 12}},
		ReviewTarget: &TaskReviewTarget{TaskID: "fam-1", RoundID: "r1", Head: "h1", TreeSHA: "t1", BaseCommit: "b1"},
		Race:        &TaskRace{ID: "r1", Member: "alpha", Members: []string{"alpha", "beta"}, Check: "go test"},
		Check: &TaskCheck{
			Command:    "go test",
			State:      CheckStatePassed,
			ExitCode:   &ec0,
			Started:    now,
			Finished:   &t2,
			DurationMs: 42,
			Tail:       []string{"ok"},
			Log:        "check.log",
			Queued:     &t3,
		},
		CheckSpec: &TaskCheckSpec{
			Command:     "go test",
			Timeout:     "5m",
			Source:      CheckSourceRepo,
			ConfirmedAt: &t4,
		},
		Crosscheck: []VerifiedCrosscheck{{Cmd: "go test", Found: CrossOK, ExitCode: &ec1}},
		Guard: &TaskGuard{
			Hits:           []GuardHit{{Rule: GuardSkip, Path: "a_test.go", Line: 10, Text: "t.Skip()"}},
			Total:          1,
			At:             now,
			Unscanned:      []string{"big.bin"},
			UnscannedTotal: 1,
		},
		Mutation: &TaskMutation{
			State:         MutationRed,
			Command:       "go test",
			Commit:        "c1",
			Base:          "b1",
			Reverted:      []string{"a.go"},
			RevertedTotal: 1,
			Tests:         []string{"a_test.go"},
			ExitCode:      &ec2,
			Queued:        now,
			Started:       &t5,
			Finished:      &t6,
			Tail:          []string{"FAIL"},
			Baseline: &MutationBaseline{
				State:    "passed",
				ExitCode: &ec3,
				Tail:     []string{"PASS"},
				Log:      "base.log",
			},
		},
		After:        []string{"prev-1"},
		AddDirs:      []string{"/extra"},
		NotBefore:    &t7,
		Status:       TaskDone,
		Created:      now,
		Started:      &t8,
		Finished:     &t9,
		ExitCode:     &ec4,
		StopSignaled: &t10,
		StopKilled:   &t11,
		Report:       makeReport("top"),
		RetryAt:      &t12,
		Dispatched:   &now,
	}

	cloned := taskCloneMeta(orig)
	if !reflect.DeepEqual(orig, cloned) {
		t.Fatalf("cloned TaskMeta differs from original")
	}

	// Verify recursively via reflection that NO non-nil pointer or non-empty
	// slice shares an address between orig and cloned.
	var checkDisjoint func(path string, a, b reflect.Value)
	checkDisjoint = func(path string, a, b reflect.Value) {
		switch a.Kind() {
		case reflect.Pointer:
			if a.IsNil() {
				return
			}
			if a.Pointer() == b.Pointer() {
				t.Errorf("%s shares pointer address %#x", path, a.Pointer())
				return
			}
			checkDisjoint("*"+path, a.Elem(), b.Elem())
		case reflect.Slice:
			if a.Len() == 0 {
				return
			}
			if a.Pointer() == b.Pointer() {
				t.Errorf("%s shares slice backing array %#x", path, a.Pointer())
				return
			}
			for i := 0; i < a.Len(); i++ {
				checkDisjoint(path+"[]", a.Index(i), b.Index(i))
			}
		case reflect.Struct:
			if a.Type() == reflect.TypeOf(time.Time{}) {
				return
			}
			for i := 0; i < a.NumField(); i++ {
				f := a.Type().Field(i)
				if !f.IsExported() {
					continue
				}
				checkDisjoint(path+"."+f.Name, a.Field(i), b.Field(i))
			}
		}
	}
	checkDisjoint("TaskMeta", reflect.ValueOf(orig), reflect.ValueOf(cloned))
}

func TestTaskRaceLiveWorktreeTasksFrom(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	wt := t.TempDir()
	otherWT := t.TempDir()
	removedAt := time.Now().UTC()

	// Create a running task with a dead runner so RefreshTask converges it.
	deadRunner := TaskMeta{
		ID:       "dead-runner",
		Status:   TaskRunning,
		Created:  time.Now().UTC().Add(-time.Hour),
		Worktree: &TaskWorktree{Path: wt},
	}
	writeTaskFixture(t, deadRunner, "dead runner")

	// Create a live queued task in the same worktree (RefreshTask keeps it queued).
	liveQueued := TaskMeta{
		ID:       "live-queued",
		Status:   TaskQueued,
		Created:  time.Now().UTC(),
		Worktree: &TaskWorktree{Path: wt},
	}
	writeTaskFixture(t, liveQueued, "live queued")

	tasks := []TaskMeta{
		{ID: "self", Status: TaskQueued, Worktree: &TaskWorktree{Path: wt}},
		{ID: "no-wt", Status: TaskQueued},
		{ID: "removed-wt", Status: TaskQueued, Worktree: &TaskWorktree{Path: wt, RemovedAt: &removedAt}},
		{ID: "other-wt", Status: TaskQueued, Worktree: &TaskWorktree{Path: otherWT}},
		{ID: "ended", Status: TaskDone, Worktree: &TaskWorktree{Path: wt}},
		deadRunner,
		liveQueued,
	}
	got := raceLiveWorktreeTasksFrom(tasks, wt, "self")
	if !reflect.DeepEqual(got, []string{"live-queued"}) {
		t.Fatalf("raceLiveWorktreeTasksFrom = %v, want [live-queued]", got)
	}
}
