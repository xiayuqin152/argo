package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/artifact"
	"loom/internal/browser"
	"loom/internal/control"
	"loom/internal/events"
	"loom/internal/paths"
	"loom/internal/procid"
	"loom/internal/ptyd"
	"loom/internal/review"
	"loom/internal/statefile"
	"loom/internal/supervise"
	"loom/internal/uibus"
	"loom/internal/userscope"
	"loom/internal/worktrees"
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
	// stranger is registered as managed run "other", so browser recovers its run
	// identity instead of falling back to a process session key.
	managedBrowser := control.Request{Method: "browser"}
	if err := e.s.ControlGate(stranger.Process.Pid, &managedBrowser); err != nil || managedBrowser.Run != "other" || managedBrowser.Terminal != "" || managedBrowser.Session != "" {
		t.Fatalf("managed Agent browser call did not recover run: %+v %v", managedBrowser, err)
	}
	// A genuinely external process outside Argo (reparented away from me/"lead")
	// gets a process session key with empty Run/Terminal.
	unownedPID := spawnUnownedSleep(t)
	external := control.Request{Method: "browser"}
	if err := e.s.ControlGate(unownedPID, &external); err != nil || external.Run != "" || external.Terminal != "" || external.Session == "" || external.Agent {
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

	tasksRoot, err := providers.TasksDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(tasksRoot, 0700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(tasksRoot, 0700) })

	sv := supervise.NewService(sdir, me)
	s := &Server{extras: []Registrar{sv}}
	params, _ := json.Marshal(supervise.Status{Supervisor: me, Serve: me})

	child := exec.Command("sleep", "60")
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { child.Process.Kill(); child.Wait() })

	assertRejectedReport := func(label string, err error) {
		t.Helper()
		if err == nil {
			t.Fatalf("%s unexpectedly bypassed ControlGate", label)
		}
		if control.ExitCode(err) != control.CodeFailed || !strings.Contains(err.Error(), "仅允许当前 serve 的看护进程调用") {
			t.Fatalf("%s: got err=%v (code %d), want supervisor-only CodeFailed", label, err, control.ExitCode(err))
		}
	}

	negativeCases := map[string]struct {
		srv  *Server
		peer int
		req  control.Request
	}{
		"wrong-peer": {
			srv:  s,
			peer: child.Process.Pid,
			req:  control.Request{Method: supervise.MethodReport, Params: params},
		},
		"wrong-peer-with-claims": {
			srv:  s,
			peer: child.Process.Pid,
			req:  control.Request{Method: supervise.MethodReport, Run: "lead", Terminal: "term-1", Task: "worker", Params: params},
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
		"missing-supervise-service": {
			srv:  &Server{},
			peer: me,
			req:  control.Request{Method: supervise.MethodReport, Params: params},
		},
		"mismatched-service-supervisor": {
			srv:  &Server{extras: []Registrar{supervise.NewService(sdir, child.Process.Pid)}},
			peer: me,
			req:  control.Request{Method: supervise.MethodReport, Params: params},
		},
	}

	assertAllowedAndStripped := func(label string, req control.Request) {
		t.Helper()
		if err := s.ControlGate(me, &req); err != nil {
			t.Fatalf("%s unexpectedly rejected: %v", label, err)
		}
		if req.Run != "" || req.Terminal != "" || req.Task != "" {
			t.Fatalf("%s did not strip inherited claims: run=%q terminal=%q task=%q", label, req.Run, req.Terminal, req.Task)
		}
	}

	// Phase 1: Make TasksDir unreadable so any TaskCapOf call MUST fail closed,
	// verifying that a real supervisor fast-paths around TasksDir scanning for
	// both supervise.report and ui.notify (even with inherited ambient claims
	// from pre-CallWithoutClaims supervisors) while non-supervise methods still
	// hit TaskCapOf.
	if os.Geteuid() != 0 {
		if err := os.Chmod(tasksRoot, 0); err != nil {
			t.Fatal(err)
		}
		assertAllowedAndStripped("unreadable-tasks/report", control.Request{Method: supervise.MethodReport, Params: params})
		assertAllowedAndStripped("unreadable-tasks/report-with-claims", control.Request{Method: supervise.MethodReport, Run: "lead", Terminal: "term-1", Task: "worker", Params: params})
		assertAllowedAndStripped("unreadable-tasks/ui.notify-with-claims", control.Request{Method: "ui.notify", Run: "lead", Terminal: "term-1", Task: "worker"})
		for name, tc := range negativeCases {
			req := tc.req
			assertRejectedReport("unreadable-tasks/"+name, tc.srv.ControlGate(tc.peer, &req))
		}
		if err := s.ControlGate(me, &control.Request{Method: "browser"}); err == nil {
			t.Fatal("other-method unexpectedly bypassed ControlGate on unreadable TasksDir")
		}
		if err := os.Chmod(tasksRoot, 0700); err != nil {
			t.Fatal(err)
		}
	}

	// Phase 2: With a normal readable tasks/ directory, supervise.report must
	// still fail closed for every non-supervisor caller (never falling through to
	// ordinary ControlGate checks), while the verified supervisor succeeds and
	// has inherited ambient claims stripped on both supervise.report and ui.notify.
	assertAllowedAndStripped("readable-tasks/report", control.Request{Method: supervise.MethodReport, Params: params})
	assertAllowedAndStripped("readable-tasks/report-task-claim", control.Request{Method: supervise.MethodReport, Task: "worker", Params: params})
	assertAllowedAndStripped("readable-tasks/report-run-claim", control.Request{Method: supervise.MethodReport, Run: "lead", Params: params})
	assertAllowedAndStripped("readable-tasks/report-terminal-claim", control.Request{Method: supervise.MethodReport, Terminal: "term-1", Params: params})
	assertAllowedAndStripped("readable-tasks/ui.notify-claims", control.Request{Method: "ui.notify", Run: "lead", Terminal: "term-1", Task: "worker"})
	if err := s.ControlGate(child.Process.Pid, &control.Request{Method: "ui.notify", Run: "lead"}); control.ExitCode(err) != control.CodeUsage {
		t.Fatalf("non-supervisor ui.notify with forged Run: got err=%v (code %d), want CodeUsage", err, control.ExitCode(err))
	}
	for name, tc := range negativeCases {
		req := tc.req
		assertRejectedReport("readable-tasks/"+name, tc.srv.ControlGate(tc.peer, &req))
	}

	// End-to-end socket check with readable tasks/: both supervise.Report and a
	// pre-CallWithoutClaims control.Call from the verified supervisor succeed
	// even when outer LOOM_* env vars were inherited (stripping those claims on
	// supervise.report and ui.notify), whereas spoofed non-supervisor peers fail
	// closed without mutating sv.View().
	ctrl := control.NewServer()
	ctrl.SetGate(s.ControlGate)
	sv.RegisterControl(ctrl)
	var seenNotify control.Request
	ctrl.Handle("ui.notify", func(_ context.Context, req control.Request) (any, error) {
		seenNotify = req
		return map[string]bool{"ok": true}, nil
	})
	ctrlSock, err := control.SocketPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := ctrl.Listen(ctrlSock); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ctrl.Close() })

	t.Setenv("LOOM_RUN_ID", "outer-run")
	t.Setenv("LOOM_TERMINAL_ID", "outer-terminal")
	t.Setenv("LOOM_TASK_ID", "outer-task")
	if err := supervise.Report(context.Background(), supervise.Status{Supervisor: me, Serve: me, Restarts: 3}); err != nil {
		t.Fatalf("supervise.Report with inherited outer LOOM_* env failed: %v", err)
	}
	if v := sv.View(); v.Status == nil || v.Status.Restarts != 3 {
		t.Fatalf("view after legitimate supervise.Report: %+v", v)
	}
	if err := control.Call(context.Background(), supervise.MethodReport, supervise.Status{Supervisor: me, Serve: me, Restarts: 4}, nil); err != nil {
		t.Fatalf("verified supervisor control.Call with ambient claims failed: %v", err)
	}
	if v := sv.View(); v.Status == nil || v.Status.Restarts != 4 {
		t.Fatalf("view after verified supervisor ambient-claim report: %+v", v)
	}
	if err := control.Call(context.Background(), "ui.notify", map[string]string{"title": "alert", "body": "ok"}, nil); err != nil {
		t.Fatalf("verified supervisor ui.notify with ambient claims failed: %v", err)
	}
	if seenNotify.Run != "" || seenNotify.Terminal != "" || seenNotify.Task != "" {
		t.Fatalf("verified supervisor ui.notify retained ambient claims: %+v", seenNotify)
	}

	supervisorParentPID = func() int { return child.Process.Pid }
	err = control.Call(context.Background(), supervise.MethodReport, supervise.Status{Supervisor: me, Serve: me, Restarts: 88}, nil)
	assertRejectedReport("socket/non-supervisor-spoof-with-claims", err)
	if err := control.Call(context.Background(), "ui.notify", map[string]string{"title": "alert", "body": "bad"}, nil); control.ExitCode(err) != control.CodeUsage {
		t.Fatalf("non-supervisor ui.notify with ambient claims: got %v (code %d), want CodeUsage", err, control.ExitCode(err))
	}
	t.Setenv("LOOM_RUN_ID", "")
	t.Setenv("LOOM_TERMINAL_ID", "")
	t.Setenv("LOOM_TASK_ID", "")
	err = control.Call(context.Background(), supervise.MethodReport, supervise.Status{Supervisor: me, Serve: me, Restarts: 88}, nil)
	assertRejectedReport("socket/non-supervisor-spoof", err)
	if v := sv.View(); v.Status == nil || v.Status.Restarts != 4 {
		t.Fatalf("spoofed non-supervisor socket call mutated view: %+v", v)
	}
	supervisorParentPID = func() int { return me }

	// Identity file checks with normal readable tasks/: tampered or partial
	// identity files must fail closed, while legacy pre-identity-file
	// supervisors (both supervisor.start and supervisor.exec absent) remain
	// accepted only for the verified lock-holding parent PID.
	startPath := filepath.Join(sdir, "supervisor.start")
	execPath := filepath.Join(sdir, "supervisor.exec")
	origStart, err := os.ReadFile(startPath)
	if err != nil {
		t.Fatal(err)
	}
	origExec, err := os.ReadFile(execPath)
	if err != nil {
		t.Fatal(err)
	}

	// Tampered supervisor.start fails closed.
	if err := os.WriteFile(startPath, []byte("stale-token\n"), 0600); err != nil {
		t.Fatal(err)
	}
	assertRejectedReport("tampered-supervisor.start", s.ControlGate(me, &control.Request{Method: supervise.MethodReport, Params: params}))

	// Partial identity: missing supervisor.start with supervisor.exec present fails closed.
	if err := os.Remove(startPath); err != nil {
		t.Fatal(err)
	}
	assertRejectedReport("partial-missing-start", s.ControlGate(me, &control.Request{Method: supervise.MethodReport, Params: params}))

	// Partial identity: missing supervisor.start with empty supervisor.exec fails closed.
	if err := os.WriteFile(execPath, []byte("   \n"), 0600); err != nil {
		t.Fatal(err)
	}
	assertRejectedReport("partial-missing-start-empty-exec", s.ControlGate(me, &control.Request{Method: supervise.MethodReport, Params: params}))

	// Partial identity: valid supervisor.start with missing supervisor.exec fails closed.
	if err := os.WriteFile(startPath, origStart, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(execPath); err != nil {
		t.Fatal(err)
	}
	assertRejectedReport("partial-missing-exec", s.ControlGate(me, &control.Request{Method: supervise.MethodReport, Params: params}))

	// Partial identity: valid supervisor.start with empty supervisor.exec fails closed.
	if err := os.WriteFile(execPath, []byte(""), 0600); err != nil {
		t.Fatal(err)
	}
	assertRejectedReport("partial-empty-exec", s.ControlGate(me, &control.Request{Method: supervise.MethodReport, Params: params}))

	// Legacy 1.0.9 supervisor (both supervisor.start and supervisor.exec absent):
	// verified lock-holding parent passes (and strips inherited ambient claims on
	// both supervise.report and ui.notify), while wrong peers and non-lock-holders
	// still fail closed.
	if err := os.Remove(startPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(execPath); err != nil {
		t.Fatal(err)
	}
	assertAllowedAndStripped("legacy/report", control.Request{Method: supervise.MethodReport, Params: params})
	assertAllowedAndStripped("legacy/report-with-claims", control.Request{Method: supervise.MethodReport, Run: "lead", Terminal: "term-1", Task: "worker", Params: params})
	assertAllowedAndStripped("legacy/ui.notify-with-claims", control.Request{Method: "ui.notify", Run: "lead", Terminal: "term-1", Task: "worker"})
	assertRejectedReport("legacy/wrong-peer", s.ControlGate(child.Process.Pid, &control.Request{Method: supervise.MethodReport, Params: params}))

	// All PID fields can agree while this directory's lock still belongs to the
	// original parent — both in legacy mode and with populated identity files.
	other := child.Process.Pid
	supervisorParentPID = func() int { return other }
	write(t, supervise.PIDFile(sdir), strconv.Itoa(other))
	otherServer := &Server{extras: []Registrar{supervise.NewService(sdir, other)}}
	otherParams, _ := json.Marshal(supervise.Status{Supervisor: other, Serve: me})
	if otherServer.isVerifiedSupervisor(other, otherParams) {
		t.Fatal("accepted a legacy supervisor without this state's lock")
	}
	assertRejectedReport("legacy/unheld-lock", otherServer.ControlGate(other, &control.Request{Method: supervise.MethodReport, Params: otherParams}))

	write(t, startPath, procid.Start(other))
	write(t, execPath, string(origExec))
	if otherServer.isVerifiedSupervisor(other, otherParams) {
		t.Fatal("accepted a supervisor without this state's lock")
	}
	assertRejectedReport("unheld-lock", otherServer.ControlGate(other, &control.Request{Method: supervise.MethodReport, Params: otherParams}))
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

// Regression test for Bug #1: interactive Agents launched with restricted
// autonomy (readonly, workspace, workspace-shell) must be gated identically to
// restricted background tasks on control.sock, both with and without LOOM_RUN_ID
// set, and even when spawning a nested full-autonomy background task.
func TestControlGateRestrictedInteractiveAgentAutonomy(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	child := exec.Command("sleep", "60")
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { child.Process.Kill(); child.Wait() })
	peer := child.Process.Pid

	writeInteractiveRun := func(id, autonomy string, pid int) {
		t.Helper()
		m := model.Manifest{
			Version: 1, ID: id, Created: time.Now().UTC(), CWD: e.home,
			Profile:  model.Profile{Engine: "claude", Command: "claude", Name: "CC"},
			Autonomy: autonomy,
		}
		if err := store.Create(m); err != nil {
			t.Fatal(err)
		}
		rt := model.Runtime{PID: pid, ProcessStart: providers.ProcessStart(pid), Started: time.Now()}
		if err := store.Write(id, "runtime.json", rt); err != nil {
			t.Fatal(err)
		}
	}

	deniedMethods := []string{
		"cli.request", "cli.context", "browser", "phone.action",
		"gateway.pair", "gateway.revoke", "mac.open", "mac.run",
		"channel.open", "agent.fork", "agent.continue",
		"ui.terminal.new", "ui.terminal.split", "ui.terminal.focus",
		"review.reply", "review.comment",
	}
	allowedMethods := []string{
		"ui.open", "ui.diff", "ui.preview", "ui.notify",
		"review.list", "review.open", "index.def", "worktree.protection",
	}

	for _, level := range []string{providers.AutonomyReadonly, providers.AutonomyWorkspace, providers.AutonomyShell} {
		t.Run("restricted-"+level, func(t *testing.T) {
			runID := "interactive-" + level
			writeInteractiveRun(runID, level, peer)
			t.Cleanup(func() {
				dir, err := store.Dir(runID)
				if err == nil {
					_ = os.RemoveAll(dir)
				}
			})

			for _, claimRun := range []string{runID, ""} {
				for _, method := range deniedMethods {
					req := control.Request{Method: method, Run: claimRun}
					err := e.s.ControlGate(peer, &req)
					if err == nil || !strings.Contains(err.Error(), "自主级别 "+level) {
						t.Errorf("level=%s runClaim=%q method=%s: got %v, want autonomy refusal", level, claimRun, method, err)
					}
				}
				for _, method := range allowedMethods {
					req := control.Request{Method: method, Run: claimRun}
					if err := e.s.ControlGate(peer, &req); err != nil {
						t.Errorf("level=%s runClaim=%q allowed method=%s refused: %v", level, claimRun, method, err)
					}
				}
			}

			// Even if a nested background task claims full autonomy on the same
			// peer, the enclosing restricted interactive Agent must still cap it.
			tasksDir, _ := providers.TasksDir()
			nestedID := "nested-full-" + level
			meta := providers.TaskMeta{
				ID: nestedID, ProtocolVersion: providers.TaskProtocolVersion,
				Engine: "claude", Autonomy: providers.AutonomyFull,
				Status: providers.TaskRunning, PID: peer,
				ProcessStart: providers.ProcessStart(peer), Created: time.Now(),
			}
			raw, _ := json.Marshal(meta)
			write(t, filepath.Join(tasksDir, nestedID, "meta.json"), string(raw))
			t.Cleanup(func() { _ = os.RemoveAll(filepath.Join(tasksDir, nestedID)) })

			for _, method := range []string{"browser", "cli.request", "gateway.pair"} {
				req := control.Request{Method: method, Run: runID}
				err := e.s.ControlGate(peer, &req)
				if err == nil || !strings.Contains(err.Error(), "自主级别 "+level) {
					t.Errorf("nested full task under %s on %s: got %v, want autonomy refusal", level, method, err)
				}
			}
		})
	}

	// Full-autonomy interactive Agents remain permitted.
	t.Run("full-interactive-allowed", func(t *testing.T) {
		writeInteractiveRun("interactive-full", providers.AutonomyFull, peer)
		t.Cleanup(func() {
			if dir, err := store.Dir("interactive-full"); err == nil {
				_ = os.RemoveAll(dir)
			}
		})
		for _, method := range []string{"browser", "agent.fork", "cli.request", "ui.terminal.new"} {
			req := control.Request{Method: method, Run: "interactive-full"}
			if err := e.s.ControlGate(peer, &req); err != nil {
				t.Errorf("full interactive agent method=%s refused: %v", method, err)
			}
		}
	})

	// Regression test for R01: a detached full-autonomy background task (separate
	// process tree with no enclosing interactive wrapper) whose TaskMeta.Run
	// points to a restricted interactive run must still be gated on control.sock
	// for both needCaller (cli.request) and non-needCaller methods (browser,
	// mac.run, phone.action, gateway.pair, etc.).
	t.Run("detached-task-under-restricted-run", func(t *testing.T) {
		detached := exec.Command("sleep", "60")
		detached.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if err := detached.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { detached.Process.Kill(); detached.Wait() })
		detachedPID := detached.Process.Pid

		tasksDir, _ := providers.TasksDir()
		for _, level := range []string{providers.AutonomyReadonly, providers.AutonomyWorkspace, providers.AutonomyShell} {
			runID := "detached-owner-" + level
			// No runtime.json on detachedPID's ancestry: only the manifest exists.
			m := model.Manifest{
				Version: 1, ID: runID, Created: time.Now().UTC(), CWD: e.home,
				Profile:  model.Profile{Engine: "claude", Command: "claude", Name: "CC"},
				Autonomy: level,
			}
			if err := store.Create(m); err != nil {
				t.Fatal(err)
			}
			taskID := "detached-full-" + level
			meta := providers.TaskMeta{
				ID: taskID, ProtocolVersion: providers.TaskProtocolVersion,
				Engine: "claude", Autonomy: providers.AutonomyFull,
				Run: runID, Status: providers.TaskRunning,
				PID: detachedPID, ProcessStart: providers.ProcessStart(detachedPID),
				Created: time.Now(),
			}
			raw, _ := json.Marshal(meta)
			write(t, filepath.Join(tasksDir, taskID, "meta.json"), string(raw))

			for _, method := range []string{"cli.request", "cli.context", "browser", "mac.run", "mac.open", "phone.action", "gateway.pair", "channel.open", "review.reply"} {
				req := control.Request{Method: method}
				err := e.s.ControlGate(detachedPID, &req)
				if err == nil || !strings.Contains(err.Error(), "自主级别 "+level) {
					t.Errorf("detached task under %s calling %s: got %v, want autonomy refusal", level, method, err)
				}
				if method == "mac.run" && (req.Task != "" || req.TaskRun != "") {
					t.Errorf("non-needCaller method %s mutated Task=%q TaskRun=%q", method, req.Task, req.TaskRun)
				}
				if method == "browser" && (req.Task != taskID || req.TaskRun != runID) {
					t.Errorf("needCaller method %s got Task=%q TaskRun=%q, want %q/%q", method, req.Task, req.TaskRun, taskID, runID)
				}
			}
			for _, method := range allowedMethods {
				req := control.Request{Method: method}
				if err := e.s.ControlGate(detachedPID, &req); err != nil {
					t.Errorf("detached task under %s calling allowed method %s: %v", level, method, err)
				}
			}
			_ = os.RemoveAll(filepath.Join(tasksDir, taskID))
			if dir, err := store.Dir(runID); err == nil {
				_ = os.RemoveAll(dir)
			}
		}

		// Corrupt manifest on TaskMeta.Run must fail closed for both cli.request and browser.
		corruptRun := "detached-owner-corrupt"
		corruptDir, err := store.Dir(corruptRun)
		if err != nil {
			t.Fatal(err)
		}
		write(t, filepath.Join(corruptDir, "manifest.json"), "{broken")
		t.Cleanup(func() { _ = os.RemoveAll(corruptDir) })
		corruptTask := "detached-corrupt-task"
		raw, _ := json.Marshal(providers.TaskMeta{
			ID: corruptTask, ProtocolVersion: providers.TaskProtocolVersion,
			Engine: "claude", Autonomy: providers.AutonomyFull,
			Run: corruptRun, Status: providers.TaskRunning,
			PID: detachedPID, ProcessStart: providers.ProcessStart(detachedPID),
			Created: time.Now(),
		})
		write(t, filepath.Join(tasksDir, corruptTask, "meta.json"), string(raw))
		t.Cleanup(func() { _ = os.RemoveAll(filepath.Join(tasksDir, corruptTask)) })
		for _, method := range []string{"cli.request", "browser", "mac.run"} {
			req := control.Request{Method: method}
			if err := e.s.ControlGate(detachedPID, &req); err == nil {
				t.Errorf("detached task with corrupt TaskMeta.Run manifest bypassed %s", method)
			}
		}
	})
}

