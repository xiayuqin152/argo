package drift

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// fakeID: pids at or above 100 are stale; paths says what they run. It
// fails on a pid it was not told about.
type fakeID struct {
	t     *testing.T
	paths map[int]string
	gone  map[int]bool
}

func (f fakeID) Same(pid int) bool {
	if _, ok := f.paths[pid]; !ok && pid >= 100 {
		f.t.Fatalf("asked about unknown pid %d", pid)
	}
	return pid < 100
}

func (f fakeID) Executable(pid int) (string, bool) { return f.paths[pid], f.gone[pid] }

type fakeRestart struct {
	idle      bool
	waiting   string
	idleCalls int
	runs      int
	fail      error
	after     func() // runs inside Run, e.g. to make the component current
}

func (r *fakeRestart) restarter() *Restarter {
	return &Restarter{Why: "重启看护进程", Idle: func() (bool, string) {
		r.idleCalls++
		return r.idle, r.waiting
	},
		Run: func(context.Context) error {
			r.runs++
			if r.after != nil {
				r.after()
			}
			return r.fail
		}}
}

func pids(p ...int) func() []int { return func() []int { return p } }

func TestListShowsStaleComponentsFirstWithTheirBuild(t *testing.T) {
	id := fakeID{t: t, paths: map[int]string{
		100: "/h/.local/share/loom/bin/0.1.0-557ac640/argo",
		101: "/h/.local/share/loom/bin/0.1.0-3cc01780/argo",
		102: "/tmp/dev/argo",
	}, gone: map[int]bool{100: true, 102: true}}
	r := &fakeRestart{}
	b := New(id, "0.2.0-abcdef12",
		Source{Name: "serve", Label: "服务", PIDs: pids(1)},
		Source{Name: "supervise", Label: "看护进程", PIDs: pids(101), Restart: r.restarter()},
		Source{Name: "ptyd", Label: "终端守护进程", PIDs: pids(100), Why: "重启会结束终端"},
		Source{Name: "agents", Label: "Agent 包装", PIDs: pids(2, 100, 102), Why: "续接后用新版本"},
		Source{Name: "stopped", Label: "未运行", PIDs: pids()},
	)
	got := b.List()
	var names []string
	for _, c := range got {
		names = append(names, c.Name)
	}
	if strings.Join(names, ",") != "supervise,ptyd,agents,serve" {
		t.Fatalf("order %v", names)
	}
	sup, ptyd, agents, serve := got[0], got[1], got[2], got[3]
	if sup.Current || sup.Build != "0.1.0-3cc01780" || sup.Restart != "idle" || sup.Why != "重启看护进程" || sup.Deleted {
		t.Fatalf("supervise %+v", sup)
	}
	if ptyd.Restart != "" || ptyd.Why != "重启会结束终端" || !ptyd.Deleted || ptyd.Build != "0.1.0-557ac640" {
		t.Fatalf("ptyd %+v", ptyd)
	}
	if agents.Build != "0.1.0-557ac640、/tmp/dev/argo（已删除）" || len(agents.PIDs) != 3 {
		t.Fatalf("agents %+v", agents)
	}
	if !serve.Current || serve.Build != "0.2.0-abcdef12" || serve.Restart != "" {
		t.Fatalf("serve %+v", serve)
	}
}

func TestRestartWaitsForIdleAndRechecksBeforeRunning(t *testing.T) {
	stale := true
	id := fakeID{t: t, paths: map[int]string{100: "/x/0.1.0-11111111/argo"}}
	r := &fakeRestart{idle: true}
	src := Source{Name: "supervise", Label: "看护进程", PIDs: func() []int {
		if stale {
			return []int{100}
		}
		return []int{1}
	}, Restart: r.restarter()}
	b := New(id, "new", src)
	if err := b.Request("supervise"); err != nil {
		t.Fatal(err)
	}
	// Idle when asked, busy by the time the board would run it: nothing runs.
	r.idle, r.waiting = false, "2 个 Agent 在工作"
	b.Tick(context.Background())
	if c := b.List()[0]; r.runs != 0 || !c.Pending || c.Waiting != "2 个 Agent 在工作" {
		t.Fatalf("ran while busy: runs %d %+v", r.runs, c)
	}
	r.idle = true
	r.after = func() { stale = false }
	b.Tick(context.Background())
	if r.runs != 1 {
		t.Fatalf("runs %d", r.runs)
	}
	if c := b.List()[0]; c.Pending || !c.Current {
		t.Fatalf("after restart %+v", c)
	}
	// A component that became current on its own is dropped without a run.
	stale = true
	b.Request("supervise")
	stale = false
	b.Tick(context.Background())
	if r.runs != 1 {
		t.Fatal("restarted a component that is already current")
	}
}

