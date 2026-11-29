//go:build linux

package hostres

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// writeProcs writes /proc/<pid>/stat lines: pid → {ppid, start, ticks, rss pages}.
type procRow struct {
	ppid, start int
	ticks       uint64
	rss         uint64
}

// lazyProc marks a fixture whose kernel lists children per thread: each
// process gets task/<pid>/children, except that loomd's (100) children are
// listed under a second thread (101), the way a Go process forks.
var lazyProc = map[string]bool{}

func writeProcs(t *testing.T, root string, procs map[int]procRow) {
	t.Helper()
	entries, _ := os.ReadDir(root)
	for _, e := range entries {
		os.RemoveAll(filepath.Join(root, e.Name()))
	}
	if lazyProc[root] {
		self := fmt.Sprint(os.Getpid())
		if err := os.MkdirAll(filepath.Join(root, self, "task", self), 0755); err != nil {
			t.Fatal(err)
		}
		os.WriteFile(filepath.Join(root, self, "task", self, "children"), nil, 0644)
		kids := map[int][]string{}
		for pid, p := range procs {
			kids[p.ppid] = append(kids[p.ppid], fmt.Sprint(pid))
		}
		for pid := range procs {
			tid := pid
			if pid == 100 {
				os.MkdirAll(filepath.Join(root, "100", "task", "100"), 0755)
				os.WriteFile(filepath.Join(root, "100", "task", "100", "children"), nil, 0644)
				tid = 101
			}
			dir := filepath.Join(root, fmt.Sprint(pid), "task", fmt.Sprint(tid))
			if err := os.MkdirAll(dir, 0755); err != nil {
				t.Fatal(err)
			}
			os.WriteFile(filepath.Join(dir, "children"), []byte(strings.Join(kids[pid], " ")), 0644)
		}
	}
	for pid, p := range procs {
		dir := filepath.Join(root, fmt.Sprint(pid))
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
		// utime carries all ticks, stime 0; fields after ')' are numbered from 0.
		line := fmt.Sprintf("%d (p %d) S %d 1 1 0 -1 0 0 0 0 0 %d 0 0 0 20 0 1 0 %d 1000 %d\n", pid, pid, p.ppid, p.ticks, p.start, p.rss)
		if err := os.WriteFile(filepath.Join(dir, "stat"), []byte(line), 0644); err != nil {
			t.Fatal(err)
		}
	}
}

func baseProcs() map[int]procRow {
	return map[int]procRow{
		1:   {0, 1, 0, 10},
		100: {1, 100, 1000, 100},  // loomd
		150: {100, 150, 10, 5},    // a git loomd runs, claimed by nobody else
		200: {1, 200, 50, 20},     // ptyd
		210: {200, 210, 100, 30},  // terminal shell in ws1
		211: {210, 211, 400, 70},  //   make under it
		220: {200, 220, 10, 10},   // Agent terminal in ws1
		221: {220, 221, 800, 300}, //  claude
		230: {200, 230, 0, 8},     // terminal of a deleted workspace
		300: {1, 300, 100, 200},   // VS Code supervisor
		301: {300, 301, 100, 400},
		400: {1, 400, 10, 6},     // task runner (ws2)
		401: {400, 401, 90, 50},  //   task CLI
		500: {1, 500, 9999, 999}, // unrelated: never counted
	}
}

func owners() ProcOwners {
	return ProcOwners{
		Workspaces: []OwnerWorkspace{{ID: "ws1", Name: "前端"}, {ID: "ws2", Name: "后端", Project: "argo"}, {ID: "ws3", Name: "空闲"}},
		Terminals: []OwnerTerminal{
			{ID: "t1", WS: "ws1", Title: "bash", PID: 210},
			{ID: "t2", WS: "ws1", Title: "Claude", PID: 220, Run: "r1"},
			{ID: "t3", WS: "gone", Title: "old", PID: 230},
		},
		Tasks: []OwnerTask{{ID: "k1", Name: "修 bug", WS: "ws2", PID: 401, Start: "401", RunnerPID: 400, RunnerStart: "400"}},
	}
}

