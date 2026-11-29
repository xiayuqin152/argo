package main

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/control"
)

func activeWaitFixture(id, run string) providers.TaskMeta {
	m := summaryTestMeta(id)
	m.Run, m.Status, m.Prev, m.Again = run, providers.TaskStarting, "", ""
	return m
}

func TestTaskWaitActiveParserAndEmpty(t *testing.T) {
	if isolate(t) {
		return
	}
	state := inboxEnvironment(t)
	for _, args := range [][]string{
		{"--active"}, {"--active", "--run", ""},
		{"--active", "--run", "team", "id"},
		{"--active", "--run", "team", "--family", "family"},
		{"--active", "--run", "team", "--family", ""},
		{"--active", "--run", "team", "--name", "name"},
		{"--active", "--run", "team", "--name", ""},
		{"--active", "--run", "team", "--team", "name"},
		{"--active", "--run", "team", "--team", ""},
		{"--active", "--run", "team", "--team="},
		{"--run", "team"}, {"--active", "--run", "team", "--timeout", "bad"},
	} {
		before := inboxState(t, state)
		out, err := capture(t, func() error { return taskWait(args) })
		if control.ExitCode(err) != 2 || out != "" || !reflect.DeepEqual(before, inboxState(t, state)) {
			t.Fatalf("usage %v: output=%q err=%v", args, out, err)
		}
	}
	for _, any := range []bool{false, true} {
		args := []string{"--run", "empty", "--active", "--summary", "--timeout", "1ms"}
		want := "[]"
		if any {
			args = append(args, "--any")
			want = `{"pending":[],"ready":[]}`
		}
		out, err := capture(t, func() error { return taskWait(args) })
		if err != nil || strings.TrimSpace(out) != want {
			t.Fatalf("empty: %q %v", out, err)
		}
	}
	t.Setenv("LOOM_RUN_ID", "forged")
	if _, err := providers.SelectActiveTaskIDs("other", false); err == nil {
		t.Fatal("environment run override accepted")
	}
}

func TestTaskWaitActiveTeamSelectionAndReadOnly(t *testing.T) {
	if isolate(t) {
		return
	}
	state := inboxEnvironment(t)
	old := model.Manifest{ID: "old", WorkspaceID: "ws", NativeHome: state, RootSessionID: "native",
		Transcript: filepath.Join(state, "sessions", "native.jsonl"), Profile: model.Profile{Engine: "codex"}, Created: time.Now().Add(-time.Hour)}
	resumed, fork := old, old
	resumed.ID, resumed.Resume, resumed.Created = "resumed", true, time.Now()
	fork.ID, fork.RootSessionID, fork.Created = "fork", "other-native", time.Now()
	for _, m := range []model.Manifest{old, resumed, fork} {
		if err := store.Create(m); err != nil {
			t.Fatal(err)
		}
	}
	for _, m := range []providers.TaskMeta{activeWaitFixture("a", old.ID), activeWaitFixture("b", resumed.ID),
		activeWaitFixture("foreign", fork.ID), activeWaitFixture("other", "unrelated")} {
		if m.ID == "a" {
			m.RunnerPID, m.RunnerStart = os.Getpid(), providers.ProcessStart(os.Getpid())
		}
		writeTeamTask(t, m)
	}
	settled := summaryTestMeta("settled")
	settled.Run, settled.Report.Status = old.ID, "partial"
	writeTeamTask(t, settled)
	checking := summaryTestMeta("checking")
	checking.Run, checking.RunnerPID, checking.RunnerStart = old.ID, os.Getpid(), providers.ProcessStart(os.Getpid())
	checking.CheckSpec = &providers.TaskCheckSpec{Command: "never-run", Source: providers.CheckSourceTask}
	checking.Check = &providers.TaskCheck{State: "running", Started: time.Now()}
	writeTeamTask(t, checking)
	before := inboxState(t, state)
	ids, err := providers.SelectActiveTaskIDs(resumed.ID, false)
	if err != nil || !slices.Equal(ids, []string{"a", "b", "checking"}) {
		t.Fatalf("trusted team selection: %v %v", ids, err)
	}
	ids, err = providers.SelectActiveTaskIDs(resumed.ID, true)
	if err != nil || !slices.Equal(ids, []string{"a", "b"}) {
		t.Fatalf("process-only selection: %v %v", ids, err)
	}
	if _, err := providers.SelectActiveTaskIDs(fork.ID, false); err == nil {
		t.Fatal("verified task caller crossed into a fork")
	}
	if !reflect.DeepEqual(before, inboxState(t, state)) {
		t.Fatal("selection changed published state")
	}
}

