package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"loom/internal/agent/providers"
	"loom/internal/checkpoints"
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
