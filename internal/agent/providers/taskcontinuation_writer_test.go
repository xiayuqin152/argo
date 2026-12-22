package providers

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
	"loom/internal/testisolate"
)

func continuationWriterProcess(t *testing.T) model.Runtime {
	t.Helper()
	cmd := exec.Command("/bin/cat")
	input, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { input.Close(); cmd.Wait() })
	rt := model.Runtime{PID: cmd.Process.Pid, ProcessStart: ProcessStart(cmd.Process.Pid), Started: time.Now()}
	if rt.ProcessStart == "" {
		t.Fatal("fixture process has no start identity")
	}
	return rt
}

// The Lead and the invoker are separate processes. Recording the test PID
// as the Lead would accidentally exercise the ancestry exemption instead.
func continuationWriterTeam(t *testing.T, dir string) (model.Manifest, model.Manifest, model.Runtime, model.Runtime) {
	t.Helper()
	home := filepath.Join(dir, ".codex")
	old := model.Manifest{Version: 1, ID: "original-lead", Created: time.Now().Add(-time.Hour), WorkspaceID: "workspace", CWD: dir,
		Profile: model.Profile{Engine: "codex", Command: "codex"}, NativeHome: home, Leader: true,
		RootSessionID: "lead-native", Transcript: filepath.Join(home, "sessions", "lead-native.jsonl")}
	if err := store.Create(old); err != nil {
		t.Fatal(err)
	}
	resumed := old
	resumed.ID, resumed.Created, resumed.Resume, resumed.TeamID = "resumed-lead", old.Created.Add(time.Minute), true, old.ID
	if err := store.Create(resumed); err != nil {
		t.Fatal(err)
	}
	oldRT, resumedRT := continuationWriterProcess(t), continuationWriterProcess(t)
	ended := time.Now()
	oldExited := oldRT
	oldExited.Exited = &ended
	if err := store.Write(old.ID, "runtime.json", oldExited); err != nil {
		t.Fatal(err)
	}
	if err := store.Write(resumed.ID, "runtime.json", resumedRT); err != nil {
		t.Fatal(err)
	}
	if caller, err := AgentRunFromPeer(os.Getpid()); err != nil || caller != "" {
		t.Fatalf("fixture invoker is an Agent: %q %v", caller, err)
	}
	return old, resumed, oldRT, resumedRT
}

func TestResumedWriterSendAndHandoffFromNonLead(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	old, _, _, _ := continuationWriterTeam(t, dir)
	for _, cli := range []string{"claude", "gemcc"} {
		fakeCLI(t, filepath.Join(dir, cli), filepath.Join(dir, cli+"-record"), jsonLines(t, claudeStream(reportBlock, false)...), "", "", 0)
	}
	runner := testRunner(t, dir)
	parent, level := "original-parent", 2
	orig := TaskMeta{ID: "original-writer", Run: old.ID, Team: "named-team", ParentTaskID: &parent, Level: &level,
		CLI: "claude", Engine: "claude", Workdir: dir, SessionID: "writer-native", Status: TaskDone}
	path := writeTaskFixture(t, orig, "implement")
	before, err := os.ReadFile(filepath.Join(path, "meta.json"))
	if err != nil {
		t.Fatal(err)
	}
	next := tasker{t}.await(SendTask(orig.ID, "continue after review", runner))
	handoff := tasker{t}.await(AgainTask(next.ID, TaskSpec{CLI: "gemcc", Handoff: true}, runner))
	for _, round := range []TaskMeta{next, handoff} {
		if round.Status != TaskDone || round.Run != old.ID || FamilyID(round) != orig.ID || round.Team != orig.Team || round.ForceShared ||
			round.ParentTaskID == nil || *round.ParentTaskID != parent || round.Level == nil || *round.Level != level {
			t.Fatalf("continuation changed ownership or failed: %+v", round)
		}
	}
	if handoff.CLI != "gemcc" || handoff.Again != next.ID || next.Prev != orig.ID {
		t.Fatalf("handoff/send paths not exercised: %+v %+v", next, handoff)
	}
	after, err := os.ReadFile(filepath.Join(path, "meta.json"))
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("original execution was rewritten: %v", err)
	}
}