func procModule(t *testing.T, lazy bool) (*Module, string, *clock) {
	t.Helper()
	proc := t.TempDir()
	lazyProc[proc] = lazy
	clk := &clock{t: time.Date(2026, 11, 6, 2, 0, 0, 0, time.UTC)}
	m := New(Options{Proc: proc, Sys: t.TempDir(), DiskPath: t.TempDir(), LoomdPID: 100,
		PTYD: func() int { return 200 }, VSCode: func() int { return 300 },
		Now: clk.now, CPUs: func() int { return 8 }, Hostname: func() (string, error) { return "devbox", nil }})
	return m, proc, clk
}

// summary is "name kind:procs:cpu" per item, the shape assertions read.
func items(g ProcGroup) []string {
	out := []string{}
	for _, it := range g.Items {
		out = append(out, fmt.Sprintf("%s %s:%d:%v", it.Name, it.Kind, it.Processes, deref(it.CPU)))
	}
	return out
}

func TestProcessesAttributeByOwnerNotName(t *testing.T) {
	for _, lazy := range []bool{false, true} {
		t.Run(fmt.Sprintf("lazy=%v", lazy), func(t *testing.T) { testAttribution(t, lazy) })
	}
}

func testAttribution(t *testing.T, lazy bool) {
	m, proc, clk := procModule(t, lazy)
	procs := baseProcs()
	writeProcs(t, proc, procs)
	first, err := m.Processes(owners())
	if err != nil {
		t.Fatal(err)
	}
	if first.Total.CPU != nil || first.SpanSec != 0 {
		t.Fatalf("first scan has no CPU baseline: %+v", first.Total)
	}
	page := uint64(os.Getpagesize())
	// The tree shape: every pid once, the unrelated 500 nowhere.
	if first.Total.Processes != 12 || first.Total.RSS != 1199*page {
		t.Fatalf("total %+v", first.Total)
	}

	// 5 s later: CPU from the tick deltas, per core (100 = one core).
	clk.add(5 * time.Second)
	bump := func(pid int, d uint64) { p := procs[pid]; p.ticks += d; procs[pid] = p }
	bump(221, 400)                        // claude: 4 s of CPU in 5 s = 80%
	bump(211, 50)                         // make: 10%
	bump(301, 25)                         // VS Code: 5%
	procs[402] = procRow{400, 402, 30, 2} // a new child of the task runner: all 30 ticks are new
	writeProcs(t, proc, procs)
	got, _ := m.Processes(owners())
	if got.SpanSec != 5 {
		t.Fatalf("span %v", got.SpanSec)
	}
	want := map[string][]string{
		"workspaces": {"前端", "后端"}, // the idle ws3 has no row; heaviest first
		"前端":         {"Claude agent:2:80", "bash terminal:2:10"},
		"后端":         {"修 bug task:3:6"},
		"共用":         {"VS Code（所有工作区共用） vscode:2:5", "argo loomd:2:0", "ptyd ptyd:1:0"},
		"其他":         {"old terminal:1:0"},
	}
	names := []string{}
	for _, g := range got.Workspaces {
		names = append(names, g.Name)
	}
	check := func(k string, v []string) {
		if fmt.Sprint(v) != fmt.Sprint(want[k]) {
			t.Errorf("%s = %v, want %v", k, v, want[k])
		}
	}
	check("workspaces", names)
	check("前端", items(got.Workspaces[0]))
	check("后端", items(got.Workspaces[1]))
	check("共用", items(got.Shared))
	check("其他", items(got.Other))
	if deref(got.Workspaces[0].CPU) != 90.0 || deref(got.Total.CPU) != 101.0 || got.Workspaces[1].Project != "argo" {
		t.Fatalf("sums: ws %v total %v", deref(got.Workspaces[0].CPU), deref(got.Total.CPU))
	}
}