func TestControlGateTerminalPromote(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)

	// Plain user terminal -> authorized for both terminal.promote and terminal.promote.check.
	plainTerm, err := e.s.PTY.Create(ptyd.CreateSpec{WS: "w", CWD: e.home, Command: []string{"/bin/cat"}, Cols: 80, Rows: 24})
	if err != nil {
		t.Fatal(err)
	}
	for _, method := range []string{"terminal.promote", "terminal.promote.check"} {
		req := control.Request{Method: method}
		if err := e.s.ControlGate(plainTerm.PID, &req); err != nil {
			t.Fatalf("plain terminal caller rejected for %s: %v", method, err)
		}
		if req.Terminal != plainTerm.ID || req.Run != "" || req.Task != "" || req.Agent {
			t.Fatalf("plain terminal caller got unexpected identity for %s: %+v", method, req)
		}
	}

	// Forged LOOM_TERMINAL_ID pointing at another terminal -> rejected.
	otherTerm, err := e.s.PTY.Create(ptyd.CreateSpec{WS: "w", CWD: e.home, Command: []string{"/bin/cat"}, Cols: 80, Rows: 24})
	if err != nil {
		t.Fatal(err)
	}
	forged := control.Request{Method: "terminal.promote", Terminal: otherTerm.ID}
	if err := e.s.ControlGate(plainTerm.PID, &forged); err == nil {
		t.Fatal("forged LOOM_TERMINAL_ID bypassed ControlGate for terminal.promote")
	}

	// Process outside any Argo terminal -> rejected.
	stranger := exec.Command("/bin/sleep", "60")
	if err := stranger.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = stranger.Process.Kill(); _ = stranger.Wait() })
	outside := control.Request{Method: "terminal.promote"}
	if err := e.s.ControlGate(stranger.Process.Pid, &outside); err == nil {
		t.Fatal("non-terminal process bypassed ControlGate for terminal.promote")
	}

	// Managed Agent terminal -> rejected.
	agentTerm, err := e.s.PTY.Create(ptyd.CreateSpec{
		WS: "w", CWD: e.home, Command: []string{"/bin/cat"}, Cols: 80, Rows: 24,
		Agent: json.RawMessage(`{"run":"managed-1","launch":"l1","profile":"Claude Code","engine":"claude"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	managedReq := control.Request{Method: "terminal.promote"}
	if err := e.s.ControlGate(agentTerm.PID, &managedReq); err == nil {
		t.Fatal("managed Agent terminal bypassed ControlGate for terminal.promote")
	}

	// Background task (even with full autonomy!) -> rejected.
	tasksDir, err := providers.TasksDir()
	if err != nil {
		t.Fatal(err)
	}
	for _, level := range []string{providers.AutonomyShell, providers.AutonomyFull} {
		taskID := "promote-task-" + level
		raw, _ := json.Marshal(providers.TaskMeta{
			ID: taskID, ProtocolVersion: providers.TaskProtocolVersion,
			Engine: "claude", Autonomy: level, Status: providers.TaskRunning,
			PID: plainTerm.PID, ProcessStart: providers.ProcessStart(plainTerm.PID),
			Created: time.Now(),
		})
		write(t, filepath.Join(tasksDir, taskID, "meta.json"), string(raw))
		req := control.Request{Method: "terminal.promote"}
		if err := e.s.ControlGate(plainTerm.PID, &req); err == nil {
			t.Fatalf("background task (%s) bypassed ControlGate for terminal.promote", level)
		}
		_ = os.RemoveAll(filepath.Join(tasksDir, taskID))
	}
}

// K11: ControlGate must populate req.TaskRun for background tasks and recover
// req.Run for interactive Agents on review.* methods so review/ctl.go confines
// every call to the caller's bound workspace, while leaving plain user calls
// unbound.
func TestControlGateReviewWorkspaceIsolation(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)

	initGitRepo := func(name string) string {
		t.Helper()
		dir := filepath.Join(t.TempDir(), name)
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
		for _, args := range [][]string{
			{"init"},
			{"config", "user.name", "Test"},
			{"config", "user.email", "test@example.com"},
		} {
			cmd := exec.Command("git", args...)
			cmd.Dir = dir
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("git %v: %v\n%s", args, err, out)
			}
		}
		write(t, filepath.Join(dir, "a.txt"), "hello\n")
		for _, args := range [][]string{
			{"add", "a.txt"},
			{"commit", "-m", "init"},
		} {
			cmd := exec.Command("git", args...)
			cmd.Dir = dir
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("git %v: %v\n%s", args, err, out)
			}
		}
		realDir, err := filepath.EvalSymlinks(dir)
		if err != nil {
			return dir
		}
		return realDir
	}

	repo1 := initGitRepo("repo1")
	repo2 := initGitRepo("repo2")
	_, ws1, err := e.s.WS.CreateProject("ws-one", repo1)
	if err != nil {
		t.Fatal(err)
	}
	_, ws2, err := e.s.WS.CreateProject("ws-two", repo2)
	if err != nil {
		t.Fatal(err)
	}

	rev, err := review.New(e.s.WS, "")
	if err != nil {
		t.Fatal(err)
	}
	rev.Open = func(_ context.Context, _ control.Request, _ review.Event) error { return nil }

	note1, err := rev.Notes.Create(repo1, review.NewNote{
		Path: "a.txt", Side: review.SideNew, StartLine: 1, EndLine: 1,
		Anchor: review.Anchor{Selected: "hello"}, Body: "note in ws1",
	}, "user", "")
	if err != nil {
		t.Fatal(err)
	}
	note2, err := rev.Notes.Create(repo2, review.NewNote{
		Path: "a.txt", Side: review.SideNew, StartLine: 1, EndLine: 1,
		Anchor: review.Anchor{Selected: "hello"}, Body: "note in ws2",
	}, "user", "")
	if err != nil {
		t.Fatal(err)
	}

	// Create lead-ws2 bound to ws2.
	leadProc := exec.Command("/bin/sleep", "60")
	if err := leadProc.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = leadProc.Process.Kill(); _ = leadProc.Wait() })
	if err := store.Create(model.Manifest{
		Version: 1, ID: "lead-ws2", Created: time.Now().UTC(), CWD: repo2, WorkspaceID: ws2.ID,
		LaunchID: "l-ws2", Profile: model.Profile{Name: "CC", Engine: "claude", Command: "claude"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.Write("lead-ws2", "runtime.json", model.Runtime{
		LaunchID: "l-ws2", PID: leadProc.Process.Pid, ProcessStart: providers.ProcessStart(leadProc.Process.Pid), Started: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}

	// 1. Unit check on ControlGate: background tasks (readonly, workspace-shell, full)
	//    get req.TaskRun = CallerRun for review.* methods.
	tasksDir, err := providers.TasksDir()
	if err != nil {
		t.Fatal(err)
	}
	makeTask := func(id, autonomy string, pid int, callerRun string) {
		t.Helper()
		raw, _ := json.Marshal(providers.TaskMeta{
			ID: id, ProtocolVersion: providers.TaskProtocolVersion, Engine: "claude",
			Autonomy: autonomy, Status: providers.TaskRunning, Run: callerRun,
			PID: pid, ProcessStart: providers.ProcessStart(pid), Created: time.Now(),
		})
		write(t, filepath.Join(tasksDir, id, "meta.json"), string(raw))
	}

	taskProc := exec.Command("/bin/sleep", "60")
	if err := taskProc.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = taskProc.Process.Kill(); _ = taskProc.Wait() })

	for _, tc := range []struct {
		autonomy string
		method   string
	}{
		{providers.AutonomyReadonly, review.MethodList},
		{providers.AutonomyReadonly, review.MethodOpen},
		{providers.AutonomyShell, review.MethodList},
		{providers.AutonomyShell, review.MethodOpen},
		{providers.AutonomyFull, review.MethodList},
		{providers.AutonomyFull, review.MethodOpen},
		{providers.AutonomyFull, review.MethodReply},
	} {
		tid := "rev-task-" + tc.autonomy + "-" + strings.ReplaceAll(tc.method, ".", "-")
		makeTask(tid, tc.autonomy, taskProc.Process.Pid, "lead-ws2")
		req := control.Request{Method: tc.method}
		if err := e.s.ControlGate(taskProc.Process.Pid, &req); err != nil {
			t.Fatalf("ControlGate(%s, %s) failed: %v", tc.autonomy, tc.method, err)
		}
		if req.TaskRun != "lead-ws2" || req.Run != "" || !req.Agent {
			t.Fatalf("ControlGate(%s, %s) = %+v, want TaskRun=lead-ws2 Run='' Agent=true", tc.autonomy, tc.method, req)
		}
		_ = os.RemoveAll(filepath.Join(tasksDir, tid))
	}

	// 2. Unit check: interactive Agent with unset LOOM_RUN_ID (even with an unverified
	//    LOOM_TASK_ID!) recovers req.Run on review.* methods.
	for _, method := range []string{review.MethodList, review.MethodOpen, review.MethodReply} {
		req := control.Request{Method: method, Task: "forged-unverified-task"}
		if err := e.s.ControlGate(leadProc.Process.Pid, &req); err != nil {
			t.Fatalf("ControlGate(interactive unset LOOM_RUN_ID, %s) failed: %v", method, err)
		}
		if req.Run != "lead-ws2" {
			t.Fatalf("ControlGate(interactive unset LOOM_RUN_ID, %s) did not recover Run: %+v", method, req)
		}
	}

	// 3. Unit check: plain user terminal & non-Agent shell remain unbound.
	plainTerm, err := e.s.PTY.Create(ptyd.CreateSpec{WS: ws1.ID, CWD: repo1, Command: []string{"/bin/cat"}, Cols: 80, Rows: 24})
	if err != nil {
		t.Fatal(err)
	}
	plainReq := control.Request{Method: review.MethodList}
	if err := e.s.ControlGate(plainTerm.PID, &plainReq); err != nil {
		t.Fatalf("ControlGate(plainTerm, review.list) failed: %v", err)
	}
	if plainReq.Run != "" || plainReq.TaskRun != "" || plainReq.Agent {
		t.Fatalf("plain terminal caller should remain unbound: %+v", plainReq)
	}
	stranger := exec.Command("/bin/sleep", "60")
	if err := stranger.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = stranger.Process.Kill(); _ = stranger.Wait() })
	shellReq := control.Request{Method: review.MethodList}
	if err := e.s.ControlGate(stranger.Process.Pid, &shellReq); err != nil {
		t.Fatalf("ControlGate(stranger, review.list) failed: %v", err)
	}
	if shellReq.Run != "" || shellReq.TaskRun != "" || shellReq.Agent {
		t.Fatalf("non-Agent shell should remain unbound: %+v", shellReq)
	}

	// 4. End-to-end check wiring review.Service.RegisterControl + ControlGate on a real control.Server!
	ctrl := control.NewServer()
	ctrl.SetGate(e.s.ControlGate)
	rev.RegisterControl(ctrl)
	ctrlSock, err := control.SocketPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := ctrl.Listen(ctrlSock); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ctrl.Close() })

	t.Setenv("LOOM_RUN_ID", "")
	t.Setenv("LOOM_TERMINAL_ID", "")
	t.Setenv("LOOM_TASK_ID", "")

	// 4a. Background full task owned by lead-ws2 (bound to ws2):
	makeTask("e2e-full-task", providers.AutonomyFull, os.Getpid(), "lead-ws2")
	t.Cleanup(func() { _ = os.RemoveAll(filepath.Join(tasksDir, "e2e-full-task")) })

	var notes []review.Note
	if err := control.Call(context.Background(), review.MethodList, review.ListParams{Repo: repo1}, &notes); err == nil {
		t.Fatalf("background task bound to ws2 listed ws1 notes: %+v", notes)
	}
	if err := control.Call(context.Background(), review.MethodList, review.ListParams{Repo: repo2}, &notes); err != nil || len(notes) != 1 || notes[0].ID != note2.ID {
		t.Fatalf("background task review.list(repo2): err=%v notes=%+v", err, notes)
	}
	if err := control.Call(context.Background(), review.MethodReply, review.ReplyParams{ID: note1.ID, Body: "cross-ws"}, nil); err == nil {
		t.Fatal("background task bound to ws2 replied to ws1 note1")
	}
	if err := control.Call(context.Background(), review.MethodOpen, review.OpenParams{Repo: repo1}, nil); err == nil {
		t.Fatal("background task bound to ws2 opened ws1 repo1")
	}
	if err := control.Call(context.Background(), review.MethodReply, review.ReplyParams{ID: note2.ID, Body: "same-ws ok"}, nil); err != nil {
		t.Fatalf("background task review.reply(note2) failed: %v", err)
	}
	_ = os.RemoveAll(filepath.Join(tasksDir, "e2e-full-task"))

	// 4b. Background readonly task owned by lead-ws2: review.list / review.open confined to ws2.
	makeTask("e2e-ro-task", providers.AutonomyReadonly, os.Getpid(), "lead-ws2")
	t.Cleanup(func() { _ = os.RemoveAll(filepath.Join(tasksDir, "e2e-ro-task")) })
	if err := control.Call(context.Background(), review.MethodList, review.ListParams{Repo: repo1}, &notes); err == nil {
		t.Fatalf("readonly background task bound to ws2 listed ws1 notes: %+v", notes)
	}
	if err := control.Call(context.Background(), review.MethodOpen, review.OpenParams{Repo: repo1}, nil); err == nil {
		t.Fatal("readonly background task bound to ws2 opened ws1 repo1")
	}
	notes = nil
	if err := control.Call(context.Background(), review.MethodList, review.ListParams{CWD: repo2}, &notes); err != nil || len(notes) != 1 || notes[0].ID != note2.ID {
		t.Fatalf("readonly background task review.list(CWD=repo2) should bind to ws2: err=%v notes=%+v", err, notes)
	}
	var openRes review.OpenResult
	if err := control.Call(context.Background(), review.MethodOpen, review.OpenParams{Repo: repo2}, &openRes); err != nil || openRes.WS != ws2.ID {
		t.Fatalf("readonly background task review.open(repo2) should bind to ws2: err=%v res=%+v", err, openRes)
	}
	_ = os.RemoveAll(filepath.Join(tasksDir, "e2e-ro-task"))

	// 4c. Interactive Agent (os.Getpid() owns lead-ws2) with LOOM_RUN_ID unset AND forged LOOM_TASK_ID:
	if err := store.Write("lead-ws2", "runtime.json", model.Runtime{
		LaunchID: "l-ws2", PID: os.Getpid(), ProcessStart: providers.ProcessStart(os.Getpid()), Started: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LOOM_RUN_ID", "")
	t.Setenv("LOOM_TASK_ID", "forged-unverified-task")
	if err := control.Call(context.Background(), review.MethodReply, review.ReplyParams{ID: note1.ID, Body: "bypass"}, nil); err == nil {
		t.Fatal("interactive Agent with unset LOOM_RUN_ID + forged LOOM_TASK_ID replied to cross-workspace note1")
	}
	if err := control.Call(context.Background(), review.MethodList, review.ListParams{Repo: repo1}, &notes); err == nil {
		t.Fatalf("interactive Agent with unset LOOM_RUN_ID + forged LOOM_TASK_ID listed ws1 notes: %+v", notes)
	}
	if err := control.Call(context.Background(), review.MethodOpen, review.OpenParams{Repo: repo1}, nil); err == nil {
		t.Fatal("interactive Agent with unset LOOM_RUN_ID + forged LOOM_TASK_ID opened ws1 repo1")
	}
	notes = nil
	if err := control.Call(context.Background(), review.MethodList, review.ListParams{CWD: repo2}, &notes); err != nil || len(notes) != 1 || notes[0].ID != note2.ID {
		t.Fatalf("interactive Agent review.list(CWD=repo2) should bind to ws2 (note2): err=%v notes=%+v", err, notes)
	}
	_ = ws1
}

// ControlGate must populate req.TaskRun for background tasks and recover
// req.Run/req.Terminal for interactive Agents on index.def and index.symbols so
// indexRoots confines every bound caller to its workspace, while standalone
// tasks (empty TaskRun) and unbound user shells outside Argo still work via
// cwd or --workspace.
func TestControlGateIndexWorkspaceIsolation(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)

	repo1 := filepath.Join(e.home, "repo1")
	repo2 := filepath.Join(e.home, "repo2")
	write(t, filepath.Join(repo1, "ws1.go"), "package repo1\n\nfunc OnlyInWS1() {}\n")
	write(t, filepath.Join(repo1, "shared.go"), "package repo1\n\nfunc SharedSym() {}\n")
	write(t, filepath.Join(repo2, "ws2.go"), "package repo2\n\nfunc OnlyInWS2() {}\n")
	write(t, filepath.Join(repo2, "shared.go"), "package repo2\n\nfunc SharedSym() {}\n")

	ws1 := e.workspace(repo1)
	ws2 := e.workspace(repo2)
	inWS1Only := filepath.Join(repo1, "ws1.go") + ":3"
	inWS2Only := filepath.Join(repo2, "ws2.go") + ":3"
	inWS2Shared := filepath.Join(repo2, "shared.go") + ":3"

	// Create lead-ws2 bound to ws2.
	leadProc := exec.Command("/bin/sleep", "60")
	if err := leadProc.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = leadProc.Process.Kill(); _ = leadProc.Wait() })
	if err := store.Create(model.Manifest{
		Version: 1, ID: "lead-ws2", Created: time.Now().UTC(), CWD: repo2, WorkspaceID: ws2,
		LaunchID: "l-idx-ws2", Profile: model.Profile{Name: "CC", Engine: "claude", Command: "claude"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.Write("lead-ws2", "runtime.json", model.Runtime{
		LaunchID: "l-idx-ws2", PID: leadProc.Process.Pid, ProcessStart: providers.ProcessStart(leadProc.Process.Pid), Started: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}

	tasksDir, err := providers.TasksDir()
	if err != nil {
		t.Fatal(err)
	}
	makeTask := func(id, autonomy string, pid int, callerRun string) {
		t.Helper()
		raw, _ := json.Marshal(providers.TaskMeta{
			ID: id, ProtocolVersion: providers.TaskProtocolVersion, Engine: "claude",
			Autonomy: autonomy, Status: providers.TaskRunning, Run: callerRun,
			PID: pid, ProcessStart: providers.ProcessStart(pid), Created: time.Now(),
		})
		write(t, filepath.Join(tasksDir, id, "meta.json"), string(raw))
	}

	taskProc := exec.Command("/bin/sleep", "60")
	if err := taskProc.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = taskProc.Process.Kill(); _ = taskProc.Wait() })

	indexMethods := []string{"index.def", "index.symbols"}

	// 1. Unit check on ControlGate: background tasks (readonly, workspace-shell,
	//    full) get req.TaskRun = CallerRun, req.Run = "", req.Agent = true.
	for _, autonomy := range []string{providers.AutonomyReadonly, providers.AutonomyShell, providers.AutonomyFull} {
		for _, method := range indexMethods {
			tid := "idx-task-" + autonomy + "-" + strings.ReplaceAll(method, ".", "-")
			makeTask(tid, autonomy, taskProc.Process.Pid, "lead-ws2")
			req := control.Request{Method: method}
			if err := e.s.ControlGate(taskProc.Process.Pid, &req); err != nil {
				t.Fatalf("ControlGate(%s, %s) failed: %v", autonomy, method, err)
			}
			if req.TaskRun != "lead-ws2" || req.Run != "" || req.Terminal != "" || !req.Agent {
				t.Fatalf("ControlGate(%s, %s) = %+v, want TaskRun=lead-ws2 Run='' Terminal='' Agent=true", autonomy, method, req)
			}
			_ = os.RemoveAll(filepath.Join(tasksDir, tid))
		}
	}

	// 2. Unit check: interactive Agent with unset LOOM_RUN_ID/LOOM_TERMINAL_ID
	//    (with or without a forged LOOM_TASK_ID) recovers req.Run on index.*.
	for _, method := range indexMethods {
		for _, forgedTask := range []string{"", "forged-unverified-task"} {
			req := control.Request{Method: method, Task: forgedTask}
			if err := e.s.ControlGate(leadProc.Process.Pid, &req); err != nil {
				t.Fatalf("ControlGate(interactive unset env, task=%q, %s) failed: %v", forgedTask, method, err)
			}
			if req.Run != "lead-ws2" {
				t.Fatalf("ControlGate(interactive unset env, task=%q, %s) did not recover Run: %+v", forgedTask, method, req)
			}
		}
	}

	// Managed Agent terminal also recovers Run/Terminal/Agent from peer ancestry.
	agentTerm, err := e.s.PTY.Create(ptyd.CreateSpec{
		WS: ws2, CWD: repo2, Command: []string{"/bin/cat"}, Cols: 80, Rows: 24,
		Agent: json.RawMessage(`{"run":"lead-ws2","launch":"l-idx-ws2","profile":"Claude Code","engine":"claude"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, method := range indexMethods {
		req := control.Request{Method: method}
		if err := e.s.ControlGate(agentTerm.PID, &req); err != nil {
			t.Fatalf("ControlGate(agentTerm, %s) failed: %v", method, err)
		}
		if req.Run != "lead-ws2" || req.Terminal != agentTerm.ID || !req.Agent {
			t.Fatalf("ControlGate(agentTerm, %s) = %+v, want Run=lead-ws2 Terminal=%s Agent=true", method, req, agentTerm.ID)
		}
	}

	// 3. Unit check: plain user terminal recovers Terminal without Agent/Run,
	//    and non-Argo shell remains completely unbound.
	plainTerm, err := e.s.PTY.Create(ptyd.CreateSpec{WS: ws1, CWD: repo1, Command: []string{"/bin/cat"}, Cols: 80, Rows: 24})
	if err != nil {
		t.Fatal(err)
	}
	for _, method := range indexMethods {
		plainReq := control.Request{Method: method}
		if err := e.s.ControlGate(plainTerm.PID, &plainReq); err != nil {
			t.Fatalf("ControlGate(plainTerm, %s) failed: %v", method, err)
		}
		if plainReq.Run != "" || plainReq.TaskRun != "" || plainReq.Agent || plainReq.Terminal != plainTerm.ID {
			t.Fatalf("plain terminal caller got unexpected identity for %s: %+v", method, plainReq)
		}
	}
	stranger := exec.Command("/bin/sleep", "60")
	if err := stranger.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = stranger.Process.Kill(); _ = stranger.Wait() })
	for _, method := range indexMethods {
		shellReq := control.Request{Method: method}
		if err := e.s.ControlGate(stranger.Process.Pid, &shellReq); err != nil {
			t.Fatalf("ControlGate(stranger, %s) failed: %v", method, err)
		}
		if shellReq.Run != "" || shellReq.TaskRun != "" || shellReq.Terminal != "" || shellReq.Agent {
			t.Fatalf("non-Argo shell should remain unbound for %s: %+v", method, shellReq)
		}
	}

	// 4. End-to-end check wiring RegisterIndexControl + ControlGate on a real control.Server.
	ctrl := control.NewServer()
	ctrl.SetGate(e.s.ControlGate)
	e.s.RegisterIndexControl(ctrl)
	ctrlSock, err := control.SocketPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := ctrl.Listen(ctrlSock); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ctrl.Close() })

	t.Setenv("LOOM_RUN_ID", "")
	t.Setenv("LOOM_TERMINAL_ID", "")
	t.Setenv("LOOM_TASK_ID", "")

	callIndex := func(method string, params map[string]any) (indexReply, error) {
		t.Helper()
		var out indexReply
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		err := control.Call(ctx, method, params, &out)
		return out, err
	}

	queryParams := func(method, sym string, extra map[string]any) map[string]any {
		p := map[string]any{}
		if method == "index.def" {
			p["name"] = sym
		} else {
			p["query"] = sym
		}
		for k, v := range extra {
			p[k] = v
		}
		return p
	}

	assertMatches := func(label, method string, got indexReply, err error, want ...string) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s (%s): unexpected error: %v", label, method, err)
		}
		if got.Building != nil {
			t.Fatalf("%s (%s): index still building: %+v", label, method, got.Building)
		}
		if strings.Join(matchPaths(got.Matches), " ") != strings.Join(want, " ") {
			t.Fatalf("%s (%s): matches = %q, want %q", label, method, matchPaths(got.Matches), want)
		}
	}

	assertConfinedToWS2 := func(label string) {
		t.Helper()
		for _, method := range indexMethods {
			// Explicit foreign workspace must fail with CodeUsage.
			if _, err := callIndex(method, queryParams(method, "OnlyInWS1", map[string]any{"ws": ws1})); control.ExitCode(err) != control.CodeUsage {
				t.Fatalf("%s (%s, ws=ws1): got err=%v (code %d), want CodeUsage", label, method, err, control.ExitCode(err))
			}
			// Foreign cwd with empty ws must be confined to ws2 (0 matches for ws1-only symbol).
			got, err := callIndex(method, queryParams(method, "OnlyInWS1", map[string]any{"cwd": repo1}))
			assertMatches(label+" cwd=repo1 ws1-only", method, got, err)

			// Foreign cwd with empty ws must return only ws2 match for shared symbol.
			got, err = callIndex(method, queryParams(method, "SharedSym", map[string]any{"cwd": repo1}))
			assertMatches(label+" cwd=repo1 shared", method, got, err, inWS2Shared)

			// Own workspace succeeds with explicit ws=ws2 and via cwd=repo2.
			got, err = callIndex(method, queryParams(method, "OnlyInWS2", map[string]any{"ws": ws2}))
			assertMatches(label+" ws=ws2", method, got, err, inWS2Only)

			got, err = callIndex(method, queryParams(method, "OnlyInWS2", map[string]any{"cwd": repo2}))
			assertMatches(label+" cwd=repo2", method, got, err, inWS2Only)
		}
	}

	// 4a. Unbound user shell outside Argo works via cwd or --workspace on both ws1 and ws2.
	for _, method := range indexMethods {
		got, err := callIndex(method, queryParams(method, "OnlyInWS1", map[string]any{"cwd": repo1}))
		assertMatches("unbound shell cwd=repo1", method, got, err, inWS1Only)

		got, err = callIndex(method, queryParams(method, "OnlyInWS2", map[string]any{"cwd": repo2}))
		assertMatches("unbound shell cwd=repo2", method, got, err, inWS2Only)

		got, err = callIndex(method, queryParams(method, "OnlyInWS1", map[string]any{"cwd": repo2, "ws": ws1}))
		assertMatches("unbound shell ws=ws1", method, got, err, inWS1Only)

		got, err = callIndex(method, queryParams(method, "OnlyInWS2", map[string]any{"cwd": repo1, "ws": ws2}))
		assertMatches("unbound shell ws=ws2", method, got, err, inWS2Only)
	}

	// 4b. Background tasks (readonly, workspace-shell, full) owned by lead-ws2
	//     are confined to ws2 on both index.def and index.symbols.
	for _, autonomy := range []string{providers.AutonomyReadonly, providers.AutonomyShell, providers.AutonomyFull} {
		tid := "e2e-idx-task-" + autonomy
		makeTask(tid, autonomy, os.Getpid(), "lead-ws2")
		t.Cleanup(func() { _ = os.RemoveAll(filepath.Join(tasksDir, tid)) })
		assertConfinedToWS2("bg-task-" + autonomy)
		_ = os.RemoveAll(filepath.Join(tasksDir, tid))
	}

	// 4c. Standalone background tasks (TaskMeta.Run == ""):
	//     - Without WorkspaceID/Workdir: fail closed (CodeFailed).
	//     - With WorkspaceID=ws2 (scheduled/race task): confined to ws2.
	//     - With Workdir=repo1 only: confined to ws1.
	makeStandaloneTask := func(id, wsID, workdir string) {
		t.Helper()
		raw, _ := json.Marshal(providers.TaskMeta{
			ID: id, ProtocolVersion: providers.TaskProtocolVersion, Engine: "claude",
			Autonomy: providers.AutonomyReadonly, Status: providers.TaskRunning, Run: "",
			WorkspaceID: wsID, Workdir: workdir,
			PID: os.Getpid(), ProcessStart: providers.ProcessStart(os.Getpid()), Created: time.Now(),
		})
		write(t, filepath.Join(tasksDir, id, "meta.json"), string(raw))
	}

	makeStandaloneTask("e2e-idx-standalone-unbound", "", "")
	t.Cleanup(func() { _ = os.RemoveAll(filepath.Join(tasksDir, "e2e-idx-standalone-unbound")) })
	for _, method := range indexMethods {
		for _, extra := range []map[string]any{{"cwd": repo1}, {"ws": ws1}} {
			if _, err := callIndex(method, queryParams(method, "OnlyInWS1", extra)); control.ExitCode(err) != control.CodeFailed || !strings.Contains(err.Error(), "没有可信的工作区绑定") {
				t.Fatalf("unbound standalone task (%s, %v): got %v (code %d), want CodeFailed", method, extra, err, control.ExitCode(err))
			}
		}
	}
	_ = os.RemoveAll(filepath.Join(tasksDir, "e2e-idx-standalone-unbound"))

	makeStandaloneTask("e2e-idx-standalone-ws2", ws2, repo2)
	t.Cleanup(func() { _ = os.RemoveAll(filepath.Join(tasksDir, "e2e-idx-standalone-ws2")) })
	assertConfinedToWS2("standalone-ws2")
	_ = os.RemoveAll(filepath.Join(tasksDir, "e2e-idx-standalone-ws2"))

	makeStandaloneTask("e2e-idx-standalone-dir1", "", repo1)
	t.Cleanup(func() { _ = os.RemoveAll(filepath.Join(tasksDir, "e2e-idx-standalone-dir1")) })
	for _, method := range indexMethods {
		if _, err := callIndex(method, queryParams(method, "OnlyInWS2", map[string]any{"ws": ws2})); control.ExitCode(err) != control.CodeUsage {
			t.Fatalf("standalone workdir=repo1 (%s, ws=ws2): got %v (code %d), want CodeUsage", method, err, control.ExitCode(err))
		}
		got, err := callIndex(method, queryParams(method, "OnlyInWS2", map[string]any{"cwd": repo2}))
		assertMatches("standalone workdir=repo1 cwd=repo2", method, got, err)
		got, err = callIndex(method, queryParams(method, "OnlyInWS1", map[string]any{"cwd": repo1}))
		assertMatches("standalone workdir=repo1 cwd=repo1", method, got, err, inWS1Only)
	}
	_ = os.RemoveAll(filepath.Join(tasksDir, "e2e-idx-standalone-dir1"))

	// 4d. Unresolved Agent cgroup scopes (argo-runner-* and stale argo-term-*)
	//     fail closed instead of honoring caller-supplied ws or cwd.
	origScope := scopeMembers
	t.Cleanup(func() { scopeMembers = origScope })
	for _, unit := range []string{"argo-runner-stale.scope", "argo-term-missing.scope"} {
		scopeMembers = func(pid int) (string, []int, error) {
			if pid == os.Getpid() {
				return unit, []int{pid}, nil
			}
			return "", nil, nil
		}
		for _, method := range indexMethods {
			for _, extra := range []map[string]any{{"cwd": repo1}, {"ws": ws1}} {
				if _, err := callIndex(method, queryParams(method, "OnlyInWS1", extra)); control.ExitCode(err) != control.CodeFailed || !strings.Contains(err.Error(), "没有可信的工作区绑定") {
					t.Fatalf("unresolved scope %s (%s, %v): got %v (code %d), want CodeFailed", unit, method, extra, err, control.ExitCode(err))
				}
			}
		}
	}
	scopeMembers = origScope

	// 4e. Unowned peer forging LOOM_TASK_ID of a live standalone task in ws1:
	//     ControlGate clears unverified req.Task and keeps req.Agent=true, failing closed.
	liveStandalone := exec.Command("/bin/sleep", "60")
	if err := liveStandalone.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = liveStandalone.Process.Kill(); _ = liveStandalone.Wait() })
	rawLive, _ := json.Marshal(providers.TaskMeta{
		ID: "e2e-idx-foreign-standalone", ProtocolVersion: providers.TaskProtocolVersion, Engine: "claude",
		Autonomy: providers.AutonomyReadonly, Status: providers.TaskRunning, Run: "",
		WorkspaceID: ws1, Workdir: repo1,
		PID: liveStandalone.Process.Pid, ProcessStart: providers.ProcessStart(liveStandalone.Process.Pid), Created: time.Now(),
	})
	write(t, filepath.Join(tasksDir, "e2e-idx-foreign-standalone", "meta.json"), string(rawLive))
	t.Cleanup(func() { _ = os.RemoveAll(filepath.Join(tasksDir, "e2e-idx-foreign-standalone")) })
	t.Setenv("LOOM_TASK_ID", "e2e-idx-foreign-standalone")
	for _, method := range indexMethods {
		for _, extra := range []map[string]any{{"cwd": repo1}, {"ws": ws1}} {
			if _, err := callIndex(method, queryParams(method, "OnlyInWS1", extra)); control.ExitCode(err) != control.CodeFailed || !strings.Contains(err.Error(), "没有可信的工作区绑定") {
				t.Fatalf("forged LOOM_TASK_ID (%s, %v): got %v (code %d), want CodeFailed", method, extra, err, control.ExitCode(err))
			}
		}
	}
	t.Setenv("LOOM_TASK_ID", "")
	_ = os.RemoveAll(filepath.Join(tasksDir, "e2e-idx-foreign-standalone"))

	// 4f. Interactive Agent (os.Getpid() owns lead-ws2) with LOOM_RUN_ID/LOOM_TERMINAL_ID
	//     unset, both with empty LOOM_TASK_ID and with forged LOOM_TASK_ID.
	if err := store.Write("lead-ws2", "runtime.json", model.Runtime{
		LaunchID: "l-idx-ws2", PID: os.Getpid(), ProcessStart: providers.ProcessStart(os.Getpid()), Started: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LOOM_RUN_ID", "")
	t.Setenv("LOOM_TERMINAL_ID", "")
	t.Setenv("LOOM_TASK_ID", "")
	assertConfinedToWS2("interactive-unset-env")

	t.Setenv("LOOM_TASK_ID", "forged-unverified-task")
	assertConfinedToWS2("interactive-forged-task")
}

// spawnUnownedSleep starts a detached `sleep 60` process in its own session
// whose parent exits immediately, so neither the test process nor any run
// registered on os.Getpid() is among its ancestors.
func spawnUnownedSleep(t *testing.T) int {
	t.Helper()
	pidFile := filepath.Join(t.TempDir(), "pid")
	cmd := exec.Command("sh", "-c", `setsid sh -c 'echo $$ > "$1"; exec sleep 60' _ "$1" </dev/null >/dev/null 2>&1 &`, "_", pidFile)
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	me := os.Getpid()
	var pid int
	t.Cleanup(func() {
		if pid > 1 {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	})
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		raw, err := os.ReadFile(pidFile)
		if err != nil || !strings.HasSuffix(string(raw), "\n") {
			continue
		}
		n, err := strconv.Atoi(strings.TrimSpace(string(raw)))
		if err != nil || n <= 1 {
			t.Fatalf("bad orphan pid: %q (%v)", raw, err)
		}
		pid = n
		st, ok := procid.StatMeta(pid)
		if ok && st.PPID != me && st.Name == "sleep" {
			return pid
		}
	}
	t.Fatalf("orphan sleep did not settle outside pid %d", me)
	return 0
}

// ControlGate + browser.RegisterControl must bind background tasks (via
// req.TaskRun), reparented scope-bound Agents, and interactive Agents with
// unset LOOM_RUN_ID to their verified workspace, fail closed for unbound
// verified Agents/standalone tasks, and still allow genuine external CLIs
// outside Argo with --workspace.
func TestControlGateBrowserWorkspaceIsolation(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	origScope := scopeMembers
	t.Cleanup(func() { scopeMembers = origScope })

	repo1 := filepath.Join(e.home, "browser-repo1")
	repo2 := filepath.Join(e.home, "browser-repo2")
	secretWS1 := filepath.Join(repo1, "secret.txt")
	okWS2 := filepath.Join(repo2, "ok.txt")
	write(t, secretWS1, "ws1-secret\n")
	write(t, okWS2, "ws2-ok\n")
	ws1 := e.workspace(repo1)
	ws2 := e.workspace(repo2)

	// Create lead-ws2 (full autonomy) bound to ws2.
	leadProc := exec.Command("/bin/sleep", "60")
	if err := leadProc.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = leadProc.Process.Kill(); _ = leadProc.Wait() })
	if err := store.Create(model.Manifest{
		Version: 1, ID: "lead-ws2", Created: time.Now().UTC(), CWD: repo2, WorkspaceID: ws2,
		LaunchID: "l-br-ws2", Autonomy: providers.AutonomyFull,
		Profile: model.Profile{Name: "CC", Engine: "claude", Command: "claude"},
	}); err != nil {
		t.Fatal(err)
	}
	setLeadPID := func(pid int) {
		t.Helper()
		if err := store.Write("lead-ws2", "runtime.json", model.Runtime{
			LaunchID: "l-br-ws2", PID: pid, ProcessStart: providers.ProcessStart(pid), Started: time.Now(),
		}); err != nil {
			t.Fatal(err)
		}
	}
	setLeadPID(leadProc.Process.Pid)

	agentTerm, err := e.s.PTY.Create(ptyd.CreateSpec{
		WS: ws2, CWD: repo2, Command: []string{"/bin/cat"}, Cols: 80, Rows: 24,
		Agent: json.RawMessage(`{"run":"lead-ws2","launch":"l-br-ws2","profile":"Claude Code","engine":"claude"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.s.PTY.Kill(agentTerm.ID) })

	plainTerm, err := e.s.PTY.Create(ptyd.CreateSpec{
		WS: ws1, CWD: repo1, Command: []string{"/bin/cat"}, Cols: 80, Rows: 24,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.s.PTY.Kill(plainTerm.ID) })

	tasksDir, err := providers.TasksDir()
	if err != nil {
		t.Fatal(err)
	}
	makeTask := func(id string, pid int, callerRun string) {
		t.Helper()
		raw, _ := json.Marshal(providers.TaskMeta{
			ID: id, ProtocolVersion: providers.TaskProtocolVersion, Engine: "claude",
			Autonomy: providers.AutonomyFull, Status: providers.TaskRunning, Run: callerRun,
			PID: pid, ProcessStart: providers.ProcessStart(pid), Created: time.Now(),
		})
		write(t, filepath.Join(tasksDir, id, "meta.json"), string(raw))
	}

	// 1. Unit checks on ControlGate for browser method.
	taskProc := exec.Command("/bin/sleep", "60")
	if err := taskProc.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = taskProc.Process.Kill(); _ = taskProc.Wait() })
	makeTask("br-bg-task", taskProc.Process.Pid, "lead-ws2")
	t.Cleanup(func() { _ = os.RemoveAll(filepath.Join(tasksDir, "br-bg-task")) })
	bgReq := control.Request{Method: browser.Method}
	if err := e.s.ControlGate(taskProc.Process.Pid, &bgReq); err != nil {
		t.Fatalf("ControlGate(bg task, browser) failed: %v", err)
	}
	if bgReq.Task != "br-bg-task" || bgReq.TaskRun != "lead-ws2" || bgReq.Run != "" || bgReq.Terminal != "" || !bgReq.Agent || bgReq.Session == "" {
		t.Fatalf("ControlGate(bg task, browser) = %+v, want Task=br-bg-task TaskRun=lead-ws2 Run='' Terminal='' Agent=true Session!=''", bgReq)
	}
	_ = os.RemoveAll(filepath.Join(tasksDir, "br-bg-task"))

	// Interactive Agent with unset LOOM_RUN_ID (and optional forged LOOM_TASK_ID)
	// recovers req.Run so ownership stays <ws>/run/<run> (empty Session).
	for _, forgedTask := range []string{"", "forged-unverified-task"} {
		req := control.Request{Method: browser.Method, Task: forgedTask}
		if err := e.s.ControlGate(leadProc.Process.Pid, &req); err != nil {
			t.Fatalf("ControlGate(interactive unset env, task=%q, browser) failed: %v", forgedTask, err)
		}
		if req.Run != "lead-ws2" || req.Session != "" {
			t.Fatalf("ControlGate(interactive unset env, task=%q, browser) = %+v, want Run=lead-ws2 Session=''", forgedTask, req)
		}
	}

	// Reparented peer inside mocked argo-term-<id>.scope recovers Run and Terminal.
	reparentedPID := spawnUnownedSleep(t)
	scopeMembers = func(pid int) (string, []int, error) {
		if pid == reparentedPID {
			return userscope.TerminalUnit(agentTerm.ID), []int{pid}, nil
		}
		return "", nil, nil
	}
	repReq := control.Request{Method: browser.Method}
	if err := e.s.ControlGate(reparentedPID, &repReq); err != nil {
		t.Fatalf("ControlGate(reparented scope, browser) failed: %v", err)
	}
	if repReq.Run != "lead-ws2" || repReq.Terminal != agentTerm.ID || !repReq.Agent || repReq.Session != "" {
		t.Fatalf("ControlGate(reparented scope, browser) = %+v, want Run=lead-ws2 Terminal=%s Agent=true Session=''", repReq, agentTerm.ID)
	}
	scopeMembers = func(int) (string, []int, error) { return "", nil, nil }

	// Plain user terminal recovers Terminal without Agent/Run.
	plainReq := control.Request{Method: browser.Method}
	if err := e.s.ControlGate(plainTerm.PID, &plainReq); err != nil {
		t.Fatalf("ControlGate(plainTerm, browser) failed: %v", err)
	}
	if plainReq.Terminal != plainTerm.ID || plainReq.Run != "" || plainReq.Agent || plainReq.Session != "" {
		t.Fatalf("ControlGate(plainTerm, browser) = %+v, want Terminal=%s Run='' Agent=false Session=''", plainReq, plainTerm.ID)
	}

	// Genuine external process outside Argo remains non-Agent with a process Session.
	extReq := control.Request{Method: browser.Method}
	if err := e.s.ControlGate(reparentedPID, &extReq); err != nil {
		t.Fatalf("ControlGate(external, browser) failed: %v", err)
	}
	if extReq.Run != "" || extReq.Terminal != "" || extReq.TaskRun != "" || extReq.Agent || extReq.Session == "" {
		t.Fatalf("ControlGate(external, browser) = %+v, want unbound non-Agent with Session", extReq)
	}

	// 2. End-to-end checks wiring browser.Hub.RegisterControl + ControlGate.
	hub, err := browser.New(browser.Options{
		Layout:                  browser.Layout{State: t.TempDir()},
		Workspace:               func(id string) error { _, err := e.s.workspaceOf(id); return err },
		Resolve:                 e.s.CallerWorkspace,
		Upload:                  e.s.BrowserUpload,
		CheckScreenshotSavePath: e.s.BrowserCheckScreenshotSavePath,
		SaveScreenshot:          e.s.BrowserSaveScreenshot,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(hub.Close)

	ctrl := control.NewServer()
	ctrl.SetGate(e.s.ControlGate)
	hub.RegisterControl(ctrl)
	ctrlSock, err := control.SocketPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := ctrl.Listen(ctrlSock); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ctrl.Close() })

	t.Setenv("LOOM_RUN_ID", "")
	t.Setenv("LOOM_TERMINAL_ID", "")
	t.Setenv("LOOM_TASK_ID", "")

	callBrowser := func(p browser.Params) error {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		var out map[string]any
		return control.Call(ctx, browser.Method, p, &out)
	}

	assertConfinedToWS2 := func(label string) {
		t.Helper()
		// Cross-workspace downloads must fail with scope mismatch.
		if err := callBrowser(browser.Params{Op: "downloads", WS: ws1}); err == nil || !strings.Contains(err.Error(), "不一致") {
			t.Fatalf("%s downloads(ws1): got %v, want workspace mismatch", label, err)
		}
		// Own workspace downloads (explicit ws2 and omitted ws) succeed.
		for _, ws := range []string{"", ws2} {
			if err := callBrowser(browser.Params{Op: "downloads", WS: ws}); err != nil {
				t.Fatalf("%s downloads(ws=%q) failed: %v", label, ws, err)
			}
		}
		// Cross-workspace BrowserUpload targeting a file in ws1 must fail both
		// with explicit ws1 (CallerWorkspace) and with omitted ws (BrowserUpload).
		ws1UploadArgs, _ := json.Marshal(map[string]any{"paths": []string{secretWS1}})
		if err := callBrowser(browser.Params{Op: "upload", WS: ws1, Args: ws1UploadArgs}); err == nil || !strings.Contains(err.Error(), "不一致") {
			t.Fatalf("%s upload(ws1, secretWS1): got %v, want workspace mismatch", label, err)
		}
		if err := callBrowser(browser.Params{Op: "upload", Args: ws1UploadArgs}); err == nil || !strings.Contains(err.Error(), "只能上传工作区") {
			t.Fatalf("%s upload('', secretWS1): got %v, want forbidden upload path", label, err)
		}
		// Own-workspace upload passes CallerWorkspace + BrowserUpload (fails only
		// later at tab lookup since no tab is open).
		ws2UploadArgs, _ := json.Marshal(map[string]any{"paths": []string{okWS2}})
		if err := callBrowser(browser.Params{Op: "upload", WS: ws2, Args: ws2UploadArgs}); err == nil || !strings.Contains(err.Error(), "找不到本 workspace 的标签") {
			t.Fatalf("%s upload(ws2, okWS2): got %v, want tab_not_found after upload validation passed", label, err)
		}
		// Cross-workspace screenshot --save into ws1 must fail both with explicit
		// ws1 and with omitted ws.
		ws1ShotArgs, _ := json.Marshal(map[string]any{"savePath": filepath.Join(repo1, "out.png")})
		if err := callBrowser(browser.Params{Op: "screenshot", WS: ws1, Args: ws1ShotArgs}); err == nil || !strings.Contains(err.Error(), "不一致") {
			t.Fatalf("%s screenshot(ws1, repo1/out.png): got %v, want workspace mismatch", label, err)
		}
		if err := callBrowser(browser.Params{Op: "screenshot", Args: ws1ShotArgs}); err == nil || !strings.Contains(err.Error(), "只能将截图保存到工作区") {
			t.Fatalf("%s screenshot('', repo1/out.png): got %v, want forbidden screenshot path", label, err)
		}
		// Own-workspace screenshot passes CallerWorkspace + CheckScreenshotSavePath
		// (fails only later because no tab / Mac host is open).
		ws2ShotArgs, _ := json.Marshal(map[string]any{"savePath": filepath.Join(repo2, "out.png")})
		if err := callBrowser(browser.Params{Op: "screenshot", WS: ws2, Args: ws2ShotArgs}); err == nil || strings.Contains(err.Error(), "不一致") || strings.Contains(err.Error(), "只能将截图保存") {
			t.Fatalf("%s screenshot(ws2, repo2/out.png): unexpectedly rejected at workspace/path check: %v", label, err)
		}
	}

	// 2a. Full-autonomy background task owned by lead-ws2.
	makeTask("e2e-br-full-task", os.Getpid(), "lead-ws2")
	t.Cleanup(func() { _ = os.RemoveAll(filepath.Join(tasksDir, "e2e-br-full-task")) })
	assertConfinedToWS2("bg-full-task")
	_ = os.RemoveAll(filepath.Join(tasksDir, "e2e-br-full-task"))

	// 2b. Standalone full-autonomy background task (TaskMeta.Run == "") fails closed.
	makeTask("e2e-br-standalone", os.Getpid(), "")
	t.Cleanup(func() { _ = os.RemoveAll(filepath.Join(tasksDir, "e2e-br-standalone")) })
	for _, ws := range []string{"", ws1, ws2} {
		if err := callBrowser(browser.Params{Op: "downloads", WS: ws}); err == nil || !strings.Contains(err.Error(), "没有可信的工作区绑定") {
			t.Fatalf("standalone task downloads(ws=%q): got %v, want fail-closed scope_mismatch", ws, err)
		}
	}
	_ = os.RemoveAll(filepath.Join(tasksDir, "e2e-br-standalone"))

	// 2c. Reparented peer inside mocked argo-term-<agentTerm.ID>.scope (no runtime.json
	//     for os.Getpid()).
	scopeMembers = func(pid int) (string, []int, error) {
		if pid == os.Getpid() {
			return userscope.TerminalUnit(agentTerm.ID), []int{pid}, nil
		}
		return "", nil, nil
	}
	assertConfinedToWS2("reparented-scope")
	scopeMembers = func(int) (string, []int, error) { return "", nil, nil }

	// 2d. Interactive Agent with unset LOOM_RUN_ID (and with forged LOOM_TASK_ID).
	setLeadPID(os.Getpid())
	t.Setenv("LOOM_RUN_ID", "")
	t.Setenv("LOOM_TERMINAL_ID", "")
	t.Setenv("LOOM_TASK_ID", "")
	assertConfinedToWS2("interactive-unset-env")

	t.Setenv("LOOM_TASK_ID", "forged-unverified-task")
	assertConfinedToWS2("interactive-forged-task")
	t.Setenv("LOOM_TASK_ID", "")
	setLeadPID(leadProc.Process.Pid)

	// 2e. Genuine external non-Agent CLI outside Argo can target ws1 and ws2 with --workspace.
	for _, ws := range []string{ws1, ws2} {
		if err := callBrowser(browser.Params{Op: "downloads", WS: ws}); err != nil {
			t.Fatalf("external CLI downloads(ws=%q) failed: %v", ws, err)
		}
	}
}

// ControlGate must recover interactive Agent identity across all ui.* methods
// even when LOOM_RUN_ID/LOOM_TERMINAL_ID are unset (or LOOM_TASK_ID is forged),
// fail closed on unresolved cgroup Agent scopes (except ui.notify), preserve
// ui.terminal.diagnostics's read-only/zero-warning invariant, and keep plain
// user terminals and non-Argo shells working normally.
func TestControlGateUIBusWorkspaceIsolation(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	origScope := scopeMembers
	t.Cleanup(func() { scopeMembers = origScope })
	scopeMembers = func(int) (string, []int, error) { return "", nil, nil }

	repo1 := filepath.Join(e.home, "ui-repo1")
	repo2 := filepath.Join(e.home, "ui-repo2")
	fileWS1 := filepath.Join(repo1, "secret.html")
	fileWS2 := filepath.Join(repo2, "report.html")
	write(t, fileWS1, "<h1>ws1 secret</h1>\n")
	write(t, fileWS2, "<h1>ws2 report</h1>\n")
	ws1 := e.workspace(repo1)
	ws2 := e.workspace(repo2)

	termWS1, err := e.s.PTY.Create(ptyd.CreateSpec{WS: ws1, CWD: repo1, Command: []string{"/bin/cat"}, Cols: 80, Rows: 24})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.s.PTY.Kill(termWS1.ID) })
	termWS2, err := e.s.PTY.Create(ptyd.CreateSpec{WS: ws2, CWD: repo2, Command: []string{"/bin/cat"}, Cols: 80, Rows: 24})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.s.PTY.Kill(termWS2.ID) })

	leadProc := exec.Command("/bin/sleep", "60")
	if err := leadProc.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = leadProc.Process.Kill(); _ = leadProc.Wait() })

	writeRun := func(id, ws, autonomy string, pid int) {
		t.Helper()
		if err := store.Create(model.Manifest{
			Version: 1, ID: id, Created: time.Now().UTC(), CWD: repo2, WorkspaceID: ws,
			LaunchID: "l-" + id, Autonomy: autonomy,
			Profile: model.Profile{Name: "CC", Engine: "claude", Command: "claude"},
		}); err != nil {
			t.Fatal(err)
		}
		if err := store.Write(id, "runtime.json", model.Runtime{
			LaunchID: "l-" + id, PID: pid, ProcessStart: providers.ProcessStart(pid), Started: time.Now(),
		}); err != nil {
			t.Fatal(err)
		}
	}
	removeRun := func(id string) {
		if dir, err := store.Dir(id); err == nil {
			_ = os.RemoveAll(dir)
		}
	}

	taskAllowedUI := []string{"ui.open", "ui.diff", "ui.changed", "ui.preview", "ui.status"}
	fullOnlyUI := []string{"ui.url", "ui.terminal.focus", "ui.terminal.set-title", "ui.terminal.diagnostics"}
	allUI := append(append([]string(nil), taskAllowedUI...), fullOnlyUI...)

	// 1. Unit checks: interactive Agents (readonly & full) with unset env and
	//    optional forged LOOM_TASK_ID recover req.Run on all ui.* methods.
	for _, autonomy := range []string{providers.AutonomyReadonly, providers.AutonomyFull} {
		runID := "ui-lead-" + autonomy
		writeRun(runID, ws2, autonomy, leadProc.Process.Pid)
		for _, forgedTask := range []string{"", "forged-unverified-task"} {
			for _, method := range taskAllowedUI {
				req := control.Request{Method: method, Task: forgedTask}
				if err := e.s.ControlGate(leadProc.Process.Pid, &req); err != nil {
					t.Fatalf("ControlGate(%s, task=%q, %s) failed: %v", autonomy, forgedTask, method, err)
				}
				if req.Run != runID {
					t.Fatalf("ControlGate(%s, task=%q, %s) did not recover Run=%s: %+v", autonomy, forgedTask, method, runID, req)
				}
			}
			for _, method := range fullOnlyUI {
				req := control.Request{Method: method, Task: forgedTask}
				err := e.s.ControlGate(leadProc.Process.Pid, &req)
				if autonomy == providers.AutonomyFull {
					if err != nil || req.Run != runID {
						t.Fatalf("ControlGate(full, task=%q, %s) = (%+v, %v), want Run=%s err=nil", forgedTask, method, req, err, runID)
					}
				} else {
					if err == nil || !strings.Contains(err.Error(), "自主级别 "+autonomy) || req.Run != runID {
						t.Fatalf("ControlGate(readonly, task=%q, %s) = (%+v, %v), want autonomy refusal with Run=%s", forgedTask, method, req, err, runID)
					}
				}
			}
		}
		// Managed Agent PTY recovers both Run and Terminal across all ui.* methods.
		agentTerm, err := e.s.PTY.Create(ptyd.CreateSpec{
			WS: ws2, CWD: repo2, Command: []string{"/bin/cat"}, Cols: 80, Rows: 24,
			Agent: json.RawMessage(`{"run":"` + runID + `","launch":"l-` + runID + `","profile":"Claude Code","engine":"claude"}`),
		})
		if err != nil {
			t.Fatal(err)
		}
		for _, method := range taskAllowedUI {
			req := control.Request{Method: method}
			if err := e.s.ControlGate(agentTerm.PID, &req); err != nil || req.Run != runID || req.Terminal != agentTerm.ID || !req.Agent {
				t.Fatalf("ControlGate(agentTerm %s, %s) = (%+v, %v), want Run=%s Terminal=%s Agent=true", autonomy, method, req, err, runID, agentTerm.ID)
			}
		}
		if autonomy == providers.AutonomyFull {
			for _, method := range fullOnlyUI {
				req := control.Request{Method: method}
				if err := e.s.ControlGate(agentTerm.PID, &req); err != nil || req.Run != runID || req.Terminal != agentTerm.ID || !req.Agent {
					t.Fatalf("ControlGate(agentTerm full, %s) = (%+v, %v), want Run=%s Terminal=%s Agent=true", method, req, err, runID, agentTerm.ID)
				}
			}
		}
		_ = e.s.PTY.Kill(agentTerm.ID)
		removeRun(runID)
	}

	// 2. Unit check: fail-closed argo-runner-* scope without run/terminal/task
	//    metadata is rejected on ui.* except ui.notify.
	runnerPID := spawnUnownedSleep(t)
	scopeMembers = func(pid int) (string, []int, error) {
		if pid == runnerPID {
			return "argo-runner-missing.scope", []int{pid}, nil
		}
		return "", nil, nil
	}
	for _, method := range allUI {
		req := control.Request{Method: method}
		err := e.s.ControlGate(runnerPID, &req)
		if control.ExitCode(err) != control.CodeFailed || !strings.Contains(err.Error(), "没有可信的工作区绑定") {
			t.Fatalf("ControlGate(unresolved argo-runner scope, %s): got %v (code %d), want fail-closed CodeFailed", method, err, control.ExitCode(err))
		}
	}
	notifyReq := control.Request{Method: "ui.notify"}
	if err := e.s.ControlGate(runnerPID, &notifyReq); err != nil {
		t.Fatalf("ControlGate(unresolved argo-runner scope, ui.notify) should stay allowed: %v", err)
	}
	scopeMembers = func(int) (string, []int, error) { return "", nil, nil }

	// 3. Unit check: plain user terminal recovers Terminal without Agent/Run,
	//    and non-Argo shell remains unbound.
	for _, method := range allUI {
		plainReq := control.Request{Method: method}
		if err := e.s.ControlGate(termWS1.PID, &plainReq); err != nil {
			t.Fatalf("ControlGate(plainTerm, %s) failed: %v", method, err)
		}
		if plainReq.Terminal != termWS1.ID || plainReq.Run != "" || plainReq.Agent {
			t.Fatalf("ControlGate(plainTerm, %s) = %+v, want Terminal=%s Run='' Agent=false", method, plainReq, termWS1.ID)
		}
		shellReq := control.Request{Method: method}
		if err := e.s.ControlGate(runnerPID, &shellReq); err != nil {
			t.Fatalf("ControlGate(non-Argo shell, %s) failed: %v", method, err)
		}
		if shellReq.Run != "" || shellReq.Terminal != "" || shellReq.TaskRun != "" || shellReq.Agent {
			t.Fatalf("ControlGate(non-Argo shell, %s) = %+v, want unbound non-Agent", method, shellReq)
		}
	}

	// 4. Unit check: ui.terminal.diagnostics with unset LOOM_RUN_ID stays strictly
	//    read-only and emits zero statefile warnings even with a legacy manifest
	//    and an unrelated corrupt manifest.json.
	writeRun("ui-diag-legacy", ws2, providers.AutonomyFull, leadProc.Process.Pid)
	t.Cleanup(func() { removeRun("ui-diag-legacy") })
	legacyDir, err := store.Dir("ui-diag-legacy")
	if err != nil {
		t.Fatal(err)
	}
	manifestPath := filepath.Join(legacyDir, "manifest.json")
	rawManifest, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	var mDoc map[string]any
	if err := json.Unmarshal(rawManifest, &mDoc); err != nil {
		t.Fatal(err)
	}
	mDoc["version"] = 0 // ordinary store.Manifest would migrate and rewrite this file
	legacyBytes, _ := json.Marshal(mDoc)
	if err := os.WriteFile(manifestPath, legacyBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	corruptRunDir, err := store.Dir("ui-diag-corrupt")
	if err != nil {
		t.Fatal(err)
	}
	corruptManifestPath := filepath.Join(corruptRunDir, "manifest.json")
	write(t, corruptManifestPath, "{truncated")
	t.Cleanup(func() { removeRun("ui-diag-corrupt") })

	warnsBefore := len(statefile.Warnings())
	diagReq := control.Request{Method: "ui.terminal.diagnostics"}
	if err := e.s.ControlGate(leadProc.Process.Pid, &diagReq); err != nil || diagReq.Run != "ui-diag-legacy" {
		t.Fatalf("ui.terminal.diagnostics recovery on legacy run: req=%+v err=%v", diagReq, err)
	}
	if len(statefile.Warnings()) != warnsBefore {
		t.Fatalf("ui.terminal.diagnostics published statefile warnings: %d -> %d", warnsBefore, len(statefile.Warnings()))
	}
	afterManifest, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(afterManifest) != string(legacyBytes) {
		t.Fatalf("ui.terminal.diagnostics rewrote legacy manifest: got %s, want %s", afterManifest, legacyBytes)
	}
	afterCorrupt, err := os.ReadFile(corruptManifestPath)
	if err != nil || string(afterCorrupt) != "{truncated" {
		t.Fatalf("ui.terminal.diagnostics mutated/quarantined corrupt manifest: %q (%v)", afterCorrupt, err)
	}
	removeRun("ui-diag-corrupt")
	removeRun("ui-diag-legacy")

	// 5. End-to-end checks wiring uibus.Bus + artifact.Service + ControlGate.
	bus := uibus.New(e.s.WS)
	bus.Timeout = 5 * time.Second
	bus.TerminalWS = func(id string) (string, error) {
		info, err := e.s.PTY.Get(id)
		return info.WS, err
	}
	bus.Register(e.s.apiMux)
	art := &artifact.Service{
		Store:   e.s.WS,
		PTY:     func() *ptyd.Client { return e.s.PTY },
		Target:  bus.Target,
		Preview: bus.Preview,
	}
	art.Register(e.s.apiMux)

	attachPage := func(ws string) (<-chan uibus.Event, func()) {
		t.Helper()
		sink := make(terminalEventSink, 16)
		sub, err := bus.Open(events.Request{WS: ws}, sink)
		if err != nil {
			t.Fatal(err)
		}
		<-sink // hello
		seen := make(chan uibus.Event, 16)
		stop := make(chan struct{})
		done := make(chan struct{})
		go func() {
			defer close(done)
			for {
				select {
				case raw := <-sink:
					var ev uibus.Event
					if json.Unmarshal(raw, &ev) == nil && ev.Type == "ui" {
						seen <- ev
						e.api(http.MethodPost, "/api/ui/ack", uibus.Ack{ID: ev.ID, OK: true}, nil)
					}
				case <-stop:
					return
				}
			}
		}()
		cleanup := func() {
			close(stop)
			sub.Close()
			<-done
		}
		t.Cleanup(cleanup)
		return seen, cleanup
	}
	page1, _ := attachPage(ws1)
	page2, _ := attachPage(ws2)

	ctrl := control.NewServer()
	ctrl.SetGate(e.s.ControlGate)
	bus.RegisterControl(ctrl)
	art.RegisterControl(ctrl)
	ctrlSock, err := control.SocketPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := ctrl.Listen(ctrlSock); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ctrl.Close() })

	callUI := func(method string, params any) error {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return control.Call(ctx, method, params, nil)
	}
	nextEvent := func(ch <-chan uibus.Event, label string) uibus.Event {
		t.Helper()
		select {
		case ev := <-ch:
			return ev
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for UI event (%s)", label)
			return uibus.Event{}
		}
	}
	assertNoEvent := func(ch <-chan uibus.Event, label string) {
		t.Helper()
		select {
		case ev := <-ch:
			t.Fatalf("unexpected UI event (%s): %+v", label, ev)
		default:
		}
	}

	t.Setenv("LOOM_RUN_ID", "")
	t.Setenv("LOOM_TERMINAL_ID", "")
	t.Setenv("LOOM_TASK_ID", "")

	// 5a. Readonly and full interactive Agents in ws2 with unset env (and forged
	//     LOOM_TASK_ID) cannot ui.open or ui.preview files in ws1, while ws2 works.
	for _, autonomy := range []string{providers.AutonomyReadonly, providers.AutonomyFull} {
		runID := "e2e-ui-" + autonomy
		writeRun(runID, ws2, autonomy, os.Getpid())
		for _, forgedTask := range []string{"", "forged-unverified-task"} {
			t.Setenv("LOOM_TASK_ID", forgedTask)
			if err := callUI("ui.open", uibus.OpenParams{Path: fileWS1}); err == nil {
				t.Fatalf("%s (task=%q) ui.open(ws1) bypassed workspace isolation", autonomy, forgedTask)
			}
			if err := callUI("ui.preview", map[string]string{"path": fileWS1}); err == nil {
				t.Fatalf("%s (task=%q) ui.preview(ws1) bypassed workspace isolation", autonomy, forgedTask)
			}
			assertNoEvent(page1, autonomy+" cross-ws open/preview")
			var ws1Artifacts []artifact.Item
			e.api(http.MethodGet, "/api/artifacts?ws="+ws1, nil, &ws1Artifacts)
			if len(ws1Artifacts) != 0 {
				t.Fatalf("%s (task=%q) leaked ws1 artifacts: %+v", autonomy, forgedTask, ws1Artifacts)
			}

			if forgedTask != "" {
				// A forged LOOM_TASK_ID without TaskRun fails closed in uibus
				// (narrowing-only invariant) rather than granting cross-workspace access.
				continue
			}
			if err := callUI("ui.open", uibus.OpenParams{Path: fileWS2}); err != nil {
				t.Fatalf("%s (task=%q) ui.open(ws2) failed: %v", autonomy, forgedTask, err)
			}
			if ev := nextEvent(page2, autonomy+" open ws2"); ev.WS != ws2 || ev.Run != runID {
				t.Fatalf("%s ui.open(ws2) event = %+v, want WS=%s Run=%s", autonomy, ev, ws2, runID)
			}
			if err := callUI("ui.preview", map[string]string{"path": fileWS2}); err != nil {
				t.Fatalf("%s (task=%q) ui.preview(ws2) failed: %v", autonomy, forgedTask, err)
			}
			if ev := nextEvent(page2, autonomy+" preview ws2"); ev.WS != ws2 || ev.Run != runID {
				t.Fatalf("%s ui.preview(ws2) event = %+v, want WS=%s Run=%s", autonomy, ev, ws2, runID)
			}
		}

		// 5b. Full-autonomy interactive Agent with unset env cannot focus/set-title
		//     on a ws1 terminal, and ui.url stays attributed to runID/ws2.
		if autonomy == providers.AutonomyFull {
			t.Setenv("LOOM_TASK_ID", "")
			if err := callUI("ui.terminal.focus", uibus.TerminalEditParams{ID: termWS1.ID}); err == nil {
				t.Fatal("full interactive Agent ui.terminal.focus(ws1) bypassed workspace isolation")
			}
			if err := callUI("ui.terminal.set-title", uibus.TerminalEditParams{ID: termWS1.ID, Title: "pwned"}); err == nil {
				t.Fatal("full interactive Agent ui.terminal.set-title(ws1) bypassed workspace isolation")
			}
			assertNoEvent(page1, "full cross-ws terminal edit")

			if err := callUI("ui.terminal.focus", uibus.TerminalEditParams{ID: termWS2.ID}); err != nil {
				t.Fatalf("full interactive Agent ui.terminal.focus(ws2) failed: %v", err)
			}
			if ev := nextEvent(page2, "focus ws2"); ev.WS != ws2 || ev.Run != runID {
				t.Fatalf("ui.terminal.focus(ws2) event = %+v, want WS=%s Run=%s", ev, ws2, runID)
			}
			if err := callUI("ui.terminal.set-title", uibus.TerminalEditParams{ID: termWS2.ID, Title: "ok"}); err != nil {
				t.Fatalf("full interactive Agent ui.terminal.set-title(ws2) failed: %v", err)
			}
			if ev := nextEvent(page2, "set-title ws2"); ev.WS != ws2 || ev.Run != runID {
				t.Fatalf("ui.terminal.set-title(ws2) event = %+v, want WS=%s Run=%s", ev, ws2, runID)
			}
			if err := callUI("ui.url", uibus.URLParams{URL: "https://example.com/"}); err != nil {
				t.Fatalf("full interactive Agent ui.url failed: %v", err)
			}
			if ev := nextEvent(page2, "url ws2"); ev.WS != ws2 || ev.Run != runID {
				t.Fatalf("ui.url event = %+v, want WS=%s Run=%s", ev, ws2, runID)
			}
			assertNoEvent(page1, "full ui.url")
		}
		removeRun(runID)
	}
}

// ControlGate + RegisterContinueControl must enforce WriteOwnWS parity for
// Agent callers (interactive Agents with env set, unset, or forged LOOM_TASK_ID;
// owned and standalone background tasks; unresolved cgroup Agent scopes) while
// preserving plain human user terminals and unbound user shells.
func TestControlGateAgentContinueWorkspaceIsolation(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	origScope := scopeMembers
	t.Cleanup(func() { scopeMembers = origScope })
	scopeMembers = func(int) (string, []int, error) { return "", nil, nil }

	repo1 := filepath.Join(e.home, "cont-repo1")
	repo2 := filepath.Join(e.home, "cont-repo2")
	write(t, filepath.Join(repo1, "a.txt"), "one\n")
	write(t, filepath.Join(repo2, "b.txt"), "two\n")
	ws1 := e.workspace(repo1)
	ws2 := e.workspace(repo2)

	setupRun := func(id, ws, root string, wrapperPID int) ptyd.Info {
		t.Helper()
		sid := store.UUID()
		m := model.Manifest{
			Version: 1, ID: id, WorkspaceID: ws, CWD: root, Created: time.Now().UTC(),
			LaunchID: "l-" + id, RootSessionID: sid, Autonomy: providers.AutonomyFull,
			NativeHome: filepath.Join(e.home, "native-"+id),
			Profile:    model.Profile{Name: "CC", Engine: "claude", Command: "claude"},
		}
		if err := store.Create(m); err != nil {
			t.Fatal(err)
		}
		transcript := providers.ClaudeTranscriptPath(m.NativeHome, m.CWD, sid)
		write(t, transcript, `{"type":"user","cwd":`+strconvQuote(root)+`,"message":{"role":"user","content":"continue"}}`+"\n")
		if err := store.Write(id, "runtime.json", model.Runtime{
			LaunchID: m.LaunchID, PID: wrapperPID, ProcessStart: providers.ProcessStart(wrapperPID), Started: time.Now(),
		}); err != nil {
			t.Fatal(err)
		}
		rawAgent, _ := json.Marshal(agentMeta{Run: id, Launch: m.LaunchID, Profile: m.Profile.Name, Engine: m.Profile.Engine})
		info, err := e.s.PTY.Create(ptyd.CreateSpec{
			WS: ws, CWD: root, Command: []string{"/bin/cat"}, Agent: rawAgent, Cols: 80, Rows: 24,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = e.s.PTY.Kill(info.ID) })
		return info
	}

	leadProc := exec.Command("/bin/sleep", "60")
	if err := leadProc.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = leadProc.Process.Kill(); _ = leadProc.Wait() })
	otherProc := exec.Command("/bin/sleep", "60")
	if err := otherProc.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = otherProc.Process.Kill(); _ = otherProc.Wait() })

	_ = setupRun("cont-run1", ws1, repo1, leadProc.Process.Pid)
	_ = setupRun("cont-run1b", ws1, repo1, otherProc.Process.Pid)
	_ = setupRun("cont-run2", ws2, repo2, otherProc.Process.Pid)

	plainTerm, err := e.s.PTY.Create(ptyd.CreateSpec{WS: ws1, CWD: repo1, Command: []string{"/bin/cat"}, Cols: 80, Rows: 24})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.s.PTY.Kill(plainTerm.ID) })

	armPlan := func(runID string) {
		t.Helper()
		if _, err := e.s.continues.mutate(runID, func(st *continueState) {
			enabled := true
			st.PlanOverride = &enabled
			st.Plan.Status = "idle"
			st.Plan.Reason = ""
		}); err != nil {
			t.Fatalf("arm continue for %s: %v", runID, err)
		}
		cv, err := e.s.continues.view(runID)
		if err != nil || cv.Plan.Status == "stopped" {
			t.Fatalf("arm continue state for %s: %+v %v", runID, cv, err)
		}
	}
	planStatus := func(runID string) string {
		t.Helper()
		cv, err := e.s.continues.view(runID)
		if err != nil {
			t.Fatal(err)
		}
		return cv.Plan.Status
	}

	tasksDir, err := providers.TasksDir()
	if err != nil {
		t.Fatal(err)
	}
	makeTask := func(id string, pid int, callerRun string) {
		t.Helper()
		raw, _ := json.Marshal(providers.TaskMeta{
			ID: id, ProtocolVersion: providers.TaskProtocolVersion, Engine: "claude",
			Autonomy: providers.AutonomyFull, Status: providers.TaskRunning, Run: callerRun,
			PID: pid, ProcessStart: providers.ProcessStart(pid), Created: time.Now(),
		})
		write(t, filepath.Join(tasksDir, id, "meta.json"), string(raw))
	}

	// 1. Unit checks on ControlGate for agent.continue.
	for _, forgedTask := range []string{"", "forged-unverified-task"} {
		req := control.Request{Method: "agent.continue", Task: forgedTask}
		if err := e.s.ControlGate(leadProc.Process.Pid, &req); err != nil || req.Run != "cont-run1" {
			t.Fatalf("ControlGate(interactive, task=%q, agent.continue) = (%+v, %v), want Run=cont-run1", forgedTask, req, err)
		}
	}
	taskProc := exec.Command("/bin/sleep", "60")
	if err := taskProc.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = taskProc.Process.Kill(); _ = taskProc.Wait() })
	makeTask("cont-bg-task", taskProc.Process.Pid, "cont-run1")
	t.Cleanup(func() { _ = os.RemoveAll(filepath.Join(tasksDir, "cont-bg-task")) })
	taskReq := control.Request{Method: "agent.continue"}
	if err := e.s.ControlGate(taskProc.Process.Pid, &taskReq); err != nil || taskReq.TaskRun != "cont-run1" || taskReq.Run != "" || !taskReq.Agent {
		t.Fatalf("ControlGate(bg task, agent.continue) = (%+v, %v), want TaskRun=cont-run1 Run='' Agent=true", taskReq, err)
	}
	_ = os.RemoveAll(filepath.Join(tasksDir, "cont-bg-task"))

	plainReq := control.Request{Method: "agent.continue"}
	if err := e.s.ControlGate(plainTerm.PID, &plainReq); err != nil || plainReq.Terminal != plainTerm.ID || plainReq.Run != "" || plainReq.Agent {
		t.Fatalf("ControlGate(plainTerm, agent.continue) = (%+v, %v), want Terminal=%s Run='' Agent=false", plainReq, err, plainTerm.ID)
	}
	orphanPID := spawnUnownedSleep(t)
	shellReq := control.Request{Method: "agent.continue"}
	if err := e.s.ControlGate(orphanPID, &shellReq); err != nil || shellReq.Run != "" || shellReq.Terminal != "" || shellReq.TaskRun != "" || shellReq.Agent {
		t.Fatalf("ControlGate(unbound shell, agent.continue) = (%+v, %v), want unbound non-Agent", shellReq, err)
	}

	// 2. End-to-end checks wiring ControlGate + RegisterContinueControl.
	ctrl := control.NewServer()
	ctrl.SetGate(e.s.ControlGate)
	e.s.RegisterContinueControl(ctrl)
	ctrlSock, err := control.SocketPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := ctrl.Listen(ctrlSock); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ctrl.Close() })

	callCancel := func(targetRun string) error {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		var res struct {
			Run    string            `json:"run"`
			Action string            `json:"action"`
			Status map[string]string `json:"status"`
		}
		err := control.Call(ctx, "agent.continue", map[string]string{"run": targetRun, "action": "cancel"}, &res)
		if err == nil && (res.Action != "cancel" || res.Status["plan"] != "stopped") {
			t.Fatalf("agent.continue cancel(%s) unexpected result: %+v", targetRun, res)
		}
		return err
	}

	setRun1PID := func(pid int) {
		t.Helper()
		if err := store.Write("cont-run1", "runtime.json", model.Runtime{
			LaunchID: "l-cont-run1", PID: pid, ProcessStart: providers.ProcessStart(pid), Started: time.Now(),
		}); err != nil {
			t.Fatal(err)
		}
	}

	t.Setenv("LOOM_RUN_ID", "")
	t.Setenv("LOOM_TERMINAL_ID", "")
	t.Setenv("LOOM_TASK_ID", "")

	// 2a. Full-autonomy interactive Agent (cont-run1 in ws1): env set, env unset,
	//     and env unset + forged LOOM_TASK_ID.
	setRun1PID(os.Getpid())
	for _, tc := range []struct {
		name, runEnv, taskEnv string
	}{
		{"env-set", "cont-run1", ""},
		{"env-unset", "", ""},
		{"env-unset-forged-task", "", "forged-unverified-task"},
	} {
		t.Setenv("LOOM_RUN_ID", tc.runEnv)
		t.Setenv("LOOM_TASK_ID", tc.taskEnv)
		armPlan("cont-run2")
		if err := callCancel("cont-run2"); control.ExitCode(err) != control.CodeFailed {
			t.Fatalf("interactive %s canceled cross-ws cont-run2: err=%v (code %d)", tc.name, err, control.ExitCode(err))
		}
		if got := planStatus("cont-run2"); got == "stopped" {
			t.Fatalf("interactive %s mutated cross-ws cont-run2 status to stopped", tc.name)
		}
		armPlan("cont-run1b")
		if err := callCancel("cont-run1b"); err != nil {
			t.Fatalf("interactive %s failed to cancel same-ws cont-run1b: %v", tc.name, err)
		}
		if got := planStatus("cont-run1b"); got != "stopped" {
			t.Fatalf("interactive %s same-ws cont-run1b status = %q, want stopped", tc.name, got)
		}
	}
	t.Setenv("LOOM_RUN_ID", "")
	t.Setenv("LOOM_TASK_ID", "")
	setRun1PID(leadProc.Process.Pid)

	// 2b. Owned full-autonomy background task (TaskMeta.Run = "cont-run1" in ws1).
	makeTask("e2e-cont-owned", os.Getpid(), "cont-run1")
	t.Cleanup(func() { _ = os.RemoveAll(filepath.Join(tasksDir, "e2e-cont-owned")) })
	armPlan("cont-run2")
	if err := callCancel("cont-run2"); control.ExitCode(err) != control.CodeFailed {
		t.Fatalf("owned task canceled cross-ws cont-run2: err=%v (code %d)", err, control.ExitCode(err))
	}
	if got := planStatus("cont-run2"); got == "stopped" {
		t.Fatal("owned task mutated cross-ws cont-run2 status to stopped")
	}
	armPlan("cont-run1b")
	if err := callCancel("cont-run1b"); err != nil {
		t.Fatalf("owned task failed to cancel same-ws cont-run1b: %v", err)
	}
	_ = os.RemoveAll(filepath.Join(tasksDir, "e2e-cont-owned"))

	// 2c. Standalone full-autonomy background task (TaskMeta.Run == "") fails closed.
	makeTask("e2e-cont-standalone", os.Getpid(), "")
	t.Cleanup(func() { _ = os.RemoveAll(filepath.Join(tasksDir, "e2e-cont-standalone")) })
	armPlan("cont-run1b")
	armPlan("cont-run2")
	for _, target := range []string{"cont-run1b", "cont-run2"} {
		if err := callCancel(target); control.ExitCode(err) != control.CodeFailed {
			t.Fatalf("standalone task canceled %s: err=%v (code %d)", target, err, control.ExitCode(err))
		}
		if got := planStatus(target); got == "stopped" {
			t.Fatalf("standalone task mutated %s status to stopped", target)
		}
	}
	_ = os.RemoveAll(filepath.Join(tasksDir, "e2e-cont-standalone"))

	// 2d. Unresolved cgroup Agent scope fails closed.
	scopeMembers = func(pid int) (string, []int, error) {
		if pid == os.Getpid() {
			return "argo-runner-missing.scope", []int{pid}, nil
		}
		return "", nil, nil
	}
	armPlan("cont-run2")
	if err := callCancel("cont-run2"); control.ExitCode(err) != control.CodeFailed {
		t.Fatalf("unresolved argo-runner scope canceled cont-run2: err=%v", err)
	}
	if got := planStatus("cont-run2"); got == "stopped" {
		t.Fatal("unresolved argo-runner scope mutated cont-run2 status to stopped")
	}

	// 2e. Plain human user terminal in ws1 preserves cli.request parity (may cancel ws2).
	scopeMembers = func(pid int) (string, []int, error) {
		if pid == os.Getpid() {
			return userscope.TerminalUnit(plainTerm.ID), []int{pid}, nil
		}
		return "", nil, nil
	}
	armPlan("cont-run2")
	if err := callCancel("cont-run2"); err != nil {
		t.Fatalf("plain user terminal failed to cancel cont-run2: %v", err)
	}
	if got := planStatus("cont-run2"); got != "stopped" {
		t.Fatalf("plain user terminal cont-run2 status = %q, want stopped", got)
	}
	scopeMembers = func(int) (string, []int, error) { return "", nil, nil }

	// 2f. Unbound user shell outside Argo preserves cli.request parity (may cancel ws2).
	armPlan("cont-run2")
	if err := callCancel("cont-run2"); err != nil {
		t.Fatalf("unbound user shell failed to cancel cont-run2: %v", err)
	}
	if got := planStatus("cont-run2"); got != "stopped" {
		t.Fatalf("unbound user shell cont-run2 status = %q, want stopped", got)
	}
}

func TestCLIScopeIdentityIgnoresInheritedOuterDaemonScope(t *testing.T) {
	srv := &Server{}
	origScope, origInherited := scopeMembers, inheritedDaemonScope
	t.Cleanup(func() {
		scopeMembers = origScope
		inheritedDaemonScope = origInherited
	})
	inheritedDaemonScope = "argo-term-outer-daemon.scope"
	scopeMembers = func(int) (string, []int, error) {
		return "argo-term-outer-daemon.scope", []int{os.Getpid()}, nil
	}
	id, err := srv.cliScopeIdentity(os.Getpid())
	if err != nil {
		t.Fatalf("cliScopeIdentity(inherited outer scope) error = %v", err)
	}
	if id != (cliScopeIdentity{}) {
		t.Fatalf("cliScopeIdentity(inherited outer scope) = %+v, want zero", id)
	}

	// An inner scope distinct from inheritedDaemonScope still fails closed as Agent.
	scopeMembers = func(int) (string, []int, error) {
		return "argo-term-closed-inner.scope", []int{os.Getpid()}, nil
	}
	id, err = srv.cliScopeIdentity(os.Getpid())
	if err != nil || !id.agent || id.run != "" || id.terminal != "" {
		t.Fatalf("cliScopeIdentity(inner closed scope) = %+v, err=%v, want {agent:true}", id, err)
	}
}

func TestControlGateTaskStuckWorkspaceIsolation(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	origScope, origInherited := scopeMembers, inheritedDaemonScope
	t.Cleanup(func() {
		scopeMembers = origScope
		inheritedDaemonScope = origInherited
	})
	inheritedDaemonScope = ""
	scopeMembers = func(int) (string, []int, error) { return "", nil, nil }

	repo1, repo2 := e.repos()
	ws1 := e.workspace(repo1)
	ws2 := e.workspace(repo2)
	outsideDir := t.TempDir()

	setupRun := func(id, ws, root string, wrapperPID int) ptyd.Info {
		t.Helper()
		sid := store.UUID()
		m := model.Manifest{
			Version: 1, ID: id, WorkspaceID: ws, CWD: root, Created: time.Now().UTC(),
			LaunchID: "l-" + id, RootSessionID: sid, Autonomy: providers.AutonomyFull,
			NativeHome: filepath.Join(e.home, "native-"+id),
			Profile:    model.Profile{Name: "CC", Engine: "claude", Command: "claude"},
		}
		if err := store.Create(m); err != nil {
			t.Fatal(err)
		}
		transcript := providers.ClaudeTranscriptPath(m.NativeHome, m.CWD, sid)
		write(t, transcript, `{"type":"user","cwd":`+strconvQuote(root)+`,"message":{"role":"user","content":"stuck-check"}}`+"\n")
		if err := store.Write(id, "runtime.json", model.Runtime{
			LaunchID: m.LaunchID, PID: wrapperPID, ProcessStart: providers.ProcessStart(wrapperPID), Started: time.Now(),
		}); err != nil {
			t.Fatal(err)
		}
		rawAgent, _ := json.Marshal(agentMeta{Run: id, Launch: m.LaunchID, Profile: m.Profile.Name, Engine: m.Profile.Engine})
		info, err := e.s.PTY.Create(ptyd.CreateSpec{
			WS: ws, CWD: root, Command: []string{"/bin/cat"}, Agent: rawAgent, Cols: 80, Rows: 24,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = e.s.PTY.Kill(info.ID) })
		return info
	}

	leadProc := exec.Command("/bin/sleep", "60")
	if err := leadProc.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = leadProc.Process.Kill(); _ = leadProc.Wait() })
	otherProc := exec.Command("/bin/sleep", "60")
	if err := otherProc.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = otherProc.Process.Kill(); _ = otherProc.Wait() })

	_ = setupRun("stuck-run1", ws1, repo1, leadProc.Process.Pid)
	_ = setupRun("stuck-run2", ws2, repo2, otherProc.Process.Pid)

	plainTerm, err := e.s.PTY.Create(ptyd.CreateSpec{WS: ws1, CWD: repo1, Command: []string{"/bin/cat"}, Cols: 80, Rows: 24})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.s.PTY.Kill(plainTerm.ID) })

	tasksDir, err := providers.TasksDir()
	if err != nil {
		t.Fatal(err)
	}
	writeLoopEvents := func(id, cmd string) {
		t.Helper()
		var lines []string
		for i := 0; i < 6; i++ {
			at := time.Now().Add(time.Duration(i-10) * time.Second).UTC().Format(time.RFC3339Nano)
			tid := "toolu_" + string(rune('a'+i))
			lines = append(lines,
				`{"type":"assistant","message":{"role":"assistant","content":[{"type":"tool_use","id":"`+tid+`","name":"Bash","input":{"command":`+strconvQuote(cmd)+`}}]},"parent_tool_use_id":null,"timestamp":"`+at+`"}`,
				`{"type":"user","message":{"role":"user","content":[{"type":"tool_result","content":"Exit code 1\nFAIL","is_error":true,"tool_use_id":"`+tid+`"}]},"parent_tool_use_id":null,"timestamp":"`+at+`"}`)
		}
		write(t, filepath.Join(tasksDir, id, "events.jsonl"), strings.Join(lines, "\n")+"\n")
	}
	makeTask := func(meta providers.TaskMeta, stuckCmd string) {
		t.Helper()
		meta.ProtocolVersion = providers.TaskProtocolVersion
		if meta.Engine == "" {
			meta.Engine = "claude"
		}
		if meta.Status == "" {
			meta.Status = providers.TaskRunning
		}
		if meta.Created.IsZero() {
			now := time.Now()
			meta.Created = now
			meta.Started = &now
		}
		if meta.PID > 0 && meta.ProcessStart == "" {
			meta.ProcessStart = providers.ProcessStart(meta.PID)
		}
		raw, _ := json.Marshal(meta)
		write(t, filepath.Join(tasksDir, meta.ID, "meta.json"), string(raw))
		if stuckCmd != "" {
			writeLoopEvents(meta.ID, stuckCmd)
		}
	}

	// Create running stuck tasks in ws1, ws2, and outside all workspaces.
	outsideCallerID := "caller-outside"
	makeTask(providers.TaskMeta{
		ID: "stuck-ws1", Run: "stuck-run1", WorkspaceID: ws1, Workdir: repo1,
		Autonomy: providers.AutonomyFull, PID: otherProc.Process.Pid,
	}, "go test ./ws1")
	makeTask(providers.TaskMeta{
		ID: "stuck-ws2", Run: "stuck-run2", WorkspaceID: ws2, Workdir: repo2,
		Autonomy: providers.AutonomyFull, PID: otherProc.Process.Pid,
	}, "go test ./ws2-secret")
	makeTask(providers.TaskMeta{
		ID: "stuck-outside-child", Workdir: outsideDir, ParentTaskID: &outsideCallerID,
		Autonomy: providers.AutonomyFull, PID: otherProc.Process.Pid,
	}, "go test ./outside-child")
	makeTask(providers.TaskMeta{
		ID: "stuck-outside-other", Workdir: outsideDir,
		Autonomy: providers.AutonomyFull, PID: otherProc.Process.Pid,
	}, "go test ./outside-other")

	// 1. Unit checks on ControlGate for task.stuck.
	for _, forgedTask := range []string{"", "forged-unverified-task", "stuck-ws2"} {
		req := control.Request{Method: "task.stuck", Task: forgedTask}
		if err := e.s.ControlGate(leadProc.Process.Pid, &req); err != nil || req.Run != "stuck-run1" || req.Task != "" {
			t.Fatalf("ControlGate(interactive, task=%q, task.stuck) = (%+v, %v), want Run=stuck-run1 Task=''", forgedTask, req, err)
		}
	}
	for _, autonomy := range []string{providers.AutonomyReadonly, providers.AutonomyShell, providers.AutonomyFull} {
		taskProc := exec.Command("/bin/sleep", "60")
		if err := taskProc.Start(); err != nil {
			t.Fatal(err)
		}
		id := "unit-bg-" + autonomy
		makeTask(providers.TaskMeta{
			ID: id, Run: "stuck-run1", WorkspaceID: ws1, Workdir: repo1,
			Autonomy: autonomy, PID: taskProc.Process.Pid,
		}, "")
		req := control.Request{Method: "task.stuck"}
		err := e.s.ControlGate(taskProc.Process.Pid, &req)
		_ = taskProc.Process.Kill()
		_ = taskProc.Wait()
		_ = os.RemoveAll(filepath.Join(tasksDir, id))
		if err != nil || req.Task != id || req.TaskRun != "stuck-run1" || req.Run != "" || req.Terminal != "" || !req.Agent {
			t.Fatalf("ControlGate(bg %s, task.stuck) = (%+v, %v), want Task=%s TaskRun=stuck-run1 Run='' Agent=true", autonomy, req, err, id)
		}
	}
	plainReq := control.Request{Method: "task.stuck"}
	if err := e.s.ControlGate(plainTerm.PID, &plainReq); err != nil || plainReq.Terminal != plainTerm.ID || plainReq.Run != "" || plainReq.Agent {
		t.Fatalf("ControlGate(plainTerm, task.stuck) = (%+v, %v), want Terminal=%s Run='' Agent=false", plainReq, err, plainTerm.ID)
	}
	orphanPID := spawnUnownedSleep(t)
	shellReq := control.Request{Method: "task.stuck"}
	if err := e.s.ControlGate(orphanPID, &shellReq); err != nil || shellReq.Run != "" || shellReq.Terminal != "" || shellReq.Task != "" || shellReq.Agent {
		t.Fatalf("ControlGate(unbound shell, task.stuck) = (%+v, %v), want unbound non-Agent", shellReq, err)
	}
	scopeMembers = func(pid int) (string, []int, error) {
		if pid == orphanPID {
			return "argo-runner-missing.scope", []int{pid}, nil
		}
		return "", nil, nil
	}
	forgedScopeReq := control.Request{Method: "task.stuck", Task: "stuck-ws2"}
	if err := e.s.ControlGate(orphanPID, &forgedScopeReq); err != nil || !forgedScopeReq.Agent || forgedScopeReq.Task != "" || forgedScopeReq.Run != "" || forgedScopeReq.TaskRun != "" {
		t.Fatalf("ControlGate(unresolved scope + forged task, task.stuck) = (%+v, %v), want Agent=true Task='' Run='' TaskRun=''", forgedScopeReq, err)
	}
	scopeMembers = func(int) (string, []int, error) { return "", nil, nil }

	// 2. End-to-end checks wiring ControlGate + RegisterTaskStuckControl.
	ctrl := control.NewServer()
	ctrl.SetGate(e.s.ControlGate)
	e.s.RegisterTaskStuckControl(ctrl)
	ctrlSock, err := control.SocketPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := ctrl.Listen(ctrlSock); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ctrl.Close() })

	callStuck := func(ids ...string) (map[string]*providers.TaskStuck, error) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		var res struct {
			Stuck map[string]*providers.TaskStuck `json:"stuck"`
		}
		err := control.Call(ctx, "task.stuck", map[string]any{"ids": ids}, &res)
		return res.Stuck, err
	}

	assertWS1Only := func(label string, stuck map[string]*providers.TaskStuck, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: task.stuck failed: %v", label, err)
		}
		if st := stuck["stuck-ws1"]; st == nil || st.Reason != "loop" {
			t.Fatalf("%s: expected ws1 stuck task, got %+v", label, stuck)
		}
		if _, leaked := stuck["stuck-ws2"]; leaked {
			t.Fatalf("%s: leaked cross-workspace ws2 task: %+v", label, stuck["stuck-ws2"])
		}
	}

	setRun1PID := func(pid int) {
		t.Helper()
		if err := store.Write("stuck-run1", "runtime.json", model.Runtime{
			LaunchID: "l-stuck-run1", PID: pid, ProcessStart: providers.ProcessStart(pid), Started: time.Now(),
		}); err != nil {
			t.Fatal(err)
		}
	}

	t.Setenv("LOOM_RUN_ID", "")
	t.Setenv("LOOM_TERMINAL_ID", "")
	t.Setenv("LOOM_TASK_ID", "")

	// 2a. Owned background tasks in ws1 across readonly, workspace-shell, and full autonomy.
	for _, autonomy := range []string{providers.AutonomyReadonly, providers.AutonomyShell, providers.AutonomyFull} {
		id := "e2e-owned-" + autonomy
		makeTask(providers.TaskMeta{
			ID: id, Run: "stuck-run1", WorkspaceID: ws1, Workdir: repo1,
			Autonomy: autonomy, PID: os.Getpid(),
		}, "")
		stuck, err := callStuck("stuck-ws1", "stuck-ws2")
		_ = os.RemoveAll(filepath.Join(tasksDir, id))
		assertWS1Only("owned-"+autonomy, stuck, err)
	}

	// 2b. Standalone background task in ws1 with WorkspaceID set.
	makeTask(providers.TaskMeta{
		ID: "e2e-standalone-wsid", WorkspaceID: ws1, Workdir: repo1,
		Autonomy: providers.AutonomyReadonly, PID: os.Getpid(),
	}, "")
	stuck, err := callStuck("stuck-ws1", "stuck-ws2")
	_ = os.RemoveAll(filepath.Join(tasksDir, "e2e-standalone-wsid"))
	assertWS1Only("standalone-with-wsid", stuck, err)

	// 2c. Standalone background task in ws1 without WorkspaceID (resolved via Workdir).
	makeTask(providers.TaskMeta{
		ID: "e2e-standalone-workdir", Workdir: repo1,
		Autonomy: providers.AutonomyReadonly, PID: os.Getpid(),
	}, "")
	stuck, err = callStuck("stuck-ws1", "stuck-ws2")
	_ = os.RemoveAll(filepath.Join(tasksDir, "e2e-standalone-workdir"))
	assertWS1Only("standalone-workdir", stuck, err)

	// 2d. Standalone background task outside all workspaces: only self and direct children allowed.
	makeTask(providers.TaskMeta{
		ID: outsideCallerID, Workdir: outsideDir,
		Autonomy: providers.AutonomyReadonly, PID: os.Getpid(),
	}, "go test ./outside-self")
	stuck, err = callStuck(outsideCallerID, "stuck-outside-child", "stuck-outside-other", "stuck-ws1", "stuck-ws2")
	_ = os.RemoveAll(filepath.Join(tasksDir, outsideCallerID))
	if err != nil {
		t.Fatalf("standalone-outside: task.stuck failed: %v", err)
	}
	if stuck[outsideCallerID] == nil || stuck["stuck-outside-child"] == nil {
		t.Fatalf("standalone-outside: expected self and direct child, got %+v", stuck)
	}
	for _, forbidden := range []string{"stuck-outside-other", "stuck-ws1", "stuck-ws2"} {
		if _, leaked := stuck[forbidden]; leaked {
			t.Fatalf("standalone-outside: leaked forbidden task %s: %+v", forbidden, stuck[forbidden])
		}
	}

	// 2e. Interactive Agent in ws1: env set, env unset, env unset + forged LOOM_TASK_ID.
	setRun1PID(os.Getpid())
	for _, tc := range []struct {
		name, runEnv, taskEnv string
	}{
		{"env-set", "stuck-run1", ""},
		{"env-unset", "", ""},
		{"env-unset-forged-unknown-task", "", "forged-unverified-task"},
		{"env-unset-forged-ws2-task", "", "stuck-ws2"},
	} {
		t.Setenv("LOOM_RUN_ID", tc.runEnv)
		t.Setenv("LOOM_TASK_ID", tc.taskEnv)
		stuck, err := callStuck("stuck-ws1", "stuck-ws2")
		assertWS1Only("interactive-"+tc.name, stuck, err)
	}
	t.Setenv("LOOM_RUN_ID", "")
	t.Setenv("LOOM_TASK_ID", "")
	setRun1PID(leadProc.Process.Pid)

	// 2f. Unresolved Agent cgroup scopes fail closed even with a forged LOOM_TASK_ID.
	for _, unit := range []string{"argo-runner-missing.scope", "argo-term-stale.scope"} {
		for _, forgedTask := range []string{"", "stuck-ws2"} {
			t.Setenv("LOOM_TASK_ID", forgedTask)
			scopeMembers = func(pid int) (string, []int, error) {
				if pid == os.Getpid() {
					return unit, []int{pid}, nil
				}
				return "", nil, nil
			}
			if _, err := callStuck("stuck-ws1", "stuck-ws2"); control.ExitCode(err) != control.CodeFailed {
				t.Fatalf("unresolved scope %s (forgedTask=%q) did not fail closed: err=%v (code %d)", unit, forgedTask, err, control.ExitCode(err))
			}
		}
	}
	t.Setenv("LOOM_TASK_ID", "")

	// 2g. Plain human user terminal in ws1 remains unrestricted (sees both workspaces).
	scopeMembers = func(pid int) (string, []int, error) {
		if pid == os.Getpid() {
			return userscope.TerminalUnit(plainTerm.ID), []int{pid}, nil
		}
		return "", nil, nil
	}
	stuck, err = callStuck("stuck-ws1", "stuck-ws2")
	if err != nil || stuck["stuck-ws1"] == nil || stuck["stuck-ws2"] == nil {
		t.Fatalf("plain user terminal expected both stuck tasks, got (%+v, %v)", stuck, err)
	}
	scopeMembers = func(int) (string, []int, error) { return "", nil, nil }

	// 2h. Unbound user shell outside Argo remains unrestricted (sees both workspaces).
	stuck, err = callStuck("stuck-ws1", "stuck-ws2")
	if err != nil || stuck["stuck-ws1"] == nil || stuck["stuck-ws2"] == nil {
		t.Fatalf("unbound user shell expected both stuck tasks, got (%+v, %v)", stuck, err)
	}
}

// TestControlGateTaskWakeQueueIsolation verifies that task.wake-queue enforces
// ControlGate allowlisting, peer recovery, forged req.Task clearing, read-only
// server-side scope/autonomy verification, and daemon-owned executable/env
// isolation (never accepting executable/env params or honoring meta.Executable).
func TestControlGateTaskWakeQueueIsolation(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	t.Setenv("LOOM_RUN_ID", "")
	t.Setenv("LOOM_TERMINAL_ID", "")
	t.Setenv("LOOM_TASK_ID", "")
	origScope, origInherited := scopeMembers, inheritedDaemonScope
	t.Cleanup(func() {
		scopeMembers = origScope
		inheritedDaemonScope = origInherited
	})
	inheritedDaemonScope = ""
	scopeMembers = func(int) (string, []int, error) { return "", nil, nil }

	now := time.Now().UTC()
	repo1, _ := e.repos()
	ws1 := e.workspace(repo1)
	base := t.TempDir()
	leadProc := exec.Command("/bin/sleep", "60")
	if err := leadProc.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = leadProc.Process.Kill()
		_ = leadProc.Wait()
	})
	for _, m := range []model.Manifest{
		{ID: "wq-team-a", WorkspaceID: ws1, Autonomy: providers.AutonomyFull, Created: now, Profile: model.Profile{Engine: "claude"}},
		{ID: "wq-team-b", WorkspaceID: ws1, Autonomy: providers.AutonomyShell, Created: now, Profile: model.Profile{Engine: "claude"}},
	} {
		if err := store.Create(m); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.Write("wq-team-b", "runtime.json", model.Runtime{
		PID: leadProc.Process.Pid, ProcessStart: providers.ProcessStart(leadProc.Process.Pid), Started: now,
	}); err != nil {
		t.Fatal(err)
	}

	tasksDir, err := providers.TasksDir()
	if err != nil {
		t.Fatal(err)
	}
	writeTask := func(meta providers.TaskMeta) {
		t.Helper()
		dir := filepath.Join(tasksDir, meta.ID)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		meta.ProtocolVersion = providers.TaskProtocolVersion
		if meta.Created.IsZero() {
			meta.Created = now
		}
		if meta.Workdir == "" {
			meta.Workdir = base
		}
		b, err := json.Marshal(meta)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "meta.json"), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// 1. ControlGate unit checks: allowed in taskMethods for all task autonomies,
	// forged req.Task cleared when !ownedTask, unresolved scope fails closed.
	for _, forgedTask := range []string{"", "forged-task"} {
		req := control.Request{Method: "task.wake-queue", Task: forgedTask}
		if err := e.s.ControlGate(leadProc.Process.Pid, &req); err != nil || req.Run != "wq-team-b" || req.Task != "" {
			t.Fatalf("ControlGate(interactive, task=%q, task.wake-queue) = (%+v, %v), want Run=wq-team-b Task=''", forgedTask, req, err)
		}
	}
	for _, autonomy := range []string{providers.AutonomyReadonly, providers.AutonomyShell, providers.AutonomyFull} {
		bgProc := exec.Command("/bin/sleep", "60")
		if err := bgProc.Start(); err != nil {
			t.Fatal(err)
		}
		id := "wq-bg-" + autonomy
		writeTask(providers.TaskMeta{
			ID: id, Run: "wq-team-b", Autonomy: autonomy, Status: providers.TaskRunning,
			PID: bgProc.Process.Pid, ProcessStart: providers.ProcessStart(bgProc.Process.Pid),
		})
		req := control.Request{Method: "task.wake-queue"}
		err := e.s.ControlGate(bgProc.Process.Pid, &req)
		_ = bgProc.Process.Kill()
		_ = bgProc.Wait()
		_ = os.RemoveAll(filepath.Join(tasksDir, id))
		if err != nil || req.Task != id || req.TaskRun != "wq-team-b" || req.Run != "" || !req.Agent {
			t.Fatalf("ControlGate(bg %s, task.wake-queue) = (%+v, %v), want Task=%s TaskRun=wq-team-b Agent=true", autonomy, req, err, id)
		}
	}
	orphanPID := spawnUnownedSleep(t)
	scopeMembers = func(pid int) (string, []int, error) {
		if pid == orphanPID {
			return "argo-runner-missing.scope", []int{pid}, nil
		}
		return "", nil, nil
	}
	forgedScopeReq := control.Request{Method: "task.wake-queue", Task: "wq-team-a-task"}
	if err := e.s.ControlGate(orphanPID, &forgedScopeReq); err != nil || !forgedScopeReq.Agent || forgedScopeReq.Task != "" || forgedScopeReq.Run != "" {
		t.Fatalf("ControlGate(unresolved scope, task.wake-queue) = (%+v, %v), want Agent=true Task='' Run=''", forgedScopeReq, err)
	}
	scopeMembers = func(int) (string, []int, error) { return "", nil, nil }

	// 2. End-to-end RegisterTaskWakeQueueControl over control.sock.
	daemonMarker := filepath.Join(base, "daemon-waker.marker")
	evilMarker := filepath.Join(base, "evil-meta-exe.marker")
	daemonExe := filepath.Join(base, "daemon-argo")
	evilExe := filepath.Join(base, "evil-argo")
	if err := os.WriteFile(daemonExe, []byte("#!/bin/sh\nprintf '%s\\n' \"$*\" >> \""+daemonMarker+"\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(evilExe, []byte("#!/bin/sh\nprintf '%s\\n' \"$*\" >> \""+evilMarker+"\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	e.s.wakeQueueExecutable = daemonExe

	ctrl := control.NewServer()
	ctrl.SetGate(e.s.ControlGate)
	e.s.RegisterTaskWakeQueueControl(ctrl)
	ctrlSock, err := control.SocketPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := ctrl.Listen(ctrlSock); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ctrl.Close() })

	callWake := func(params any) (bool, error) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		var res struct {
			Woken bool `json:"woken"`
		}
		err := control.Call(ctx, "task.wake-queue", params, &res)
		return res.Woken, err
	}

	// Non-empty params (e.g., attempted executable/env injection) are rejected with CodeUsage.
	if _, err := callWake(map[string]any{"executable": evilExe}); control.ExitCode(err) != control.CodeUsage {
		t.Fatalf("non-empty params got %v (code %d), want CodeUsage", err, control.ExitCode(err))
	}

	// Bind current test process as Team B AutonomyShell interactive Agent.
	if err := store.Write("wq-team-b", "runtime.json", model.Runtime{
		PID: os.Getpid(), ProcessStart: providers.ProcessStart(os.Getpid()), Started: now,
	}); err != nil {
		t.Fatal(err)
	}

	// Team A time-held task + Team B higher-autonomy (full) time-held task must NOT wake for Team B AutonomyShell.
	writeTask(providers.TaskMeta{
		ID: "q-team-a-load", Run: "wq-team-a", Autonomy: providers.AutonomyFull,
		Status: providers.TaskQueued, QueueReason: providers.QueueLoad, Executable: evilExe,
	})
	writeTask(providers.TaskMeta{
		ID: "q-team-b-full-load", Run: "wq-team-b", Autonomy: providers.AutonomyFull,
		Status: providers.TaskQueued, QueueReason: providers.QueueLoad, Executable: evilExe,
	})
	if woken, err := callWake(nil); err != nil || woken {
		t.Fatalf("Team B AutonomyShell woke queue for foreign/higher-tier tasks: woken=%v err=%v", woken, err)
	}
	if _, err := os.Stat(daemonMarker); !os.IsNotExist(err) {
		t.Fatalf("waker unexpectedly ran when no in-scope time-held task existed")
	}

	// Add an in-scope Team B AutonomyShell time-held task (with a poisoned meta.Executable):
	// daemon must wake using daemonExe (NEVER meta.Executable) and pass `task _drain`.
	writeTask(providers.TaskMeta{
		ID: "q-team-b-shell-load", Run: "wq-team-b", Autonomy: providers.AutonomyShell,
		Status: providers.TaskQueued, QueueReason: providers.QueueLoad, Executable: evilExe,
	})
	if woken, err := callWake(nil); err != nil || !woken {
		t.Fatalf("Team B AutonomyShell failed to wake queue for own time-held task: woken=%v err=%v", woken, err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		if b, err := os.ReadFile(daemonMarker); err == nil && strings.Contains(string(b), "task _drain") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("daemon waker did not run with task _drain")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, err := os.Stat(evilMarker); !os.IsNotExist(err) {
		t.Fatalf("task.wake-queue executed attacker-controlled meta.Executable instead of daemon binary")
	}

	// Also verify providers.DrainQueue() from Team B Lead Agent delegates cleanly to
	// task.wake-queue after releasing .queue.lock (no AB-BA deadlock).
	_ = os.Remove(daemonMarker)
	cfgDir := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfgDir, "config.json"), []byte(`{"tasks":{"limit":10,"maxLoad":0.0001,"maxCPU":1,"maxMem":1,"admitGap":"0s"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := providers.DrainQueue(); err != nil {
		t.Fatalf("providers.DrainQueue() via task.wake-queue failed: %v", err)
	}
	deadline = time.Now().Add(5 * time.Second)
	for {
		if b, err := os.ReadFile(daemonMarker); err == nil && strings.Contains(string(b), "task _drain") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("providers.DrainQueue() did not trigger daemon task.wake-queue")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

type recordingProtectionExtra struct {
	reasons map[string]worktrees.Protection
	calls   int
}

func (*recordingProtectionExtra) Register(*http.ServeMux) {}

func (p *recordingProtectionExtra) WorktreeProtection(_ context.Context, paths []string) map[string]worktrees.Protection {
	p.calls++
	out := make(map[string]worktrees.Protection, len(paths))
	for _, path := range paths {
		out[path] = p.reasons[path]
	}
	return out
}

// TestControlGateWorktreeProtectionWorkspaceIsolation verifies that
// worktree.protection enforces ControlGate caller/peer recovery and fail-closed
// workspace isolation for interactive Agents and background tasks while keeping
// plain human user terminals and unbound user shells unrestricted.
func TestControlGateWorktreeProtectionWorkspaceIsolation(t *testing.T) {
	if isolate(t) {
		return
	}
	oldScope := scopeMembers
	t.Cleanup(func() { scopeMembers = oldScope })
	scopeMembers = func(int) (string, []int, error) { return "", nil, nil }

	fake := &recordingProtectionExtra{reasons: map[string]worktrees.Protection{}}
	e := newEnv(t, fake)
	repo1, repo2 := e.repos()
	ws1 := e.workspace(repo1)
	ws2 := e.workspace(repo2)

	wt1 := filepath.Join(e.home, "wts", "ws1-linked")
	git(t, repo1, "worktree", "add", "-q", "-b", "wt-ws1", wt1)
	wt2 := filepath.Join(e.home, "wts", "ws2-linked")
	git(t, repo2, "worktree", "add", "-q", "-b", "wt-ws2", wt2)

	outsideDir := filepath.Join(e.home, "outside-wt-dir")
	outsideWT := filepath.Join(e.home, "outside-wt-own")
	otherOutside := filepath.Join(e.home, "outside-wt-other")
	for _, dir := range []string{outsideDir, outsideWT, otherOutside} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// Symlink escape inside repo1 pointing to repo2, and dangling symlink inside repo1.
	symlinkEscape := filepath.Join(repo1, "escape-to-ws2")
	if err := os.Symlink(repo2, symlinkEscape); err != nil {
		t.Fatal(err)
	}
	danglingEscape := filepath.Join(repo1, "dangling-to-ws2")
	if err := os.Symlink(filepath.Join(repo2, "removed-wt"), danglingEscape); err != nil {
		t.Fatal(err)
	}
	// Forged .git files outside repo1 pointing at repo1's admin dirs.
	forgedLinked := filepath.Join(e.home, "forged-linked")
	if err := os.MkdirAll(forgedLinked, 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(forgedLinked, ".git"), "gitdir: "+filepath.Join(repo1, ".git", "worktrees", "ws1-linked")+"\n")
	forgedMain := filepath.Join(e.home, "forged-main")
	if err := os.MkdirAll(forgedMain, 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(forgedMain, ".git"), "gitdir: "+filepath.Join(repo1, ".git")+"\n")

	fake.reasons[repo1] = worktrees.Protection{Reasons: []worktrees.KeepReason{{Kind: "review", Label: "ws1-repo-note"}}}
	fake.reasons[wt1] = worktrees.Protection{Reasons: []worktrees.KeepReason{{Kind: "review", Label: "ws1-wt-note"}}}
	fake.reasons[repo2] = worktrees.Protection{Reasons: []worktrees.KeepReason{{Kind: "review", Label: "ws2-secret-note"}}}
	fake.reasons[wt2] = worktrees.Protection{Reasons: []worktrees.KeepReason{{Kind: "review", Label: "ws2-wt-secret"}}}
	fake.reasons[outsideDir] = worktrees.Protection{Reasons: []worktrees.KeepReason{{Kind: "editor", Label: "outside-note"}}}
	fake.reasons[outsideWT] = worktrees.Protection{Reasons: []worktrees.KeepReason{{Kind: "editor", Label: "outside-wt-note"}}}

	setupRun := func(id, ws, root string, wrapperPID int) {
		t.Helper()
		m := model.Manifest{
			Version: 1, ID: id, LaunchID: "l-" + id, WorkspaceID: ws, CWD: root, Created: time.Now(),
			Profile: model.Profile{Name: "CC", Engine: "claude", Command: "claude"},
		}
		if err := store.Create(m); err != nil {
			t.Fatal(err)
		}
		if err := store.Write(id, "runtime.json", model.Runtime{
			LaunchID: m.LaunchID, PID: wrapperPID, ProcessStart: providers.ProcessStart(wrapperPID), Started: time.Now(),
		}); err != nil {
			t.Fatal(err)
		}
		rawAgent, _ := json.Marshal(agentMeta{Run: id, Launch: m.LaunchID, Profile: m.Profile.Name, Engine: m.Profile.Engine})
		info, err := e.s.PTY.Create(ptyd.CreateSpec{
			WS: ws, CWD: root, Command: []string{"/bin/cat"}, Agent: rawAgent, Cols: 80, Rows: 24,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = e.s.PTY.Kill(info.ID) })
	}

	leadProc := exec.Command("/bin/sleep", "60")
	if err := leadProc.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = leadProc.Process.Kill(); _ = leadProc.Wait() })
	otherProc := exec.Command("/bin/sleep", "60")
	if err := otherProc.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = otherProc.Process.Kill(); _ = otherProc.Wait() })

	setupRun("wt-run1", ws1, repo1, leadProc.Process.Pid)
	setupRun("wt-run2", ws2, repo2, otherProc.Process.Pid)

	plainTerm, err := e.s.PTY.Create(ptyd.CreateSpec{WS: ws1, CWD: repo1, Command: []string{"/bin/cat"}, Cols: 80, Rows: 24})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.s.PTY.Kill(plainTerm.ID) })

	tasksDir, err := providers.TasksDir()
	if err != nil {
		t.Fatal(err)
	}
	makeTask := func(meta providers.TaskMeta) {
		t.Helper()
		meta.ProtocolVersion = providers.TaskProtocolVersion
		if meta.Engine == "" {
			meta.Engine = "claude"
		}
		if meta.Status == "" {
			meta.Status = providers.TaskRunning
		}
		if meta.Created.IsZero() {
			now := time.Now()
			meta.Created = now
			meta.Started = &now
		}
		if meta.PID > 0 && meta.ProcessStart == "" {
			meta.ProcessStart = providers.ProcessStart(meta.PID)
		}
		raw, _ := json.Marshal(meta)
		write(t, filepath.Join(tasksDir, meta.ID, "meta.json"), string(raw))
	}
	makeTask(providers.TaskMeta{
		ID: "wt-task-ws2", Run: "wt-run2", WorkspaceID: ws2, Workdir: repo2,
		Autonomy: providers.AutonomyFull, PID: otherProc.Process.Pid,
	})

	// 1. Direct ControlGate checks for worktree.protection.
	for _, forgedTask := range []string{"", "forged-unknown-task", "wt-task-ws2"} {
		req := control.Request{Method: "worktree.protection", Task: forgedTask}
		if err := e.s.ControlGate(leadProc.Process.Pid, &req); err != nil || req.Run != "wt-run1" || req.Task != "" {
			t.Fatalf("ControlGate(interactive, task=%q, worktree.protection) = (%+v, %v), want Run=wt-run1 Task=''", forgedTask, req, err)
		}
	}
	for _, autonomy := range []string{providers.AutonomyReadonly, providers.AutonomyWorkspace, providers.AutonomyShell, providers.AutonomyFull} {
		taskProc := exec.Command("/bin/sleep", "60")
		if err := taskProc.Start(); err != nil {
			t.Fatal(err)
		}
		id := "unit-wt-bg-" + autonomy
		makeTask(providers.TaskMeta{
			ID: id, Run: "wt-run1", WorkspaceID: ws1, Workdir: repo1,
			Autonomy: autonomy, PID: taskProc.Process.Pid,
		})
		req := control.Request{Method: "worktree.protection"}
		err := e.s.ControlGate(taskProc.Process.Pid, &req)
		_ = taskProc.Process.Kill()
		_ = taskProc.Wait()
		_ = os.RemoveAll(filepath.Join(tasksDir, id))
		if err != nil || req.Task != id || req.TaskRun != "wt-run1" || req.Run != "" || req.Terminal != "" || !req.Agent {
			t.Fatalf("ControlGate(bg %s, worktree.protection) = (%+v, %v), want Task=%s TaskRun=wt-run1 Run='' Agent=true", autonomy, req, err, id)
		}
	}
	plainReq := control.Request{Method: "worktree.protection"}
	if err := e.s.ControlGate(plainTerm.PID, &plainReq); err != nil || plainReq.Terminal != plainTerm.ID || plainReq.Run != "" || plainReq.Agent {
		t.Fatalf("ControlGate(plainTerm, worktree.protection) = (%+v, %v), want Terminal=%s Run='' Agent=false", plainReq, err, plainTerm.ID)
	}
	orphanPID := spawnUnownedSleep(t)
	scopeMembers = func(pid int) (string, []int, error) {
		if pid == orphanPID {
			return "argo-runner-missing.scope", []int{pid}, nil
		}
		return "", nil, nil
	}
	forgedScopeReq := control.Request{Method: "worktree.protection", Task: "wt-task-ws2"}
	if err := e.s.ControlGate(orphanPID, &forgedScopeReq); err != nil || !forgedScopeReq.Agent || forgedScopeReq.Task != "" || forgedScopeReq.Run != "" || forgedScopeReq.TaskRun != "" {
		t.Fatalf("ControlGate(unresolved scope + forged task, worktree.protection) = (%+v, %v), want Agent=true Task='' Run='' TaskRun=''", forgedScopeReq, err)
	}
	scopeMembers = func(int) (string, []int, error) { return "", nil, nil }

	// 2. End-to-end checks wiring ControlGate + RegisterWorktreeControl.
	ctrl := control.NewServer()
	ctrl.SetGate(e.s.ControlGate)
	e.s.RegisterWorktreeControl(ctrl)
	ctrlSock, err := control.SocketPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := ctrl.Listen(ctrlSock); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ctrl.Close() })

	callProtect := func(reqPaths ...string) (map[string]worktrees.Protection, error) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		var res struct {
			Worktrees map[string]worktrees.Protection `json:"worktrees"`
		}
		err := control.Call(ctx, "worktree.protection", map[string]any{"paths": reqPaths}, &res)
		return res.Worktrees, err
	}

	assertDenied := func(label string, reqPaths ...string) {
		t.Helper()
		before := fake.calls
		got, err := callProtect(reqPaths...)
		if control.ExitCode(err) != control.CodeFailed {
			t.Fatalf("%s(%v): got (%+v, %v), want CodeFailed", label, reqPaths, got, err)
		}
		if fake.calls != before {
			t.Fatalf("%s(%v): ProtectWorktrees called %d times on rejected request", label, reqPaths, fake.calls-before)
		}
	}

	assertWS1Scoped := func(label string) {
		t.Helper()
		got, err := callProtect(repo1, wt1)
		if err != nil || len(got[repo1].Reasons) != 1 || got[repo1].Reasons[0].Label != "ws1-repo-note" ||
			len(got[wt1].Reasons) != 1 || got[wt1].Reasons[0].Label != "ws1-wt-note" {
			t.Fatalf("%s: allowed ws1 paths failed: (%+v, %v)", label, got, err)
		}
		for _, bad := range [][]string{
			{repo2},
			{wt2},
			{repo1, repo2},
			{symlinkEscape},
			{danglingEscape},
			{forgedLinked},
			{forgedMain},
			{outsideDir},
		} {
			assertDenied(label, bad...)
		}
	}

	setRun1PID := func(pid int) {
		t.Helper()
		if err := store.Write("wt-run1", "runtime.json", model.Runtime{
			LaunchID: "l-wt-run1", PID: pid, ProcessStart: providers.ProcessStart(pid), Started: time.Now(),
		}); err != nil {
			t.Fatal(err)
		}
	}

	t.Setenv("LOOM_RUN_ID", "")
	t.Setenv("LOOM_TERMINAL_ID", "")
	t.Setenv("LOOM_TASK_ID", "")

	// 2a. Owned background tasks in ws1 across readonly, workspace, workspace-shell, and full autonomy.
	for _, autonomy := range []string{providers.AutonomyReadonly, providers.AutonomyWorkspace, providers.AutonomyShell, providers.AutonomyFull} {
		id := "e2e-wt-owned-" + autonomy
		makeTask(providers.TaskMeta{
			ID: id, Run: "wt-run1", WorkspaceID: ws1, Workdir: repo1,
			Autonomy: autonomy, PID: os.Getpid(),
		})
		assertWS1Scoped("owned-" + autonomy)
		_ = os.RemoveAll(filepath.Join(tasksDir, id))
	}

	// 2b. Standalone background task in ws1 with WorkspaceID set.
	makeTask(providers.TaskMeta{
		ID: "e2e-wt-standalone-wsid", WorkspaceID: ws1, Workdir: repo1,
		Autonomy: providers.AutonomyReadonly, PID: os.Getpid(),
	})
	assertWS1Scoped("standalone-wsid")
	_ = os.RemoveAll(filepath.Join(tasksDir, "e2e-wt-standalone-wsid"))

	// 2c. Standalone background task in ws1 without WorkspaceID (resolved via Workdir).
	makeTask(providers.TaskMeta{
		ID: "e2e-wt-standalone-workdir", Workdir: repo1,
		Autonomy: providers.AutonomyReadonly, PID: os.Getpid(),
	})
	assertWS1Scoped("standalone-workdir")
	_ = os.RemoveAll(filepath.Join(tasksDir, "e2e-wt-standalone-workdir"))

	// 2d. Standalone background task outside all workspaces: only its own workdir and worktree allowed.
	makeTask(providers.TaskMeta{
		ID: "e2e-wt-standalone-outside", Workdir: outsideDir,
		Worktree: &providers.TaskWorktree{Path: outsideWT, Repo: outsideDir},
		Autonomy: providers.AutonomyReadonly, PID: os.Getpid(),
	})
	got, err := callProtect(outsideDir, outsideWT)
	if err != nil || len(got[outsideDir].Reasons) != 1 || len(got[outsideWT].Reasons) != 1 {
		t.Fatalf("standalone-outside own paths failed: (%+v, %v)", got, err)
	}
	for _, bad := range [][]string{{repo1}, {repo2}, {otherOutside}, {outsideDir, repo2}} {
		assertDenied("standalone-outside", bad...)
	}
	_ = os.RemoveAll(filepath.Join(tasksDir, "e2e-wt-standalone-outside"))

	// 2e. Interactive Agent in ws1: env set, env unset, env unset + forged LOOM_TASK_ID.
	setRun1PID(os.Getpid())
	for _, tc := range []struct {
		name, runEnv, taskEnv string
	}{
		{"env-set", "wt-run1", ""},
		{"env-unset", "", ""},
		{"env-unset-forged-unknown-task", "", "forged-unverified-task"},
		{"env-unset-forged-ws2-task", "", "wt-task-ws2"},
	} {
		t.Setenv("LOOM_RUN_ID", tc.runEnv)
		t.Setenv("LOOM_TASK_ID", tc.taskEnv)
		assertWS1Scoped("interactive-" + tc.name)
	}
	t.Setenv("LOOM_RUN_ID", "")
	t.Setenv("LOOM_TASK_ID", "")
	setRun1PID(leadProc.Process.Pid)

	// 2f. Unresolved Agent cgroup scopes fail closed even with a forged LOOM_TASK_ID or empty paths.
	for _, unit := range []string{"argo-runner-missing.scope", "argo-term-stale.scope"} {
		for _, forgedTask := range []string{"", "wt-task-ws2"} {
			t.Setenv("LOOM_TASK_ID", forgedTask)
			scopeMembers = func(pid int) (string, []int, error) {
				if pid == os.Getpid() {
					return unit, []int{pid}, nil
				}
				return "", nil, nil
			}
			assertDenied("unresolved-"+unit+"-"+forgedTask, repo1)
			assertDenied("unresolved-empty-" + unit + "-" + forgedTask)
		}
	}
	t.Setenv("LOOM_TASK_ID", "")

	// 2g. Plain human user terminal in ws1 remains unrestricted (sees both workspaces and outside).
	scopeMembers = func(pid int) (string, []int, error) {
		if pid == os.Getpid() {
			return userscope.TerminalUnit(plainTerm.ID), []int{pid}, nil
		}
		return "", nil, nil
	}
	got, err = callProtect(repo1, repo2, wt2, outsideDir)
	if err != nil || len(got[repo1].Reasons) != 1 || len(got[repo2].Reasons) != 1 || len(got[wt2].Reasons) != 1 || len(got[outsideDir].Reasons) != 1 {
		t.Fatalf("plain user terminal expected all paths unrestricted, got (%+v, %v)", got, err)
	}
	scopeMembers = func(int) (string, []int, error) { return "", nil, nil }

	// 2h. Unbound user shell outside Argo remains unrestricted.
	got, err = callProtect(repo1, repo2, wt2, outsideDir)
	if err != nil || len(got[repo1].Reasons) != 1 || len(got[repo2].Reasons) != 1 || len(got[wt2].Reasons) != 1 || len(got[outsideDir].Reasons) != 1 {
		t.Fatalf("unbound user shell expected all paths unrestricted, got (%+v, %v)", got, err)
	}
}

