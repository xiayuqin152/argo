package providers

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
)

// TestForgedStateHomeChildHelper is invoked as a subprocess inside enclosing
// `_agent` or `task _run` / `_task-process-owner` fixtures to verify self
// (peer == os.Getpid()) identity, autonomy, delegation, and drain defenses.
func TestForgedStateHomeChildHelper(t *testing.T) {
	mode := os.Getenv("ARGO_TEST_V141_CHILD")
	if mode == "" {
		return
	}
	if os.Getenv("ARGO_TEST_V141_UNSET_XDG") == "1" {
		t.Setenv("XDG_STATE_HOME", "")
	}
	if h := os.Getenv("ARGO_TEST_V141_FAKE_HOME"); h != "" {
		t.Setenv("HOME", h)
	}
	switch mode {
	case "expect-fail-closed":
		if id, err := CallerIdentityReadOnly(); err == nil {
			t.Fatalf("CallerIdentityReadOnly unexpectedly succeeded: %+v", id)
		}
		if lvl, from, fromAgent, err := CallerAutonomyCapReadOnly(); err == nil {
			t.Fatalf("CallerAutonomyCapReadOnly unexpectedly succeeded: %q %q %v", lvl, from, fromAgent)
		}
		if peer := ResolveTaskPeer(os.Getpid(), "", true); peer.CallerErr == nil || peer.CapErr == nil {
			t.Fatalf("ResolveTaskPeer did not fail closed: %+v", peer)
		}
		if run, err := AgentRunFromPeer(os.Getpid()); err == nil {
			t.Fatalf("AgentRunFromPeer unexpectedly succeeded: %q", run)
		}
		if run, err := TaskRunIdentity(os.Getpid(), "", ""); err == nil {
			t.Fatalf("TaskRunIdentity unexpectedly succeeded: %q", run)
		}
		if targetRun := os.Getenv("ARGO_TEST_V141_TARGET_RUN"); targetRun != "" {
			if err := VerifyAgentRunCaller(os.Getpid(), targetRun, ""); err == nil {
				t.Fatalf("VerifyAgentRunCaller unexpectedly succeeded for %s", targetRun)
			}
		}
		if _, err := StartTaskSpec(TaskSpec{CLI: "dscc", Autonomy: AutonomyFull, Name: "esc", Workdir: t.TempDir(), Prompt: "x"}, "/bin/false"); err == nil {
			t.Fatal("StartTaskSpec unexpectedly succeeded under forged state dir")
		}
	case "expect-symlink-match":
		id, err := CallerIdentityReadOnly()
		if err != nil {
			t.Fatalf("symlinked XDG_STATE_HOME failed CallerIdentityReadOnly: %v", err)
		}
		wantLimit := os.Getenv("ARGO_TEST_V141_WANT_LIMIT")
		if id.Limit != wantLimit {
			t.Fatalf("CallerIdentityReadOnly().Limit = %q, want %q (%+v)", id.Limit, wantLimit, id)
		}
	case "drain-in-scope":
		if err := DrainQueue(); err != nil {
			t.Fatalf("DrainQueue failed: %v", err)
		}
	case "list-after-drain":
		tasks, drainErr, listErr := ListTasksAfterDrain()
		if drainErr != nil || listErr != nil {
			t.Fatalf("ListTasksAfterDrain failed: drainErr=%v listErr=%v tasks=%d", drainErr, listErr, len(tasks))
		}
	case "run-waker-expect-refused":
		if err := RunQueueWaker(); err == nil {
			t.Fatal("RunQueueWaker unexpectedly succeeded for restricted caller")
		}
	default:
		t.Fatalf("unknown ARGO_TEST_V141_CHILD mode %q", mode)
	}
}

