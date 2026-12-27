package providers

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
	"time"
)

func legacyTaskFileStampForTest(info os.FileInfo) string {
	st := info.Sys().(*syscall.Stat_t)
	csec, cnsec := taskMetaCtimePartsForTest(info)
	return fmt.Sprintf("%d/%d/%d/%d/%d/%d/%o", st.Dev, st.Ino, info.Size(), info.ModTime().UnixNano(), csec, cnsec, info.Mode())
}

func taskMetaCtimePartsForTest(info os.FileInfo) (int64, int64) {
	ct := taskMetaCtime(info)
	return ct.Unix(), int64(ct.Nanosecond())
}

func TestTaskFileStampMatchesLegacyFormat(t *testing.T) {
	dir := t.TempDir()
	reg := filepath.Join(dir, "meta.json")
	if err := os.WriteFile(reg, []byte(`{"id":"x"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(dir, "wrapper.sh")
	if err := os.WriteFile(exe, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	sym := filepath.Join(dir, "link")
	if err := os.Symlink(reg, sym); err != nil {
		t.Fatal(err)
	}

	for _, p := range []string{dir, reg, exe, sym} {
		info, err := os.Lstat(p)
		if err != nil {
			t.Fatalf("Lstat(%s): %v", p, err)
		}
		got := taskFileStamp(info)
		want := legacyTaskFileStampForTest(info)
		if got != want {
			t.Fatalf("taskFileStamp(%s) = %q, want %q", p, got, want)
		}
	}

	info, err := os.Lstat(reg)
	if err != nil {
		t.Fatal(err)
	}
	allocs := testing.AllocsPerRun(200, func() {
		if s := taskFileStamp(info); s == "" {
			t.Fatal("empty stamp")
		}
	})
	if allocs > 1 {
		t.Fatalf("taskFileStamp allocs = %v, want <= 1", allocs)
	}
}

func TestListSessionTaskRefsReadOnlyParityAndUpdates(t *testing.T) {
	base := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
	tasksRoot, err := TasksDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(tasksRoot, 0o700); err != nil {
		t.Fatal(err)
	}

	writeTask := func(m TaskMeta) {
		t.Helper()
		m.ProtocolVersion = TaskProtocolVersion
		d := filepath.Join(tasksRoot, m.ID)
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
		b, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "meta.json"), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// Unrelated corrupt sibling must be tolerated leniency-style.
	corruptDir := filepath.Join(tasksRoot, "corrupt-task")
	if err := os.MkdirAll(corruptDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(corruptDir, "meta.json"), []byte("{invalid"), 0o600); err != nil {
		t.Fatal(err)
	}

	t0 := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	writeTask(TaskMeta{
		ID: "task-no-sess", TaskID: "task-no-sess", Engine: "claude", CLI: "claude",
		Status: TaskQueued, Created: t0,
	})
	writeTask(TaskMeta{
		ID: "task-live", TaskID: "task-live", Engine: "claude", CLI: "claude",
		SessionID: "sess-1", NativeHome: "/tmp/h1", Name: "worker-a",
		Worktree: &TaskWorktree{Path: "/tmp/wt-a"},
		Status:   TaskRunning, Created: t0.Add(time.Minute),
		Report: &TaskReport{Status: "done", Summary: "heavy payload"},
	})
	fin := t0.Add(3 * time.Minute)
	writeTask(TaskMeta{
		ID: "task-ended", TaskID: "task-ended", Engine: "codex", CLI: "codex",
		SessionID: "sess-2", Name: "worker-b",
		Status: TaskDone, Created: t0.Add(2 * time.Minute), Finished: &fin,
	})

	refs, err := ListSessionTaskRefsReadOnly()
	if err != nil {
		t.Fatalf("ListSessionTaskRefsReadOnly: %v", err)
	}
	if len(refs) != 2 {
		t.Fatalf("refs = %+v, want 2 session-bound entries", refs)
	}
	slices.SortFunc(refs, func(a, b SessionTaskRef) int {
		if a.ID < b.ID {
			return -1
		}
		if a.ID > b.ID {
			return 1
		}
		return 0
	})
	if refs[0].ID != "task-ended" || !refs[0].Ended || refs[0].SessionID != "sess-2" || refs[0].Name != "worker-b" {
		t.Fatalf("ended ref mismatch: %+v", refs[0])
	}
	if refs[1].ID != "task-live" || refs[1].Ended || refs[1].SessionID != "sess-1" || refs[1].WorktreePath != "/tmp/wt-a" {
		t.Fatalf("live ref mismatch: %+v", refs[1])
	}

	// Second warm call hits raw cache cleanly; transitioning task-live to done
	// must be reflected immediately on the next call.
	refsWarm, err := ListSessionTaskRefsReadOnly()
	if err != nil || len(refsWarm) != 2 {
		t.Fatalf("warm ListSessionTaskRefsReadOnly: %v %+v", err, refsWarm)
	}
	writeTask(TaskMeta{
		ID: "task-live", TaskID: "task-live", Engine: "claude", CLI: "claude",
		SessionID: "sess-1", NativeHome: "/tmp/h1", Name: "worker-a-renamed",
		Worktree: &TaskWorktree{Path: "/tmp/wt-a"},
		Status:   TaskDone, Created: t0.Add(time.Minute), Finished: &fin,
	})
	refsUpdated, err := ListSessionTaskRefsReadOnly()
	if err != nil {
		t.Fatal(err)
	}
	idx := slices.IndexFunc(refsUpdated, func(r SessionTaskRef) bool { return r.ID == "task-live" })
	if idx < 0 || !refsUpdated[idx].Ended || refsUpdated[idx].Name != "worker-a-renamed" {
		t.Fatalf("updated ref mismatch: %+v", refsUpdated)
	}
}

func TestModelDiscoveryCachesInvalidateOnEdit(t *testing.T) {
	dir := t.TempDir()
	home := filepath.Join(dir, "home")
	cwd := filepath.Join(dir, "proj")
	claudeHome := filepath.Join(home, ".claude")
	if err := os.MkdirAll(claudeHome, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cwd, 0o700); err != nil {
		t.Fatal(err)
	}

	settingsA := filepath.Join(dir, "override-a.json")
	settingsB := filepath.Join(dir, "override-b.json")
	if err := os.WriteFile(settingsA, []byte(`{"availableModels":["model-alpha"],"enforceAvailableModels":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(settingsB, []byte(`{"availableModels":["model-beta"],"enforceAvailableModels":true}`), 0o600); err != nil {
		t.Fatal(err)
	}

	wrapper := filepath.Join(dir, "myclaude")
	if err := os.WriteFile(wrapper, []byte("#!/bin/sh\nexec claude --settings "+settingsA+" \"$@\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	discover := func() DiscoverLocalModelsResult {
		return DiscoverLocalModelsDetailed(ModelDiscoveryOptions{
			Engine:         "claude",
			NativeHome:     claudeHome,
			HomeDir:        home,
			CWD:            cwd,
			ExecutablePath: wrapper,
		})
	}

	first := discover()
	if !first.Restricted || len(first.Models) != 1 || first.Models[0].ID != "model-alpha" {
		t.Fatalf("first discovery = %+v, want restricted [model-alpha]", first)
	}
	// Warm hit returns an isolated copy.
	second := discover()
	if !second.Restricted || len(second.Models) != 1 || second.Models[0].ID != "model-alpha" {
		t.Fatalf("second discovery = %+v", second)
	}

	// Equal-length settings edit within the same coarse clock tick must never
	// serve stale cached data, and once stable must cache cleanly and still
	// invalidate on a subsequent equal-length edit.
	if err := os.WriteFile(settingsA, []byte(`{"availableModels":["model-alph2"],"enforceAvailableModels":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	afterSameTick := discover()
	if len(afterSameTick.Models) != 1 || afterSameTick.Models[0].ID != "model-alph2" {
		t.Fatalf("after same-tick equal-length settings edit = %+v, want [model-alph2]", afterSameTick)
	}
	if st, err := os.Stat(settingsA); err == nil {
		_ = StampTranscript(st).WaitStable(t.Context())
	}
	if warmStable := discover(); len(warmStable.Models) != 1 || warmStable.Models[0].ID != "model-alph2" {
		t.Fatalf("warm stable discovery = %+v, want [model-alph2]", warmStable)
	}
	if err := os.WriteFile(settingsA, []byte(`{"availableModels":["model-alph3"],"enforceAvailableModels":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	afterSettingsEdit := discover()
	if len(afterSettingsEdit.Models) != 1 || afterSettingsEdit.Models[0].ID != "model-alph3" {
		t.Fatalf("after settings edit = %+v, want [model-alph3]", afterSettingsEdit)
	}

	// Updating wrapper script target (equal byte length!) invalidates immediately.
	if st, err := os.Stat(wrapper); err == nil {
		_ = StampTranscript(st).WaitStable(t.Context())
	}
	_ = discover() // populate stable wrapper cache entry
	if err := os.WriteFile(wrapper, []byte("#!/bin/sh\nexec claude --settings "+settingsB+" \"$@\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	afterWrapperEdit := discover()
	if len(afterWrapperEdit.Models) != 1 || afterWrapperEdit.Models[0].ID != "model-beta" {
		t.Fatalf("after wrapper edit = %+v, want [model-beta]", afterWrapperEdit)
	}
}