func TestFailedRestartIsRetriedThenGivenUp(t *testing.T) {
	id := fakeID{t: t, paths: map[int]string{100: "/x/0.1.0-11111111/argo"}}
	r := &fakeRestart{idle: true, fail: errors.New("看护进程 10 秒内没有退出")}
	b := New(id, "new", Source{Name: "supervise", Label: "看护进程", PIDs: pids(100), Restart: r.restarter()})
	b.Request("supervise")

	// After one failed attempt (< MaxAttempts), it remains pending and not given up.
	b.Tick(context.Background())
	if c := b.List()[0]; r.runs != 1 || !c.Pending || c.GaveUp || c.Error == "" {
		t.Fatalf("after first failure: runs %d %+v", r.runs, c)
	}

	// Exhaust remaining attempts plus extra ticks.
	for range MaxAttempts + 1 {
		b.Tick(context.Background())
	}
	r.idle, r.waiting = false, "2 个 Agent 在工作"
	idleBefore := r.idleCalls
	c := b.List()[0]
	if r.runs != MaxAttempts || c.Pending || !c.GaveUp || !strings.Contains(c.Error, "已放弃") || c.Waiting != "" {
		t.Fatalf("after giving up: runs %d %+v", r.runs, c)
	}
	if r.idleCalls != idleBefore {
		t.Fatalf("List called Idle() %d times while GaveUp=true, want 0", r.idleCalls-idleBefore)
	}
	raw, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	var wire map[string]any
	if err := json.Unmarshal(raw, &wire); err != nil {
		t.Fatal(err)
	}
	if wire["gaveUp"] != true {
		t.Fatalf("wire JSON gaveUp = %v, want true (%s)", wire["gaveUp"], raw)
	}
	if _, hasPending := wire["pending"]; hasPending {
		t.Fatalf("wire JSON should omit pending when gaveUp=true (%s)", raw)
	}

	// Asking again after the board gave up resets attempts/error and starts fresh.
	r.idle, r.waiting, r.fail = true, "", nil
	if err := b.Request("supervise"); err != nil {
		t.Fatal(err)
	}
	if c := b.List()[0]; !c.Pending || c.GaveUp || c.Error != "" {
		t.Fatalf("immediately after retry Request: %+v", c)
	}
	b.Tick(context.Background())
	if c := b.List()[0]; r.runs != MaxAttempts+1 || c.Pending || c.GaveUp || c.Error != "" {
		t.Fatalf("after retry succeeded: runs %d %+v", r.runs, c)
	}

	// Cancel also clears a gave-up entry.
	r.fail = errors.New("still failing")
	if err := b.Request("supervise"); err != nil {
		t.Fatal(err)
	}
	for range MaxAttempts {
		b.Tick(context.Background())
	}
	if c := b.List()[0]; !c.GaveUp || c.Pending || c.Error == "" {
		t.Fatalf("second give-up: %+v", c)
	}
	b.Cancel("supervise")
	if c := b.List()[0]; c.GaveUp || c.Pending || c.Error != "" {
		t.Fatalf("after cancel on gave-up entry: %+v", c)
	}
}

func TestHTTPRequestAndCancel(t *testing.T) {
	id := fakeID{t: t, paths: map[int]string{100: "/x/0.1.0-11111111/argo"}}
	r := &fakeRestart{}
	b := New(id, "new",
		Source{Name: "supervise", Label: "看护进程", PIDs: pids(100), Restart: r.restarter()},
		Source{Name: "ptyd", Label: "终端守护进程", PIDs: pids(100), Why: "x"},
		Source{Name: "serve", Label: "服务", PIDs: pids(1), Restart: r.restarter()})
	mux := http.NewServeMux()
	b.Register(mux)
	do := func(method, path string) int {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest(method, path, nil))
		return w.Code
	}
	for _, tc := range []struct {
		method, path string
		code         int
	}{
		{"GET", "/api/components", 200},
		{"POST", "/api/components/nope/restart", 404},
		{"POST", "/api/components/ptyd/restart", 404},  // not restartable
		{"POST", "/api/components/serve/restart", 409}, // already current
		{"POST", "/api/components/supervise/restart", 202},
		{"DELETE", "/api/components/supervise/restart", 204},
	} {
		if got := do(tc.method, tc.path); got != tc.code {
			t.Fatalf("%s %s: %d, want %d", tc.method, tc.path, got, tc.code)
		}
	}
	if b.List()[0].Pending {
		t.Fatal("DELETE did not withdraw the request")
	}
}

