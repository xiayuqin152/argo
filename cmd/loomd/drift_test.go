package main

import (
	"encoding/json"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/checkpoints"
	"loom/internal/procid"
	"loom/internal/ptyd"
	"loom/internal/server"
	"loom/internal/workspace"
	"loom/internal/workspace/workspacetest"
)

func TestStackIsIdleOnlyWhenNothingWouldBeInterrupted(t *testing.T) {
	for _, tc := range []struct {
		b    stackBusy
		idle bool
		says string
	}{
		{stackBusy{}, true, ""},
		{stackBusy{agents: 2}, false, "2 个 Agent 在工作"},
		{stackBusy{tasks: 1, scheduled: 1}, false, "1 个后台任务在跑、1 个定时任务在跑"},
		{stackBusy{upgrading: true}, false, "正在升级 Argo"},
	} {
		if idle, says := tc.b.idle(); idle != tc.idle || says != tc.says {
			t.Errorf("%+v: %v %q", tc.b, idle, says)
		}
	}
}

// BG60-01: a list that cannot be read is not "nothing running": the stack
// is busy and says why, even when the part that was read is empty.
func TestStackIsBusyWhenItCannotTell(t *testing.T) {
	none := func() ([]server.WorkingAgent, error) { return nil, nil }
	noTasks := func() ([]providers.TaskMeta, error) { return nil, nil }
	broken := errors.New("ptyd 没有回应")
	for name, tc := range map[string]struct {
		agents func() ([]server.WorkingAgent, error)
		tasks  func() ([]providers.TaskMeta, error)
		idle   bool
		says   string
	}{
		"all read":        {none, noTasks, true, ""},
		"agents unread":   {func() ([]server.WorkingAgent, error) { return nil, broken }, noTasks, false, "读不到 Agent 状态（ptyd 没有回应）"},
		"one task unread": {none, func() ([]providers.TaskMeta, error) { return []providers.TaskMeta{}, errors.New("任务 t1：坏了") }, false, "读不到后台任务列表（任务 t1：坏了）"},
		"running task": {none, func() ([]providers.TaskMeta, error) {
			return []providers.TaskMeta{{Status: providers.TaskRunning}}, nil
		}, false, "1 个后台任务在跑"},
	} {
		if idle, says := busyOf(tc.agents, tc.tasks).idle(); idle != tc.idle || says != tc.says {
			t.Errorf("%s: %v %q", name, idle, says)
		}
	}
}

// BG60-02: the supervisor pid serve was started with is checked again on
// every use; once it names another process (pid reuse after a kill -9) the
// board shows no supervisor instead of that program.
func TestSupervisorPIDIsReverifiedOnEveryUse(t *testing.T) {
	cmd := exec.Command("sleep", "30")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	a := stackArgs{supervisor: cmd.Process.Pid, sdir: t.TempDir()}
	if got := a.supervisorPIDs(); got != nil {
		t.Fatalf("a reused pid is listed as the supervisor: %v", got)
	}
	if got := (stackArgs{sdir: a.sdir}).supervisorPIDs(); got != nil {
		t.Fatalf("no supervisor: %v", got)
	}
}

// BG60-05: when `_restart-stack` stopped the stack but could not start it
// again, nobody is left to retry; the failure is recorded and the next serve
// (started by hand) shows it once in the health warnings.
func TestFailedStackRestartIsShownByTheNextServe(t *testing.T) {
	if isolate(t) {
		return
	}
	privateDirs(t)
	stop, start := stopStack, startStack
	t.Cleanup(func() { stopStack, startStack = stop, start })
	stopStack = func() error { return nil }
	startStack = func(stackArgs) error { return errors.New("端口 3430 被占用") }
	restartStackSettle = 0
	if err := restartStackCommand([]string{"--port", "3430", "--token-file", "/x/token"}); err == nil {
		t.Fatal("a failed start reported success")
	}
	w := takeStackRestartFailure()
	if w == nil || !strings.Contains(w.Message, "端口 3430 被占用") || !strings.Contains(w.Message, "空闲时重启") {
		t.Fatalf("warning %+v", w)
	}
	if again := takeStackRestartFailure(); again != nil {
		t.Fatalf("shown twice: %+v", again)
	}
	startStack = func(stackArgs) error { return nil }
	if err := restartStackCommand([]string{"--port", "3430", "--token-file", "/x/token"}); err != nil {
		t.Fatal(err)
	}
	if w := takeStackRestartFailure(); w != nil {
		t.Fatalf("a successful restart left %+v", w)
	}
}

