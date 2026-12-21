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

func TestTaskWaitNamedTeamWithBusyQueue(t *testing.T) {
	if isolate(t) {
		return
	}
	summaryTestEnv(t)
	partial := summaryTestMeta("partial")
	partial.Report.Status = "partial"
	failed := summaryTestMeta("failed")
	failed.Status = providers.TaskFailed
	queued := summaryTestMeta("queued")
	queued.Status, queued.After = providers.TaskQueued, []string{partial.ID}
	for _, task := range []providers.TaskMeta{queued, partial, failed} {
		task.TaskID, task.Name, task.Team = task.ID, task.ID, "review"
		writeTeamTask(t, task)
	}
	dir, err := providers.TasksDir()
	if err != nil {
		t.Fatal(err)
	}
	lock, err := os.OpenFile(filepath.Join(dir, ".queue.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	// Release the fixture lock on regression so the test can report the stall.
	watchdog := time.AfterFunc(2*time.Second, func() { lock.Close() })
	defer watchdog.Stop()

	for _, tc := range []struct {
		extra   []string
		code    int
		ids     []string
		pending []string
	}{
		{nil, 4, []string{queued.ID, partial.ID}, nil},
		{[]string{queued.ID, "--family", queued.ID, "--name", partial.ID, "--any"}, 4, []string{partial.ID}, []string{queued.ID}},
		{[]string{"--name", failed.ID}, 1, []string{queued.ID, partial.ID, failed.ID}, nil},
		{[]string{"--process-only", "--any"}, 0, []string{partial.ID}, []string{queued.ID}},
		{[]string{"--process-only"}, 124, []string{queued.ID, partial.ID}, nil},
	} {
		args := []string{"--team", "review", "--name", queued.ID, "--name", partial.ID, "--summary", "--timeout", "200ms"}
		out, waitErr := capture(t, func() error { return taskWait(append(args, tc.extra...)) })
		if _, err := lock.Stat(); err != nil {
			t.Fatalf("task wait %v stalled while the queue was locked", tc.extra)
		}
		if code := control.ExitCode(waitErr); code != tc.code {
			t.Fatalf("task wait %v: exit=%d, want %d; %s", tc.extra, code, tc.code, out)
		}
		var view struct {
			Ready   []taskSummary `json:"ready"`
			Pending []string      `json:"pending"`
		}
		if tc.pending == nil {
			err = json.Unmarshal([]byte(out), &view.Ready)
		} else {
			err = json.Unmarshal([]byte(out), &view)
		}
		if err != nil || len(view.Ready) != len(tc.ids) || !slices.Equal(view.Pending, tc.pending) {
			t.Fatalf("task wait %v: unexpected snapshots: %s (%v)", tc.extra, out, err)
		}
		for i, row := range view.Ready {
			if row.ID != tc.ids[i] {
				t.Fatalf("task wait %v: got execution %s, want %s", tc.extra, row.ID, tc.ids[i])
			}
		}
	}
}

func TestTaskWaitReportsNewlyBlockedDependency(t *testing.T) {
	if isolate(t) {
		return
	}
	summaryTestEnv(t)
	partial := summaryTestMeta("partial")
	partial.Report.Status = "partial"
	writeTeamTask(t, partial)
	writeTeamTask(t, providers.TaskMeta{ID: "dependent", ProtocolVersion: 1, Status: providers.TaskQueued, After: []string{partial.ID}})
	out, err := capture(t, func() error {
		return taskWait([]string{partial.ID, "dependent", "--summary", "--timeout", "1s"})
	})
	var rows []taskSummary
	if control.ExitCode(err) != 3 || json.Unmarshal([]byte(out), &rows) != nil || len(rows) != 2 ||
		rows[0].Outcome != providers.OutcomePartial || rows[1].Outcome != providers.OutcomeBlocked || rows[1].BlockedReason == "" {
		t.Fatalf("blocked dependency must outrank partial: exit=%d, %s", control.ExitCode(err), out)
	}
}

func TestTaskWaitUnusedAutoContinueBudget(t *testing.T) {
	if isolate(t) {
		return
	}
	summaryTestEnv(t)
	// An unrelated damaged record must not prevent collecting a settled
	// execution that could never have an automatic successor.
	writeTeamTask(t, providers.TaskMeta{ID: "unrelated"})
	path, err := providers.TaskFile("unrelated", "meta.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("broken"), 0600); err != nil {
		t.Fatal(err)
	}
	m := summaryTestMeta("finished")
	m.TaskID, m.Prev, m.Again = m.ID, "", ""
	m.SessionID, m.AutoLimit, m.AutoContinue = "native", 2, 2
	m.Report.Status = "partial"
	writeTeamTask(t, m)
	for _, tc := range []struct {
		args []string
		code int
	}{
		{[]string{m.ID, "--summary"}, 4},
		{[]string{m.ID, "--summary", "--process-only"}, 0},
	} {
		out, err := capture(t, func() error { return taskWait(tc.args) })
		var rows []taskSummary
		if control.ExitCode(err) != tc.code || json.Unmarshal([]byte(out), &rows) != nil ||
			len(rows) != 1 || rows[0].ID != m.ID || rows[0].Outcome != providers.OutcomePartial {
			t.Errorf("wait %v: exit=%d want=%d, output=%q err=%v", tc.args, control.ExitCode(err), tc.code, out, err)
		}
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
