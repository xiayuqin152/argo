package providers

import (
	"context"
	"errors"
	"io"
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

func TestQueuedResumedWriterRechecksLateInteractiveWriter(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, mode := range []string{"late-writer", "single-lead", "readonly", "force-shared", "scheduled"} {
		t.Run(mode, func(t *testing.T) { queuedWriterArrival(t, mode) })
	}
}

// Reuse the original overlap probe's real SendTask child and detached runner.
// Only an occupied slot is synthetic; all writers and their identities are
// independent processes in private HOME/XDG directories and an empty checkout.
func queuedWriterArrival(t *testing.T, mode string) {
	t.Helper()
	dir := taskTestEnvironment(t)
	repo := filepath.Join(dir, "checkout")
	if out, err := exec.Command("git", "init", "--quiet", repo).CombinedOutput(); err != nil {
		t.Fatalf("init private checkout: %v %s", err, out)
	}
	old, resumed, _, _ := continuationWriterTeam(t, repo)
	leadRT := model.Runtime{PID: os.Getpid(), ProcessStart: ProcessStart(os.Getpid()), Started: time.Now()}
	if err := store.Write(resumed.ID, "runtime.json", leadRT); err != nil {
		t.Fatal(err)
	}

	writeTaskConfig(t, `{"tasks":{"limit":1}}`)
	blockRT := continuationWriterProcess(t)
	blockDir := t.TempDir()
	writeTaskFixture(t, TaskMeta{ID: "occupied-slot", CLI: "dscc", Engine: "claude", Autonomy: AutonomyFull,
		Workdir: blockDir, WriteRoot: blockDir, Status: TaskRunning, Created: time.Now(),
		PID: blockRT.PID, ProcessStart: blockRT.ProcessStart}, "private concurrency slot fixture")
	orig := TaskMeta{ID: "parent", Run: old.ID, CLI: "claude", Engine: "claude", Autonomy: AutonomyFull,
		Workdir: repo, SessionID: "writer-native", Status: TaskDone, ForceShared: mode == "force-shared"}
	if mode == "scheduled" {
		orig.Origin = TaskOriginSchedule
	}
	if mode == "readonly" {
		orig.Autonomy = AutonomyReadonly
	}
	writeTaskFixture(t, orig, "private writer fixture")

	releaseTask := testisolate.NewGate(t)
	taskMarker := filepath.Join(repo, "task-started")
	if mode == "readonly" {
		taskMarker = filepath.Join(dir, "task-started")
	}
	t.Setenv("ARRIVAL_PROBE_CHECKOUT", repo)
	t.Setenv("ARRIVAL_PROBE_TASK_MARKER", taskMarker)
	t.Setenv("ARRIVAL_PROBE_AUTONOMY", orig.Autonomy)
	report := "```argo-task\n" + `{"v":1,"kind":"result","report":{"status":"done","summary":"private probe only","changed":[],"commits":[],"verified":[{"cmd":"test -f shared.log","ok":true}],"assumptions":[],"blockers":[]}}` + "\n```"
	cli := filepath.Join(dir, "claude")
	fakeCLI(t, cli, filepath.Join(dir, "record"), jsonLines(t, claudeStream(report, false)...), "", "", 0)
	b, err := os.ReadFile(cli)
	if err != nil {
		t.Fatal(err)
	}
	prefix := `#!/bin/sh
if [ ` + shellSingleQuote(orig.Autonomy) + ` != readonly ]; then
  printf 'task-before\n' >> ` + shellSingleQuote(filepath.Join(repo, "shared.log")) + `
fi
: > ` + shellSingleQuote(taskMarker) + `
` + releaseTask.Command() + ` || exit $?
test -f shared.log || exit 25
`
	if err := os.WriteFile(cli, []byte(strings.Replace(string(b), "#!/bin/sh\n", prefix, 1)), 0700); err != nil {
		t.Fatal(err)
	}
	runner := testRunner(t, dir)
	usage := filepath.Join(dir, "usage")
	writeTestUsage(t, usage, 1, 1)
	t.Setenv("LOOM_TASK_TEST_USAGE", usage)
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, "-test.run=^TestResumedWriterLeadCLIProbeProcess$", "-test.timeout=12s")
	cmd.WaitDelay = time.Second
	cmd.Env = append(os.Environ(), "ARGO_TASK_SEND_PROBE=1", "ARGO_TASK_PROBE_RUNNER="+runner, "LOOM_RUN_ID="+resumed.ID)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("Lead CLI failed: %v %s", err, out)
	}
	id := strings.TrimSpace(string(out))
	t.Cleanup(func() {
		releaseTask.Release()
		cur, err := ReadTask(id)
		if err != nil {
			t.Error(err)
			return
		}
		if !cur.Ended() {
			if err := StopTask(id); err != nil {
				t.Error(err)
			}
		}
		if cur.RunnerPID > 0 {
			if err := waitAdmissionTestActor(cur.RunnerPID); err != nil {
				t.Error(err)
			}
		}
		t.Logf("RUNNER_CLEANED pid=%d start=%s", cur.RunnerPID, cur.RunnerStart)
	})
	initial := mustRead(t, id)
	wantRoot := repo
	if mode == "readonly" {
		wantRoot = ""
	}
	if initial.Status != TaskQueued || initial.RunnerPID != 0 || initial.QueueReason != QueueLimitTotal ||
		initial.Autonomy != orig.Autonomy || initial.Run != old.ID || FamilyID(initial) != "parent" ||
		initial.ForceShared != orig.ForceShared || initial.Origin != orig.Origin || initial.WriteRoot != wantRoot {
		t.Fatalf("not a legally queued resumed writer: %+v", initial)
	}
	if err := checkInteractiveWriters(initial); err != nil {
		t.Fatalf("single resumed Lead must be allowed before arrival: %v", err)
	}
	t.Logf("LEGAL_QUEUE id=%s status=%s reason=%s runner=%d autonomy=%s run=%s family=%s force_shared=%v origin=%s", id,
		initial.Status, initial.QueueReason, initial.RunnerPID, initial.Autonomy, initial.Run, FamilyID(initial), initial.ForceShared, initial.Origin)

	var lateRT model.Runtime
	var input io.WriteCloser
	if mode != "single-lead" {
		// The same actual overlapping-write fixture as the original probe.
		interactive := exec.Command("/bin/sh", "-c", `printf 'interactive-before\n' >> shared.log
: > interactive-ready
IFS= read -r write_signal
printf 'interactive-during\n' >> shared.log
: > interactive-wrote
IFS= read -r release_signal || :`)
		interactive.Dir = repo
		input, err = interactive.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := interactive.Start(); err != nil {
			t.Fatal(err)
		}
		lateRT = model.Runtime{PID: interactive.Process.Pid, ProcessStart: ProcessStart(interactive.Process.Pid), Started: time.Now()}
		t.Cleanup(func() {
			input.Close()
			if err := interactive.Wait(); err != nil {
				t.Error(err)
			}
			t.Logf("INTERACTIVE_CLEANED pid=%d start=%s", lateRT.PID, lateRT.ProcessStart)
		})
		if lateRT.ProcessStart == "" {
			t.Fatal("late writer has no process identity")
		}
		awaitTaskCondition(t, func() bool { _, err := os.Stat(filepath.Join(repo, "interactive-ready")); return err == nil })
		late := resumed
		late.ID, late.Created, late.Title = "late-team-writer", time.Now(), "late private interactive writer"
		if err := store.Create(late); err != nil {
			t.Fatal(err)
		}
		if err := store.Write(late.ID, "runtime.json", lateRT); err != nil {
			t.Fatal(err)
		}
		err := checkInteractiveWriters(initial)
		if mode == "readonly" {
			if err != nil {
				t.Fatalf("readonly has no write root: %v", err)
			}
		} else if !errors.Is(err, ErrInteractiveWriter) || !strings.Contains(err.Error(), late.ID) {
			t.Fatalf("late writer not recognized by current guard: %v", err)
		}
		t.Logf("LATE_WRITER_READY pid=%d start=%s same_team=%s guard=%v", lateRT.PID, lateRT.ProcessStart, late.TeamID, err)
	}
	// No time-based waker exists for limit:total. Only this explicit drain
	// runs after the second writer is ready and the private slot is released.
	if _, err := updateTask("occupied-slot", func(m *TaskMeta) bool {
		now := time.Now().UTC()
		m.Status, m.Finished = TaskDone, &now
		return true
	}); err != nil {
		t.Fatal(err)
	}
	if err := DrainQueue(); err != nil {
		t.Fatal(err)
	}
	cur := mustRead(t, id)
	if cur.Status == TaskQueued {
		t.Fatalf("drain retained queued state instead of deciding admission: %+v", cur)
	}
	awaitTaskCondition(t, func() bool {
		cur = mustRead(t, id)
		_, err := os.Stat(taskMarker)
		return cur.Ended() || cur.Status == TaskRunning && err == nil
	})
	if cur.Ended() {
		if mode != "late-writer" || cur.Status != TaskFailed || !strings.Contains(cur.Error, "write_conflict") ||
			!strings.Contains(cur.Error, "late-team-writer") || cur.Finished == nil || cur.Dispatched != nil || cur.Started != nil ||
			cur.RunnerPID != 0 || cur.PID != 0 || cur.RunnerStart != "" || cur.ProcessStart != "" {
			t.Fatalf("unexpected rejection or spawned a conflicting task: %+v", cur)
		}
		if _, err := os.Stat(taskMarker); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("rejected task wrote its marker: %v", err)
		}
		if !wrapperProcessAlive(leadRT) || !wrapperProcessAlive(lateRT) {
			t.Fatal("rejecting the queued task stopped an original interactive process")
		}
		if shared, err := os.ReadFile(filepath.Join(repo, "shared.log")); err != nil || string(shared) != "interactive-before\n" {
			t.Fatalf("rejected task modified the checkout: %q %v", shared, err)
		}
		if _, err := input.Write([]byte("interactive remains usable\n")); err != nil {
			t.Fatal(err)
		}
		awaitTaskCondition(t, func() bool { _, err := os.Stat(filepath.Join(repo, "interactive-wrote")); return err == nil })
		shared, err := os.ReadFile(filepath.Join(repo, "shared.log"))
		if err != nil || string(shared) != "interactive-before\ninteractive-during\n" || !wrapperProcessAlive(lateRT) {
			t.Fatalf("original interactive writer did not remain usable: %q %v", shared, err)
		}
		t.Logf("REFUSED_BEFORE_SPAWN status=%s runner=%d cli=%d dispatched=%v started=%v interactive_pid=%d interactive_start=%s writes=%q error=%s",
			cur.Status, cur.RunnerPID, cur.PID, cur.Dispatched, cur.Started, lateRT.PID, lateRT.ProcessStart, shared, cur.Error)
		return
	}
	if cur.Autonomy != orig.Autonomy || cur.ForceShared != orig.ForceShared || cur.Origin != orig.Origin || cur.WriteRoot != wantRoot ||
		!wrapperProcessAlive(model.Runtime{PID: cur.PID, ProcessStart: cur.ProcessStart}) || !wrapperProcessAlive(leadRT) ||
		cur.PID == leadRT.PID || mode != "single-lead" && (!wrapperProcessAlive(lateRT) || cur.PID == lateRT.PID) {
		t.Fatalf("not independent live processes with the original policy: %+v lead=%+v late=%+v", cur, leadRT, lateRT)
	}
	wantWrites := "task-before\n"
	if input != nil {
		if _, err := input.Write([]byte("write while task CLI is alive\n")); err != nil {
			t.Fatal(err)
		}
		awaitTaskCondition(t, func() bool { _, err := os.Stat(filepath.Join(repo, "interactive-wrote")); return err == nil })
		wantWrites = "interactive-before\ntask-before\ninteractive-during\n"
		if mode == "readonly" {
			wantWrites = "interactive-before\ninteractive-during\n"
		}
	}
	shared, err := os.ReadFile(filepath.Join(repo, "shared.log"))
	if err != nil || string(shared) != wantWrites || !wrapperProcessAlive(model.Runtime{PID: cur.PID, ProcessStart: cur.ProcessStart}) ||
		input != nil && !wrapperProcessAlive(lateRT) {
		t.Fatalf("missing real process/write evidence: shared=%q want=%q err=%v task=%+v late=%+v", shared, wantWrites, err, cur, lateRT)
	}
	t.Logf("ADMITTED mode=%s task_pid=%d task_start=%s runner_pid=%d runner_start=%s interactive_pid=%d interactive_start=%s writes=%q",
		mode, cur.PID, cur.ProcessStart, cur.RunnerPID, cur.RunnerStart, lateRT.PID, lateRT.ProcessStart, shared)
	releaseTask.Release()
	settled, err := WaitTasks([]string{id}, 8*time.Second)
	if err != nil || len(settled) != 1 || settled[0].Status != TaskDone || settled[0].Outcome != OutcomeReportedDone {
		t.Fatalf("fixture task did not settle cleanly: %+v %v", settled, err)
	}
	t.Logf("TASK_SETTLED status=%s outcome=%s", settled[0].Status, settled[0].Outcome)
	if mode == "late-writer" {
		t.Errorf("write_conflict regression: drain launched a full writer after a second live interactive writer arrived in the same checkout")
	}
}