func TestTaskWaitActiveAnyQuestionsQueueAndTimeout(t *testing.T) {
	if isolate(t) {
		return
	}
	state := inboxEnvironment(t)
	question := activeWaitFixture("question", "team")
	m := inboxMessage(question.ID, "question", 1)
	m.Question = &providers.TaskQuestion{Text: "choose next action", Blocking: true}
	question.Coordination.Messages, question.Coordination.AckedThrough = []providers.TaskMessage{m}, 0
	queued := activeWaitFixture("queued", "team")
	queued.Status, queued.Executable, queued.Workdir = providers.TaskQueued, "/bin/false", state
	for _, task := range []providers.TaskMeta{question, queued, activeWaitFixture("pending", "team"), activeWaitFixture("foreign", "other")} {
		writeTeamTask(t, task)
	}
	// Any accidental queue dispatch errors immediately, instead of starting a
	// worker. Transcript paths are FIFOs: observation must never open them.
	dir, _ := providers.TasksDir()
	if err := os.Mkdir(filepath.Join(dir, ".queue.lock"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"events.jsonl", "result.txt", "output.txt"} {
		path, _ := providers.TaskFile(question.ID, name)
		if err := syscall.Mkfifo(path, 0600); err != nil {
			t.Fatal(err)
		}
	}
	before := inboxState(t, state)
	for _, mode := range []string{"--summary", "--json", ""} {
		args := []string{"--run", "team", "--active", "--any", "--timeout", "1ms"}
		if mode != "" {
			args = append(args, mode)
		}
		out, err := capture(t, func() error { return taskWait(args) })
		if control.ExitCode(err) != 3 || !strings.Contains(out, m.ID) || strings.Contains(out, "foreign") {
			t.Fatalf("question %s: %q %v", mode, out, err)
		}
		if mode != "" {
			var view struct {
				Ready   []taskSummary `json:"ready"`
				Pending []string      `json:"pending"`
			}
			if err := json.Unmarshal([]byte(out), &view); err != nil || len(view.Ready) != 1 || view.Ready[0].ID != question.ID || !slices.Equal(view.Pending, []string{"pending", "queued"}) {
				t.Fatalf("ready/pending: %q %v", out, err)
			}
		}
	}
	_, err := capture(t, func() error {
		return taskWait([]string{"--run", "team", "--active", "--summary", "--any", "--process-only", "--timeout", "1ms"})
	})
	if control.ExitCode(err) != 124 {
		t.Fatalf("process-only question must stay pending: %v", err)
	}
	if !reflect.DeepEqual(before, inboxState(t, state)) {
		t.Fatal("wait changed metadata/queue/ack or opened transcript")
	}
}

func TestTaskWaitActiveFrozenExecutionsRetainTerminalResults(t *testing.T) {
	if isolate(t) {
		return
	}
	inboxEnvironment(t)
	for _, status := range []string{"done", "partial", "blocked", "failed", "protocol", "unreported"} {
		t.Run(status, func(t *testing.T) {
			m := activeWaitFixture("original-"+status, status)
			m.SessionID, m.Engine, m.Profile, m.CLI = "native-session", "codex", "fake-profile", "fake-cc"
			m.Workdir, m.NativeHome = t.TempDir(), t.TempDir()
			writeTeamTask(t, m)
			ids, err := providers.SelectActiveTaskIDs(status, false)
			if err != nil || !slices.Equal(ids, []string{m.ID}) {
				t.Fatalf("selection: %v %v", ids, err)
			}
			// These are created after selection, including an automatic
			// successor. None may replace the frozen execution's identity.
			next := m
			next.ID = "successor-" + status
			next.Prev, next.AutoReason, next.Resume = m.ID, "unreported", true
			m.Status, m.AutoNext, m.AutoPending = providers.TaskDone, next.ID, true
			switch status {
			case "partial", "blocked":
				m.Report.Status = status
			case "failed":
				m.Status = providers.TaskFailed
			case "protocol":
				m.Coordination.Error = "invalid frame"
			case "unreported":
				m.Report = nil
			}
			m.ReportFile = "research/report.md"
			writeTeamTask(t, next)
			writeTeamTask(t, activeWaitFixture("new-"+status, status))
			writeTeamTask(t, m)
			rows, err := providers.WaitTaskExecutions(ids, time.Second, false, true)
			if err != nil || len(rows) != 1 || rows[0].ID != m.ID || rows[0].ReportFile != m.ReportFile {
				t.Fatalf("frozen result: %+v %v", rows, err)
			}
			want := map[string]int{"done": 0, "partial": 4, "blocked": 3, "failed": 1, "protocol": 1, "unreported": 4}[status]
			out, err := capture(t, func() error { return printWaitAny(rows, true, true, false, false, nil, true) })
			if control.ExitCode(err) != want || !strings.Contains(out, m.ID) || strings.Contains(out, `"id":"successor-`) || !strings.Contains(out, m.ReportFile) {
				t.Fatalf("terminal result %s: %q %v", status, out, err)
			}
		})
	}
	if rows, err := providers.WaitTaskExecutions([]string{"deleted"}, time.Millisecond, false, true); !errors.Is(err, os.ErrNotExist) || len(rows) != 1 {
		t.Fatalf("disappeared execution was silently dropped: %+v %v", rows, err)
	}
}

func TestTaskWaitActiveDamageAndSchema(t *testing.T) {
	if isolate(t) {
		return
	}
	state := inboxEnvironment(t)
	writeTeamTask(t, activeWaitFixture("ours", "team"))
	writeTeamTask(t, activeWaitFixture("private-foreign-id", "foreign"))
	path, _ := providers.TaskFile("private-foreign-id", "meta.json")
	if err := os.WriteFile(path, []byte("broken"), 0600); err != nil {
		t.Fatal(err)
	}
	before := inboxState(t, state)
	out, err := capture(t, func() error { return taskWait([]string{"--active", "--run", "team", "--summary"}) })
	if err == nil || out != "" || !strings.Contains(err.Error(), "1 unreadable") || strings.Contains(err.Error(), "private-foreign-id") || strings.Contains(err.Error(), state) || !reflect.DeepEqual(before, inboxState(t, state)) {
		t.Fatalf("damaged membership: %q %v", out, err)
	}
	var schema strings.Builder
	if err := argoAgentContext([]string{"--group", "task"}, &schema, io.Discard); err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Commands []struct {
			Command string `json:"command"`
			Flags   []struct {
				Name       string `json:"name"`
				Type       string `json:"type"`
				TakesValue bool   `json:"takesValue"`
			} `json:"flags"`
		} `json:"commands"`
	}
	if err := json.Unmarshal([]byte(schema.String()), &doc); err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, cmd := range doc.Commands {
		if cmd.Command == "task wait" {
			for _, flag := range cmd.Flags {
				if flag.Name == "--active" && flag.Type == "boolean" && !flag.TakesValue {
					count++
				}
			}
		}
	}
	if count != 1 || !strings.Contains(taskHelp, "task wait --run RUN --active") {
		t.Fatal("active wait is not discoverable in help/schema")
	}
}