// ControlGate + ReviewCallerWorkspaces must enforce fail-closed cross-workspace
// isolation on review.list, review.open, and review.reply for standalone
// background tasks, unmanaged Agent terminals, unresolved Agent scopes, and
// forged LOOM_TASK_ID callers while leaving plain human users unrestricted.
func TestControlGateReviewFullCallerScopeIsolation(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	origScope := scopeMembers
	t.Cleanup(func() { scopeMembers = origScope })
	scopeMembers = func(int) (string, []int, error) { return "", nil, nil }

	initGitRepo := func(name string) string {
		t.Helper()
		dir := filepath.Join(t.TempDir(), name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		for _, args := range [][]string{
			{"init"},
			{"config", "user.name", "Test"},
			{"config", "user.email", "test@example.com"},
		} {
			cmd := exec.Command("git", args...)
			cmd.Dir = dir
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("git %v: %v\n%s", args, err, out)
			}
		}
		write(t, filepath.Join(dir, "a.txt"), "hello\n")
		for _, args := range [][]string{
			{"add", "a.txt"},
			{"commit", "-m", "init"},
		} {
			cmd := exec.Command("git", args...)
			cmd.Dir = dir
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("git %v: %v\n%s", args, err, out)
			}
		}
		if realDir, err := filepath.EvalSymlinks(dir); err == nil {
			return realDir
		}
		return dir
	}

	repo1 := initGitRepo("rev-full-repo1")
	repo2 := initGitRepo("rev-full-repo2")
	outsideDir := filepath.Join(t.TempDir(), "outside")
	if err := os.MkdirAll(outsideDir, 0o755); err != nil {
		t.Fatal(err)
	}
	_, ws1, err := e.s.WS.CreateProject("rev-ws1", repo1)
	if err != nil {
		t.Fatal(err)
	}
	_, ws2, err := e.s.WS.CreateProject("rev-ws2", repo2)
	if err != nil {
		t.Fatal(err)
	}

	rev, err := review.New(e.s.WS, "")
	if err != nil {
		t.Fatal(err)
	}
	var openedEvents []review.Event
	rev.Open = func(_ context.Context, _ control.Request, ev review.Event) error {
		openedEvents = append(openedEvents, ev)
		return nil
	}
	rev.CallerWorkspaces = e.s.ReviewCallerWorkspaces

	note1, err := rev.Notes.Create(repo1, review.NewNote{
		Path: "a.txt", Side: review.SideNew, StartLine: 1, EndLine: 1,
		Anchor: review.Anchor{Selected: "hello"}, Body: "note in ws1",
	}, "user", "")
	if err != nil {
		t.Fatal(err)
	}
	note2, err := rev.Notes.Create(repo2, review.NewNote{
		Path: "a.txt", Side: review.SideNew, StartLine: 1, EndLine: 1,
		Anchor: review.Anchor{Selected: "hello"}, Body: "note in ws2",
	}, "user", "")
	if err != nil {
		t.Fatal(err)
	}

	ctrl := control.NewServer()
	ctrl.SetGate(e.s.ControlGate)
	rev.RegisterControl(ctrl)
	ctrlSock, err := control.SocketPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := ctrl.Listen(ctrlSock); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ctrl.Close() })

	tasksDir, err := providers.TasksDir()
	if err != nil {
		t.Fatal(err)
	}
	makeTask := func(meta providers.TaskMeta) {
		t.Helper()
		meta.ProtocolVersion = providers.TaskProtocolVersion
		meta.Engine = "claude"
		meta.Status = providers.TaskRunning
		meta.ProcessStart = providers.ProcessStart(meta.PID)
		meta.Created = time.Now()
		raw, _ := json.Marshal(meta)
		write(t, filepath.Join(tasksDir, meta.ID, "meta.json"), string(raw))
	}

	ctx := context.Background()
	t.Setenv("LOOM_RUN_ID", "")
	t.Setenv("LOOM_TERMINAL_ID", "")
	t.Setenv("LOOM_TASK_ID", "")

	assertNote2Unchanged := func(label string, wantMsgs int) {
		t.Helper()
		stored, err := rev.Notes.Get(note2.ID)
		if err != nil || len(stored.Messages) != wantMsgs {
			t.Fatalf("%s: note2 messages = %d (err=%v), want %d", label, len(stored.Messages), err, wantMsgs)
		}
	}

	// 1. Standalone readonly task in ws1 (Run == "", WorkspaceID == "", Workdir == repo1).
	makeTask(providers.TaskMeta{
		ID: "rev-standalone-ro", Autonomy: providers.AutonomyReadonly,
		Workdir: repo1, PID: os.Getpid(),
	})
	var notes []review.Note
	if err := control.Call(ctx, review.MethodList, review.ListParams{CWD: repo1, Repo: repo2}, &notes); err == nil {
		t.Fatalf("standalone readonly task listed ws2 notes: %+v", notes)
	}
	openedBefore := len(openedEvents)
	if err := control.Call(ctx, review.MethodOpen, review.OpenParams{CWD: repo1, Repo: repo2}, nil); err == nil {
		t.Fatal("standalone readonly task opened ws2 repo")
	}
	if len(openedEvents) != openedBefore {
		t.Fatalf("refused standalone readonly review.open emitted events: %+v", openedEvents[openedBefore:])
	}
	if err := control.Call(ctx, review.MethodReply, review.ReplyParams{ID: note2.ID, Body: "ro-inject"}, nil); err == nil {
		t.Fatal("standalone readonly task replied to ws2 note")
	}
	assertNote2Unchanged("standalone-ro", 1)
	notes = nil
	if err := control.Call(ctx, review.MethodList, review.ListParams{CWD: repo1}, &notes); err != nil || len(notes) != 1 || notes[0].ID != note1.ID {
		t.Fatalf("standalone readonly task own-ws review.list = (%+v, %v), want [note1]", notes, err)
	}
	var openRes review.OpenResult
	if err := control.Call(ctx, review.MethodOpen, review.OpenParams{CWD: repo1}, &openRes); err != nil || openRes.WS != ws1.ID {
		t.Fatalf("standalone readonly task own-ws review.open = (%+v, %v), want ws1", openRes, err)
	}
	_ = os.RemoveAll(filepath.Join(tasksDir, "rev-standalone-ro"))

	// 2. Standalone full-autonomy task in ws1 (Run == "", Workdir == repo1).
	makeTask(providers.TaskMeta{
		ID: "rev-standalone-full", Autonomy: providers.AutonomyFull,
		Workdir: repo1, PID: os.Getpid(),
	})
	if err := control.Call(ctx, review.MethodList, review.ListParams{CWD: repo1, Repo: repo2}, &notes); err == nil {
		t.Fatalf("standalone full task listed ws2 notes: %+v", notes)
	}
	openedBefore = len(openedEvents)
	if err := control.Call(ctx, review.MethodOpen, review.OpenParams{CWD: repo1, Repo: repo2}, nil); err == nil {
		t.Fatal("standalone full task opened ws2 repo")
	}
	if len(openedEvents) != openedBefore {
		t.Fatalf("refused standalone full review.open emitted events: %+v", openedEvents[openedBefore:])
	}
	if err := control.Call(ctx, review.MethodReply, review.ReplyParams{ID: note2.ID, Body: "full-inject"}, nil); err == nil {
		t.Fatal("standalone full task replied to ws2 note")
	}
	assertNote2Unchanged("standalone-full", 1)
	if err := control.Call(ctx, review.MethodReply, review.ReplyParams{ID: note1.ID, Body: "standalone-ws1-ok"}, nil); err != nil {
		t.Fatalf("standalone full task own-ws review.reply failed: %v", err)
	}
	_ = os.RemoveAll(filepath.Join(tasksDir, "rev-standalone-full"))

	// 3. Standalone task with explicit WorkspaceID == ws1.ID (even if Workdir is outsideDir).
	makeTask(providers.TaskMeta{
		ID: "rev-standalone-wsid", Autonomy: providers.AutonomyFull,
		WorkspaceID: ws1.ID, Workdir: outsideDir, PID: os.Getpid(),
	})
	if err := control.Call(ctx, review.MethodList, review.ListParams{Repo: repo2}, &notes); err == nil {
		t.Fatalf("standalone WorkspaceID=ws1 listed ws2: %+v", notes)
	}
	if err := control.Call(ctx, review.MethodReply, review.ReplyParams{ID: note2.ID, Body: "inject"}, nil); err == nil {
		t.Fatal("standalone WorkspaceID=ws1 replied to ws2 note")
	}
	notes = nil
	if err := control.Call(ctx, review.MethodList, review.ListParams{Repo: repo1}, &notes); err != nil || len(notes) != 1 || notes[0].ID != note1.ID {
		t.Fatalf("standalone WorkspaceID=ws1 own-ws list = (%+v, %v)", notes, err)
	}
	_ = os.RemoveAll(filepath.Join(tasksDir, "rev-standalone-wsid"))

	// 4. Standalone task outside all workspaces fails closed on list, open, and reply.
	makeTask(providers.TaskMeta{
		ID: "rev-standalone-outside", Autonomy: providers.AutonomyFull,
		Workdir: outsideDir, PID: os.Getpid(),
	})
	for _, tc := range []struct {
		method string
		params any
	}{
		{review.MethodList, review.ListParams{Repo: repo1}},
		{review.MethodOpen, review.OpenParams{Repo: repo1}},
		{review.MethodReply, review.ReplyParams{ID: note1.ID, Body: "nope"}},
	} {
		if err := control.Call(ctx, tc.method, tc.params, nil); control.ExitCode(err) != control.CodeFailed {
			t.Fatalf("standalone outside %s = %v (code %d), want CodeFailed", tc.method, err, control.ExitCode(err))
		}
	}
	_ = os.RemoveAll(filepath.Join(tasksDir, "rev-standalone-outside"))

	// 5. Unmanaged Agent CLI inside plain Argo terminal in ws1:
	//    ControlGate detects the live foreground `claude` process via unmanagedOf
	//    and sets req.Terminal = unmanagedTermWS1, req.Agent = true, req.Run = "", req.TaskRun = "".
	fakeClaude := filepath.Join(t.TempDir(), "claude")
	if err := os.Symlink("/bin/cat", fakeClaude); err != nil {
		t.Fatal(err)
	}
	unmanagedTermWS1, err := e.s.PTY.Create(ptyd.CreateSpec{WS: ws1.ID, CWD: repo1, Command: []string{fakeClaude}, Cols: 80, Rows: 24})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.s.PTY.Kill(unmanagedTermWS1.ID) })
	plainTermWS1, err := e.s.PTY.Create(ptyd.CreateSpec{WS: ws1.ID, CWD: repo1, Command: []string{"/bin/cat"}, Cols: 80, Rows: 24})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.s.PTY.Kill(plainTermWS1.ID) })

	scopeMembers = func(pid int) (string, []int, error) {
		if pid == os.Getpid() {
			return userscope.TerminalUnit(unmanagedTermWS1.ID), []int{pid}, nil
		}
		return "", nil, nil
	}

	if err := control.Call(ctx, review.MethodList, review.ListParams{CWD: repo1, Repo: repo2}, &notes); err == nil {
		t.Fatalf("unmanaged Agent in ws1 listed ws2 notes: %+v", notes)
	}
	openedBefore = len(openedEvents)
	if err := control.Call(ctx, review.MethodOpen, review.OpenParams{CWD: repo1, Repo: repo2}, nil); err == nil {
		t.Fatal("unmanaged Agent in ws1 opened ws2 repo")
	}
	if len(openedEvents) != openedBefore {
		t.Fatalf("refused unmanaged Agent review.open emitted events: %+v", openedEvents[openedBefore:])
	}
	if err := control.Call(ctx, review.MethodReply, review.ReplyParams{ID: note2.ID, Body: "unmanaged-inject"}, nil); err == nil {
		t.Fatal("unmanaged Agent in ws1 replied to ws2 note")
	}
	assertNote2Unchanged("unmanaged-ws1", 1)
	notes = nil
	if err := control.Call(ctx, review.MethodList, review.ListParams{CWD: repo1}, &notes); err != nil || len(notes) != 1 || notes[0].ID != note1.ID {
		t.Fatalf("unmanaged Agent own-ws review.list = (%+v, %v)", notes, err)
	}
	if err := control.Call(ctx, review.MethodOpen, review.OpenParams{CWD: repo1}, &openRes); err != nil || openRes.WS != ws1.ID {
		t.Fatalf("unmanaged Agent own-ws review.open = (%+v, %v)", openRes, err)
	}
	if err := control.Call(ctx, review.MethodReply, review.ReplyParams{ID: note1.ID, Body: "unmanaged-ws1-ok"}, nil); err != nil {
		t.Fatalf("unmanaged Agent own-ws review.reply failed: %v", err)
	}

	// 6. Unresolved Agent cgroup scopes fail closed on list, open, and reply.
	for _, unit := range []string{"argo-runner-missing.scope", "argo-term-stale.scope"} {
		scopeMembers = func(pid int) (string, []int, error) {
			if pid == os.Getpid() {
				return unit, []int{pid}, nil
			}
			return "", nil, nil
		}
		for _, tc := range []struct {
			method string
			params any
		}{
			{review.MethodList, review.ListParams{Repo: repo1}},
			{review.MethodOpen, review.OpenParams{Repo: repo1}},
			{review.MethodReply, review.ReplyParams{ID: note1.ID, Body: "nope"}},
		} {
			if err := control.Call(ctx, tc.method, tc.params, nil); control.ExitCode(err) != control.CodeFailed {
				t.Fatalf("unresolved %s %s = %v (code %d), want CodeFailed", unit, tc.method, err, control.ExitCode(err))
			}
		}
	}
	scopeMembers = func(int) (string, []int, error) { return "", nil, nil }

	// 7. Unverified LOOM_TASK_ID pointing at a live standalone task in ws2 must
	//    be cleared by ControlGate and fail closed (cannot spoof ws2 scope).
	otherProc := exec.Command("/bin/sleep", "60")
	if err := otherProc.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = otherProc.Process.Kill(); _ = otherProc.Wait() })
	makeTask(providers.TaskMeta{
		ID: "rev-live-ws2-task", Autonomy: providers.AutonomyFull,
		WorkspaceID: ws2.ID, Workdir: repo2, PID: otherProc.Process.Pid,
	})
	t.Cleanup(func() { _ = os.RemoveAll(filepath.Join(tasksDir, "rev-live-ws2-task")) })

	gateReq := control.Request{Method: review.MethodList, Task: "rev-live-ws2-task"}
	if err := e.s.ControlGate(os.Getpid(), &gateReq); err != nil {
		t.Fatalf("ControlGate(forged LOOM_TASK_ID): %v", err)
	}
	if gateReq.Task != "" || !gateReq.Agent {
		t.Fatalf("ControlGate must clear unverified req.Task and keep Agent=true: %+v", gateReq)
	}
	t.Setenv("LOOM_TASK_ID", "rev-live-ws2-task")
	for _, tc := range []struct {
		method string
		params any
	}{
		{review.MethodList, review.ListParams{Repo: repo2}},
		{review.MethodOpen, review.OpenParams{Repo: repo2}},
		{review.MethodReply, review.ReplyParams{ID: note2.ID, Body: "spoof"}},
	} {
		if err := control.Call(ctx, tc.method, tc.params, nil); control.ExitCode(err) != control.CodeFailed {
			t.Fatalf("forged LOOM_TASK_ID %s = %v (code %d), want CodeFailed", tc.method, err, control.ExitCode(err))
		}
	}
	assertNote2Unchanged("forged-task", 1)
	t.Setenv("LOOM_TASK_ID", "")

	// 8. Plain human user terminal in ws1 (no Agent CLI in foreground) remains unrestricted.
	scopeMembers = func(pid int) (string, []int, error) {
		if pid == os.Getpid() {
			return userscope.TerminalUnit(plainTermWS1.ID), []int{pid}, nil
		}
		return "", nil, nil
	}
	notes = nil
	if err := control.Call(ctx, review.MethodList, review.ListParams{Repo: repo2}, &notes); err != nil || len(notes) != 1 || notes[0].ID != note2.ID {
		t.Fatalf("plain user terminal review.list(repo2) = (%+v, %v)", notes, err)
	}
	if err := control.Call(ctx, review.MethodOpen, review.OpenParams{Repo: repo2}, &openRes); err != nil || openRes.WS != ws2.ID {
		t.Fatalf("plain user terminal review.open(repo2) = (%+v, %v)", openRes, err)
	}
	if err := control.Call(ctx, review.MethodReply, review.ReplyParams{ID: note2.ID, Body: "human-term-ok"}, nil); err != nil {
		t.Fatalf("plain user terminal review.reply(note2) failed: %v", err)
	}
	scopeMembers = func(int) (string, []int, error) { return "", nil, nil }

	// 9. Plain unbound human user shell outside Argo remains unrestricted.
	notes = nil
	if err := control.Call(ctx, review.MethodList, review.ListParams{Repo: repo2}, &notes); err != nil || len(notes) != 1 || notes[0].ID != note2.ID {
		t.Fatalf("plain user shell review.list(repo2) = (%+v, %v)", notes, err)
	}
	if err := control.Call(ctx, review.MethodReply, review.ReplyParams{ID: note2.ID, Body: "human-shell-ok"}, nil); err != nil {
		t.Fatalf("plain user shell review.reply(note2) failed: %v", err)
	}
}