func TestResumedWriterAutoContinueFromRunner(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	old, resumed, oldRT, resumedRT := continuationWriterTeam(t, dir)
	ended := time.Now()
	resumedExited := resumedRT
	resumedExited.Exited = &ended
	if err := store.Write(resumed.ID, "runtime.json", resumedExited); err != nil {
		t.Fatal(err)
	}
	if err := store.Write(old.ID, "runtime.json", oldRT); err != nil {
		t.Fatal(err)
	}
	runner := autoFake(t, dir, "text", "done")
	// Hold the first CLI until the Lead has moved from R0 to R1, then let
	// the real detached runner finish and start the automatic continuation.
	release := testisolate.NewGate(t)
	cli := filepath.Join(dir, "claude")
	b, err := os.ReadFile(cli)
	if err != nil {
		t.Fatal(err)
	}
	b = bytes.Replace(b, []byte("#!/bin/sh\n"), []byte("#!/bin/sh\n"+release.Command()+" || exit $?\n"), 1)
	if err := os.WriteFile(cli, b, 0700); err != nil {
		t.Fatal(err)
	}
	var first TaskMeta
	t.Cleanup(func() {
		release.Release()
		if first.ID == "" {
			return
		}
		// Let each detached runner finish its own CLI Wait and continuation
		// before the test store's Scope fallback can terminate it.
		if _, err := WaitTasks([]string{first.ID}, 8*time.Second); err != nil {
			if err := StopTask(first.ID); err != nil {
				t.Error(err)
			}
		}
		tasks, err := ListTasks()
		if err != nil {
			t.Error(err)
			return
		}
		for _, meta := range tasks {
			if !meta.Ended() {
				if err := StopTask(meta.ID); err != nil {
					t.Error(err)
				}
			}
			if _, err := waitTask(meta.ID, 4*time.Second); err != nil {
				t.Error(err)
			}
			if meta.RunnerPID > 0 {
				if err := waitAdmissionTestActor(meta.RunnerPID); err != nil {
					t.Error(err)
				}
			}
		}
		awaitNoWaker(t)
	})
	first, err = StartTaskSpec(TaskSpec{CLI: "claude", Workdir: dir, Run: old.ID, Prompt: "implement", AutoLimit: 1, AutoLeft: 1}, runner)
	if err != nil {
		t.Fatal(err)
	}
	oldRT.Exited = &ended
	if err := store.Write(old.ID, "runtime.json", oldRT); err != nil {
		t.Fatal(err)
	}
	if err := store.Write(resumed.ID, "runtime.json", resumedRT); err != nil {
		t.Fatal(err)
	}
	release.Release()
	got, err := WaitTaskResults([]string{first.ID}, 20*time.Second)
	if err != nil || len(got) != 1 {
		t.Fatalf("automatic continuation: %+v %v", got, err)
	}
	last := got[0]
	if last.ID == first.ID || last.Prev != first.ID || last.AutoRound != 1 || last.Outcome != OutcomeReportedDone || last.Run != old.ID || FamilyID(last) != first.ID || last.ForceShared {
		t.Fatalf("runner continuation did not retain ownership: %+v", last)
	}
	if last.RunnerPID == os.Getpid() || last.RunnerPID == resumedRT.PID || first.RunnerPID == last.RunnerPID {
		t.Fatalf("runner/Lead process identities were conflated: %+v %+v", first, last)
	}
}

func TestResumedWriterLeadCLIProcess(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, mode := range []string{"normal", "queued"} {
		t.Run(mode, func(t *testing.T) { resumedWriterLeadCLIProcess(t, mode == "queued") })
	}
}

// Only this fixture's CLI probe samples the controlled usage file; the
// existing generic probe and production admission keep their own behavior.
func TestResumedWriterLeadCLIProbeProcess(t *testing.T) {
	if os.Getenv("ARGO_TASK_SEND_PROBE") != "1" {
		return
	}
	readTaskUsage = func(context.Context) (TaskUsage, error) { return readTestUsage(os.Getenv("LOOM_TASK_TEST_USAGE")) }
	TestTaskSendProbeProcess(t)
}

func resumedWriterLeadCLIProcess(t *testing.T, queued bool) {
	t.Helper()
	dir := taskTestEnvironment(t)
	old, resumed, _, _ := continuationWriterTeam(t, dir)
	// This process is the live Lead wrapper; the CLI calling SendTask is
	// a separate child, so its real process ancestry establishes identity.
	if err := store.Write(resumed.ID, "runtime.json", model.Runtime{PID: os.Getpid(), ProcessStart: ProcessStart(os.Getpid())}); err != nil {
		t.Fatal(err)
	}
	fakeCLI(t, filepath.Join(dir, "claude"), filepath.Join(dir, "record"), jsonLines(t, claudeStream(reportBlock, false)...), "", "", 0)
	runner := testRunner(t, dir)
	writeTaskFixture(t, TaskMeta{ID: "parent", Run: old.ID, CLI: "claude", Engine: "claude", Autonomy: AutonomyFull, Workdir: dir, SessionID: "writer-native", Status: TaskDone}, "implement")
	usage := filepath.Join(dir, "usage")
	if queued {
		writeTestUsage(t, usage, 100, 100)
	} else {
		writeTestUsage(t, usage, 1, 1)
	}
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, "-test.run=^TestResumedWriterLeadCLIProbeProcess$", "-test.timeout=20s")
	cmd.WaitDelay = time.Second
	cmd.Env = append(os.Environ(), "ARGO_TASK_SEND_PROBE=1", "ARGO_TASK_PROBE_RUNNER="+runner, "LOOM_RUN_ID="+resumed.ID, "LOOM_TASK_TEST_USAGE="+usage)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("Lead's CLI failed: %v %s", err, out)
	}
	id := strings.TrimSpace(string(out))
	t.Cleanup(func() { _ = StopTask(id) })
	initial, err := ReadTask(id)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("initial status=%s runner=%d autonomy=%s workdir=%s", initial.Status, initial.RunnerPID, initial.Autonomy, initial.Workdir)
	if queued {
		if initial.Status != TaskQueued || initial.RunnerPID != 0 || initial.QueueReason != QueueCPU {
			t.Fatalf("probe did not retain the forced queue: %+v", initial)
		}
		writeTestUsage(t, usage, 1, 1)
	} else if initial.Status == TaskQueued || initial.RunnerPID <= 0 {
		t.Fatalf("normal probe did not start a runner: %+v", initial)
	}
	// WaitTasks follows queued admission and runner settlement. The launcher
	// reaps its own runner; an initial queued snapshot has no PID to wait on.
	rounds, err := WaitTasks([]string{id}, 8*time.Second)
	if err != nil || len(rounds) != 1 {
		t.Fatalf("wait for Lead CLI continuation: %+v %v", rounds, err)
	}
	next := rounds[0]
	if next.RunnerPID <= 0 || next.RunnerStart == "" || next.Started == nil || next.Finished == nil || next.Autonomy != AutonomyFull {
		t.Fatalf("continuation has no completed runner identity: %+v", next)
	}
	t.Logf("final status=%s runner=%d run=%s family=%s force_shared=%v started=%s finished=%s", next.Status, next.RunnerPID, next.Run, FamilyID(next), next.ForceShared, next.Started, next.Finished)
	if next.Status != TaskDone || next.Run != old.ID || FamilyID(next) != "parent" || next.ForceShared {
		t.Fatalf("Lead CLI changed continuation identity: %+v", next)
	}
}