func TestHotModeTransientAbsentKeepPendingAndWake(t *testing.T) {
	id := fakeID{t: t, paths: map[int]string{100: "/x/1.0.74-adbd641d/argo"}}
	absent := false
	lockHeld := false
	var current atomic.Bool
	var runs atomic.Int32
	src := Source{
		Name:  "ptyd",
		Label: "终端守护进程",
		PIDs: func() []int {
			if absent {
				return nil
			}
			if current.Load() {
				return []int{1}
			}
			return []int{100}
		},
		TransientAbsent: func() bool { return lockHeld },
		Restart: &Restarter{
			Idle:                 func() (bool, string) { return true, "" },
			ModeFunc:             func() (string, string) { return "hot", "无损热重启" },
			KeepPendingOnSuccess: true,
			Run: func(context.Context) error {
				runs.Add(1)
				return nil
			},
		},
	}
	b := New(id, "1.0.170-abcdef12", src)
	if err := b.Request("ptyd"); err != nil {
		t.Fatal(err)
	}
	absent, lockHeld = true, true
	rows := b.List()
	if len(rows) != 1 || rows[0].Restart != "hot" || !rows[0].Pending || rows[0].Build != "正在切换" {
		t.Fatalf("synthetic handoff row = %+v", rows)
	}
	b.Tick(context.Background())
	absent, lockHeld = false, false
	if !b.List()[0].Pending {
		t.Fatal("transient absence cancelled pending restart")
	}

	if runs.Load() != 1 {
		t.Fatalf("initial dispatches = %d, want 1", runs.Load())
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.Run(ctx, time.Hour)
	}()
	defer func() { cancel(); <-done }()
	// The first Tick already dispatched the restart. Wait for Run's
	// initial refresh before testing Wake against the cached state.
	waitFor := func(wantCurrent bool) {
		t.Helper()
		for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); {
			rows := b.Cached()
			if len(rows) == 1 && len(rows[0].PIDs) > 0 && rows[0].Current == wantCurrent && rows[0].Pending != wantCurrent {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("expected current=%v pending=%v, got %+v", wantCurrent, !wantCurrent, b.Cached())
	}
	waitFor(false)
	current.Store(true)
	b.Wake()
	waitFor(true)
	if runs.Load() != 1 || b.List()[0].Pending || !b.List()[0].Current {
		t.Fatalf("wake must clear pending without redispatch: runs=%d, list=%+v", runs.Load(), b.List())
	}
}

// TestHelperSleep is a child process for the identity test.
func TestHelperSleep(t *testing.T) {
	if os.Getenv("DRIFT_HELPER") != "1" {
		t.Skip("helper")
	}
	if ready := os.Getenv("DRIFT_READY_FILE"); ready != "" {
		if err := os.WriteFile(ready, []byte("ready"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(30 * time.Second)
}

// The real identity: a child running this very binary is current; one
// running a copy is not, and a pruned copy is reported deleted with its
// install directory as the build.
func TestProcIdentityWithRealProcesses(t *testing.T) {
	p, err := NewProc()
	if err != nil {
		t.Fatal(err)
	}
	start := func(exe string) *exec.Cmd {
		t.Helper()
		readyFile := filepath.Join(t.TempDir(), "ready")
		cmd := exec.Command(exe, "-test.run=^TestHelperSleep$")
		cmd.Env = append(os.Environ(), "DRIFT_HELPER=1", "DRIFT_READY_FILE="+readyFile)
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			if b, err := os.ReadFile(readyFile); err == nil && string(b) == "ready" {
				return cmd
			}
		}
		t.Fatalf("helper %s (pid %d) did not signal readiness within 10s", exe, cmd.Process.Pid)
		return nil
	}
	self := start(os.Args[0])
	// Started through a symlink (~/.local/bin/loomd → the version), still
	// the same binary.
	link := filepath.Join(t.TempDir(), "argo")
	if err := os.Symlink(os.Args[0], link); err != nil {
		t.Fatal(err)
	}
	viaLink := start(link)
	copyPath := filepath.Join(t.TempDir(), "0.1.0-557ac640", "argo")
	b, err := os.ReadFile(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(copyPath), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(copyPath, b, 0700); err != nil {
		t.Fatal(err)
	}
	other := start(copyPath)
	if !p.Same(self.Process.Pid) || !p.Same(viaLink.Process.Pid) || p.Same(other.Process.Pid) {
		t.Fatalf("same: self %v link %v other %v", p.Same(self.Process.Pid), p.Same(viaLink.Process.Pid), p.Same(other.Process.Pid))
	}
	if path, deleted := p.Executable(other.Process.Pid); path != copyPath || deleted {
		t.Fatalf("copy: %q %v", path, deleted)
	}
	if err := os.Remove(copyPath); err != nil {
		t.Fatal(err)
	}
	if _, deleted := p.Executable(other.Process.Pid); !deleted || p.Same(other.Process.Pid) {
		t.Fatal("pruned binary not reported deleted")
	}
	// BG60-03: started through the install link while it named the old
	// copy, then the upgrade pointed the link at this build: still stale
	// (on macOS the path the process was started by is that link).
	oldCopy := filepath.Join(t.TempDir(), "0.1.0-3cc01780", "argo")
	os.MkdirAll(filepath.Dir(oldCopy), 0700)
	if err := os.WriteFile(oldCopy, b, 0700); err != nil {
		t.Fatal(err)
	}
	installLink := filepath.Join(t.TempDir(), "argo")
	if err := os.Symlink(oldCopy, installLink); err != nil {
		t.Fatal(err)
	}
	beforeSwitch := start(installLink)
	os.Remove(installLink)
	if err := os.Symlink(os.Args[0], installLink); err != nil {
		t.Fatal(err)
	}
	if path, _ := p.Executable(beforeSwitch.Process.Pid); p.Same(beforeSwitch.Process.Pid) || filepath.Base(filepath.Dir(path)) != "0.1.0-3cc01780" {
		t.Fatalf("a process started through the switched link: same %v, path %q", p.Same(beforeSwitch.Process.Pid), path)
	}
	board := New(p, "self", Source{Name: "ptyd", Label: "终端守护进程", PIDs: pids(other.Process.Pid)})
	if c := board.List()[0]; c.Build != "0.1.0-557ac640" || !c.Deleted || c.Current {
		t.Fatalf("component %+v", c)
	}
}

// BG60-02: the board never runs a component's binary to name it — the pid
// may have been reused by any program since. A binary outside an install
// directory is named by its path.
func TestListNeverRunsAComponentBinary(t *testing.T) {
	dir := t.TempDir()
	ran := filepath.Join(dir, "ran")
	exe := filepath.Join(dir, "bash")
	if err := os.WriteFile(exe, []byte("#!/bin/sh\ntouch "+ran+"\necho '{\"version\":\"9\",\"commit\":\"x\"}'\n"), 0700); err != nil {
		t.Fatal(err)
	}
	b := New(fakeID{t: t, paths: map[int]string{100: exe}}, "self", Source{Name: "supervise", Label: "看护进程", PIDs: pids(100)})
	if c := b.List()[0]; c.Build != exe || c.Current {
		t.Fatalf("component %+v", c)
	}
	if _, err := os.Stat(ran); err == nil {
		t.Fatal("the board ran the component's binary")
	}
}

// BG60-04: /api/health shows the list of the last Tick and asks no
// component anything itself (pinging ptyd or scanning every run would hold
// up the Mac's 3 s health probe); /api/components stays live.
func TestCachedListAsksNothing(t *testing.T) {
	calls := 0
	b := New(fakeID{t: t, paths: map[int]string{100: "/x/0.1.0-11111111/argo"}}, "new",
		Source{Name: "ptyd", Label: "终端守护进程", PIDs: func() []int { calls++; return []int{100} }})
	if got := b.Cached(); got != nil || calls != 0 {
		t.Fatalf("before the first tick: %+v, %d calls", got, calls)
	}
	b.Tick(context.Background())
	n := calls
	for range 3 {
		if got := b.Cached(); len(got) != 1 || got[0].Build != "0.1.0-11111111" {
			t.Fatalf("cached %+v", got)
		}
	}
	if calls != n {
		t.Fatalf("Cached asked the source %d times", calls-n)
	}
}

func TestRestartDependencyBlocksUntilSuperviseCurrentAndCancelWithdraws(t *testing.T) {
	supStale := true
	id := fakeID{t: t, paths: map[int]string{
		100: "/x/1.0.169-aaaaaaaa/argo",
		101: "/x/1.0.169-bbbbbbbb/argo",
	}}
	var ptydRun int
	supR := &fakeRestart{idle: true}
	ptydRestart := &Restarter{
		Why:         "热交接升级终端守护进程",
		Requires:    "supervise",
		RequiresWhy: "旧版看护进程不识别无损交接标记，会误报终端已结束；请先重启看护进程并确认已是当前版本，再重启终端守护进程",
		ModeFunc:    func() (string, string) { return "hot", "热交接升级终端守护进程" },
		Idle:        func() (bool, string) { return true, "" },
		Run: func(context.Context) error {
			ptydRun++
			return nil
		},
	}
	b := New(id, "1.0.170-abcdef12",
		Source{Name: "supervise", Label: "看护进程", PIDs: func() []int {
			if supStale {
				return []int{100}
			}
			return []int{1}
		}, Restart: supR.restarter()},
		Source{Name: "ptyd", Label: "终端守护进程", PIDs: func() []int {
			if ptydRun > 0 {
				return []int{1}
			}
			return []int{101}
		}, Restart: ptydRestart},
		Source{Name: "serve", Label: "Argo 服务", PIDs: pids(1)},
	)
	find := func(name string) Component {
		t.Helper()
		for _, c := range b.List() {
			if c.Name == name {
				return c
			}
		}
		t.Fatalf("component %s missing", name)
		return Component{}
	}

	ptydRow := find("ptyd")
	if ptydRow.BlockedBy != "supervise" || !strings.Contains(ptydRow.BlockedReason, "看护进程") || ptydRow.Restart != "hot" {
		t.Fatalf("blocked ptyd row = %+v", ptydRow)
	}
	if err := b.Request("ptyd"); !errors.Is(err, ErrBlocked) || !strings.Contains(err.Error(), "看护进程") {
		t.Fatalf("Request(ptyd) while supervise stale = %v, want ErrBlocked", err)
	}
	if b.Handoff() != nil {
		t.Fatal("blocked request queued a handoff")
	}
	b.Tick(context.Background())
	if ptydRun != 0 {
		t.Fatalf("blocked ptyd ran %d times", ptydRun)
	}

	// The supervisor itself is not blocked and becomes current.
	supR.after = func() { supStale = false }
	if err := b.Request("supervise"); err != nil {
		t.Fatal(err)
	}
	b.Tick(context.Background())
	if supR.runs != 1 {
		t.Fatalf("supervise runs = %d, want 1", supR.runs)
	}
	if row := find("ptyd"); row.BlockedBy != "" || row.BlockedReason != "" {
		t.Fatalf("ptyd still blocked after supervise current: %+v", row)
	}
	if err := b.Request("ptyd"); err != nil {
		t.Fatal(err)
	}
	if h := b.Handoff(); h == nil || h.Status != HandoffQueued {
		t.Fatalf("new handoff = %+v", h)
	}
	// Withdrawing before Tick must cancel the pending restart and not run it.
	b.Cancel("ptyd")
	if h := b.Handoff(); h == nil || h.Status != HandoffCanceled {
		t.Fatalf("canceled handoff = %+v", h)
	}
	b.Tick(context.Background())
	if ptydRun != 0 {
		t.Fatalf("canceled ptyd ran %d times", ptydRun)
	}
	if find("ptyd").Pending {
		t.Fatal("canceled request still pending")
	}

	// Once confirmed current, the dependency permits the restart.
	if err := b.Request("ptyd"); err != nil {
		t.Fatal(err)
	}
	b.Tick(context.Background())
	if ptydRun != 1 {
		t.Fatalf("ptyd runs = %d, want 1", ptydRun)
	}
}

func TestRestartGateAndHTTPBlockedReportAndGuard(t *testing.T) {
	gateReason := "看护进程身份或版本无法确认"
	id := fakeID{t: t, paths: map[int]string{100: "/x/old/argo"}}
	run := 0
	b := New(id, "new", Source{Name: "ptyd", Label: "终端守护进程", PIDs: pids(100), Restart: &Restarter{
		Idle: func() (bool, string) { return true, "" },
		Gate: func() string { return gateReason },
		Run: func(context.Context) error {
			run++
			return nil
		},
	}})
	mux := http.NewServeMux()
	b.Register(mux)
	do := func(method, path string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest(method, path, nil))
		return w
	}
	if w := do("GET", "/api/components"); w.Code != 200 || !strings.Contains(w.Body.String(), `"handoff":null`) {
		t.Fatalf("GET before handoff: %d %s", w.Code, w.Body)
	}
	if w := do("POST", "/api/components/ptyd/restart"); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), gateReason) {
		t.Fatalf("POST gated: %d %s", w.Code, w.Body)
	}
	b.Tick(context.Background())
	if run != 0 {
		t.Fatal("gated restart ran")
	}

	gateReason = ""
	b.SetHandoff(&HandoffReport{Status: HandoffQueued})
	if w := do("GET", "/api/components"); w.Code != 200 || !strings.Contains(w.Body.String(), `"status":"queued"`) {
		t.Fatalf("GET with handoff: %d %s", w.Code, w.Body)
	}
	// Returned copies must not let callers mutate the board's report.
	h := b.Handoff()
	h.Status = "tampered"
	if b.Handoff().Status != HandoffQueued {
		t.Fatal("Handoff returned an aliased report")
	}
	if w := do("POST", "/api/components/ptyd/restart"); w.Code != http.StatusAccepted || !strings.Contains(w.Body.String(), `"status":"queued"`) {
		t.Fatalf("POST allowed: %d %s", w.Code, w.Body)
	}
	b.Cancel("ptyd")

	b.Guard = func(context.Context, string) error { return errors.New("Agent 不能重启 Argo 组件") }
	if w := do("POST", "/api/components/ptyd/restart"); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "Agent 不能重启") {
		t.Fatalf("guarded POST: %d %s", w.Code, w.Body)
	}
	if w := do("DELETE", "/api/components/ptyd/restart"); w.Code != http.StatusForbidden {
		t.Fatalf("guarded DELETE: %d", w.Code)
	}
}

