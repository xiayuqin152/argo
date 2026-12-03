package server

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/control"
	"loom/internal/paths"
	"loom/internal/ptyd"
	"loom/internal/statefile"
	"loom/internal/supervise"
)

// BG9-01: the control socket's caller is decided by loomd from the peer
// process, not from the LOOM_RUN_ID/LOOM_TERMINAL_ID the client sends; a peer
// inside a background task below full autonomy only gets UI and read-only
// methods.
func TestControlGate(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	// A process that is nobody's ancestor here.
	stranger := exec.Command("sleep", "60")
	if err := stranger.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { stranger.Process.Kill(); stranger.Wait() })
	me := os.Getpid()
	run := func(id string, pid int, exited bool) {
		t.Helper()
		m := model.Manifest{Version: 1, ID: id, Created: time.Now().UTC(), CWD: e.home, Profile: model.Profile{Engine: "claude", Command: "claude", Name: "CC"}}
		if err := store.Create(m); err != nil {
			t.Fatal(err)
		}
		rt := model.Runtime{PID: pid, ProcessStart: providers.ProcessStart(pid), Started: time.Now()}
		if exited {
			now := time.Now()
			rt.Exited = &now
		}
		if err := store.Write(id, "runtime.json", rt); err != nil {
			t.Fatal(err)
		}
	}
	run("lead", me, false) // this process runs inside the lead
	run("other", stranger.Process.Pid, false)
	run("gone", me, true)
	gate := func(peer int, r control.Request) error { return e.s.ControlGate(peer, &r) }

	if err := gate(me, control.Request{Method: "agent.fork", Run: "lead"}); err != nil {
		t.Fatalf("the lead's own process: %v", err)
	}
	recovered := control.Request{Method: "cli.request"}
	if err := e.s.ControlGate(me, &recovered); err != nil || recovered.Run != "lead" {
		t.Fatalf("cli.request must recover an unset Agent run from peer ancestry: %+v, %v", recovered, err)
	}
	// stranger is a child of this process: the lead's wrapper is its ancestor.
	if err := gate(stranger.Process.Pid, control.Request{Method: "agent.fork", Run: "lead"}); err != nil {
		t.Fatalf("a descendant of the lead: %v", err)
	}
	// The Mac keeps 「本次会话允许」 per run (BG70-01, fix/maccap-ux): a
	// forged run must not reach mac.* either.
	for _, method := range []string{"agent.fork", "mac.run", "mac.open"} {
		for _, id := range []string{"other", "gone", "no-such-run", "../x"} {
			err := gate(me, control.Request{Method: method, Run: id})
			if control.ExitCode(err) != control.CodeUsage || !strings.Contains(err.Error(), "不属于发起调用的进程") {
				t.Errorf("%s with forged run %q: %v", method, id, err)
			}
		}
	}
	if err := gate(0, control.Request{Method: "browser", Run: "lead"}); err == nil {
		t.Error("an unknown peer proved a run")
	}
	if err := gate(stranger.Process.Pid, control.Request{Method: "browser"}); err != nil {
		t.Errorf("a call that claims nothing: %v", err)
	}

	// A terminal claim needs the peer inside that terminal's process.
	term, err := e.s.PTY.Create(ptyd.CreateSpec{WS: "w", CWD: e.home, Command: []string{"/bin/cat"}, Cols: 80, Rows: 24})
	if err != nil {
		t.Fatal(err)
	}
	if err := gate(term.PID, control.Request{Method: "ui.notify", Terminal: term.ID}); err != nil {
		t.Errorf("the terminal's own process: %v", err)
	}
	anonymous := control.Request{Method: "browser"}
	if err := e.s.ControlGate(term.PID, &anonymous); err != nil || anonymous.Terminal != term.ID {
		t.Fatalf("browser did not recover the terminal from peer ancestry: %+v %v", anonymous, err)
	}
	external := control.Request{Method: "browser"}
	if err := e.s.ControlGate(stranger.Process.Pid, &external); err != nil || external.Terminal != "" || external.Session == "" {
		t.Fatalf("external browser CLI did not get a process session: %+v %v", external, err)
	}
	if err := gate(me, control.Request{Method: "ui.notify", Terminal: term.ID}); err == nil || !strings.Contains(err.Error(), "LOOM_TERMINAL_ID") {
		t.Errorf("forged terminal: %v", err)
	}

	// A running workspace-shell task's process: only UI and read-only calls.
	// (Its records come after the run checks: the stranger is now a worker.)
	task := func(id, autonomy string, pid int) {
		t.Helper()
		dir, _ := providers.TasksDir()
		m := providers.TaskMeta{ID: id, ProtocolVersion: providers.TaskProtocolVersion, Engine: "claude", Autonomy: autonomy, Status: providers.TaskRunning, PID: pid, ProcessStart: providers.ProcessStart(pid), Created: time.Now()}
		b, _ := json.Marshal(m)
		write(t, filepath.Join(dir, id, "meta.json"), string(b))
	}
	worker := stranger.Process.Pid
	task("worker", providers.AutonomyShell, worker)
	for _, method := range []string{"cli.request", "cli.context", "agent.fork", "agent.continue", "browser", "mac.open", "phone.action", "channel.open", "gateway.pair", "ui.terminal.new", "ui.terminal.split", "ui.terminal.focus", "ui.terminal.set-title", "ext.mr.write", "ext.mr.reviewers.update", "review.reply", "review.comment"} {
		err := gate(worker, control.Request{Method: method})
		if err == nil || !strings.Contains(err.Error(), "后台任务 worker（自主级别 workspace-shell）不能调用 "+method) {
			t.Errorf("%s from a workspace-shell worker: %v", method, err)
		}
	}
	RegisterTaskMethods("ext.mr.status", "ext.mr.reviewers", "ext.scm.wait")
	t.Cleanup(func() {
		taskMethodsMu.Lock()
		delete(taskMethods, "ext.mr.status")
		delete(taskMethods, "ext.mr.reviewers")
		delete(taskMethods, "ext.scm.wait")
		taskMethodsMu.Unlock()
	})
	for _, method := range []string{"ui.notify", "ui.open", "review.list", "ext.mr.status", "ext.mr.reviewers", "ext.scm.wait", "task.stuck", "index.def", "index.symbols"} {
		if err := gate(worker, control.Request{Method: method}); err != nil {
			t.Errorf("%s from a worker: %v", method, err)
		}
	}
	// A claimed LOOM_TASK_ID only narrows: a stranger naming the worker is
	// treated as it.
	claimant := exec.Command("sleep", "60")
	claimant.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := claimant.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { claimant.Process.Kill(); claimant.Wait() })
	if err := gate(claimant.Process.Pid, control.Request{Method: "browser", Task: "worker"}); err == nil || !strings.Contains(err.Error(), "后台任务 worker（自主级别 workspace-shell）不能调用 browser") {
		t.Errorf("LOOM_TASK_ID did not narrow: %v", err)
	}
	task("worker", providers.AutonomyFull, worker)
	if err := gate(worker, control.Request{Method: "agent.fork"}); err != nil {
		t.Errorf("a full task is not limited: %v", err)
	}
}

