package providers

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
)

func metadataReuseFixture(t *testing.T) (model.Manifest, string) {
	t.Helper()
	dir := taskTestEnvironment(t)
	transcript := filepath.Join(dir, "codex", "sessions", "root.jsonl")
	writeLines(t, transcript, object{"type": "session_meta", "timestamp": "2026-11-14T00:00:00Z", "payload": object{"id": "root", "cwd": dir}})
	m := model.Manifest{Version: 1, ID: "metadata-run", Created: time.Date(2026, 11, 14, 0, 0, 0, 0, time.UTC),
		CWD: dir, Profile: model.Profile{Engine: "codex", NativeHome: filepath.Join(dir, "codex")},
		RootSessionID: "root", NativeHome: filepath.Join(dir, "codex"), Transcript: transcript}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	meta := TaskMeta{ID: "worker", Run: m.ID, CLI: "claude", Engine: "claude", Status: TaskDone, Workdir: dir, Created: m.Created}
	task := writeTaskFixture(t, meta, "synthetic assignment")
	writeLines(t, filepath.Join(task, "events.jsonl"), object{"type": "assistant", "timestamp": "2026-11-14T00:00:01Z", "message": object{"content": "generation 0"}})
	return m, task
}

func metadataReuseAgent(t *testing.T, snap model.Snapshot) model.Agent {
	t.Helper()
	for _, a := range snap.Agents {
		if a.ID == TaskMemberID("worker") {
			return a
		}
	}
	t.Fatal("worker absent")
	return model.Agent{}
}

func TestTaskMetadataReuseGenerationLock(t *testing.T) {
	if isolate(t) {
		return
	}
	if runtime.GOOS != "linux" {
		t.Skip("deterministic blocked-flock observation uses /proc/locks")
	}
	m, task := metadataReuseFixture(t)
	var loader Loader
	first := loader.Load(m)
	old := loader.TaskMetadata()
	if old["worker"].Attempts != 0 || lastAssistant(metadataReuseAgent(t, first)) != "generation 0" {
		t.Fatal("initial metadata and events disagree")
	}
	locked, release, written := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		written <- withTaskLock("worker", func() error {
			close(locked)
			<-release // the reader first reaches flock with generation 0 cached
			meta, err := ReadTask("worker")
			if err != nil {
				return err
			}
			meta.Attempts, meta.Status, meta.Error = 1, TaskFailed, "generation 1 failed"
			if err := writeTask(meta); err != nil {
				return err
			}
			if err := os.Rename(filepath.Join(task, "events.jsonl"), filepath.Join(task, "events.0.jsonl")); err != nil {
				return err
			}
			return os.WriteFile(filepath.Join(task, "events.jsonl"), []byte(`{"type":"assistant","timestamp":"2026-11-14T00:00:02Z","message":{"content":"generation 1"}}`+"\n"), 0600)
		})
	}()
	select {
	case <-locked:
	case err := <-written:
		t.Fatalf("writer: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("writer did not take lock")
	}
	loaded := make(chan model.Snapshot, 1)
	go func() { loaded <- loader.Load(m) }()
	lockInfo, err := os.Stat(filepath.Join(task, "lock"))
	if err != nil {
		close(release)
		<-written
		t.Fatal(err)
	}
	inode := ":" + strconv.FormatUint(lockInfo.Sys().(*syscall.Stat_t).Ino, 10)
	deadline := time.Now().Add(5 * time.Second)
	blocked := false
	for !blocked && time.Now().Before(deadline) {
		locks, err := os.ReadFile("/proc/locks")
		if err != nil {
			close(release)
			<-written
			t.Fatal(err)
		}
		for _, line := range strings.Split(string(locks), "\n") {
			for _, field := range strings.Fields(line) {
				if strings.Contains(line, "-> FLOCK") && strings.HasSuffix(field, inode) {
					blocked = true
				}
			}
		}
		if !blocked {
			time.Sleep(time.Millisecond)
		}
	}
	close(release)
	if err := <-written; err != nil {
		t.Fatal(err)
	}
	var next model.Snapshot
	select {
	case next = <-loaded:
	case <-time.After(5 * time.Second):
		t.Fatal("load deadlocked after archive publication")
	}
	if !blocked {
		t.Fatal("reader did not reach the task generation lock before retry publication")
	}
	meta := loader.TaskMetadata()["worker"]
	a := metadataReuseAgent(t, next)
	if meta.Attempts != 1 || meta.Status != TaskFailed || a.Status != model.Failed || lastAssistant(a) != "generation 1" || strings.Contains(fmt.Sprint(a.Entries), "generation 0") {
		t.Fatalf("mixed generation: meta=%+v agent=%+v", meta, a)
	}
	if old["worker"].Attempts != 0 || old["worker"].Status != TaskDone || first.Revision == next.Revision {
		t.Fatal("published metadata changed in place or revision failed to advance")
	}
	delete(old, "worker")
	if len(loader.TaskMetadata()) != 1 {
		t.Fatal("caller map aliases loader state")
	}
}

func TestTaskMetadataReuseFailedReadAndParseWarning(t *testing.T) {
	if isolate(t) {
		return
	}
	m, task := metadataReuseFixture(t)
	var loader Loader
	loader.Load(m)
	if err := os.WriteFile(filepath.Join(task, "events.jsonl"), []byte("{broken\n"), 0600); err != nil {
		t.Fatal(err)
	}
	snap := loader.Load(m)
	if len(snap.Warnings) == 0 || len(loader.TaskMetadata()) != 1 {
		t.Fatal("event parse warning hid a valid metadata read")
	}
	metaPath := filepath.Join(task, "meta.json")
	info, err := os.Stat(metaPath)
	if err != nil {
		t.Fatal(err)
	}
	// Keep inode, length and mtime unchanged to force the failure to occur
	// in the locked fresh read rather than the stamp optimization.
	if err := os.WriteFile(metaPath, []byte(strings.Repeat("!", int(info.Size()))), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(metaPath, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	snap = loader.Load(m)
	if len(loader.TaskMetadata()) != 0 || len(snap.Agents) != 2 || len(snap.Warnings) == 0 || !strings.Contains(snap.Warnings[0], "后台任务 worker") {
		t.Fatal("failed locked read lost its reason, reused cached metadata or hid the existing member")
	}
	// Early loadTasks failure must also clear last-load eligibility.
	m, task = metadataReuseFixture(t)
	loader = Loader{}
	loader.Load(m)
	if err := os.Rename(filepath.Dir(task), filepath.Dir(task)+"-away"); err != nil {
		t.Fatal(err)
	}
	loader.Load(m)
	if len(loader.TaskMetadata()) != 0 {
		t.Fatal("directory failure reused a prior load's metadata")
	}
}

func TestTaskMetadataReuseMatchesDiskV2(t *testing.T) {
	if isolate(t) {
		return
	}
	m, task := metadataReuseFixture(t)
	var loader Loader
	loader.Load(m)
	disk, err := ReadTask("worker")
	if err != nil || !reflect.DeepEqual(loader.TaskMetadata()["worker"], disk) {
		t.Fatalf("v2 metadata changed: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(task, "meta.json"))
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		t.Fatal(err)
	}
	if string(fields["version"]) != "2" || taskKind.Current != 2 || fields["ledger_dispatch"] != nil {
		t.Fatal("R5 task-meta contract changed")
	}
}