// BG60-05: a stop that fails leaves the old serve running; the record is
// written too and that serve's health shows it at once (read, not taken),
// so the page sees why the restart did not happen.
func TestFailedStackStopIsShownByTheRunningServe(t *testing.T) {
	if isolate(t) {
		return
	}
	privateDirs(t)
	stop, start := stopStack, startStack
	t.Cleanup(func() { stopStack, startStack = stop, start })
	started := false
	stopStack = func() error { return errors.New("看护进程没有响应") }
	startStack = func(stackArgs) error { started = true; return nil }
	restartStackSettle = 0
	if err := restartStackCommand([]string{"--port", "3430", "--token-file", "/x/token"}); err == nil || started {
		t.Fatalf("a failed stop: %v, started %v", err, started)
	}
	for range 2 {
		if w := stackRestartWarning(); w == nil || !strings.Contains(w.Message, "看护进程没有响应") {
			t.Fatalf("live warning %+v", w)
		}
	}
	if w := takeStackRestartFailure(); w == nil {
		t.Fatal("the next serve does not see it")
	}
}

// BG91-01: a record that cannot be read or parsed is said so (path and
// reason), never a warning with an empty reason dated year 1; a start that
// did not answer in time while the supervisor it started is still retrying
// is a slow restart, not "could not restart".
func TestStackRestartRecordEdges(t *testing.T) {
	if isolate(t) {
		return
	}
	privateDirs(t)
	path, _ := stackRestartFile()
	for name, tc := range map[string]struct {
		write func() error
		why   string // the reason the warning gives
	}{
		"truncated":  {func() error { return os.WriteFile(path, []byte(`{"at":"2026-11-06T05:`), 0600) }, "unexpected end"},
		"multibyte":  {func() error { b := []byte(`{"error":"端口被占`); return os.WriteFile(path, b[:len(b)-1], 0600) }, "unexpected end"},
		"unreadable": {func() error { return os.Mkdir(path, 0700) }, "directory"},
		"no fields":  {func() error { return os.WriteFile(path, []byte(`{}`), 0600) }, "缺少时间或原因"},
	} {
		os.RemoveAll(path)
		if err := tc.write(); err != nil {
			t.Fatal(err)
		}
		w := stackRestartWarning()
		if w == nil || !strings.Contains(w.Message, path) || strings.Contains(w.Message, "0001") || !strings.Contains(w.Reason, tc.why) {
			t.Errorf("%s: %+v", name, w)
		}
	}
	os.RemoveAll(path)

	stop, start, up := stopStack, startStack, stackSupervisorUp
	t.Cleanup(func() { stopStack, startStack, stackSupervisorUp = stop, start, up })
	stopStack = func() error { return nil }
	startStack = func(stackArgs) error { return errors.New("argo serve（看护进程 pid 7）20 秒内没有响应") }
	restartStackSettle = 0
	stackSupervisorUp = func() bool { return true }
	restartStackCommand([]string{"--port", "3430", "--token-file", "/x/token"})
	if w := takeStackRestartFailure(); w != nil {
		t.Fatalf("a slow start under a live supervisor reported as failed: %+v", w)
	}
	stackSupervisorUp = func() bool { return false }
	restartStackCommand([]string{"--port", "3430", "--token-file", "/x/token"})
	if w := takeStackRestartFailure(); w == nil || !strings.Contains(w.Message, "没能重新启动") {
		t.Fatalf("no supervisor left: %+v", w)
	}
}

// BG60-01: the restore preview loomd wires refuses when the working Agents
// cannot be read (ptyd not answering) instead of showing no warning.
func TestRestorePreviewRefusesWhenAgentsCannotBeRead(t *testing.T) {
	if isolate(t) {
		return
	}
	base := t.TempDir()
	for _, n := range []string{"HOME", "XDG_CONFIG_HOME", "XDG_STATE_HOME", "XDG_CACHE_HOME", "XDG_RUNTIME_DIR", "XDG_DATA_HOME"} {
		t.Setenv(n, filepath.Join(base, n))
	}
	root := filepath.Join(base, "repo")
	for _, args := range [][]string{{"init", "-q", root}, {"-C", root, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "--allow-empty", "-m", "a"}} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %s %v", args, out, err)
		}
	}
	store := workspace.OpenAt(filepath.Join(base, "workspaces.json"))
	ws, err := workspacetest.Create(store, "preview", []workspace.Root{{Path: root, Name: "repo", Kind: "repo"}})
	if err != nil {
		t.Fatal(err)
	}
	f, err := newFeatures(store, "token", "/bin/true", nil)
	if err != nil {
		t.Fatal(err)
	}
	f.srv.Store(&server.Server{WS: store, PTY: &ptyd.Client{Socket: filepath.Join(base, "no-ptyd.sock")}})
	cp, err := f.checkpoints.Create(ws.ID, checkpoints.TriggerManual, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "new.txt"), []byte("x\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := f.checkpoints.PlanRestore(ws.ID, cp.Checkpoint.ID, "", nil); err == nil || !strings.Contains(err.Error(), "读不到 Agent 状态") {
		t.Fatalf("PlanRestore with ptyd down: %v", err)
	}
}