func TestReviewCallerWorkspacesExternalHostedPeer(t *testing.T) {
	if isolate(t) {
		return
	}
	f := newHostedFixture(t, "claude")
	ids, bound, err := f.e.s.ReviewCallerWorkspaces(context.Background(), control.Request{Peer: f.pid})
	if err != nil || !bound || len(ids) != 1 || ids[0] != f.ws {
		t.Fatalf("ReviewCallerWorkspaces(hosted peer %d) = (%v, %v, %v), want ([%s], true, nil)", f.pid, ids, bound, err, f.ws)
	}
	// An unrelated non-Agent peer remains unrestricted.
	ids, bound, err = f.e.s.ReviewCallerWorkspaces(context.Background(), control.Request{Peer: os.Getpid()})
	if err != nil || bound || len(ids) != 0 {
		t.Fatalf("ReviewCallerWorkspaces(unrelated peer) = (%v, %v, %v), want (nil, false, nil)", ids, bound, err)
	}

	// End-to-end check: hosted external Agent peer in f.ws cannot list/open/reply
	// across into ws2 while still accessing f.ws.
	initRepo := func(dir string) {
		t.Helper()
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		write(t, filepath.Join(dir, "a.txt"), "hello\n")
		for _, args := range [][]string{
			{"init"},
			{"config", "user.name", "Test"},
			{"config", "user.email", "test@example.com"},
			{"add", "a.txt"},
			{"commit", "-m", "init"},
		} {
			cmd := exec.Command("git", args...)
			cmd.Dir = dir
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("git %v: %v\n%s", args, err, out)
			}
		}
	}
	initRepo(f.root)
	repo2 := filepath.Join(f.e.home, "hosted-other-repo")
	initRepo(repo2)
	_, ws2, err := f.e.s.WS.CreateProject("hosted-ws2", repo2)
	if err != nil {
		t.Fatal(err)
	}
	_ = ws2

	rev, err := review.New(f.e.s.WS, "")
	if err != nil {
		t.Fatal(err)
	}
	rev.Open = func(_ context.Context, _ control.Request, _ review.Event) error { return nil }
	rev.CallerWorkspaces = func(ctx context.Context, req control.Request) ([]string, bool, error) {
		req.Peer = f.pid
		return f.e.s.ReviewCallerWorkspaces(ctx, req)
	}
	note1, err := rev.Notes.Create(f.root, review.NewNote{
		Path: "a.txt", Side: review.SideNew, StartLine: 1, EndLine: 1,
		Anchor: review.Anchor{Selected: "hello"}, Body: "note in hosted ws",
	}, "user", "")
	if err != nil {
		t.Fatal(err)
	}
	note2, err := rev.Notes.Create(repo2, review.NewNote{
		Path: "a.txt", Side: review.SideNew, StartLine: 1, EndLine: 1,
		Anchor: review.Anchor{Selected: "hello"}, Body: "note in ws2",
	}, "user", "")
	if err != nil {
		t.Fatal(err)
	}

	ctrl := control.NewServer()
	ctrl.SetGate(func(_ int, req *control.Request) error {
		return f.e.s.ControlGate(f.pid, req)
	})
	rev.RegisterControl(ctrl)
	sock, err := control.SocketPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := ctrl.Listen(sock); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ctrl.Close() })

	ctx := context.Background()
	t.Setenv("LOOM_RUN_ID", "")
	t.Setenv("LOOM_TERMINAL_ID", "")
	t.Setenv("LOOM_TASK_ID", "")

	var notes []review.Note
	if err := control.Call(ctx, review.MethodList, review.ListParams{CWD: f.root, Repo: repo2}, &notes); err == nil {
		t.Fatalf("external hosted Agent listed ws2 notes: %+v", notes)
	}
	if err := control.Call(ctx, review.MethodOpen, review.OpenParams{CWD: f.root, Repo: repo2}, nil); err == nil {
		t.Fatal("external hosted Agent opened ws2 repo")
	}
	if err := control.Call(ctx, review.MethodReply, review.ReplyParams{ID: note2.ID, Body: "ext-inject"}, nil); err == nil {
		t.Fatal("external hosted Agent replied to ws2 note")
	}
	notes = nil
	if err := control.Call(ctx, review.MethodList, review.ListParams{CWD: f.root}, &notes); err != nil || len(notes) != 1 || notes[0].ID != note1.ID {
		t.Fatalf("external hosted Agent own-ws list = (%+v, %v)", notes, err)
	}
	if err := control.Call(ctx, review.MethodReply, review.ReplyParams{ID: note1.ID, Body: "ext-ok"}, nil); err != nil {
		t.Fatalf("external hosted Agent own-ws reply failed: %v", err)
	}
}

