package providers

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestTaskExecutionFromPeerUsesKernelOwner(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	rt := callerFixtureProcess(t, "task", "_run", "worker")
	writeTaskFixture(t, TaskMeta{ID: "worker", Name: "actual worker", Run: "team", Status: TaskRunning, PID: rt.PID, ProcessStart: rt.ProcessStart, Created: time.Now()}, "")
	writeTaskFixture(t, TaskMeta{ID: "forged", Name: "wrong worker", Run: "other", Status: TaskRunning, Created: time.Now()}, "")
	t.Setenv("LOOM_TASK_ID", "forged")

	got, ok, err := TaskExecutionFromPeer(rt.PID)
	if err != nil || !ok || got.ID != "worker" || got.Name != "actual worker" {
		t.Fatalf("creator must come from process identity, not LOOM_TASK_ID: %+v ok=%v err=%v", got, ok, err)
	}
	if run, err := TaskRunIdentity(rt.PID, "", ""); err != nil || run != "team" {
		t.Fatalf("shared owner lookup changed team identity: %q %v", run, err)
	}
}

func TestTaskExecutionFromPeerDoesNotTrustClaimWithoutOwner(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	writeTaskFixture(t, TaskMeta{ID: "forged", Name: "wrong worker", Status: TaskRunning, Created: time.Now()}, "")
	t.Setenv("LOOM_TASK_ID", "forged")
	if got, ok, err := TaskExecutionFromPeer(os.Getpid()); err != nil || ok || got.ID != "" {
		t.Fatalf("environment-only claim became a creator: %+v ok=%v err=%v", got, ok, err)
	}
}

func TestTaskExecutionFromPeerRejectsSameProcessAmbiguity(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	rt := callerFixtureProcess(t, "task", "_run", "ambiguous")
	for _, id := range []string{"worker-a", "worker-b"} {
		writeTaskFixture(t, TaskMeta{ID: id, Status: TaskRunning, PID: rt.PID, ProcessStart: rt.ProcessStart, Created: time.Now()}, "")
	}
	if _, ok, err := TaskExecutionFromPeer(rt.PID); err == nil || ok || !strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("same-process ambiguity must fail explicitly: ok=%v err=%v", ok, err)
	}
}

func TestTaskExecutionFromPeerNarrowsUnreadableStoreToUnowned(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	writeTaskFixture(t, TaskMeta{ID: "present", Name: "worker", Status: TaskRunning, Created: time.Now()}, "")
	dir, err := TasksDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0); err != nil {
		t.Fatal(err)
	}
	// LIFO cleanup restores access before t.TempDir tries to remove the tree.
	t.Cleanup(func() {
		if err := os.Chmod(dir, 0700); err != nil {
			t.Errorf("restore tasks dir permission: %v", err)
		}
	})
	// Creator provenance is display-only: a peer authenticated before the
	// store became unreadable stays live as unowned instead of failing.
	got, ok, err := TaskExecutionFromPeer(os.Getpid())
	if err != nil || ok || got.ID != "" {
		t.Fatalf("permission-denied store must narrow to unowned: %+v ok=%v err=%v", got, ok, err)
	}
	// The team-identity gate keeps the same read fail-closed.
	if _, err := TaskRunIdentity(os.Getpid(), "", ""); err == nil {
		t.Fatal("TaskRunIdentity must still refuse on an unreadable task store")
	}
}

func TestReadTaskReadOnlyKeepsLegacyBytes(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	dir := mustTaskDir(t, "legacy")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "meta.json")
	raw := []byte(`{"version":0,"id":"legacy","name":"legacy worker","status":"completed"}` + "\n")
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	got, err := ReadTaskReadOnly("legacy")
	if err != nil || got.Status != TaskDone {
		t.Fatalf("legacy in-memory migration: %+v %v", got, err)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(raw) {
		t.Fatalf("read-only projection rewrote legacy metadata:\nbefore %q\nafter  %q", raw, after)
	}
}