// GFSC-03: repeated liveWrapperPIDs polls over historical exited runs must hit
// the stat-stamp cache with zero runtime.json re-reads while immediately
// picking up restored/relaunched historical runs and newly created runtime.json.
func TestLiveWrapperPIDsStatStampCache(t *testing.T) {
	if isolate(t) {
		return
	}
	privateDirs(t)
	root, err := store.Root()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}

	exitedAt := time.Now().Add(-time.Hour).UTC()
	const histCount = 40
	for i := 0; i < histCount; i++ {
		id := filepath.Base(t.TempDir()) + "-hist"
		if err := store.Create(model.Manifest{Version: 1, ID: id, Created: exitedAt}); err != nil {
			t.Fatal(err)
		}
		if err := store.Write(id, "runtime.json", model.Runtime{PID: 999999, ProcessStart: "old", Exited: &exitedAt}); err != nil {
			t.Fatal(err)
		}
	}
	// Historical run without runtime.json yet.
	noRT := "run-no-runtime"
	if err := store.Create(model.Manifest{Version: 1, ID: noRT, Created: exitedAt}); err != nil {
		t.Fatal(err)
	}
	// Historical exited run that will later be restored/relaunched.
	restorable := "run-restorable"
	if err := store.Create(model.Manifest{Version: 1, ID: restorable, Created: exitedAt}); err != nil {
		t.Fatal(err)
	}
	if err := store.Write(restorable, "runtime.json", model.Runtime{PID: 999998, ProcessStart: "old", Exited: &exitedAt}); err != nil {
		t.Fatal(err)
	}
	// One live wrapper (using our own process identity for a guaranteed live PID).
	selfPID := os.Getpid()
	selfStart := procid.Start(selfPID)
	if selfStart == "" {
		t.Fatal("procid.Start(self) returned empty")
	}
	liveRun := "run-live"
	if err := store.Create(model.Manifest{Version: 1, ID: liveRun, Created: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	if err := store.Write(liveRun, "runtime.json", model.Runtime{PID: selfPID, ProcessStart: selfStart}); err != nil {
		t.Fatal(err)
	}

	var reads atomic.Int64
	origRead := readWrapperRuntime
	readWrapperRuntime = func(id string) (model.Runtime, error) {
		reads.Add(1)
		return origRead(id)
	}
	t.Cleanup(func() { readWrapperRuntime = origRead })

	// First scan populates the cache for existing runtime.json files (histCount + restorable + liveRun);
	// noRT has no runtime.json and must not invoke ReadWrapperProcess at all.
	pids := liveWrapperPIDs()
	if len(pids) != 1 || pids[0] != selfPID {
		t.Fatalf("first liveWrapperPIDs = %v, want [%d]", pids, selfPID)
	}
	if got := reads.Load(); got != histCount+2 {
		t.Fatalf("first scan reads = %d, want %d", got, histCount+2)
	}

	// Repeated ticks perform zero runtime.json disk reads.
	reads.Store(0)
	for i := 0; i < 5; i++ {
		pids = liveWrapperPIDs()
		if len(pids) != 1 || pids[0] != selfPID {
			t.Fatalf("cached liveWrapperPIDs[%d] = %v, want [%d]", i, pids, selfPID)
		}
	}
	if got := reads.Load(); got != 0 {
		t.Fatalf("steady-state ticks performed %d runtime.json reads, want 0", got)
	}

	// Atomically replacing restorable's runtime.json (relaunch of historical run)
	// must invalidate its cache entry immediately.
	if err := store.Write(restorable, "runtime.json", model.Runtime{PID: selfPID, ProcessStart: selfStart}); err != nil {
		t.Fatal(err)
	}
	pids = liveWrapperPIDs()
	if len(pids) != 2 {
		t.Fatalf("after relaunch liveWrapperPIDs = %v, want 2 live pids", pids)
	}
	if got := reads.Load(); got != 1 {
		t.Fatalf("relaunch scan reads = %d, want 1", got)
	}

	// Newly appearing runtime.json in previously absent run must be detected immediately.
	reads.Store(0)
	if err := store.Write(noRT, "runtime.json", model.Runtime{PID: selfPID, ProcessStart: selfStart}); err != nil {
		t.Fatal(err)
	}
	pids = liveWrapperPIDs()
	if len(pids) != 3 {
		t.Fatalf("after runtime appearance liveWrapperPIDs = %v, want 3 live pids", pids)
	}
	if got := reads.Load(); got != 1 {
		t.Fatalf("appearance scan reads = %d, want 1", got)
	}

	// Removing a run directory prunes it from the cache.
	if err := os.RemoveAll(filepath.Join(root, noRT)); err != nil {
		t.Fatal(err)
	}
	pids = liveWrapperPIDs()
	if len(pids) != 2 {
		t.Fatalf("after removal liveWrapperPIDs = %v, want 2 live pids", pids)
	}
	wrapperRuntimes.mu.Lock()
	_, stillCached := wrapperRuntimes.entries[filepath.Join(root, noRT, "runtime.json")]
	wrapperRuntimes.mu.Unlock()
	if stillCached {
		t.Fatal("deleted run directory was not pruned from wrapperRuntimes cache")
	}
}

func fakePtydListSocket(t *testing.T, terminals []ptyd.Info) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "ptyd-idle-*")
	if err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(dir, "ptyd.sock")
	ln, err := net.Listen("unix", socket)
	if err != nil {
		os.RemoveAll(dir)
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			wg.Add(1)
			go func(c net.Conn) {
				defer wg.Done()
				defer c.Close()
				_ = c.SetDeadline(time.Now().Add(5 * time.Second))
				for {
					kind, payload, err := ptyd.ReadFrame(c)
					if err != nil || kind != ptyd.FrameJSON {
						return
					}
					var req ptyd.Request
					if err := json.Unmarshal(payload, &req); err != nil {
						return
					}
					switch req.Op {
					case "hello":
						if ptyd.WriteJSON(c, ptyd.Response{OK: true, Version: ptyd.Version, PID: os.Getpid()}) != nil {
							return
						}
					case "list":
						if ptyd.WriteJSON(c, ptyd.Response{OK: true, PID: os.Getpid(), Terminals: terminals}) != nil {
							return
						}
					default:
						_ = ptyd.WriteJSON(c, ptyd.Response{OK: false, Error: "unexpected op " + req.Op})
						return
					}
				}
			}(conn)
		}
	}()
	t.Cleanup(func() {
		ln.Close()
		wg.Wait()
		os.RemoveAll(dir)
	})
	return socket
}