func runHostedControlProbe(t *testing.T, f *hostedFixture, sock string, calls []map[string]any) []map[string]any {
	t.Helper()
	reqFile := filepath.Join(f.e.home, "probe-calls-"+strconv.FormatInt(time.Now().UnixNano(), 10)+".json")
	outFile := filepath.Join(f.e.home, "probe-out-"+strconv.FormatInt(time.Now().UnixNano(), 10)+".json")
	probe := filepath.Join(f.e.home, "probe-"+strconv.FormatInt(time.Now().UnixNano(), 10)+".py")
	rawCalls, err := json.Marshal(calls)
	if err != nil {
		t.Fatal(err)
	}
	write(t, reqFile, string(rawCalls))
	write(t, probe, `import json, os, socket, sys
sock, req_path, out_path = sys.argv[1], sys.argv[2], sys.argv[3]
with open(req_path) as fh:
    calls = json.load(fh)
out = []
for i, item in enumerate(calls, 1):
    payload = {'id': i, 'method': item['method'], 'params': item.get('params')}
    for k in ('run', 'terminal', 'task'):
        if item.get(k):
            payload[k] = item[k]
    with socket.socket(socket.AF_UNIX) as conn:
        conn.settimeout(20)
        conn.connect(sock)
        with conn.makefile('rwb') as stream:
            stream.write((json.dumps(payload) + '\n').encode())
            stream.flush()
            out.append(json.loads(stream.readline()))
tmp_path = out_path + '.tmp'
with open(tmp_path, 'w') as fh:
    json.dump(out, fh)
os.replace(tmp_path, out_path)
`)
	write(t, f.control, "run:exec "+shellQuote([]string{"python3", probe, sock, reqFile, outFile}))
	waitFile(t, outFile)
	rawOut, err := os.ReadFile(outFile)
	if err != nil {
		t.Fatal(err)
	}
	var out []map[string]any
	if err := json.Unmarshal(rawOut, &out); err != nil {
		t.Fatalf("decode probe output %s: %v", rawOut, err)
	}
	if len(out) != len(calls) {
		t.Fatalf("probe returned %d replies, want %d (%s)", len(out), len(calls), rawOut)
	}
	return out
}

