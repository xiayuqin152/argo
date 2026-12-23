package schedule

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/statefile"
)

// fileState reads what is on disk, not the service's memory.
func (f *fixture) fileState() savedState {
	f.t.Helper()
	doc, _, _, err := loadState(f.path)
	if err != nil {
		f.t.Fatal(err)
	}
	return doc
}

func runsFor(runs []Run, itemID string) int {
	n := 0
	for _, r := range runs {
		if r.ItemID == itemID {
			n++
		}
	}
	return n
}

// breakSave blocks writes with a non-empty directory (even for root).
// Repair brings back the last committed ledger, as after a failed rename.
func (f *fixture) breakSave() func() {
	f.t.Helper()
	backup := f.path + ".saved"
	if err := os.Rename(f.path, backup); err != nil {
		f.t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(f.path, "x"), 0o700); err != nil {
		f.t.Fatal(err)
	}
	return func() {
		if err := os.RemoveAll(f.path); err != nil {
			f.t.Fatal(err)
		}
		if err := os.Rename(backup, f.path); err != nil {
			f.t.Fatal(err)
		}
	}
}

func TestPendingMissedStaysWithDeletedItem(t *testing.T) {
	f := newFixture(t)
	old := f.createWith("巡检", func(it *Item) { it.Cron = "*/5 * * * *" })
	plan := f.clk.Now().Add(5 * time.Minute)
	f.clk.Set(plan.Add(20 * time.Second))
	repair := f.breakSave()
	f.svc.markMissed(f.clk.Now())
	repair()
	if err := f.svc.Delete(old.ID); err != nil {
		t.Fatal(err)
	}

	// A same-name replacement gets its own live slot during the undo window.
	replacement := f.createWith(old.Name, func(*Item) {})
	live := plan.Add(time.Minute)
	f.clk.Set(live)
	f.svc.Tick(live)
	st := f.fileState()
	if len(st.Runs) != 1 || st.Runs[0].ItemID != replacement.ID || st.Runs[0].Status != RunRunning ||
		!st.Runs[0].Plan.Equal(live) || len(st.Notices) != 0 || f.agent.count() != 1 {
		t.Fatalf("deleted item affected replacement: %+v", st)
	}

	// Undo restores the original cursor, so its pending downtime slot must
	// still be treated as missed, never as a new dispatch.
	if _, err := f.svc.Restore(old.ID); err != nil {
		t.Fatal(err)
	}
	f.svc.Tick(live)
	f.svc.Tick(live)
	if runs, _ := f.svc.Runs(old.ID, 10); len(runs) != 1 || runs[0].Status != RunMissed || !runs[0].Plan.Equal(plan) ||
		len(f.svc.Notices()) != 1 || f.agent.count() != 1 {
		t.Fatalf("undo lost pending downtime: runs=%+v starts=%d", runs, f.agent.count())
	}
}

func TestDeleteBeforeDispatchDoesNotLaunchOldItem(t *testing.T) {
	f := newFixture(t)
	f.createWith("先派发", func(*Item) {})
	old := f.createWith("巡检", func(*Item) {})
	var replacement Item
	f.svc.opts.Agent = hookedAgent{fakeAgent: f.agent, afterStart: func() {
		if f.agent.count() == 1 {
			// Both rounds are committed, but only the first has reached Start.
			if err := f.svc.Delete(old.ID); err != nil {
				t.Fatal(err)
			}
			replacement = f.createWith(old.Name, func(*Item) {})
		}
	}}
	plan := f.clk.Now().Add(time.Minute)
	f.clk.Set(plan)
	f.svc.Tick(plan)
	if f.agent.count() != 1 || f.inflightRun(old.ID) != "" {
		t.Fatalf("deleted pending round launched: starts=%d runs=%+v", f.agent.count(), f.fileState().Runs)
	}
	if _, err := f.svc.Restore(old.ID); err != nil {
		t.Fatal(err)
	}
	if runs, _ := f.svc.Runs(old.ID, 10); len(runs) != 1 || runs[0].Status != RunSkipped || runs[0].TaskID != "" {
		t.Fatalf("undo found a phantom running round: %+v", runs)
	}
	if err := f.svc.Delete(old.ID); err != nil {
		t.Fatal(err)
	}
	f.svc.Tick(plan.Add(time.Minute))
	if f.inflightRun(replacement.ID) == "" || f.agent.count() != 2 {
		t.Fatalf("replacement failed to run: %+v", f.fileState().Runs)
	}
}

type shellWithCleanupHook struct {
	*fakeShell
	beforeKill func()
}

func (sh shellWithCleanupHook) Kill(id string) error {
	sh.beforeKill()
	return sh.fakeShell.Kill(id)
}