func TestControlGateSuperviseReportFastPath(t *testing.T) {
	if isolate(t) {
		return
	}
	if os.Geteuid() == 0 {
		t.Skip("chmod 0 test requires non-root user")
	}
	base := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "config"))

	stateDir, err := paths.StateDir()
	if err != nil {
		t.Fatal(err)
	}
	sdir := filepath.Join(stateDir, "supervise")
	lock, err := supervise.Lock(sdir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lock.Close() })

	me := os.Getpid()
	origPPID := supervisorParentPID
	supervisorParentPID = func() int { return me }
	t.Cleanup(func() { supervisorParentPID = origPPID })

	// Make TasksDir unreadable so any TaskCapOf call MUST fail closed.
	tasksRoot, err := providers.TasksDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(tasksRoot, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(tasksRoot, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(tasksRoot, 0700) })

	sv := supervise.NewService(sdir, me)
	s := &Server{extras: []Registrar{sv}}
	params, _ := json.Marshal(supervise.Status{Supervisor: me, Serve: me})

	// Verified supervisor peer takes the fast path without touching TasksDir.
	if err := s.ControlGate(me, &control.Request{Method: supervise.MethodReport, Params: params}); err != nil {
		t.Fatalf("verified supervisor supervise.report did not fast-path: %v", err)
	}

	// Forged or non-matching peers must NOT fast-path and must fail closed on unreadable TasksDir.
	child := exec.Command("sleep", "60")
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { child.Process.Kill(); child.Wait() })

	for name, tc := range map[string]struct {
		srv  *Server
		peer int
		req  control.Request
	}{
		"wrong-peer": {
			srv:  s,
			peer: child.Process.Pid,
			req:  control.Request{Method: supervise.MethodReport, Params: params},
		},
		"non-empty-task-claim": {
			srv:  s,
			peer: me,
			req:  control.Request{Method: supervise.MethodReport, Task: "worker", Params: params},
		},
		"mismatched-status-supervisor": {
			srv:  s,
			peer: me,
			req:  control.Request{Method: supervise.MethodReport, Params: json.RawMessage(`{"supervisor":1}`)},
		},
		"unsupervised-service": {
			srv:  &Server{extras: []Registrar{supervise.NewService(sdir, 0)}},
			peer: me,
			req:  control.Request{Method: supervise.MethodReport, Params: params},
		},
		"other-method": {
			srv:  s,
			peer: me,
			req:  control.Request{Method: "browser"},
		},
	} {
		req := tc.req
		if err := tc.srv.ControlGate(tc.peer, &req); err == nil {
			t.Fatalf("%s unexpectedly bypassed ControlGate", name)
		}
	}

	// Tampered supervisor.start must also disable the fast path and fail closed.
	if err := os.WriteFile(filepath.Join(sdir, "supervisor.start"), []byte("stale-token\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := s.ControlGate(me, &control.Request{Method: supervise.MethodReport, Params: params}); err == nil {
		t.Fatal("mismatched supervisor.start unexpectedly fast-pathed")
	}
}