func TestResumedWriterContinuationRefusals(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, scenario := range []string{"unknown-caller", "forged-process", "forged-run", "forged-family", "unrelated-writer", "original-still-live", "second-team-writer", "starting-writer", "unreadable-runtime", "foreign-caller"} {
		t.Run(scenario, func(t *testing.T) {
			dir := taskTestEnvironment(t)
			old, resumed, oldRT, _ := continuationWriterTeam(t, dir)
			orig := TaskMeta{ID: "writer", Run: old.ID, CLI: "claude", Engine: "claude", Workdir: dir, SessionID: "writer-native", Status: TaskDone}
			writeTaskFixture(t, orig, "implement")
			next := TaskMeta{ID: "next", TaskID: orig.ID, Prev: orig.ID, Run: old.ID, WriteRoot: dir}
			switch scenario {
			case "unknown-caller", "forged-process":
				next.Prev = ""
				t.Setenv("LOOM_RUN_ID", resumed.ID)
				t.Setenv("LOOM_TASK_ID", orig.ID)
				if scenario == "forged-process" {
					fake := resumed
					fake.ID = "forged-process"
					if err := store.Create(fake); err != nil {
						t.Fatal(err)
					}
					if err := store.Write(fake.ID, "runtime.json", model.Runtime{PID: os.Getpid(), ProcessStart: "wrong-start"}); err != nil {
						t.Fatal(err)
					}
				}
				if _, err := TaskRunIdentity(os.Getpid(), "", resumed.ID); err == nil {
					t.Fatal("environment claim established a caller")
				}
			case "forged-run":
				next.Run = "invented-team"
			case "forged-family":
				next.TaskID = "another-family"
			case "unrelated-writer":
				liveAgent(t, dir)
			case "original-still-live":
				if err := store.Write(old.ID, "runtime.json", oldRT); err != nil {
					t.Fatal(err)
				}
			case "second-team-writer", "starting-writer":
				other := resumed
				other.ID, other.Created = "second-team-writer", time.Now()
				if err := store.Create(other); err != nil {
					t.Fatal(err)
				}
				if scenario == "second-team-writer" {
					if err := store.Write(other.ID, "runtime.json", continuationWriterProcess(t)); err != nil {
						t.Fatal(err)
					}
				}
			case "unreadable-runtime":
				runDir, err := store.Dir(resumed.ID)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(runDir, "runtime.json"), []byte("{truncated"), 0600); err != nil {
					t.Fatal(err)
				}
			case "foreign-caller":
				foreign := old
				foreign.ID, foreign.WorkspaceID = "foreign-caller", "other-workspace"
				if err := store.Create(foreign); err != nil {
					t.Fatal(err)
				}
				if err := store.Write(foreign.ID, "runtime.json", model.Runtime{PID: os.Getpid(), ProcessStart: ProcessStart(os.Getpid())}); err != nil {
					t.Fatal(err)
				}
				t.Setenv("LOOM_RUN_ID", resumed.ID)
				t.Setenv("LOOM_TASK_ID", orig.ID)
				fakeCLI(t, filepath.Join(dir, "claude"), filepath.Join(dir, "record"), "", "", "", 0)
				if _, err := SendTask(orig.ID, "forged caller", "/bin/false"); err == nil || !strings.Contains(err.Error(), "belongs to run") {
					t.Fatalf("foreign caller reached writer exemption: %v", err)
				}
				return
			}
			if err := checkInteractiveWriters(next); !errors.Is(err, ErrInteractiveWriter) {
				t.Fatalf("%s was exempted: %v", scenario, err)
			}
		})
	}
}
