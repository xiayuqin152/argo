package schedule

import (
	"fmt"
	"path/filepath"
	"testing"
	"time"
)

func (f *fixture) inflightRun(itemID string) string {
	f.svc.mu.Lock()
	defer f.svc.mu.Unlock()
	return f.svc.inflight[itemID]
}

func findRun(runs []Run, id string) (Run, int) {
	var found Run
	n := 0
	for _, r := range runs {
		if r.ID == id {
			found, n = r, n+1
		}
	}
	return found, n
}

// BG483-01: 1100 rounds of another item are recorded while a long round
// runs. The ledger trim drops only the oldest finished rounds, so the long
// round still ends with its result, frees the item, and the next slot runs.
func TestRunningRoundSurvivesLedgerTrim(t *testing.T) {
	f := newFixture(t)
	long := f.createWith("长任务", func(*Item) {})
	other := f.create(agentItem("每分钟检查"))
	now := f.clk.Now()
	f.svc.Tick(now.Add(time.Minute))
	runID := f.inflightRun(long.ID)
	if runID == "" {
		t.Fatal("round not started")
	}
	f.svc.mu.Lock()
	next := f.svc.doc.clone()
	for i := range 1100 {
		at := now.Add(time.Duration(i) * time.Second)
		next.Runs = append(next.Runs, Run{ID: fmt.Sprintf("o-%d", i), ItemID: other.ID, Trigger: TriggerManual, Status: RunDone, Started: at, Finished: &at})
	}
	err := f.svc.saveLocked(next)
	f.svc.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}

	f.svc.finish(runID, RunDone, "CI 全绿", nil, now.Add(time.Hour))
	runs := f.fileState().Runs
	if r, n := findRun(runs, runID); n != 1 || r.Status != RunDone || r.Summary != "CI 全绿" {
		t.Fatalf("long round = %+v (%d records)", r, n)
	}
	if _, n := findRun(runs, "o-0"); len(runs) != 1000 || n != 0 {
		t.Fatalf("trim kept %d runs, oldest finished kept: %v", len(runs), n == 1)
	}
	f.svc.Tick(now.Add(2 * time.Minute))
	if f.svc.Running() != 1 || f.agent.count() != 2 {
		t.Fatalf("next slot after the trimmed round: running %d starts %d", f.svc.Running(), f.agent.count())
	}
}

// BG483-02: the result writes fail when a scheduled and a manual round end,
// and the retry in the next Tick fails once more. The results stay queued,
// are written exactly once by the Tick after the disk recovers, and that Tick
// frees both items: the scheduled one runs its due slot instead of skipping
// it, the manual one (nothing due) is left idle.
func TestFailedResultWriteIsRetriedByTick(t *testing.T) {
	f := newFixture(t)
	item := f.createWith("巡检", func(it *Item) { it.Notify = NotifyAlways })
	ch, unsubscribe := f.svc.Subscribe(t.Context())
	defer unsubscribe()
	now := f.clk.Now()
	f.svc.Tick(now.Add(time.Minute))
	runID := f.inflightRun(item.ID)
	manual, err := f.svc.RunNow(f.create(agentItem("手动")).ID)
	if err != nil {
		t.Fatal(err)
	}

	repair := f.breakSave()
	f.svc.finish(runID, RunDone, "CI 全绿", nil, now.Add(90*time.Second))
	f.svc.finish(manual.ID, RunDone, "", nil, now.Add(90*time.Second))
	f.svc.Tick(now.Add(2 * time.Minute))
	repair()
	if r, _ := f.svc.Run(runID); r.Status != RunRunning || f.inflightRun(item.ID) != runID || len(ch) != 0 {
		t.Fatalf("failed writes changed state: %+v inflight %q notices %d", r, f.inflightRun(item.ID), len(ch))
	}

	f.svc.Tick(now.Add(3 * time.Minute))
	tries := f.saveTries()
	f.svc.Tick(now.Add(3 * time.Minute))
	if f.saveTries() != tries {
		t.Fatal("written result stayed queued: an idle Tick wrote again")
	}
	st := f.fileState()
	if r, n := findRun(st.Runs, runID); n != 1 || r.Status != RunDone || r.Summary != "CI 全绿" || !r.Finished.Equal(now.Add(90*time.Second)) {
		t.Fatalf("queued result = %+v (%d records)", r, n)
	}
	if r, n := findRun(st.Runs, manual.ID); n != 1 || r.Status != RunDone {
		t.Fatalf("queued manual result = %+v (%d records)", r, n)
	}
	saved, published := 0, 0
	for _, n := range st.Notices {
		if n.RunID == runID {
			saved++
		}
	}
	for len(ch) > 0 {
		if n := <-ch; n.RunID == runID {
			published++
		}
	}
	if saved != 1 || published != 1 {
		t.Fatalf("result notices: file %d published %d", saved, published)
	}
	if f.agent.count() != 3 || f.svc.Running() != 1 || f.inflightRun(item.ID) == runID {
		t.Fatalf("items not freed: starts %d running %d", f.agent.count(), f.svc.Running())
	}
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(f.path), ".scheduled-*")); len(left) != 0 {
		t.Fatalf("temp files left: %v", left)
	}
}