func TestControlGateDeduplicatesTaskCallerAndCapPrecedence(t *testing.T) {
	if isolate(t) {
		return
	}
	base := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "config"))
	s := &Server{}

	// Unrelated broken task + forged Run on ui.terminal.diagnostics:
	// forged Run must still fail with CodeUsage (preserving error precedence),
	// while valid claims fail closed on the broken task without publishing warnings.
	tasksRoot, err := providers.TasksDir()
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(tasksRoot, "unrelated-broken", "meta.json"), "{truncated")
	write(t, filepath.Join(tasksRoot, "future-task", "meta.json"), `{"version":999,"id":"future-task","autonomy":"full","status":"done","created":"2026-11-02T00:00:00Z"}`)

	warnsBefore := len(statefile.Warnings())
	err = s.ControlGate(os.Getpid(), &control.Request{Method: "ui.terminal.diagnostics", Run: "missing"})
	if control.ExitCode(err) != control.CodeUsage {
		t.Fatalf("forged Run precedence changed: got %v (code %d), want CodeUsage", err, control.ExitCode(err))
	}
	if len(statefile.Warnings()) != warnsBefore {
		t.Fatalf("ui.terminal.diagnostics published statefile warnings: %d -> %d", warnsBefore, len(statefile.Warnings()))
	}
	if err := s.ControlGate(os.Getpid(), &control.Request{Method: "ui.notify"}); err == nil {
		t.Fatal("ui.notify with broken task did not fail closed")
	}
}