func TestCancelDuringActiveRestartPreservesHandoff(t *testing.T) {
	stale := true
	id := fakeID{t: t, paths: map[int]string{100: "/x/old/argo"}}
	started := make(chan struct{})
	release := make(chan struct{})
	runs := 0
	b := New(id, "new", Source{Name: "ptyd", Label: "终端守护进程", PIDs: func() []int {
		if stale {
			return []int{100}
		}
		return []int{1}
	}, Restart: &Restarter{
		Idle:     func() (bool, string) { return true, "" },
		ModeFunc: func() (string, string) { return "hot", "" },
		Run: func(context.Context) error {
			runs++
			close(started)
			<-release
			stale = false
			return nil
		},
	}})
	if err := b.Request("ptyd"); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		b.Tick(context.Background())
		close(done)
	}()
	<-started
	b.Cancel("ptyd")
	h := b.Handoff()
	b.SetHandoff(&HandoffReport{Status: HandoffPreserved, BeforeTerminals: 2, KeptTerminals: 2})
	close(release)
	<-done
	b.Cancel("ptyd")
	if runs != 1 || h == nil || h.Status != HandoffRunning || b.Handoff().Status != HandoffPreserved {
		t.Fatalf("runs=%d during=%+v after=%+v", runs, h, b.Handoff())
	}
}

func TestHandoffUnknownDoesNotRedispatch(t *testing.T) {
	id := fakeID{t: t, paths: map[int]string{100: "/x/old/argo"}}
	var b *Board
	calls := 0
	b = New(id, "new", Source{Name: "ptyd", PIDs: pids(100), Restart: &Restarter{
		ModeFunc: func() (string, string) { return "hot", "" },
		Idle:     func() (bool, string) { return true, "" },
		Run: func(context.Context) error {
			calls++
			b.SetHandoff(&HandoffReport{Status: HandoffUnknown})
			return errors.New("observation timed out")
		},
	}})
	if err := b.Request("ptyd"); err != nil {
		t.Fatal(err)
	}
	b.Tick(context.Background())
	b.Tick(context.Background())
	if calls != 1 || b.List()[0].Pending || b.Handoff().Status != HandoffUnknown {
		t.Fatalf("calls=%d list=%+v handoff=%+v", calls, b.List(), b.Handoff())
	}
}
