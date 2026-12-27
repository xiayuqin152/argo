//go:build linux

package hostres

import (
	"fmt"
	"runtime"
	"sync/atomic"
	"testing"
	"time"
)

// A slow scan must not race a faster one and overwrite the newer baseline
// with older ticks under a newer timestamp.
func TestProcessesSerializesScanAndBaseline(t *testing.T) {
	m, proc, clk := procModule(t, false)
	procs := baseProcs()
	writeProcs(t, proc, procs)
	if _, err := m.Processes(owners()); err != nil {
		t.Fatal(err)
	}
	clk.add(5 * time.Second)

	realTree := procTreeFn
	t.Cleanup(func() { procTreeFn = realTree })
	var calls, active, maxActive int32
	entered := make(chan int32, 2)
	gate := make(chan struct{})
	procTreeFn = func(root string) (*tree, error) {
		n := atomic.AddInt32(&active, 1)
		for {
			mx := atomic.LoadInt32(&maxActive)
			if n <= mx || atomic.CompareAndSwapInt32(&maxActive, mx, n) {
				break
			}
		}
		idx := atomic.AddInt32(&calls, 1)
		entered <- idx
		if idx == 1 {
			<-gate
		}
		tr, err := realTree(root)
		atomic.AddInt32(&active, -1)
		return tr, err
	}

	done := make(chan error, 2)
	go func() { _, err := m.Processes(owners()); done <- err }()
	select {
	case idx := <-entered:
		if idx != 1 {
			t.Fatalf("first scan index = %d", idx)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("first scan never started")
	}
	go func() { _, err := m.Processes(owners()); done <- err }()
	select {
	case idx := <-entered:
		t.Fatalf("second scan entered procTree while first held the lock (idx %d)", idx)
	case <-time.After(150 * time.Millisecond):
	}
	close(gate)
	select {
	case idx := <-entered:
		if idx != 2 {
			t.Fatalf("second scan index = %d", idx)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("second scan never started after the first released the lock")
	}
	for i := 0; i < 2; i++ {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	if mx := atomic.LoadInt32(&maxActive); mx != 1 {
		t.Fatalf("concurrent procTree scans = %d, want 1", mx)
	}

	// The baseline kept by the two serialized scans is the newer one.
	clk.add(5 * time.Second)
	procs[221] = procRow{ppid: procs[221].ppid, start: procs[221].start, ticks: procs[221].ticks + 400, rss: procs[221].rss} // 4 s of CPU in 5 s = 80%
	writeProcs(t, proc, procs)
	got, err := m.Processes(owners())
	if err != nil {
		t.Fatal(err)
	}
	if got.SpanSec != 5 || fmt.Sprint(items(got.Workspaces[0])) != "[Claude agent:2:80 bash terminal:2:0]" {
		t.Fatalf("span %v ws1 %v", got.SpanSec, items(got.Workspaces[0]))
	}
}

// A lazy scan that temporarily skips an owner must not drop that process's
// baseline: when it reappears, its CPU is measured from its own previous
// sample instead of counting all lifetime ticks over the new window.
func TestProcessesKeepsRecentBaselineAcrossMaskedLazyScan(t *testing.T) {
	m, proc, clk := procModule(t, true)
	procs := baseProcs()
	writeProcs(t, proc, procs)
	if _, err := m.Processes(owners()); err != nil {
		t.Fatal(err)
	}

	clk.add(2 * time.Second)
	o := owners()
	o.Terminals = []OwnerTerminal{o.Terminals[0], o.Terminals[2]} // t2 (agent 220/221) not scanned
	if _, err := m.Processes(o); err != nil {
		t.Fatal(err)
	}

	clk.add(2 * time.Second)
	procs[221] = procRow{ppid: procs[221].ppid, start: procs[221].start, ticks: procs[221].ticks + 10, rss: procs[221].rss} // 10 ticks over the 4 s since the first scan = 2.5%
	writeProcs(t, proc, procs)
	got, err := m.Processes(owners())
	if err != nil {
		t.Fatal(err)
	}
	if got.SpanSec != 2 {
		t.Fatalf("span = %v, want 2", got.SpanSec)
	}
	var agent *ProcItem
	for i := range got.Workspaces[0].Items {
		if got.Workspaces[0].Items[i].ID == "t2" {
			agent = &got.Workspaces[0].Items[i]
		}
	}
	if agent == nil || agent.CPU == nil || *agent.CPU != 2.5 {
		t.Fatalf("agent after masked scan = %+v, want CPU 2.5", agent)
	}
}

// A merged bucket's span is the sum of its points' actual spans, not the
// point count times the last span.
func TestMergeBucketSumsActualSpans(t *testing.T) {
	base := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	pts := []Point{
		{At: base.Add(1 * time.Minute), SpanSec: 60, CPU: ptr(10.0)},
		{At: base.Add(2 * time.Minute), SpanSec: 120, CPU: ptr(30.0)},
		{At: base.Add(3 * time.Minute), SpanSec: 60, CPU: ptr(20.0)},
		{At: base.Add(6 * time.Minute), SpanSec: 17.3, CPU: ptr(5.0)},
	}
	got := aggregate(pts, 5*time.Minute, time.Minute)
	if len(got) != 2 {
		t.Fatalf("len(got) = %d, want 2", len(got))
	}
	if got[0].SpanSec != 240 {
		t.Fatalf("first bucket span = %v, want 240", got[0].SpanSec)
	}
	if got[0].CPU == nil || *got[0].CPU != 20 || got[0].Max == nil || got[0].Max.CPU == nil || *got[0].Max.CPU != 30 {
		t.Fatalf("first bucket = %+v", got[0])
	}
	if got[1].SpanSec != 17.3 {
		t.Fatalf("second bucket span = %v, want 17.3", got[1].SpanSec)
	}
}

func TestProcessesBaselineTimesLiveOnModuleAndAreClearedOnReset(t *testing.T) {
	m, proc, _ := procModule(t, false)
	writeProcs(t, proc, baseProcs())
	if _, err := m.Processes(owners()); err != nil {
		t.Fatal(err)
	}
	if m.procPrev == nil || m.procPrevTimes == nil || len(m.procPrevTimes) != len(m.procPrev) {
		t.Fatalf("baseline state: prev=%d times=%d", len(m.procPrev), len(m.procPrevTimes))
	}
	m.resetBaseline()
	if m.procPrev != nil || m.procPrevTimes != nil || !m.procPrevAt.IsZero() {
		t.Fatalf("resetBaseline left state: prev=%v times=%v at=%v", m.procPrev, m.procPrevTimes, m.procPrevAt)
	}
}

func scannedModuleForGC(t *testing.T) *Module {
	t.Helper()
	m, proc, _ := procModule(t, false)
	writeProcs(t, proc, baseProcs())
	if _, err := m.Processes(owners()); err != nil {
		t.Fatal(err)
	}
	return m
}

// The baseline timestamps live on Module, not in a package-level map, so a
// Module that is no longer referenced can be collected.
func TestProcessesModuleCanBeGarbageCollected(t *testing.T) {
	m := scannedModuleForGC(t)
	finalized := make(chan struct{})
	runtime.SetFinalizer(m, func(*Module) { close(finalized) })
	m = nil
	for i := 0; i < 100; i++ {
		runtime.GC()
		select {
		case <-finalized:
			return
		default:
			time.Sleep(5 * time.Millisecond)
		}
	}
	t.Fatal("Module with process baseline was not garbage collected")
}