func TestProcessesExposeVerifiedResourceIdentityAndOrphans(t *testing.T) {
	m, proc, _ := procModule(t, false)
	writeProcs(t, proc, baseProcs())
	o := owners()
	o.Terminals[2].Orphan = true
	got, err := m.Processes(o)
	if err != nil {
		t.Fatal(err)
	}
	agent, shell := got.Workspaces[0].Items[0], got.Workspaces[0].Items[1]
	if agent.ID != "t2" || agent.Run != "r1" || agent.PID != 220 || agent.Start != "220" || agent.WS != "ws1" || agent.Orphan {
		t.Fatalf("agent identity: %+v", agent)
	}
	if shell.ID != "t1" || shell.Run != "" || shell.PID != 210 || shell.Start != "210" || shell.WS != "ws1" {
		t.Fatalf("terminal identity: %+v", shell)
	}
	task := got.Workspaces[1].Items[0]
	if task.ID != "k1" || task.PID != 400 || task.Start != "400" || task.WS != "ws2" {
		t.Fatalf("task identity: %+v", task)
	}
	if len(got.Other.Items) != 1 || !got.Other.Items[0].Orphan || got.Other.Items[0].PID != 230 || got.Other.Items[0].Start != "230" || got.Other.Items[0].WS != "gone" {
		t.Fatalf("orphan identity: %+v", got.Other.Items)
	}
	for _, it := range got.Shared.Items {
		if it.PID == 0 || it.Start == "" || it.Orphan || it.ID != "" {
			t.Fatalf("shared process must not look like a session: %+v", it)
		}
	}
}

func TestProcessesVerifyTaskIdentityAndDropStaleBaselines(t *testing.T) {
	m, proc, clk := procModule(t, false)
	procs := baseProcs()
	writeProcs(t, proc, procs)
	o := owners()
	// The runner pid was reused by something else: its start differs, so the
	// task falls back to its CLI's verified pid.
	o.Tasks[0].RunnerStart = "999"
	got, _ := m.Processes(o)
	if fmt.Sprint(items(got.Workspaces[1])) != "[修 bug task:1:<nil>]" {
		t.Fatalf("reused runner pid: %v", items(got.Workspaces[1]))
	}
	// Both identities wrong: the task owns nothing and has no row.
	o.Tasks[0].Start = "998"
	got, _ = m.Processes(o)
	for _, g := range got.Workspaces {
		if g.ID == "ws2" {
			t.Fatalf("a task with no verified process got a row: %v", items(g))
		}
	}
	// A tab reopened after a pause does not average over the pause.
	clk.add(procBaselineTTL + time.Second)
	got, _ = m.Processes(owners())
	if got.Total.CPU != nil || got.SpanSec != 0 {
		t.Fatalf("stale baseline used: %+v span %v", got.Total, got.SpanSec)
	}
}

func TestProcessesEndpoint(t *testing.T) {
	m, proc, _ := procModule(t, false)
	writeProcs(t, proc, baseProcs())
	mux := http.NewServeMux()
	m.Register(mux)
	get := func() *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest("GET", "/api/host/processes", nil))
		return rec
	}
	if rec := get(); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("no owners yet: %d", rec.Code)
	}
	calls := 0
	m.o.Owners = func() (ProcOwners, error) { calls++; return owners(), nil }
	rec := get()
	var out Processes
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &out) != nil || out.Host != "devbox" || out.CPUs != 8 || calls != 1 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if fmt.Sprint(out.Unsupported) != "[browser]" {
		t.Fatalf("unsupported %v", out.Unsupported)
	}
	m.o.Owners = func() (ProcOwners, error) { return ProcOwners{}, fmt.Errorf("ptyd 不可用") }
	if rec := get(); rec.Code != 500 {
		t.Fatalf("owner error: %d", rec.Code)
	}
}

// BenchmarkProcessesRealProc is one 「资源」 read of this machine: a stat of
// every process and the attribution (no owners: the cost is the scan).
func BenchmarkProcessesRealProc(b *testing.B) {
	m := New(Options{})
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if _, err := m.Processes(ProcOwners{}); err != nil {
			b.Fatal(err)
		}
	}
}