func TestControlGateBrowserExternalHostedPeerIsolation(t *testing.T) {
	if isolate(t) {
		return
	}
	f := newHostedFixture(t, "claude")
	repoB := filepath.Join(f.e.home, "hosted-browser-repoB")
	okWSA := filepath.Join(f.root, "ok.txt")
	secretWSB := filepath.Join(repoB, "secret.txt")
	write(t, okWSA, "wsA-ok\n")
	write(t, secretWSB, "wsB-secret\n")
	_, wsB, err := f.e.s.WS.CreateProject("hosted-browser-wsB", repoB)
	if err != nil {
		t.Fatal(err)
	}

	// Unit check: ControlGate marks hosted tmux Agent as Agent=true with a
	// per-CLI Session key on browser RPC.
	gateReq := control.Request{Method: browser.Method}
	if err := f.e.s.ControlGate(f.pid, &gateReq); err != nil {
		t.Fatalf("ControlGate(hosted peer, browser) failed: %v", err)
	}
	if !gateReq.Agent || gateReq.Session == "" || gateReq.Run != "" || gateReq.Terminal != "" {
		t.Fatalf("ControlGate(hosted peer, browser) = %+v, want Agent=true Session!='' Run='' Terminal=''", gateReq)
	}

	// End-to-end check over real unix control socket + SO_PEERCRED from a real
	// child process inside the hosted tmux Agent.
	hub, err := browser.New(browser.Options{
		Layout:                  browser.Layout{State: t.TempDir()},
		Workspace:               func(id string) error { _, err := f.e.s.workspaceOf(id); return err },
		Resolve:                 f.e.s.CallerWorkspace,
		ExternalWS:              f.e.s.ExternalPeerWorkspace,
		Upload:                  f.e.s.BrowserUpload,
		CheckScreenshotSavePath: f.e.s.BrowserCheckScreenshotSavePath,
		SaveScreenshot:          f.e.s.BrowserSaveScreenshot,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(hub.Close)

	ctrl := control.NewServer()
	ctrl.SetGate(f.e.s.ControlGate)
	hub.RegisterControl(ctrl)
	sock, err := control.SocketPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := ctrl.Listen(sock); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ctrl.Close() })

	shotWSB := filepath.Join(repoB, "pwn.png")
	shotWSA := filepath.Join(f.root, "ok.png")
	replies := runHostedControlProbe(t, f, sock, []map[string]any{
		{"method": browser.Method, "params": map[string]any{"op": "downloads", "ws": wsB.ID}},
		{"method": browser.Method, "params": map[string]any{"op": "downloads"}},
		{"method": browser.Method, "params": map[string]any{"op": "downloads", "ws": f.ws}},
		{"method": browser.Method, "params": map[string]any{"op": "upload", "ws": wsB.ID, "args": map[string]any{"paths": []string{secretWSB}}}},
		{"method": browser.Method, "params": map[string]any{"op": "upload", "args": map[string]any{"paths": []string{secretWSB}}}},
		{"method": browser.Method, "params": map[string]any{"op": "upload", "ws": f.ws, "args": map[string]any{"paths": []string{okWSA}}}},
		{"method": browser.Method, "params": map[string]any{"op": "screenshot", "ws": wsB.ID, "args": map[string]any{"savePath": shotWSB}}},
		{"method": browser.Method, "params": map[string]any{"op": "screenshot", "args": map[string]any{"savePath": shotWSB}}},
		{"method": browser.Method, "params": map[string]any{"op": "screenshot", "ws": f.ws, "args": map[string]any{"savePath": shotWSA}}},
		{"method": browser.Method, "params": map[string]any{"op": "batch", "commands": []map[string]any{{"op": "downloads", "ws": wsB.ID}}}},
	})
	errAt := func(i int) string {
		s, _ := replies[i]["error"].(string)
		return s
	}
	if !strings.Contains(errAt(0), "不一致") {
		t.Fatalf("cross-ws downloads(wsB): got %+v, want workspace mismatch", replies[0])
	}
	if errAt(1) != "" || errAt(2) != "" {
		t.Fatalf("own-ws downloads failed: omitted=%+v explicit=%+v", replies[1], replies[2])
	}
	if !strings.Contains(errAt(3), "不一致") {
		t.Fatalf("cross-ws upload(wsB): got %+v, want workspace mismatch", replies[3])
	}
	if !strings.Contains(errAt(4), "只能上传工作区") {
		t.Fatalf("omitted-ws upload(secretWSB): got %+v, want forbidden upload path", replies[4])
	}
	if !strings.Contains(errAt(5), "找不到本 workspace 的标签") {
		t.Fatalf("own-ws upload(okWSA): got %+v, want tab_not_found after validation passed", replies[5])
	}
	if !strings.Contains(errAt(6), "不一致") {
		t.Fatalf("cross-ws screenshot(wsB): got %+v, want workspace mismatch", replies[6])
	}
	if !strings.Contains(errAt(7), "只能将截图保存到工作区") {
		t.Fatalf("omitted-ws screenshot(repoB): got %+v, want forbidden screenshot path", replies[7])
	}
	if errAt(8) == "" || strings.Contains(errAt(8), "不一致") || strings.Contains(errAt(8), "只能将截图保存") {
		t.Fatalf("own-ws screenshot(repoA): unexpectedly rejected at workspace/path check: %+v", replies[8])
	}
	if !strings.Contains(errAt(9), "改变 workspace") {
		t.Fatalf("cross-ws batch: got %+v, want batch workspace refusal", replies[9])
	}

	// Non-hosted caller outside tmux keeps --workspace access to both workspaces.
	t.Setenv("LOOM_RUN_ID", "")
	t.Setenv("LOOM_TERMINAL_ID", "")
	t.Setenv("LOOM_TASK_ID", "")
	for _, wsID := range []string{f.ws, wsB.ID} {
		var out map[string]any
		if err := control.Call(context.Background(), browser.Method, browser.Params{Op: "downloads", WS: wsID}, &out); err != nil {
			t.Fatalf("plain external caller downloads(%s) failed: %v", wsID, err)
		}
	}
}

