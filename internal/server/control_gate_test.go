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
