package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/control"
	"loom/internal/statefile"
)

func writeTeamTask(t *testing.T, task providers.TaskMeta) {
	t.Helper()
	path, err := providers.TaskFile(task.ID, "meta.json")
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(task)
	if err != nil {
		t.Fatal(err)
	}
	if err := statefile.WriteAtomic(path, b); err != nil {
		t.Fatal(err)
	}
}

func TestTaskCLIResumedTeamListBoardStatusWaitAndSend(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))
	t.Setenv("LOOM_RUN_ID", "")
	t.Setenv("LOOM_TASK_ID", "")
	old := model.Manifest{ID: "original", WorkspaceID: "workspace", Created: time.Now().Add(-time.Hour), Profile: model.Profile{Engine: "codex"},
		NativeHome: dir, RootSessionID: "native", Transcript: filepath.Join(dir, "sessions", "native.jsonl")}
	if err := store.Create(old); err != nil {
		t.Fatal(err)
	}
	resumed := old
	resumed.ID, resumed.Created, resumed.Resume = "resumed", old.Created.Add(time.Minute), true
	if err := store.Create(resumed); err != nil {
		t.Fatal(err)
	}
	writeTeamTask(t, providers.TaskMeta{ID: "original-worker", TaskID: "original-worker", Name: "fix", Run: old.ID, ProtocolVersion: 1,
		Status: providers.TaskDone, Outcome: providers.OutcomeReportedDone, Autonomy: providers.AutonomyFull, Created: old.Created})
	for name, call := range map[string]func() error{
		"list":   func() error { return taskList([]string{"--run", resumed.ID, "--json"}) },
		"board":  func() error { return taskBoard([]string{"--run", resumed.ID, "--json"}) },
		"status": func() error { return taskStatus([]string{"--name", "fix", "--run", resumed.ID, "--json"}) },
		"wait": func() error {
			return taskWait([]string{"--name", "fix", "--run", resumed.ID, "--json", "--process-only"})
		},
	} {
		out, err := capture(t, call)
		if err != nil || !strings.Contains(out, "original-worker") || !strings.Contains(out, `"run"`) || !strings.Contains(out, `"original"`) {
			t.Fatalf("%s did not expose original task: %s %v", name, out, err)
		}
	}
	// send reaches the original record; the fixture has no native session
	// so the command stops before launching anything.
	if err := taskSend([]string{"--name", "fix", "--run", resumed.ID, "-t", "continue"}); err == nil || !strings.Contains(err.Error(), "original-worker has no native session") {
		t.Fatalf("send name did not resolve original task: %v", err)
	}
}

func TestTaskCLIMessagesVerifyCallerBeforeRunClaim(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	q := providers.TaskMessage{ID: "target:r0:1", Seq: 1, TaskFrame: providers.TaskFrame{Version: 1, Kind: "question", Summary: "input",
		Question: &providers.TaskQuestion{Text: "input?", Blocking: true}}}
	writeTeamTask(t, providers.TaskMeta{ID: "target", Run: "team-b", Status: providers.TaskDone, Autonomy: providers.AutonomyFull, ProtocolVersion: 1,
		Coordination: &providers.TaskCoordination{Sequence: 1, Messages: []providers.TaskMessage{q}}})
	caller := providers.TaskMeta{ID: "caller", Run: "team-a", Status: providers.TaskRunning, Autonomy: providers.AutonomyFull,
		PID: os.Getpid(), ProcessStart: providers.ProcessStart(os.Getpid()), ProtocolVersion: 1}
	writeTeamTask(t, caller)
	t.Setenv("LOOM_RUN_ID", "team-b")
	t.Setenv("LOOM_TASK_ID", "target")
	for _, explicit := range []bool{false, true} {
		ack := []string{"target", "--through", q.ID}
		answer := []string{"target", "--question", q.ID, "-t", "yes"}
		if explicit {
			ack, answer = append(ack, "--run", "team-b"), append(answer, "--run", "team-b")
		}
		if err := taskAck(ack); err == nil || !strings.Contains(err.Error(), "caller team") {
			t.Fatalf("ack forged run: %v", err)
		}
		if err := taskAnswer(answer); err == nil || !strings.Contains(err.Error(), "caller team") {
			t.Fatalf("answer forged run: %v", err)
		}
	}
	meta, err := providers.ReadTask("target")
	if err != nil || meta.Coordination.AckedThrough != 0 {
		t.Fatalf("forged calls changed target: %+v %v", meta, err)
	}
	caller.Status, caller.PID = providers.TaskDone, 0
	writeTeamTask(t, caller)
	t.Setenv("LOOM_RUN_ID", "")
	t.Setenv("LOOM_TASK_ID", "")
	if _, err := capture(t, func() error { return taskAck([]string{"target", "--through", q.ID, "--run", "team-b"}) }); err != nil {
		t.Fatalf("human explicit run refused: %v", err)
	}
}