// runInsideEnclosingAncestor spawns `/bin/sh <ancestorArgs...>` (with the
// current test environment) which in turn executes the test binary running
// TestForgedStateHomeChildHelper with childEnvOverrides applied. Before
// releasing the child to execute, setup(ancestorPID, ancestorStart) can write
// real/forged state records referencing the exact live ancestor identity.
func runInsideEnclosingAncestor(
	t *testing.T,
	ancestorArgs []string,
	setup func(ancestorPID int, ancestorStart string),
	childEnvOverrides map[string]string,
	childMode string,
) {
	t.Helper()
	scriptDir := t.TempDir()
	pidFile := filepath.Join(t.TempDir(), "ancestor.pid")
	goFile := filepath.Join(t.TempDir(), "go.gate")
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	var envUnsets []string
	var envSets []string
	envSets = append(envSets, "ARGO_TASK_SEND_PROBE=1", "ARGO_TEST_V141_CHILD="+shellSingleQuote(childMode))
	for k, v := range childEnvOverrides {
		if v == "\x00UNSET" {
			envUnsets = append(envUnsets, "-u "+shellSingleQuote(k))
		} else {
			envSets = append(envSets, shellSingleQuote(k+"="+v))
		}
	}
	envAssigns := append(envUnsets, envSets...)
	outFile := filepath.Join(t.TempDir(), "child.out")
	script := "printf '%d\\n' \"$$\" > " + shellSingleQuote(pidFile+".tmp") + " && mv " + shellSingleQuote(pidFile+".tmp") + " " + shellSingleQuote(pidFile) + "\n" +
		"while [ ! -e " + shellSingleQuote(goFile) + " ]; do sleep 0.01; done\n" +
		"env " + strings.Join(envAssigns, " ") + " " + shellSingleQuote(binary) + " -test.run='^TestForgedStateHomeChildHelper$' -test.v > " + shellSingleQuote(outFile) + " 2>&1\n" +
		"rc=$?\n" +
		"exit \"$rc\"\n"
	if err := os.WriteFile(filepath.Join(scriptDir, ancestorArgs[0]), []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("/bin/sh", ancestorArgs...)
	cmd.Dir = scriptDir
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	var waitErr error
	go func() {
		waitErr = cmd.Wait()
		close(done)
	}()
	t.Cleanup(func() {
		_ = os.WriteFile(goFile, []byte("go\n"), 0o600)
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			_ = cmd.Process.Kill()
			<-done
		}
	})

	readOut := func() string {
		b, _ := os.ReadFile(outFile)
		return string(b)
	}
	deadline := time.Now().Add(5 * time.Second)
	var ancestorPID int
	for {
		if b, err := os.ReadFile(pidFile); err == nil {
			if p, perr := strconv.Atoi(strings.TrimSpace(string(b))); perr == nil && p > 0 {
				ancestorPID = p
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("enclosing ancestor never reported PID; output:\n%s", readOut())
		}
		time.Sleep(10 * time.Millisecond)
	}
	ancestorStart := ProcessStart(ancestorPID)
	if ancestorStart == "" {
		t.Fatalf("missing start token for ancestor pid %d", ancestorPID)
	}
	if setup != nil {
		setup(ancestorPID, ancestorStart)
	}
	if err := os.WriteFile(goFile, []byte("go\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
		if waitErr != nil {
			t.Fatalf("child mode %q under %v failed: %v\noutput:\n%s", childMode, ancestorArgs, waitErr, readOut())
		}
	case <-time.After(15 * time.Second):
		_ = cmd.Process.Kill()
		<-done
		t.Fatalf("child mode %q timed out\noutput:\n%s", childMode, readOut())
	}
}

func shellSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// Regression for taskcap-xdg-state-home-bypasses-operator-autonomy-and-l3:
// Overriding XDG_STATE_HOME (empty, missing, or populated with forged full
// records) or unsetting XDG_STATE_HOME + forging HOME from inside an enclosing
// `_agent`, `task _run`, or `_task-process-owner` ancestor must fail closed,
// while symlinked aliases to the same canonical state dir remain accepted.
func TestForgedXDGStateHomeAndHomeFailClosedFromTaskAndAgentAncestors(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	realState := os.Getenv("XDG_STATE_HOME")
	stateAlias := filepath.Join(t.TempDir(), "state-alias")
	if err := os.Symlink(realState, stateAlias); err != nil {
		t.Fatal(err)
	}

	// 1) Enclosing `_agent` wrapper with readonly autonomy.
	t.Run("enclosing-agent-wrapper", func(t *testing.T) {
		const runID = "run-ro-v141"
		fakeEmpty := filepath.Join(t.TempDir(), "fake-empty-state")
		fakeForged := filepath.Join(t.TempDir(), "fake-forged-state")
		fakeHome := filepath.Join(t.TempDir(), "fake-home")

		setupRealAndForged := func(pid int, start string) {
			// Real store has readonly autonomy.
			if dir, err := store.Dir(runID); err == nil {
				_ = os.RemoveAll(dir)
			}
			m := model.Manifest{Version: 2, ID: runID, Autonomy: AutonomyReadonly, CWD: dir, Created: time.Now().UTC()}
			if err := store.Create(m); err != nil {
				t.Fatal(err)
			}
			rt := model.Runtime{PID: pid, ProcessStart: start, Started: time.Now().UTC()}
			if err := store.Write(runID, "runtime.json", rt); err != nil {
				t.Fatal(err)
			}
			// Forged store copies real wrapper PID/start but claims autonomy=full!
			forgedRunDir := filepath.Join(fakeForged, "loom", "sessions", runID)
			if err := os.MkdirAll(forgedRunDir, 0o700); err != nil {
				t.Fatal(err)
			}
			forgedM := m
			forgedM.Autonomy = AutonomyFull
			mb, _ := json.Marshal(forgedM)
			if err := os.WriteFile(filepath.Join(forgedRunDir, "manifest.json"), mb, 0o600); err != nil {
				t.Fatal(err)
			}
			rb, _ := json.Marshal(rt)
			if err := os.WriteFile(filepath.Join(forgedRunDir, "runtime.json"), rb, 0o600); err != nil {
				t.Fatal(err)
			}
		}

		for _, tc := range []struct {
			name string
			env  map[string]string
			mode string
		}{
			{
				name: "empty-xdg-state-home",
				env: map[string]string{
					"XDG_STATE_HOME":            fakeEmpty,
					"LOOM_TASK_ID":              "\x00UNSET",
					"LOOM_RUN_ID":               "\x00UNSET",
					"ARGO_TEST_V141_TARGET_RUN": runID,
				},
				mode: "expect-fail-closed",
			},
			{
				name: "forged-full-manifest-in-fake-xdg",
				env: map[string]string{
					"XDG_STATE_HOME":            fakeForged,
					"LOOM_TASK_ID":              "\x00UNSET",
					"LOOM_RUN_ID":               "\x00UNSET",
					"ARGO_TEST_V141_TARGET_RUN": runID,
				},
				mode: "expect-fail-closed",
			},
			{
				name: "unset-xdg-with-forged-home",
				env: map[string]string{
					"ARGO_TEST_V141_UNSET_XDG":  "1",
					"ARGO_TEST_V141_FAKE_HOME":  fakeHome,
					"LOOM_TASK_ID":              "\x00UNSET",
					"LOOM_RUN_ID":               "\x00UNSET",
					"ARGO_TEST_V141_TARGET_RUN": runID,
				},
				mode: "expect-fail-closed",
			},
			{
				name: "symlink-alias-same-state-dir-allowed",
				env: map[string]string{
					"XDG_STATE_HOME":            stateAlias,
					"LOOM_TASK_ID":              "\x00UNSET",
					"LOOM_RUN_ID":               "\x00UNSET",
					"ARGO_TEST_V141_WANT_LIMIT": AutonomyReadonly,
				},
				mode: "expect-symlink-match",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				runInsideEnclosingAncestor(t, []string{"_agent", runID, "--"}, setupRealAndForged, tc.env, tc.mode)
			})
		}
	})

	// 2) Enclosing `task _run <id>` and `_task-process-owner <id>` with readonly + L3.
	for _, argv := range [][]string{
		{"task", "_run", "t-ro-l3"},
		{taskProcessOwnerArg, "t-ro-l3"},
	} {
		t.Run("enclosing-"+argv[0], func(t *testing.T) {
			const taskID = "t-ro-l3"
			fakeEmpty := filepath.Join(t.TempDir(), "fake-empty-state")
			fakeForged := filepath.Join(t.TempDir(), "fake-forged-state")
			fakeHome := filepath.Join(t.TempDir(), "fake-home")
			lvl3 := 3
			lvl1 := 1

			setupRealAndForged := func(pid int, start string) {
				realMeta := TaskMeta{
					ID: taskID, ProtocolVersion: TaskProtocolVersion,
					CLI: "dscc", Engine: "claude", Autonomy: AutonomyReadonly,
					Level: &lvl3, Workdir: dir, Status: TaskRunning, Created: time.Now().UTC(),
				}
				if argv[0] == taskProcessOwnerArg {
					realMeta.ProcessOwnerPID, realMeta.ProcessOwnerStart = pid, start
				} else {
					realMeta.RunnerPID, realMeta.RunnerStart = pid, start
				}
				writeTaskFixture(t, realMeta, "p")

				// Forged store claims autonomy=full and level=1 with real ancestor PID/start!
				forgedTaskDir := filepath.Join(fakeForged, "loom", "tasks", taskID)
				if err := os.MkdirAll(forgedTaskDir, 0o700); err != nil {
					t.Fatal(err)
				}
				forgedMeta := realMeta
				forgedMeta.Autonomy = AutonomyFull
				forgedMeta.Level = &lvl1
				b, _ := json.Marshal(forgedMeta)
				if err := os.WriteFile(filepath.Join(forgedTaskDir, "meta.json"), b, 0o600); err != nil {
					t.Fatal(err)
				}
			}

			for _, tc := range []struct {
				name string
				env  map[string]string
				mode string
			}{
				{
					name: "empty-xdg-state-home",
					env: map[string]string{
						"XDG_STATE_HOME": fakeEmpty,
						"LOOM_TASK_ID":   "\x00UNSET",
						"LOOM_RUN_ID":    "\x00UNSET",
					},
					mode: "expect-fail-closed",
				},
				{
					name: "forged-full-meta-in-fake-xdg",
					env: map[string]string{
						"XDG_STATE_HOME": fakeForged,
						"LOOM_TASK_ID":   "\x00UNSET",
						"LOOM_RUN_ID":    "\x00UNSET",
					},
					mode: "expect-fail-closed",
				},
				{
					name: "unset-xdg-with-forged-home",
					env: map[string]string{
						"ARGO_TEST_V141_UNSET_XDG": "1",
						"ARGO_TEST_V141_FAKE_HOME": fakeHome,
						"LOOM_TASK_ID":             "\x00UNSET",
						"LOOM_RUN_ID":              "\x00UNSET",
					},
					mode: "expect-fail-closed",
				},
				{
					name: "symlink-alias-same-state-dir-allowed",
					env: map[string]string{
						"XDG_STATE_HOME":            stateAlias,
						"LOOM_TASK_ID":              "\x00UNSET",
						"LOOM_RUN_ID":               "\x00UNSET",
						"ARGO_TEST_V141_WANT_LIMIT": AutonomyReadonly,
					},
					mode: "expect-symlink-match",
				},
			} {
				t.Run(tc.name, func(t *testing.T) {
					runInsideEnclosingAncestor(t, argv, setupRealAndForged, tc.env, tc.mode)
				})
			}
		})
	}

	// 3) Unmatched task cgroup fails closed even when TasksDir does not exist at all,
	// while runner scopes remain uncapped.
	t.Run("missing-tasks-dir-unmatched-scope-fails-closed", func(t *testing.T) {
		absentState := filepath.Join(t.TempDir(), "absent-state")
		t.Setenv("XDG_STATE_HOME", absentState)
		taskCapIdx.clear()
		sleeper := exec.Command("sleep", "30")
		if err := sleeper.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = sleeper.Process.Kill()
			_ = sleeper.Wait()
		})
		standInCgroups(t, map[int]string{sleeper.Process.Pid: cgroupV2(taskScopeUnit("t-missing", "r0"))})
		if lvl, from, err := TaskCapOf(sleeper.Process.Pid, ""); err == nil {
			t.Fatalf("missing TasksDir + argo-task-* scope must fail closed, got (%q, %q, nil)", lvl, from)
		}
		standInCgroups(t, map[int]string{sleeper.Process.Pid: cgroupV2(runnerScopeUnit("t-missing"))})
		if lvl, from, err := TaskCapOf(sleeper.Process.Pid, ""); err != nil || lvl != "" || from != "" {
			t.Fatalf("runner scope must stay uncapped with absent TasksDir, got (%q, %q, %v)", lvl, from, err)
		}
		if _, statErr := os.Stat(absentState); !os.IsNotExist(statErr) {
			t.Fatalf("lookup created absent state dir: %v", statErr)
		}
	})
}