func TestDeleteDuringShellCleanupSkipsPendingLaunch(t *testing.T) {
	f := newFixture(t)
	item := f.createWith("巡检", func(it *Item) {
		it.Mode, it.CLI, it.Autonomy, it.Prompt, it.Command = ModeShell, "", "", "", "./check.sh"
	})
	f.svc.opts.Shell = shellWithCleanupHook{f.shell, func() {
		if err := f.svc.Delete(item.ID); err != nil {
			t.Fatal(err)
		}
	}}
	prev, err := f.svc.RunNow(item.ID)
	if err != nil {
		t.Fatal(err)
	}
	f.shell.set(prev.TerminalID, ShellState{ExitCode: intp(0)})
	f.svc.finish(prev.ID, RunDone, "退出码 0", nil, f.clk.Now())
	f.svc.Tick(f.clk.Now().Add(time.Minute))
	if f.shell.count() != 1 || f.svc.Running() != 0 || len(f.shell.killed()) != 1 {
		t.Fatalf("deleted during cleanup: starts=%d runs=%+v", f.shell.count(), f.fileState().Runs)
	}
}

// Delete takes the item out at once; Restore within the window puts back the
// same ID, position, enabled state, cursor and history, and only once.
func TestDeleteThenRestoreKeepsItemAndRuns(t *testing.T) {
	f := newFixture(t)
	a := f.create(agentItem("巡检"))
	f.create(agentItem("周报"))
	f.enable(a.ID)
	if _, err := f.svc.RunNow(a.ID); err != nil {
		t.Fatal(err)
	}
	cursor := f.svc.doc.Cursors[a.ID]

	if err := f.svc.Delete(a.ID); err != nil {
		t.Fatal(err)
	}
	if snap := f.svc.Snapshot(); len(snap.Items) != 1 || snap.Items[0].Name != "周报" {
		t.Fatalf("deleted item still listed: %+v", snap.Items)
	}
	if doc := f.fileState(); len(doc.Items) != 1 || runsFor(doc.Runs, a.ID) != 1 {
		t.Fatalf("file after delete: items=%d runs=%d, want 1 item and the run kept for undo", len(doc.Items), runsFor(doc.Runs, a.ID))
	}
	if got := f.svc.RunsBetween(time.Time{}, f.clk.Now().Add(time.Hour)); len(got) != 0 {
		t.Fatalf("digest sees runs of a deleted item: %+v", got)
	}

	back, err := f.svc.Restore(a.ID)
	if err != nil {
		t.Fatal(err)
	}
	snap := f.svc.Snapshot()
	if back.ID != a.ID || snap.Items[0].ID != a.ID || !snap.Items[0].Enabled || snap.Items[0].LastRun == nil {
		t.Fatalf("restored = %+v, list = %+v", back, snap.Items)
	}
	if !f.fileState().Cursors[a.ID].Equal(cursor) {
		t.Fatalf("cursor not restored")
	}
	if _, err := f.svc.Restore(a.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second restore = %v, want ErrNotFound", err)
	}
}

// After UndoWindow the next tick removes the runs from the file and undo is
// refused; a restart inside the window drops them too.
func TestDeletedRunsArePurgedAfterUndoWindow(t *testing.T) {
	f := newFixture(t)
	a := f.create(agentItem("巡检"))
	if _, err := f.svc.RunNow(a.ID); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.Delete(a.ID); err != nil {
		t.Fatal(err)
	}
	f.svc.Tick(f.clk.Now().Add(UndoWindow - time.Second))
	if runsFor(f.fileState().Runs, a.ID) != 1 {
		t.Fatal("runs purged before the undo window ended")
	}
	f.svc.Tick(f.clk.Now().Add(UndoWindow))
	if runsFor(f.fileState().Runs, a.ID) != 0 {
		t.Fatal("runs kept after the undo window")
	}
	if _, err := f.svc.Restore(a.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("restore after the window = %v", err)
	}

	b := f.create(agentItem("周报"))
	if _, err := f.svc.RunNow(b.ID); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.Delete(b.ID); err != nil {
		t.Fatal(err)
	}
	f.svc.Close()
	again, err := New(f.svc.opts)
	if err != nil {
		t.Fatal(err)
	}
	if runsFor(again.doc.Runs, b.ID) != 0 {
		t.Fatal("a restart kept runs whose undo window died with the process")
	}
}

// A failed write leaves nothing half done: Delete keeps the item, a failed
// purge or restore is retried and then succeeds.
func TestUndoWritesFailCleanlyAndRetry(t *testing.T) {
	f := newFixture(t)
	a := f.create(agentItem("巡检"))
	if _, err := f.svc.RunNow(a.ID); err != nil {
		t.Fatal(err)
	}

	repair := f.breakSave()
	if err := f.svc.Delete(a.ID); err == nil {
		t.Fatal("delete reported success with a broken state file")
	}
	repair()
	if len(f.svc.Snapshot().Items) != 1 || len(f.svc.trash) != 0 {
		t.Fatal("failed delete removed the item or left it in the trash")
	}

	if err := f.svc.Delete(a.ID); err != nil {
		t.Fatal(err)
	}
	repair = f.breakSave()
	if _, err := f.svc.Restore(a.ID); err == nil {
		t.Fatal("restore reported success with a broken state file")
	}
	repair()
	if _, err := f.svc.Restore(a.ID); err != nil {
		t.Fatalf("restore retry: %v", err)
	}

	if err := f.svc.Delete(a.ID); err != nil {
		t.Fatal(err)
	}
	repair = f.breakSave()
	f.svc.Tick(f.clk.Now().Add(UndoWindow))
	repair()
	if _, ok := f.svc.trash[a.ID]; !ok {
		t.Fatal("failed purge forgot the item before its runs were removed")
	}
	f.svc.Tick(f.clk.Now().Add(UndoWindow))
	if runsFor(f.fileState().Runs, a.ID) != 0 || len(f.svc.trash) != 0 {
		t.Fatal("purge was not retried")
	}
}