func TestTaskCLIEventsVerifyCallerTeam(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, caller := range []string{"agent", "task", "task-without-run", "terminal"} {
		t.Run(caller, func(t *testing.T) {
			state := inboxEnvironment(t)
			original := model.Manifest{ID: "original", WorkspaceID: "workspace", Created: time.Now().Add(-time.Hour),
				Profile: model.Profile{Engine: "codex"}, NativeHome: state, RootSessionID: "native", Transcript: filepath.Join(state, "native.jsonl")}
			resumed, fork := original, original
			resumed.ID, resumed.Resume, resumed.Created = "resumed", true, time.Now()
			fork.ID, fork.RootSessionID, fork.Created = "fork", "fork-native", time.Now()
			for _, run := range []model.Manifest{original, resumed, fork} {
				if err := store.Create(run); err != nil {
					t.Fatal(err)
				}
			}
			pid := os.Getpid()
			start := providers.ProcessStart(pid)
			switch caller {
			case "agent":
				if err := store.Write(resumed.ID, "runtime.json", model.Runtime{PID: pid, ProcessStart: start, Started: time.Now()}); err != nil {
					t.Fatal(err)
				}
			case "task", "task-without-run":
				task := inboxRecord("caller", resumed.ID)
				if caller == "task-without-run" {
					task.Run = ""
				}
				task.Status, task.PID, task.ProcessStart = providers.TaskRunning, pid, start
				writeTeamTask(t, task)
			}
			t.Setenv("LOOM_RUN_ID", fork.ID)
			t.Setenv("LOOM_TASK_ID", "worker-"+fork.ID)
			for _, run := range []string{original.ID, resumed.ID, fork.ID, ""} {
				id := "worker-" + run
				message := inboxMessage(id, "result", 1)
				message.Report = &providers.TaskReport{Status: "partial", Summary: id + " result"}
				target := inboxRecord(id, run, message)
				allowed := caller == "terminal" || caller == "task-without-run" && run == "" ||
					(caller == "agent" || caller == "task") && (run == resumed.ID || run == original.ID)
				if !allowed {
					// An unauthorized observation must not even refresh a lost runner.
					target.Status, target.Created = providers.TaskStarting, time.Now().Add(-time.Hour)
				}
				writeTeamTask(t, target)
				out, err := capture(t, func() error { return taskCommand([]string{"events", id, "--json", "--wait", "--timeout", "20ms"}) })
				if !allowed {
					if control.ExitCode(err) != control.CodeFailed || out != "" || !strings.Contains(err.Error(), "caller's team") {
						t.Errorf("foreign execution %q: output=%q err=%v", run, out, err)
					}
					if got, err := providers.ReadTaskReadOnly(id); err != nil || got.Status != providers.TaskStarting {
						t.Errorf("foreign execution refreshed: status=%s err=%v", got.Status, err)
					}
					continue
				}
				var view providers.TaskEvents
				if err != nil || json.Unmarshal([]byte(out), &view) != nil || view.ID != id || len(view.Messages) != 1 ||
					view.Messages[0].Report == nil || view.Messages[0].Report.Summary != message.Report.Summary {
					t.Errorf("events for %q: output=%q err=%v", run, out, err)
				}
			}
		})
	}
}