func TestPtydIdleIgnoresExternalTerminals(t *testing.T) {
	cases := []struct {
		name      string
		terminals []ptyd.Info
		wantIdle  bool
		wantWhy   string
	}{
		{
			name:      "no terminals",
			terminals: nil,
			wantIdle:  true,
			wantWhy:   "",
		},
		{
			name: "only external terminals",
			terminals: []ptyd.Info{
				{ID: "ext-1", Alive: true, External: true},
				{ID: "ext-2", Alive: true, External: true},
			},
			wantIdle: true,
			wantWhy:  "",
		},
		{
			name: "mixed external and owned terminals",
			terminals: []ptyd.Info{
				{ID: "ext-1", Alive: true, External: true},
				{ID: "own-1", Alive: true, External: false},
				{ID: "ext-2", Alive: true, External: true},
				{ID: "own-2", Alive: true, External: false},
			},
			wantIdle: false,
			wantWhy:  "还有 2 个终端",
		},
		{
			name: "only owned terminal",
			terminals: []ptyd.Info{
				{ID: "own-1", Alive: true, External: false},
			},
			wantIdle: false,
			wantWhy:  "还有 1 个终端",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sock := fakePtydListSocket(t, tc.terminals)
			var f features
			f.srv.Store(&server.Server{PTY: &ptyd.Client{Socket: sock}})
			gotIdle, gotWhy := f.ptydIdle()
			if gotIdle != tc.wantIdle || gotWhy != tc.wantWhy {
				t.Fatalf("ptydIdle() = (%v, %q), want (%v, %q)", gotIdle, gotWhy, tc.wantIdle, tc.wantWhy)
			}
		})
	}

	t.Run("not ready", func(t *testing.T) {
		var f features
		if idle, why := f.ptydIdle(); idle || why != "Argo 尚未就绪" {
			t.Fatalf("nil server ptydIdle() = (%v, %q)", idle, why)
		}
		f.srv.Store(&server.Server{})
		if idle, why := f.ptydIdle(); idle || why != "Argo 尚未就绪" {
			t.Fatalf("nil PTY ptydIdle() = (%v, %q)", idle, why)
		}
	})

	t.Run("list error", func(t *testing.T) {
		var f features
		f.srv.Store(&server.Server{PTY: &ptyd.Client{Socket: filepath.Join(t.TempDir(), "missing.sock")}})
		if idle, why := f.ptydIdle(); idle || !strings.HasPrefix(why, "读不到终端列表：") {
			t.Fatalf("unreachable ptydIdle() = (%v, %q)", idle, why)
		}
	})
}