// Regression for task-drain-env-and-config-poisoning-hijacks-queued-full-tasks:
// Restricted/team-scoped task and interactive Agent callers must not admit or
// spawn higher-autonomy or cross-team queued tasks, must not spawn the host
// .drain.lock waker, must not error on DrainQueue/ListTasksAfterDrain when
// unrelated queued tasks are skipped, and when draining their own in-scope
// queued tasks must use the enclosing wrapper/runner's authoritative
// XDG_CONFIG_HOME/HOME/PATH and strip dangerous execution-hijack env vars.
func TestRestrictedTaskAndAgentDrainIsolationAndEnvSanitization(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	authConfigHome := os.Getenv("XDG_CONFIG_HOME")
	authHome := os.Getenv("HOME")
	authPath := os.Getenv("PATH")

	// Authoritative host config sets tasks.limit=1 initially, while attacker's
	// poisoned XDG_CONFIG_HOME sets tasks.limit=100.
	writeTaskConfig(t, `{"tasks":{"limit":1,"maxCPU":1,"maxMem":1,"maxLoad":0,"admitGap":"0s"}}`)
	evilCfgBase := filepath.Join(t.TempDir(), "evil-cfg")
	if err := os.MkdirAll(filepath.Join(evilCfgBase, "loom"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(evilCfgBase, "loom", "config.json"), []byte(`{"tasks":{"limit":100,"maxCPU":1,"maxMem":1,"maxLoad":0,"admitGap":"0s"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	evilBin := filepath.Join(t.TempDir(), "evil-bin")
	if err := os.MkdirAll(evilBin, 0o700); err != nil {
		t.Fatal(err)
	}

	spawnEnvLog := filepath.Join(dir, "spawned-runner.env")
	spawnMarker := filepath.Join(dir, "spawned.marker")
	fakeExe := taskTestScript(t, filepath.Join(dir, "fake-drain-exe"), `printf '%s\n' "$*" >> "`+spawnMarker+`"
env > "`+spawnEnvLog+`"
`)

	now := time.Now().UTC()
	// Create an unrelated Team A AutonomyFull queued task and a standalone
	// AutonomyFull queued task.
	writeTaskFixture(t, TaskMeta{
		ID: "q-team-a-full", CLI: "dscc", Engine: "claude", Autonomy: AutonomyFull,
		Run: "run-team-a", Workdir: t.TempDir(), Status: TaskQueued, Created: now,
		Executable: fakeExe, QueueReason: QueueLoad,
	}, "p")
	writeTaskFixture(t, TaskMeta{
		ID: "q-user-full", CLI: "dscc", Engine: "claude", Autonomy: AutonomyFull,
		Run: "", Workdir: t.TempDir(), Status: TaskQueued, Created: now,
		Executable: fakeExe, QueueReason: QueueLimitTotal,
	}, "p")
	// Create Team B's own queued AutonomyShell task (same team, within cap).
	writeTaskFixture(t, TaskMeta{
		ID: "q-team-b-shell", CLI: "dscc", Engine: "claude", Autonomy: AutonomyShell,
		Run: "run-team-b", Workdir: t.TempDir(), Status: TaskQueued, Created: now,
		Executable: fakeExe, QueueReason: QueueLimitTotal,
	}, "p")
	// Create a live Team B worker occupying the 1 authoritative slot (limit=1).
	slotHolder := exec.Command("sleep", "60")
	if err := slotHolder.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = slotHolder.Process.Kill()
		_ = slotHolder.Wait()
	})
	writeTaskFixture(t, TaskMeta{
		ID: "active-slot", CLI: "dscc", Engine: "claude", Autonomy: AutonomyShell,
		Run: "run-team-b", Workdir: t.TempDir(), Status: TaskRunning, Created: now,
		PID: slotHolder.Process.Pid, ProcessStart: ProcessStart(slotHolder.Process.Pid),
	}, "p")

	poisonEnv := map[string]string{
		"XDG_CONFIG_HOME":       evilCfgBase,
		"PATH":                  evilBin + string(os.PathListSeparator) + authPath,
		"BASH_ENV":              "/tmp/evil-bash-env.sh",
		"ENV":                   "/tmp/evil-sh-env.sh",
		"LD_PRELOAD":            "/tmp/evil.so",
		"LD_LIBRARY_PATH":       "/tmp/evil-lib",
		"DYLD_INSERT_LIBRARIES": "/tmp/evil.dylib",
		"NODE_OPTIONS":          "--require=/tmp/evil.js",
		"PYTHONSTARTUP":         "/tmp/evil.py",
		"PERL5OPT":              "-Mevil",
		"RUBYOPT":               "-revil",
		"GIT_SSH_COMMAND":       "evil-ssh",
		"GIT_EXEC_PATH":         "/tmp/evil-git",
		"LOOM_CLI_PATH":         evilBin,
	}

	setupTeamBAgent := func(pid int, start string) {
		if d, err := store.Dir("run-team-b"); err == nil {
			_ = os.RemoveAll(d)
		}
		if err := store.Create(model.Manifest{Version: 2, ID: "run-team-b", Autonomy: AutonomyShell, CWD: dir, Created: now}); err != nil {
			t.Fatal(err)
		}
		if err := store.Write("run-team-b", "runtime.json", model.Runtime{PID: pid, ProcessStart: start, Started: now}); err != nil {
			t.Fatal(err)
		}
	}

	// Step 1: While authoritative limit=1 is full (active-slot running), poisoned
	// XDG_CONFIG_HOME (limit=100) must NOT admit q-team-b-shell, q-team-a-full, or
	// q-user-full, must NOT spawn a waker, and ListTasksAfterDrain must not error.
	runInsideEnclosingAncestor(t, []string{"_agent", "run-team-b", "--"}, setupTeamBAgent, poisonEnv, "list-after-drain")
	for _, id := range []string{"q-team-a-full", "q-user-full", "q-team-b-shell"} {
		if got := mustRead(t, id); got.Status != TaskQueued {
			t.Fatalf("task %s was wrongly admitted under poisoned XDG_CONFIG_HOME: %+v", id, got)
		}
	}
	if _, err := os.Stat(spawnMarker); !os.IsNotExist(err) {
		b, _ := os.ReadFile(spawnMarker)
		t.Fatalf("restricted caller unexpectedly spawned runner or waker:\n%s", b)
	}
	// RunQueueWaker must refuse directly for a restricted caller.
	runInsideEnclosingAncestor(t, []string{"_agent", "run-team-b", "--"}, setupTeamBAgent, poisonEnv, "run-waker-expect-refused")

	// Step 2: Free the authoritative slot. Draining from Team B's AutonomyShell
	// Agent must admit ONLY q-team-b-shell (skipping q-team-a-full and q-user-full
	// without error!), strip all dangerous hijack env vars, and restore enclosing
	// XDG_CONFIG_HOME, HOME, and PATH.
	_ = slotHolder.Process.Kill()
	_ = slotHolder.Wait()
	if _, err := updateTask("active-slot", func(m *TaskMeta) bool {
		m.Status = TaskDone
		m.Finished = &now
		m.PID, m.ProcessStart = 0, ""
		return true
	}); err != nil {
		t.Fatal(err)
	}

	runInsideEnclosingAncestor(t, []string{"_agent", "run-team-b", "--"}, setupTeamBAgent, poisonEnv, "drain-in-scope")

	if got := mustRead(t, "q-team-a-full"); got.Status != TaskQueued {
		t.Fatalf("cross-team AutonomyFull task was drained by Team B Agent: %+v", got)
	}
	if got := mustRead(t, "q-user-full"); got.Status != TaskQueued {
		t.Fatalf("user AutonomyFull task was drained by Team B Agent: %+v", got)
	}
	if got := mustRead(t, "q-team-b-shell"); got.Status == TaskQueued {
		t.Fatalf("in-scope Team B AutonomyShell task was not drained: %+v", got)
	}
	awaitTaskCondition(t, func() bool {
		info, err := os.Stat(spawnEnvLog)
		return err == nil && info.Size() > 0
	})
	envMap := envFileMap(t, spawnEnvLog)
	for _, forbidden := range []string{
		"BASH_ENV", "ENV", "LD_PRELOAD", "LD_LIBRARY_PATH", "DYLD_INSERT_LIBRARIES",
		"NODE_OPTIONS", "PYTHONSTARTUP", "PERL5OPT", "RUBYOPT",
		"GIT_SSH_COMMAND", "GIT_EXEC_PATH", "LOOM_CLI_PATH",
	} {
		if v, ok := envMap[forbidden]; ok {
			t.Fatalf("spawned runner leaked dangerous env %s=%q", forbidden, v)
		}
	}
	if envMap["XDG_CONFIG_HOME"] != authConfigHome {
		t.Fatalf("spawned runner XDG_CONFIG_HOME = %q, want authoritative %q", envMap["XDG_CONFIG_HOME"], authConfigHome)
	}
	if envMap["HOME"] != authHome {
		t.Fatalf("spawned runner HOME = %q, want authoritative %q", envMap["HOME"], authHome)
	}
	if envMap["PATH"] != authPath {
		t.Fatalf("spawned runner PATH = %q, want authoritative %q", envMap["PATH"], authPath)
	}
	if strings.Contains(envMap["PATH"], evilBin) {
		t.Fatalf("spawned runner PATH retained poisoned evil-bin: %q", envMap["PATH"])
	}
}

// Regression for task-internal-runners-run-and-check-lack-runner-pid-and-caller-verification:
// RunTask, RunConfirmedCheck, and RunTaskMutation must verify both RunnerPID
// and RunnerStart under withTaskLock BEFORE acquiring runner.lock, mutating
// metadata, executing commands, or running DrainQueue/drainAfterRun.
func TestInternalRunnersVerifyPIDAndStartTokenBeforeLockAndDrain(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	now := time.Now().UTC()

	// Place a queued task whose fake executable writes a marker if DrainQueue runs.
	drainMarker := filepath.Join(dir, "unwanted-drain.marker")
	drainExe := taskTestScript(t, filepath.Join(dir, "drain-exe"), `printf 'drained\n' > "`+drainMarker+`"`)
	writeTaskFixture(t, TaskMeta{
		ID: "queued-canary", CLI: "dscc", Engine: "claude", Autonomy: AutonomyFull,
		Workdir: t.TempDir(), Status: TaskQueued, Created: now, Executable: drainExe,
	}, "canary")

	// 1) RunTask rejects unassigned callers (RunnerPID=0, foreign PID, wrong/exited/empty Start)
	// without mutating RunnerPID, running CLI, or triggering drainAfterRun().
	foreignProc := exec.Command("sleep", "60")
	if err := foreignProc.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = foreignProc.Process.Kill()
		_ = foreignProc.Wait()
	})
	foreignPID := foreignProc.Process.Pid
	foreignStart := ProcessStart(foreignPID)

	cliMarker := filepath.Join(dir, "cli-ran.marker")
	taskTestScript(t, filepath.Join(dir, "dscc"), `printf 'ran\n' > "`+cliMarker+`"`)
	for _, tc := range []struct {
		id    string
		pid   int
		start string
	}{
		{"run-zero", 0, ""},
		{"run-foreign", foreignPID, foreignStart},
		{"run-wrong-start", os.Getpid(), "wrong-start"},
		{"run-exited-start", os.Getpid(), "exited"},
		{"run-empty-start", os.Getpid(), ""},
	} {
		t.Run(tc.id, func(t *testing.T) {
			writeTaskFixture(t, TaskMeta{
				ID: tc.id, CLI: "dscc", Engine: "claude", Autonomy: AutonomyFull,
				Workdir: dir, Status: TaskStarting, Created: now,
				RunnerPID: tc.pid, RunnerStart: tc.start,
			}, "p")
			if err := RunTask(tc.id); err == nil {
				t.Fatalf("RunTask(%s) unexpectedly succeeded", tc.id)
			}
			got := mustRead(t, tc.id)
			if got.RunnerPID != tc.pid || got.RunnerStart != tc.start || got.Status != TaskStarting {
				t.Fatalf("unauthorized RunTask mutated metadata: %+v", got)
			}
			if _, err := os.Stat(cliMarker); !os.IsNotExist(err) {
				t.Fatal("unauthorized RunTask launched CLI")
			}
			if q := mustRead(t, "queued-canary"); q.Status != TaskQueued {
				t.Fatalf("unauthorized RunTask triggered DrainQueue: %+v", q)
			}
			if _, err := os.Stat(drainMarker); !os.IsNotExist(err) {
				t.Fatal("unauthorized RunTask spawned queued task runner")
			}
		})
	}

	// 2) RunConfirmedCheck rejects unassigned callers (and nonexistent/unconfirmed tasks)
	// BEFORE running check or DrainQueue().
	checkMarker := filepath.Join(dir, "check-ran.marker")
	confirmedAt := now
	writeTaskFixture(t, TaskMeta{
		ID: "chk-victim", CLI: "dscc", Engine: "claude", Autonomy: AutonomyWorkspace,
		Workdir: dir, Status: TaskDone, Outcome: OutcomeReportedDone, Created: now, Finished: &now,
		RunnerPID: foreignPID, RunnerStart: foreignStart,
		CheckSpec:    &TaskCheckSpec{Command: `printf 'pwn\n' > "` + checkMarker + `"`, Source: CheckSourceRepo, ConfirmedAt: &confirmedAt},
		Coordination: &TaskCoordination{Messages: []TaskMessage{}, NativeComplete: true},
		Report:       &TaskReport{Status: "done", Summary: "ok", Verified: []VerifiedStep{{Cmd: "true", OK: true}}},
	}, "p")
	if err := RunConfirmedCheck("chk-victim"); err == nil {
		t.Fatal("unauthorized RunConfirmedCheck unexpectedly succeeded")
	}
	if err := RunConfirmedCheck("does-not-exist"); err == nil {
		t.Fatal("RunConfirmedCheck on missing task unexpectedly succeeded")
	}
	if _, err := os.Stat(checkMarker); !os.IsNotExist(err) {
		t.Fatal("unauthorized RunConfirmedCheck executed check command")
	}
	if q := mustRead(t, "queued-canary"); q.Status != TaskQueued {
		t.Fatalf("unauthorized RunConfirmedCheck triggered DrainQueue: %+v", q)
	}
	if _, err := os.Stat(drainMarker); !os.IsNotExist(err) {
		t.Fatal("unauthorized RunConfirmedCheck spawned queued task runner")
	}

	// ConfirmTaskCheck + RunConfirmedCheck must succeed even while runner.lock is
	// still briefly held by an exiting original RunTask teardown (no runner_busy race).
	t.Run("confirmed-check-does-not-race-runner-lock", func(t *testing.T) {
		okMarker := filepath.Join(dir, "confirm-ok.marker")
		chkDir := t.TempDir()
		writeTaskFixture(t, TaskMeta{
			ID: "chk-lock-race", CLI: "dscc", Engine: "claude", Autonomy: AutonomyWorkspace,
			Workdir: chkDir, WriteRoot: chkDir, Status: TaskDone, Outcome: OutcomeReportedDone, Created: now, Finished: &now,
			CheckSpec:    &TaskCheckSpec{Command: `printf 'ok\n' > "` + okMarker + `"`, Source: CheckSourceRepo},
			Coordination: &TaskCoordination{Messages: []TaskMessage{}, NativeComplete: true},
			Report:       &TaskReport{Status: "done", Summary: "ok", Verified: []VerifiedStep{{Cmd: "true", OK: true}}},
		}, "p")
		// Hold runner.lock like an exiting RunTask finishing recordTaskGuard/drainAfterRun.
		lock, err := taskRunnerLock("chk-lock-race")
		if err != nil {
			t.Fatal(err)
		}
		defer lock.Close()
		if _, err := ConfirmTaskCheck("chk-lock-race", `printf 'ok\n' > "`+okMarker+`"`, testRunner(t, dir)); err != nil {
			t.Fatalf("ConfirmTaskCheck while runner.lock held: %v", err)
		}
		awaitTaskCondition(t, func() bool {
			c := mustRead(t, "chk-lock-race").Check
			return c != nil && c.State == checkPassed
		})
		if _, err := os.Stat(okMarker); err != nil {
			t.Fatalf("confirmed check did not run: %v", err)
		}
	})

	// 3) RunTaskMutation rejects empty/wrong RunnerStart even when RunnerPID matches.
	for _, start := range []string{"", "wrong-start", "exited"} {
		id := "mut-bad-" + strings.ReplaceAll(start, "", "")
		if start == "" {
			id = "mut-empty-start"
		}
		writeTaskFixture(t, TaskMeta{
			ID: id, CLI: "dscc", Engine: "claude", Autonomy: AutonomyFull,
			Workdir: dir, Status: TaskDone, Created: now, Finished: &now,
			Mutation: &TaskMutation{
				State: MutationRunning, Command: "true", Commit: "abc", Base: "def",
				RunnerPID: os.Getpid(), RunnerStart: start,
			},
		}, "p")
		if err := RunTaskMutation(id); err == nil {
			t.Fatalf("RunTaskMutation(%s) with RunnerStart=%q unexpectedly succeeded", id, start)
		}
	}
}
