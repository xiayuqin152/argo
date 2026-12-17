package server

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/control"
	"loom/internal/paths"
	"loom/internal/procid"
	"loom/internal/ptyd"
	"loom/internal/review"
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
	// All the PID fields can agree while this directory's lock still
	// belongs to the original parent.
	other := child.Process.Pid
	supervisorParentPID = func() int { return other }
	write(t, supervise.PIDFile(sdir), strconv.Itoa(other))
	write(t, filepath.Join(sdir, "supervisor.start"), procid.Start(other))
	otherServer := &Server{extras: []Registrar{supervise.NewService(sdir, other)}}
	params, _ = json.Marshal(supervise.Status{Supervisor: other, Serve: me})
	if otherServer.isVerifiedSupervisor(other, params) {
		t.Fatal("accepted a supervisor without this state's lock")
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
				if method == "browser" && (req.Task != "" || req.TaskRun != "") {
					t.Errorf("non-needCaller method %s mutated Task=%q TaskRun=%q", method, req.Task, req.TaskRun)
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

	// 4c. Standalone background task (TaskMeta.Run == "") keeps the cwd fallback.
	makeTask("e2e-idx-standalone", providers.AutonomyReadonly, os.Getpid(), "")
	t.Cleanup(func() { _ = os.RemoveAll(filepath.Join(tasksDir, "e2e-idx-standalone")) })
	for _, method := range indexMethods {
		got, err := callIndex(method, queryParams(method, "OnlyInWS1", map[string]any{"cwd": repo1}))
		assertMatches("standalone task cwd=repo1", method, got, err, inWS1Only)
	}
	_ = os.RemoveAll(filepath.Join(tasksDir, "e2e-idx-standalone"))

	// 4d. Interactive Agent (os.Getpid() owns lead-ws2) with LOOM_RUN_ID/LOOM_TERMINAL_ID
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