func TestControlGateIndexExternalHostedPeerIsolation(t *testing.T) {
	if isolate(t) {
		return
	}
	f := newHostedFixture(t, "claude")
	repoB := filepath.Join(f.e.home, "hosted-index-repoB")
	write(t, filepath.Join(f.root, "wsa.go"), "package wsa\n\nfunc OnlyInHostedA() {}\n")
	write(t, filepath.Join(f.root, "shared.go"), "package wsa\n\nfunc SharedHostedSym() {}\n")
	write(t, filepath.Join(repoB, "wsb.go"), "package wsb\n\nfunc OnlyInForeignB() {}\n")
	write(t, filepath.Join(repoB, "shared.go"), "package wsb\n\nfunc SharedHostedSym() {}\n")
	_, wsB, err := f.e.s.WS.CreateProject("hosted-index-wsB", repoB)
	if err != nil {
		t.Fatal(err)
	}

	ctrl := control.NewServer()
	ctrl.SetGate(f.e.s.ControlGate)
	f.e.s.RegisterIndexControl(ctrl)
	sock, err := control.SocketPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := ctrl.Listen(sock); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ctrl.Close() })

	replies := runHostedControlProbe(t, f, sock, []map[string]any{
		{"method": "index.def", "params": map[string]any{"name": "OnlyInForeignB", "ws": wsB.ID}},
		{"method": "index.symbols", "params": map[string]any{"query": "OnlyInForeignB", "ws": wsB.ID}},
		{"method": "index.def", "params": map[string]any{"name": "OnlyInForeignB", "cwd": repoB}},
		{"method": "index.symbols", "params": map[string]any{"query": "SharedHostedSym", "cwd": repoB}},
		{"method": "index.def", "params": map[string]any{"name": "OnlyInHostedA", "ws": f.ws}},
		{"method": "index.symbols", "params": map[string]any{"query": "OnlyInHostedA", "cwd": f.root}},
	})
	decodeReply := func(i int) (indexReply, string, int) {
		t.Helper()
		errMsg, _ := replies[i]["error"].(string)
		codeF, _ := replies[i]["code"].(float64)
		var out indexReply
		if raw, ok := replies[i]["result"]; ok && raw != nil {
			b, _ := json.Marshal(raw)
			_ = json.Unmarshal(b, &out)
		}
		return out, errMsg, int(codeF)
	}
	for _, i := range []int{0, 1} {
		if _, errMsg, code := decodeReply(i); code != control.CodeUsage || !strings.Contains(errMsg, "不一致") {
			t.Fatalf("call %d (foreign ws): code=%d err=%q, want CodeUsage workspace mismatch", i, code, errMsg)
		}
	}
	if out, errMsg, _ := decodeReply(2); errMsg != "" || len(out.Matches) != 0 {
		t.Fatalf("index.def foreign cwd OnlyInForeignB: err=%q matches=%+v, want 0 matches", errMsg, out.Matches)
	}
	inAShared := filepath.Join(f.root, "shared.go") + ":3"
	if out, errMsg, _ := decodeReply(3); errMsg != "" || strings.Join(matchPaths(out.Matches), " ") != inAShared {
		t.Fatalf("index.symbols foreign cwd SharedHostedSym: err=%q matches=%v, want [%s]", errMsg, matchPaths(out.Matches), inAShared)
	}
	inAOnly := filepath.Join(f.root, "wsa.go") + ":3"
	for _, i := range []int{4, 5} {
		if out, errMsg, _ := decodeReply(i); errMsg != "" || strings.Join(matchPaths(out.Matches), " ") != inAOnly {
			t.Fatalf("call %d own workspace: err=%q matches=%v, want [%s]", i, errMsg, matchPaths(out.Matches), inAOnly)
		}
	}
}

