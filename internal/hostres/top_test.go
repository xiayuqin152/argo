//go:build linux

package hostres

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

type topProc struct {
	ppid  int
	comm  string
	ticks uint64
	cwd   string
}

func writeTopProcs(t *testing.T, proc string, procs map[int]topProc) {
	t.Helper()
	for pid, p := range procs {
		dir := filepath.Join(proc, fmt.Sprint(pid))
		os.RemoveAll(dir)
		os.MkdirAll(dir, 0o755)
		line := fmt.Sprintf("%d (%s) S %d 1 1 0 -1 0 0 0 0 0 %d 0 0 0 20 0 1 0 %d 1000 10\n", pid, p.comm, p.ppid, p.ticks, pid)
		os.WriteFile(filepath.Join(dir, "stat"), []byte(line), 0o644)
		if p.cwd != "" {
			os.Symlink(p.cwd, filepath.Join(dir, "cwd"))
		}
	}
}

// FT25-03: a minute point names its top CPU users (share of the whole
// machine): Loom's own by owner, other processes by the workspace their
// working directory is in, else by process name. Same names add up.
func TestMinutePointsNameTheirTopCPUUsers(t *testing.T) {
	proc := fakeProc(t) // loadavg, meminfo, stat (pids 100–600 from fakeProc are left as they are)
	baseCounters().write(t, proc)
	work := t.TempDir()
	repo := filepath.Join(work, "fix-xxx")
	os.MkdirAll(filepath.Join(repo, "pkg"), 0o755)
	base := map[int]topProc{
		700: {1, "bash", 0, ""},                         // terminal shell of ws1
		701: {700, "go", 0, ""},                         //   go test under it
		702: {700, "go", 0, ""},                         //   a second go: same owner, adds up
		710: {1, "node", 0, filepath.Join(repo, "pkg")}, // outside Loom, in a workspace root
		720: {1, "chrome", 0, "/"},                      // outside Loom and every workspace
		730: {1, "sleep", 0, ""},                        // idle
	}
	writeTopProcs(t, proc, base)
	clk := &clock{t: time.Date(2026, 11, 6, 14, 30, 0, 0, time.UTC)}
	m := New(Options{Proc: proc, Sys: standardSys(t), DiskPath: t.TempDir(), LoomdPID: 100, Now: clk.now, CPUs: func() int { return 4 },
		Owners: func() (ProcOwners, error) {
			return ProcOwners{
				Workspaces: []OwnerWorkspace{{ID: "ws1", Name: "loom/fix-xxx", Roots: []string{repo}}},
				Terminals:  []OwnerTerminal{{ID: "t1", WS: "ws1", Title: "go test", PID: 700}},
			}, nil
		}})
	m.tick(clk.now()) // baseline
	clk.add(time.Minute)
	// One minute on 4 CPUs = 24000 ticks. go: 6000+3840 = 41 %; node 20 %;
	// chrome 5 %; sleep 0.
	bump := map[int]uint64{701: 6000, 702: 3840, 710: 4800, 720: 1200}
	next := map[int]topProc{}
	for pid, p := range base {
		p.ticks += bump[pid]
		next[pid] = p
	}
	writeTopProcs(t, proc, next)
	c := baseCounters()
	c.user += 1600
	c.idle += 400
	c.write(t, proc)
	m.tick(clk.now())
	pts := m.history.after(time.Time{})
	if len(pts) != 1 {
		t.Fatalf("%d points", len(pts))
	}
	got := fmt.Sprint(pts[0].Top)
	want := "[{loom/fix-xxx · go test 41} {loom/fix-xxx · node 20} {chrome 5}]"
	if got != want {
		t.Fatalf("top\n got %s\nwant %s", got, want)
	}
	// The owners could not be read: process names only, the point is kept.
	m.o.Owners = func() (ProcOwners, error) { return ProcOwners{}, fmt.Errorf("ptyd 不可用") }
	clk.add(time.Minute)
	for pid, p := range next {
		p.ticks += bump[pid]
		next[pid] = p
	}
	writeTopProcs(t, proc, next)
	m.tick(clk.now())
	pts = m.history.after(time.Time{})
	if got := fmt.Sprint(pts[1].Top); got != "[{go 41} {node 20} {chrome 5}]" {
		t.Fatalf("without owners: %s", got)
	}
}

// BenchmarkTopUsersRealProc is FT25-03's cost per minute point on this
// machine: a full process scan and the labels (no owners).
//
//	go test -run '^$' -bench TopUsersRealProc -benchmem ./internal/hostres
func BenchmarkTopUsersRealProc(b *testing.B) {
	m := New(Options{})
	m.topUsers(time.Now())
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		m.topUsers(time.Now().Add(time.Duration(i+1) * time.Minute))
	}
}