// A round that ends between delete and undo is recorded without a notice
// (the item is deleted) and shows up once the item is restored; the kept
// inflight slot refuses a second round meanwhile.
func TestRoundEndingWhileDeletedIsKeptForUndo(t *testing.T) {
	f := newFixture(t, func(o *Options) { o.PollInterval = time.Millisecond })
	a := f.create(agentItem("巡检"))
	if _, err := f.svc.RunNow(a.ID); err != nil {
		t.Fatal(err)
	}
	ch, unsubscribe := f.svc.Subscribe(t.Context())
	defer unsubscribe()
	if err := f.svc.Delete(a.ID); err != nil {
		t.Fatal(err)
	}
	f.agent.set("task-1", AgentState{Ended: true, Outcome: "reported_done", Summary: "CI 全绿"})
	waitFor(t, "round recorded", func() bool {
		r, _ := f.svc.Run(f.fileState().Runs[0].ID)
		return r.Status == RunDone
	})
	select {
	case n := <-ch:
		t.Fatalf("deleted item notified: %+v", n)
	case <-time.After(50 * time.Millisecond):
	}
	if _, err := f.svc.Restore(a.ID); err != nil {
		t.Fatal(err)
	}
	if last := f.svc.Snapshot().Items[0].LastRun; last == nil || last.Status != RunDone {
		t.Fatalf("restored item lost the round: %+v", last)
	}
}

func TestRestoreRoute(t *testing.T) {
	f := newFixture(t)
	a := f.create(agentItem("巡检"))
	mux := http.NewServeMux()
	f.svc.Register(mux)
	call := func(method, path string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(method, path, nil))
		return rec
	}
	if rec := call(http.MethodDelete, "/api/scheduled/tasks/"+a.ID); rec.Code != http.StatusOK {
		t.Fatalf("delete = %d %s", rec.Code, rec.Body)
	}
	rec := call(http.MethodPost, "/api/scheduled/tasks/"+a.ID+"/restore")
	var item Item
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &item) != nil || item.ID != a.ID {
		t.Fatalf("restore = %d %s", rec.Code, rec.Body)
	}
	if rec := call(http.MethodPost, "/api/scheduled/tasks/"+a.ID+"/restore"); rec.Code != http.StatusNotFound {
		t.Fatalf("second restore = %d, want 404", rec.Code)
	}
}

// BG123-01: after the purge rewrote the prompts in the state file, the
// service takes the file back, so its next save does not write the old
// text again.
func TestPurgedPromptIsNotWrittenBack(t *testing.T) {
	f := newFixture(t)
	item := agentItem("巡检")
	item.Prompt = "看 http://x.in/a"
	a := f.create(item)
	b, err := os.ReadFile(f.path)
	if err != nil {
		t.Fatal(err)
	}
	out, _ := statefile.RedactStrings(b, func(s string) string { return strings.ReplaceAll(s, "http://x.in/a", "[已清理]") })
	if err := os.WriteFile(f.path, out, 0600); err != nil {
		t.Fatal(err)
	}
	statefile.TextRewritten()
	f.enable(a.ID) // a save
	if doc := f.fileState(); doc.Items[0].Prompt != "看 [已清理]" || !doc.Items[0].Enabled {
		t.Fatalf("after the save: %+v", doc.Items[0])
	}
}

// BG212-02: the purge rewrites the file while the service's lock is held
// and the service has taken the new file before it lets a save run.
func TestPurgeRewritesTheScheduleUnderItsLock(t *testing.T) {
	f := newFixture(t)
	item := agentItem("巡检")
	item.Prompt = "看 http://x.in/a"
	f.create(item)
	if err := stateKind.WithTextLock(f.path, func() error {
		if f.svc.mu.TryLock() {
			f.svc.mu.Unlock()
			t.Error("the service lock was free during the rewrite")
		}
		b, _ := os.ReadFile(f.path)
		out, _ := statefile.RedactStrings(b, func(s string) string { return strings.ReplaceAll(s, "http://x.in/a", "[已清理]") })
		return os.WriteFile(f.path, out, 0600)
	}); err != nil {
		t.Fatal(err)
	}
	if got := f.svc.Snapshot().Items[0].Prompt; got != "看 [已清理]" {
		t.Fatalf("in memory after the rewrite: %q", got)
	}
}