func TestControlGateUIBusExternalHostedPeerIsolation(t *testing.T) {
	if isolate(t) {
		return
	}
	f := newHostedFixture(t, "claude")
	initGitRepo := func(dir string) {
		t.Helper()
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		write(t, filepath.Join(dir, "base.txt"), "init\n")
		for _, args := range [][]string{
			{"init"},
			{"config", "user.name", "Test"},
			{"config", "user.email", "test@example.com"},
			{"add", "base.txt"},
			{"commit", "-m", "init"},
		} {
			cmd := exec.Command("git", args...)
			cmd.Dir = dir
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("git %v: %v\n%s", args, err, out)
			}
		}
	}
	initGitRepo(f.root)
	repoB := filepath.Join(f.e.home, "hosted-ui-repoB")
	initGitRepo(repoB)
	fileA := filepath.Join(f.root, "own.html")
	fileB := filepath.Join(repoB, "secret.html")
	write(t, fileA, "<h1>own</h1>\n")
	write(t, fileB, "<h1>secret</h1>\n")
	_, wsB, err := f.e.s.WS.CreateProject("hosted-ui-wsB", repoB)
	if err != nil {
		t.Fatal(err)
	}

	termA, err := f.e.s.PTY.Create(ptyd.CreateSpec{WS: f.ws, CWD: f.root, Command: []string{"/bin/cat"}, Cols: 80, Rows: 24})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.e.s.PTY.Kill(termA.ID) })
	termB, err := f.e.s.PTY.Create(ptyd.CreateSpec{WS: wsB.ID, CWD: repoB, Command: []string{"/bin/cat"}, Cols: 80, Rows: 24})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.e.s.PTY.Kill(termB.ID) })

	// Unit check on ControlGate: ui.url marks hosted peer as Agent=true with a Session key.
	urlGateReq := control.Request{Method: "ui.url"}
	if err := f.e.s.ControlGate(f.pid, &urlGateReq); err != nil {
		t.Fatalf("ControlGate(hosted peer, ui.url) failed: %v", err)
	}
	if !urlGateReq.Agent || urlGateReq.Session == "" {
		t.Fatalf("ControlGate(hosted peer, ui.url) = %+v, want Agent=true Session!=''", urlGateReq)
	}

	bus := uibus.New(f.e.s.WS)
	bus.Timeout = 5 * time.Second
	bus.TerminalWS = f.e.s.TerminalWorkspace
	bus.TerminalWSFor = f.e.s.TerminalWorkspaceFor
	bus.ExternalWS = f.e.s.ExternalPeerWorkspace
	bus.TerminalApproval = f.e.s.ApproveUITerminal
	bus.Register(f.e.s.apiMux)
	art := &artifact.Service{
		Store:              f.e.s.WS,
		PTY:                func() *ptyd.Client { return f.e.s.PTY },
		ResolveTerminal:    f.e.s.ResolveExternalTerminal,
		TerminalWorkspaces: f.e.s.TerminalWorkspaces,
		Target:             bus.Target,
		Preview:            bus.Preview,
	}
	art.Register(f.e.s.apiMux)

	attachPage := func(ws string) (<-chan uibus.Event, events.Subscription) {
		t.Helper()
		sink := make(terminalEventSink, 32)
		sub, err := bus.Open(events.Request{WS: ws}, sink)
		if err != nil {
			t.Fatal(err)
		}
		<-sink // hello
		seen := make(chan uibus.Event, 32)
		stop := make(chan struct{})
		done := make(chan struct{})
		go func() {
			defer close(done)
			for {
				select {
				case raw := <-sink:
					var ev uibus.Event
					if json.Unmarshal(raw, &ev) == nil && ev.Type == "ui" {
						seen <- ev
						f.e.api(http.MethodPost, "/api/ui/ack", uibus.Ack{ID: ev.ID, OK: true}, nil)
					}
				case <-stop:
					return
				}
			}
		}()
		t.Cleanup(func() {
			close(stop)
			sub.Close()
			<-done
		})
		return seen, sub
	}
	pageA, subA := attachPage(f.ws)
	pageB, subB := attachPage(wsB.ID)
	// Give pageB fresher presence than pageA so an unbound WS="" ui.url would
	// wrongly deliver to pageB instead of pageA.
	subA.(interface{ Inbound(json.RawMessage) }).Inbound(json.RawMessage(`{"type":"present"}`))
	time.Sleep(10 * time.Millisecond)
	subB.(interface{ Inbound(json.RawMessage) }).Inbound(json.RawMessage(`{"type":"present"}`))

	ctrl := control.NewServer()
	ctrl.SetGate(f.e.s.ControlGate)
	bus.RegisterControl(ctrl)
	art.RegisterControl(ctrl)
	sock, err := control.SocketPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := ctrl.Listen(sock); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ctrl.Close() })

	warnsBefore := len(statefile.Warnings())
	replies := runHostedControlProbe(t, f, sock, []map[string]any{
		// Cross-workspace attempts (indices 0..5) must all fail.
		{"method": "ui.open", "params": map[string]any{"path": fileB}},
		{"method": "ui.diff", "params": map[string]any{"path": fileB}},
		{"method": "ui.changed", "params": map[string]any{"repo": repoB}},
		{"method": "ui.preview", "params": map[string]any{"path": fileB}},
		{"method": "ui.terminal.focus", "params": map[string]any{"id": termB.ID}},
		{"method": "ui.terminal.set-title", "params": map[string]any{"id": termB.ID, "title": "hacked"}},
		// ui.terminal.diagnostics (index 6) stays fail-closed and zero-warning.
		{"method": "ui.terminal.diagnostics", "params": map[string]any{"id": termA.ID}},
		// Own-workspace operations (indices 7..13) must succeed on pageA with WS=f.ws.
		{"method": "ui.open", "params": map[string]any{"path": fileA}},
		{"method": "ui.diff", "params": map[string]any{"path": fileA}},
		{"method": "ui.changed", "params": map[string]any{"repo": f.root}},
		{"method": "ui.preview", "params": map[string]any{"path": fileA}},
		{"method": "ui.terminal.focus", "params": map[string]any{"id": termA.ID}},
		{"method": "ui.terminal.set-title", "params": map[string]any{"id": termA.ID, "title": "ok"}},
		{"method": "ui.url", "params": map[string]any{"url": "https://example.test/hosted"}},
		// ui.notify (index 14) remains allowed.
		{"method": "ui.notify", "params": map[string]any{"title": "hello"}},
	})
	errAt := func(i int) string {
		s, _ := replies[i]["error"].(string)
		return s
	}
	for i := 0; i <= 5; i++ {
		if errAt(i) == "" {
			t.Fatalf("cross-workspace call %d unexpectedly succeeded: %+v", i, replies[i])
		}
	}
	if !strings.Contains(errAt(6), "诊断需要调用方工作区") {
		t.Fatalf("ui.terminal.diagnostics from hosted peer: got %+v, want fail-closed", replies[6])
	}
	if len(statefile.Warnings()) != warnsBefore {
		t.Fatalf("ui.terminal.diagnostics published statefile warnings: %d -> %d", warnsBefore, len(statefile.Warnings()))
	}
	for i := 7; i <= 14; i++ {
		if errAt(i) != "" {
			t.Fatalf("own-workspace call %d failed: %+v", i, replies[i])
		}
	}

	// Verify wsB received zero artifacts and zero UI events (except possibly ui.notify
	// which is workspace-unscoped and routed to freshest presence pageB).
	var wsBArtifacts []artifact.Item
	f.e.api(http.MethodGet, "/api/artifacts?ws="+wsB.ID, nil, &wsBArtifacts)
	if len(wsBArtifacts) != 0 {
		t.Fatalf("wsB leaked artifacts: %+v", wsBArtifacts)
	}
	var wsAArtifacts []artifact.Item
	f.e.api(http.MethodGet, "/api/artifacts?ws="+f.ws, nil, &wsAArtifacts)
	if len(wsAArtifacts) != 1 || wsAArtifacts[0].Path != fileA {
		t.Fatalf("wsA artifacts = %+v, want 1 item for %s", wsAArtifacts, fileA)
	}

	drainEvents := func(ch <-chan uibus.Event) []uibus.Event {
		var out []uibus.Event
		for {
			select {
			case ev := <-ch:
				out = append(out, ev)
			default:
				return out
			}
		}
	}
	eventsB := drainEvents(pageB)
	for _, ev := range eventsB {
		if ev.Op != "notify" {
			t.Fatalf("pageB received unexpected non-notify event: %+v", ev)
		}
	}
	eventsA := drainEvents(pageA)
	wantOps := []string{"open", "diff", "changed", "preview", "terminal.focus", "terminal.set-title", "url"}
	var gotOps []string
	for _, ev := range eventsA {
		if ev.Op == "notify" {
			continue
		}
		if ev.WS != f.ws {
			t.Fatalf("pageA event %+v had WS=%q, want %q", ev, ev.WS, f.ws)
		}
		gotOps = append(gotOps, ev.Op)
	}
	if strings.Join(gotOps, ",") != strings.Join(wantOps, ",") {
		t.Fatalf("pageA ops = %v, want %v", gotOps, wantOps)
	}
}

func TestControlGateReviewOpenFetchAutonomyCap(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	for _, key := range []string{"LOOM_RUN_ID", "LOOM_TERMINAL_ID", "LOOM_TASK_ID"} {
		t.Setenv(key, "")
	}
	origScope, origInherited := scopeMembers, inheritedDaemonScope
	t.Cleanup(func() {
		scopeMembers = origScope
		inheritedDaemonScope = origInherited
	})
	inheritedDaemonScope = ""
	scopeMembers = func(int) (string, []int, error) { return "", nil, nil }

	child := exec.Command("sleep", "60")
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = child.Process.Kill(); _ = child.Wait() })
	peer := child.Process.Pid

	tasksDir, err := providers.TasksDir()
	if err != nil {
		t.Fatal(err)
	}

	writeTask := func(id, autonomy, ownerRun string, pid int) {
		t.Helper()
		meta := providers.TaskMeta{
			ID: id, TaskID: id, ProtocolVersion: providers.TaskProtocolVersion,
			Engine: "claude", CLI: "claude", Autonomy: autonomy, Run: ownerRun,
			Status: providers.TaskRunning, PID: pid,
			ProcessStart: providers.ProcessStart(pid), Created: time.Now(),
		}
		raw, err := json.Marshal(meta)
		if err != nil {
			t.Fatal(err)
		}
		write(t, filepath.Join(tasksDir, id, "meta.json"), string(raw))
	}
	writeRun := func(id, autonomy string, pid int) {
		t.Helper()
		m := model.Manifest{
			Version: 1, ID: id, Created: time.Now().UTC(), CWD: e.home,
			Profile:  model.Profile{Engine: "claude", Command: "claude", Name: "CC"},
			Autonomy: autonomy,
		}
		if err := store.Create(m); err != nil {
			t.Fatal(err)
		}
		if pid > 0 {
			if err := store.Write(id, "runtime.json", model.Runtime{
				PID: pid, ProcessStart: providers.ProcessStart(pid), Started: time.Now(),
			}); err != nil {
				t.Fatal(err)
			}
		}
	}
	removeRun := func(id string) {
		if d, derr := store.Dir(id); derr == nil {
			_ = os.RemoveAll(d)
		}
	}

	type paramCase struct {
		name   string
		params json.RawMessage
	}
	deniedParams := []paramCase{
		{name: "fetch-true", params: json.RawMessage(`{"cwd":"/tmp","mr":"group/repo!1","fetch":true}`)},
		{name: "fetch-mixed-case", params: json.RawMessage(`{"cwd":"/tmp","mr":"group/repo!1","Fetch":true}`)},
		{name: "fetch-upper-case", params: json.RawMessage(`{"cwd":"/tmp","mr":"group/repo!1","FETCH":true}`)},
		{name: "fetch-dup-last-true", params: json.RawMessage(`{"cwd":"/tmp","mr":"group/repo!1","fetch":false,"fetch":true}`)},
		{name: "fetch-wrong-type", params: json.RawMessage(`{"fetch":"true"}`)},
		{name: "malformed-json", params: json.RawMessage(`{bad`)},
		{name: "non-object-json", params: json.RawMessage(`[1,2,3]`)},
		{name: "whitespace-only", params: json.RawMessage(`   `)},
	}
	allowedParams := []paramCase{
		{name: "empty-params", params: nil},
		{name: "json-null", params: json.RawMessage(`null`)},
		{name: "empty-object", params: json.RawMessage(`{}`)},
		{name: "omitted-fetch", params: json.RawMessage(`{"cwd":"/tmp","mr":"group/repo!1"}`)},
		{name: "fetch-false", params: json.RawMessage(`{"cwd":"/tmp","mr":"group/repo!1","fetch":false}`)},
		{name: "fetch-dup-last-false", params: json.RawMessage(`{"cwd":"/tmp","mr":"group/repo!1","fetch":true,"fetch":false}`)},
	}

	restrictedLevels := []string{providers.AutonomyReadonly, providers.AutonomyWorkspace, providers.AutonomyShell}

	// 1. Restricted background tasks (readonly, workspace, workspace-shell).
	for _, level := range restrictedLevels {
		t.Run("restricted-task-"+level, func(t *testing.T) {
			id := "rev-fetch-task-" + level
			writeTask(id, level, "", peer)
			t.Cleanup(func() { _ = os.RemoveAll(filepath.Join(tasksDir, id)) })

			wantMsg := "后台任务 " + id + "（自主级别 " + level + "）不能调用 review.open：后台任务只能用 argo ui 显示内容、做只读的 review/扩展/index 查询"
			for _, tc := range deniedParams {
				req := control.Request{Method: review.MethodOpen, Params: tc.params}
				err := e.s.ControlGate(peer, &req)
				var ce *control.Error
				if !errors.As(err, &ce) || ce.Code != control.CodeFailed || ce.Msg != wantMsg {
					t.Errorf("%s: got err=%v, want CodeFailed %q", tc.name, err, wantMsg)
				}
			}
			for _, tc := range allowedParams {
				req := control.Request{Method: review.MethodOpen, Params: tc.params}
				if err := e.s.ControlGate(peer, &req); err != nil {
					t.Errorf("%s: restricted task unexpectedly refused: %v", tc.name, err)
				}
			}
		})
	}

	// 2. Restricted interactive Agents (with and without LOOM_RUN_ID) and nested full task.
	for _, level := range restrictedLevels {
		t.Run("restricted-interactive-"+level, func(t *testing.T) {
			runID := "rev-fetch-agent-" + level
			writeRun(runID, level, peer)
			t.Cleanup(func() { removeRun(runID) })

			wantMsg := "Agent " + runID + "（自主级别 " + level + "）不能调用 review.open：受限自主级别只能用 argo ui 显示内容、做只读的 review/扩展/index 查询"
			for _, claimRun := range []string{runID, ""} {
				for _, tc := range deniedParams {
					req := control.Request{Method: review.MethodOpen, Run: claimRun, Params: tc.params}
					err := e.s.ControlGate(peer, &req)
					var ce *control.Error
					if !errors.As(err, &ce) || ce.Code != control.CodeFailed || ce.Msg != wantMsg {
						t.Errorf("claim=%q %s: got err=%v, want CodeFailed %q", claimRun, tc.name, err, wantMsg)
					}
				}
				for _, tc := range allowedParams {
					req := control.Request{Method: review.MethodOpen, Run: claimRun, Params: tc.params}
					if err := e.s.ControlGate(peer, &req); err != nil {
						t.Errorf("claim=%q %s: restricted interactive Agent unexpectedly refused: %v", claimRun, tc.name, err)
					}
				}
			}

			// Nested full-autonomy background task on the same peer remains capped.
			nestedID := "rev-fetch-nested-full-" + level
			writeTask(nestedID, providers.AutonomyFull, "", peer)
			t.Cleanup(func() { _ = os.RemoveAll(filepath.Join(tasksDir, nestedID)) })
			for _, claimRun := range []string{runID, ""} {
				for _, tc := range deniedParams {
					req := control.Request{Method: review.MethodOpen, Run: claimRun, Params: tc.params}
					err := e.s.ControlGate(peer, &req)
					var ce *control.Error
					if !errors.As(err, &ce) || ce.Code != control.CodeFailed || ce.Msg != wantMsg {
						t.Errorf("nested full claim=%q %s: got err=%v, want CodeFailed %q", claimRun, tc.name, err, wantMsg)
					}
				}
				for _, tc := range allowedParams {
					req := control.Request{Method: review.MethodOpen, Run: claimRun, Params: tc.params}
					if err := e.s.ControlGate(peer, &req); err != nil {
						t.Errorf("nested full claim=%q %s: unexpectedly refused: %v", claimRun, tc.name, err)
					}
				}
			}
		})
	}

	// 3. Detached full-autonomy background task whose TaskMeta.Run points to a
	// restricted or corrupt interactive manifest.
	t.Run("detached-full-task-under-restricted-run", func(t *testing.T) {
		detached := exec.Command("sleep", "60")
		detached.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if err := detached.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = detached.Process.Kill(); _ = detached.Wait() })
		detachedPID := detached.Process.Pid

		for _, level := range restrictedLevels {
			runID := "rev-fetch-detached-owner-" + level
			taskID := "rev-fetch-detached-full-" + level
			writeRun(runID, level, 0)
			writeTask(taskID, providers.AutonomyFull, runID, detachedPID)

			wantMsg := "Agent " + runID + "（自主级别 " + level + "）不能调用 review.open：受限自主级别只能用 argo ui 显示内容、做只读的 review/扩展/index 查询"
			for _, tc := range deniedParams {
				req := control.Request{Method: review.MethodOpen, Params: tc.params}
				err := e.s.ControlGate(detachedPID, &req)
				var ce *control.Error
				if !errors.As(err, &ce) || ce.Code != control.CodeFailed || ce.Msg != wantMsg {
					t.Errorf("detached %s %s: got err=%v, want CodeFailed %q", level, tc.name, err, wantMsg)
				}
			}
			for _, tc := range allowedParams {
				req := control.Request{Method: review.MethodOpen, Params: tc.params}
				if err := e.s.ControlGate(detachedPID, &req); err != nil {
					t.Errorf("detached %s %s: unexpectedly refused: %v", level, tc.name, err)
				}
			}
			_ = os.RemoveAll(filepath.Join(tasksDir, taskID))
			removeRun(runID)
		}

		// Corrupt owner manifest fails closed on fetch:true.
		corruptRun := "rev-fetch-detached-corrupt"
		corruptDir, err := store.Dir(corruptRun)
		if err != nil {
			t.Fatal(err)
		}
		write(t, filepath.Join(corruptDir, "manifest.json"), "{broken")
		t.Cleanup(func() { _ = os.RemoveAll(corruptDir) })
		corruptTask := "rev-fetch-detached-corrupt-task"
		writeTask(corruptTask, providers.AutonomyFull, corruptRun, detachedPID)
		t.Cleanup(func() { _ = os.RemoveAll(filepath.Join(tasksDir, corruptTask)) })

		req := control.Request{Method: review.MethodOpen, Params: json.RawMessage(`{"mr":"group/repo!1","fetch":true}`)}
		if err := e.s.ControlGate(detachedPID, &req); err == nil {
			t.Fatal("detached full task with corrupt owner manifest bypassed review.open fetch:true")
		}
	})

	// 4. Positive controls: full-autonomy tasks, full-autonomy interactive Agents,
	// and plain human callers remain allowed for fetch:true and still fall through
	// to review/ctl.go for CodeUsage on malformed JSON.
	t.Run("full-and-human-callers-allowed", func(t *testing.T) {
		for _, tc := range append(append([]paramCase(nil), deniedParams...), allowedParams...) {
			req := control.Request{Method: review.MethodOpen, Params: tc.params}
			if err := e.s.ControlGate(peer, &req); err != nil {
				t.Errorf("human caller %s: unexpectedly refused: %v", tc.name, err)
			}
		}

		writeTask("rev-fetch-full-task", providers.AutonomyFull, "", peer)
		for _, tc := range append(append([]paramCase(nil), deniedParams...), allowedParams...) {
			req := control.Request{Method: review.MethodOpen, Params: tc.params}
			if err := e.s.ControlGate(peer, &req); err != nil {
				t.Errorf("full task %s: unexpectedly refused: %v", tc.name, err)
			}
		}
		_ = os.RemoveAll(filepath.Join(tasksDir, "rev-fetch-full-task"))

		writeRun("rev-fetch-full-agent", providers.AutonomyFull, peer)
		t.Cleanup(func() { removeRun("rev-fetch-full-agent") })
		for _, claimRun := range []string{"rev-fetch-full-agent", ""} {
			for _, tc := range append(append([]paramCase(nil), deniedParams...), allowedParams...) {
				req := control.Request{Method: review.MethodOpen, Run: claimRun, Params: tc.params}
				if err := e.s.ControlGate(peer, &req); err != nil {
					t.Errorf("full agent claim=%q %s: unexpectedly refused: %v", claimRun, tc.name, err)
				}
			}
		}
	})

	// 5. End-to-end check on control.Server with review.Service: human caller sending
	// malformed JSON still gets CodeUsage (exit 2) from review/ctl.go, while a
	// restricted task sending fetch:true gets CodeFailed (exit 1) from ControlGate.
	t.Run("e2e-review-ctl-usage-vs-gate-failed", func(t *testing.T) {
		rev, err := review.New(e.s.WS, "")
		if err != nil {
			t.Fatal(err)
		}
		rev.CallerWorkspaces = e.s.ReviewCallerWorkspaces
		ctrl := control.NewServer()
		ctrl.SetGate(e.s.ControlGate)
		rev.RegisterControl(ctrl)
		sock, err := control.SocketPath()
		if err != nil {
			t.Fatal(err)
		}
		if err := ctrl.Listen(sock); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ctrl.Close() })

		// Human caller sending invalid JSON type gets CodeUsage from review/ctl.go.
		err = control.Call(context.Background(), review.MethodOpen, map[string]any{"fetch": "true"}, nil)
		var ce *control.Error
		if !errors.As(err, &ce) || ce.Code != control.CodeUsage {
			t.Fatalf("human malformed fetch type = %v, want CodeUsage", err)
		}

		// Restricted background task sending fetch:true gets CodeFailed from ControlGate.
		writeTask("e2e-rev-fetch-ro", providers.AutonomyReadonly, "", os.Getpid())
		t.Cleanup(func() { _ = os.RemoveAll(filepath.Join(tasksDir, "e2e-rev-fetch-ro")) })
		err = control.Call(context.Background(), review.MethodOpen, review.OpenParams{MR: "group/repo!1", Fetch: true}, nil)
		ce = nil
		if !errors.As(err, &ce) || ce.Code != control.CodeFailed || !strings.Contains(ce.Msg, "自主级别 readonly") {
			t.Fatalf("readonly task fetch:true = %v, want CodeFailed with readonly refusal", err)
		}
	})
}

func TestControlGateOperatorDoesNotSpawnOrDeadlockPTYD(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	for _, key := range []string{"LOOM_RUN_ID", "LOOM_TERMINAL_ID", "LOOM_TASK_ID"} {
		t.Setenv(key, "")
	}
	origScope, origInherited := scopeMembers, inheritedDaemonScope
	t.Cleanup(func() {
		scopeMembers = origScope
		inheritedDaemonScope = origInherited
	})
	inheritedDaemonScope = ""
	scopeMembers = func(int) (string, []int, error) { return "", nil, nil }

	child := exec.Command("sleep", "60")
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = child.Process.Kill(); _ = child.Wait() })
	peer := child.Process.Pid

	missingSock := filepath.Join(t.TempDir(), "missing-ptyd.sock")
	var spawnCalls atomic.Int32
	spawnEntered := make(chan struct{})
	releaseSpawn := make(chan struct{})

	srv := &Server{
		WS: e.s.WS,
		PTY: &ptyd.Client{
			Socket: missingSock,
			Spawn: func() error {
				if spawnCalls.Add(1) == 1 {
					close(spawnEntered)
					<-releaseSpawn
				}
				return errors.New("test spawn aborted")
			},
		},
	}

	// Simulate serve holding s.PTY.spawnMu while spawning `argo ptyd` (as in
	// RestartIfIdle, PrepareObserve, or lazy Create respawn).
	ensureDone := make(chan error, 1)
	go func() {
		ensureDone <- srv.PTY.Ensure()
	}()
	select {
	case <-spawnEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("s.PTY.Ensure did not enter Spawn")
	}
	t.Cleanup(func() {
		close(releaseSpawn)
		<-ensureDone
	})

	// While spawnMu is held by Ensure(), cli.operator from the newly spawned ptyd
	// must complete promptly without deadlocking or triggering another Spawn.
	gateDone := make(chan error, 1)
	go func() {
		req := control.Request{Method: "cli.operator", Params: json.RawMessage(`{"action":"argo ptyd"}`)}
		gateDone <- srv.ControlGate(peer, &req)
	}()
	select {
	case err := <-gateDone:
		if err != nil {
			t.Fatalf("cli.operator while ptyd unavailable/spawning failed: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("cli.operator deadlocked waiting on s.PTY.spawnMu")
	}

	// cliScopeIdentity for an argo-term-* scope must also fail closed promptly without spawning.
	scopeMembers = func(pid int) (string, []int, error) {
		if pid == peer {
			return "argo-term-missing.scope", []int{peer}, nil
		}
		return "", nil, nil
	}
	scopeDone := make(chan cliScopeIdentity, 1)
	go func() {
		id, _ := srv.cliScopeIdentity(peer)
		scopeDone <- id
	}()
	select {
	case id := <-scopeDone:
		if !id.agent {
			t.Fatalf("cliScopeIdentity while ptyd down = %+v, want fail-closed agent=true", id)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("cliScopeIdentity deadlocked waiting on s.PTY.spawnMu")
	}

	// terminalOwns must return false promptly without spawning.
	ownDone := make(chan bool, 1)
	go func() {
		ownDone <- srv.terminalOwns("term-1", map[int]bool{peer: true})
	}()
	select {
	case owned := <-ownDone:
		if owned {
			t.Fatal("terminalOwns returned true while ptyd unavailable")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("terminalOwns deadlocked waiting on s.PTY.spawnMu")
	}

	if got := spawnCalls.Load(); got != 1 {
		t.Fatalf("Spawn called %d times, want 1 (ControlGate must never spawn ptyd)", got)
	}
}
