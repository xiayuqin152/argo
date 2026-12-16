package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"loom/internal/agent/providers"
	"loom/internal/control"
)

func summaryTestMeta(id string) providers.TaskMeta {
	return providers.TaskMeta{
		ID: id, TaskID: "exact-family", Prev: "previous-execution", Again: "comparison-execution",
		Status: providers.TaskDone, ProtocolVersion: 1, Autonomy: providers.AutonomyFull, Created: time.Now(),
		Coordination: &providers.TaskCoordination{NativeComplete: true, Sequence: 4, AckedThrough: 4},
		Report:       &providers.TaskReport{Status: "done", Summary: "accepted summary", Verified: []providers.VerifiedStep{{Cmd: "VERIFIED_COMMAND_BODY", OK: true}}},
	}
}

func summaryTestEnv(t *testing.T) {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("LOOM_RUN_ID", "")
	t.Setenv("LOOM_TASK_ID", "")
}

func TestTaskSummaryProjection(t *testing.T) {
	if isolate(t) {
		return
	}
	summaryTestEnv(t)
	m := summaryTestMeta("exact-execution")
	m.Outcome = providers.OutcomePartial
	m.Attempts = 2
	m.AutoNext, m.AutoPending = "exact-auto-successor", true
	m.QueueReason, m.QueueMessage, m.BlockedReason = "check", "queue reason", "dependency blocked"
	m.Error, m.ErrorSummary, m.ErrorCode, m.Gateway = "raw error", "readable error", "stable_error", true
	m.ReportFile, m.ReportError = "research/report.md", "report warning"
	m.Report.Summary = strings.Repeat("界", 250)
	m.Report.Changed = []string{"CHANGED_BODY"}
	m.Report.Verified = []providers.VerifiedStep{{Cmd: "VERIFIED_COMMAND_BODY", OK: true}, {Cmd: "VERIFIED_COMMAND_BODY_2", OK: false}}
	m.Report.Blockers = []string{"report blocker"}
	m.CheckSpec = &providers.TaskCheckSpec{Command: "check", Source: providers.CheckSourceTask}
	code := 7
	m.Check = &providers.TaskCheck{State: "failed", ExitCode: &code, Error: "check error", Log: "/exact/check.log", Tail: []string{"\x1b[31mCHECK_TAIL_BODY\x1b[0m"}}
	questionID := "exact-execution:r2:" + strings.Repeat("q", 240)
	m.Coordination.Messages = []providers.TaskMessage{
		{TaskFrame: providers.TaskFrame{Kind: "question", Question: &providers.TaskQuestion{Text: "old question", Blocking: true}, Blockers: []string{"OLD_RETRY_BLOCKER"}}, ID: "old-question", Source: providers.TaskSource{Retry: 1}},
		{TaskFrame: providers.TaskFrame{Kind: "question", Question: &providers.TaskQuestion{Text: strings.Repeat("问", 250), Blocking: true}, Artifacts: []providers.TaskArtifact{{Path: "ARTIFACT_BODY"}}}, ID: questionID, Seq: 3, Source: providers.TaskSource{Retry: 2}},
		{TaskFrame: providers.TaskFrame{Kind: "question", Question: &providers.TaskQuestion{Text: "nonblocking marker", Blocking: false}}, ID: "second-question", Seq: 4, Source: providers.TaskSource{Retry: 2}},
		{TaskFrame: providers.TaskFrame{Kind: "blocked", Blockers: []string{"one", "two", "three", "four", "five", "six", "seven", strings.Repeat("阻", 250), "nine"}}, Source: providers.TaskSource{Retry: 2}},
	}
	m.Guard = &providers.TaskGuard{Hits: []providers.GuardHit{{Path: "GUARD_PATH_BODY"}}, Total: 200, Unscanned: []string{strings.Repeat("GUARD_PATH_BODY", 2000)}, UnscannedTotal: 97083, Error: "guard budget"}
	m.Crosscheck = []providers.VerifiedCrosscheck{{Cmd: "CROSSCHECK_COMMAND_BODY", Found: "failed"}, {Found: "unknown"}, {Found: "future-state"}}
	before, _ := json.Marshal(m)
	row := summarizeTask(m)
	after, _ := json.Marshal(m)
	if !bytes.Equal(before, after) {
		t.Fatal("summary changed the original evidence")
	}
	if row.ID != m.ID || row.TaskID != m.TaskID || row.Status != m.Status || row.Outcome != m.Outcome || row.Prev != m.Prev || row.Again != m.Again || row.AutoNext != m.AutoNext || row.AutoPending || row.AutoError == "" {
		t.Fatal("execution identity or stale AutoState changed")
	}
	if row.NativeComplete == nil || !*row.NativeComplete || *row.Sequence != 4 || *row.AckedThrough != 4 || row.ErrorCode != "stable_error" || !row.Gateway || row.QueueReason != "check" || row.BlockedReason != "dependency blocked" {
		t.Fatal("control metadata lost")
	}
	if len(row.Questions) != 2 || row.Questions[0].ID != questionID || row.Questions[0].Blocking == nil || !*row.Questions[0].Blocking || row.Questions[1].Blocking == nil || *row.Questions[1].Blocking {
		t.Fatal("current retry question IDs/flags, including acknowledged questions, lost")
	}
	text, err := capture(t, func() error { printStatus(m); return nil })
	if err != nil || strings.Contains(text, "old question") || strings.Contains(text, "OLD_RETRY_BLOCKER") || !strings.Contains(text, "blocked: one") {
		t.Fatalf("status mixed retries: %q, %v", text, err)
	}
	for _, text := range []string{row.Report.Summary, row.Questions[0].Text, row.Blockers[7]} {
		if utf8.RuneCountInString(text) != 200 || !strings.HasSuffix(text, "…") {
			t.Fatal("text truncation is not explicit and rune bounded")
		}
	}
	if row.BlockersTotal != 10 || len(row.Blockers) != 8 || row.BlockersOmitted != 2 || row.Verified.Total != 2 || row.Verified.OK != 1 || row.Verified.Failed != 1 || row.Guard.UnscannedTotal != 97083 || row.Guard.Total != 200 || row.Crosscheck.ByState["unknown"] != 1 || row.Crosscheck.ByState["future-state"] != 1 || row.Crosscheck.Mismatches != 1 {
		t.Fatal("evidence counts changed")
	}
	if row.Check.State != "failed" || *row.Check.ExitCode != 7 || row.Check.Error != "check error" || row.Check.Log != "/exact/check.log" || row.ReportFile != m.ReportFile || row.ReportError != m.ReportError {
		t.Fatal("check/report references lost")
	}
	data, _ := json.Marshal(row)
	for _, body := range []string{"GUARD_PATH_BODY", "CHECK_TAIL_BODY", "ARTIFACT_BODY", "VERIFIED_COMMAND_BODY", "CROSSCHECK_COMMAND_BODY", "CHANGED_BODY", "OLD_RETRY_BLOCKER"} {
		if bytes.Contains(data, []byte(body)) {
			t.Fatalf("large body leaked: %s", body)
		}
	}
	t.Logf("Go DTO fixture: full=%d bytes summary=%d bytes", len(before), len(data))
}

func TestTaskSummaryMissingAndCheckStates(t *testing.T) {
	if isolate(t) {
		return
	}
	summaryTestEnv(t)
	m := summaryTestMeta("missing")
	m.Coordination, m.Report = nil, nil
	m.Status, m.Outcome = "future-status", "future-outcome"
	row := summarizeTask(m)
	data, _ := json.Marshal(row)
	if row.Status != m.Status || row.Outcome != m.Outcome || row.Report != nil || row.Verified != nil || row.Guard != nil || !bytes.Contains(data, []byte(`"native_complete":null`)) || !bytes.Contains(data, []byte(`"sequence":null`)) {
		t.Fatal("unknown metadata inferred as false, none or success")
	}
	m.Coordination = &providers.TaskCoordination{Error: "protocol error", NativeComplete: true, Messages: []providers.TaskMessage{{TaskFrame: providers.TaskFrame{Kind: "result", Report: &providers.TaskReport{Status: "done", Summary: "UNACCEPTED_REPORT"}}}}}
	row = summarizeTask(m)
	if row.Report != nil || row.ProtocolError != "protocol error" {
		t.Fatal("receipt evidence was promoted to an accepted report")
	}
	m.Check = &providers.TaskCheck{State: "unknown-recorded-state", Error: "retained", Log: "retained.log"}
	if got := summarizeTask(m).Check; got.State != m.Check.State || got.Log != m.Check.Log || got.Error != m.Check.Error {
		t.Fatal("recorded unknown check without a spec was mapped to none")
	}
	for _, state := range []string{"none", "waiting", "unconfirmed", "checking", "passed", "failed", "timeout", "error", "future-state", ""} {
		t.Run(state, func(t *testing.T) {
			v := summaryTestMeta("check-" + state)
			v.Outcome = providers.OutcomeReportedDone
			v.CheckSpec = &providers.TaskCheckSpec{Command: "never-run", Source: providers.CheckSourceTask}
			v.Check = &providers.TaskCheck{State: state, Error: "kept error", Log: "kept.log"}
			switch state {
			case "none":
				v.CheckSpec, v.Check = nil, nil
			case "waiting":
				v.Status, v.Check = providers.TaskStarting, nil
			case "unconfirmed":
				v.Autonomy, v.CheckSpec.Source, v.Check = providers.AutonomyReadonly, providers.CheckSourceRepo, nil
			case "checking":
				v.RunnerPID, v.RunnerStart = os.Getpid(), providers.ProcessStart(os.Getpid())
				v.Check.State, v.Check.Started = "running", time.Now()
			}
			writeTeamTask(t, v)
			out, err := capture(t, func() error { return taskStatus([]string{v.ID, "--summary"}) })
			var got taskSummary
			if err != nil || json.Unmarshal([]byte(out), &got) != nil || got.Check.State != state {
				t.Fatalf("check state %q: %q %v", state, out, err)
			}
		})
	}
}

func TestTaskSummaryCLIShapesAndDefaults(t *testing.T) {
	if isolate(t) {
		return
	}
	summaryTestEnv(t)
	m := summaryTestMeta("shape")
	m.Report.Changed = []string{"FULL_CHANGED_BODY"}
	m.Guard = &providers.TaskGuard{Unscanned: []string{"FULL_GUARD_PATH"}, UnscannedTotal: 97083}
	writeTeamTask(t, m)
	path, _ := providers.TaskFile(m.ID, "output.md")
	if err := os.WriteFile(path, []byte("FULL_OUTPUT_BODY\n"), 0600); err != nil {
		t.Fatal(err)
	}
	full, err := capture(t, func() error { return taskStatus([]string{m.ID, "--json"}) })
	var fullObject map[string]any
	if err != nil || json.Unmarshal([]byte(full), &fullObject) != nil || fullObject["report"] == nil || !strings.Contains(full, "VERIFIED_COMMAND_BODY") || !strings.Contains(full, "FULL_GUARD_PATH") {
		t.Fatal("default complete status JSON changed")
	}
	text, err := capture(t, func() error { return taskStatus([]string{m.ID}) })
	if err != nil || !strings.Contains(text, "VERIFIED_COMMAND_BODY") {
		t.Fatal("default text status lost evidence")
	}
	text, err = capture(t, func() error { return taskWait([]string{m.ID}) })
	if err != nil || !strings.Contains(text, "FULL_OUTPUT_BODY") || !strings.Contains(text, "VERIFIED_COMMAND_BODY") {
		t.Fatal("default text wait changed")
	}
	out, err := capture(t, func() error { return taskWait([]string{m.ID, "--json"}) })
	var fullRows []map[string]any
	if err != nil || json.Unmarshal([]byte(out), &fullRows) != nil || len(fullRows) != 1 || !reflect.DeepEqual(fullObject, fullRows[0]) {
		t.Fatal("complete wait JSON changed")
	}
	status, err := capture(t, func() error { return taskStatus([]string{m.ID, "--summary"}) })
	var single taskSummary
	if err != nil || json.Unmarshal([]byte(status), &single) != nil || single.ID != m.ID {
		t.Fatal("status summary is not one object")
	}
	both, err := capture(t, func() error { return taskStatus([]string{m.ID, "--summary", "--json"}) })
	if err != nil || both != status {
		t.Fatal("summary does not imply/compose with JSON")
	}
	for _, any := range []bool{false, true} {
		args := []string{m.ID, "--summary"}
		if any {
			args = append(args, "--any")
		}
		out, err := capture(t, func() error { return taskWait(args) })
		var rows []taskSummary
		if any {
			var envelope struct {
				Ready   []taskSummary `json:"ready"`
				Pending []string      `json:"pending"`
			}
			if json.Unmarshal([]byte(out), &envelope) != nil || envelope.Ready == nil || envelope.Pending == nil || len(envelope.Pending) != 0 {
				t.Fatal("--any envelope/empty arrays changed")
			}
			rows = envelope.Ready
		} else if json.Unmarshal([]byte(out), &rows) != nil {
			t.Fatal("wait summary is not an array")
		}
		if err != nil || len(rows) != 1 || !reflect.DeepEqual(rows[0], single) || strings.Contains(out, "FULL_GUARD_PATH") || strings.Contains(out, "FULL_OUTPUT_BODY") || strings.Contains(out, "VERIFIED_COMMAND_BODY") {
			t.Fatal("summary shape/body changed")
		}
	}
}

func TestTaskSummaryWaitStaleMutation(t *testing.T) {
	if isolate(t) {
		return
	}
	summaryTestEnv(t)
	for _, scenario := range []struct {
		name   string
		status string
		report string
		code   int
	}{
		{"done", providers.TaskDone, "done", 0},
		{"failed", providers.TaskFailed, "done", 1},
		{"partial", providers.TaskDone, "partial", 4},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			meta := summaryTestMeta("mutation-" + scenario.name)
			meta.Status, meta.Report.Status = scenario.status, scenario.report
			meta.Mutation = &providers.TaskMutation{State: providers.MutationRunning, RunnerPID: 0, Tail: []string{"\x1b[31mraw mutation tail\x1b[0m"}}
			writeTeamTask(t, meta)
			path, err := providers.TaskFile(meta.ID, "meta.json")
			if err != nil {
				t.Fatal(err)
			}
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			for _, mode := range [][]string{{"--summary"}, {"--summary", "--any"}, {"--json"}} {
				args := append([]string{meta.ID}, mode...)
				out, waitErr := capture(t, func() error { return taskWait(args) })
				if control.ExitCode(waitErr) != scenario.code {
					t.Fatalf("%v: exit=%d want=%d", mode, control.ExitCode(waitErr), scenario.code)
				}
				if mode[0] == "--summary" {
					var rows []taskSummary
					if len(mode) > 1 {
						var envelope struct {
							Ready []taskSummary `json:"ready"`
						}
						if err := json.Unmarshal([]byte(out), &envelope); err != nil {
							t.Fatal(err)
						}
						rows = envelope.Ready
					} else if err := json.Unmarshal([]byte(out), &rows); err != nil {
						t.Fatal(err)
					}
					if len(rows) != 1 || rows[0].ID != meta.ID || rows[0].Status != meta.Status || rows[0].Report == nil || rows[0].Report.Status != meta.Report.Status || strings.Contains(out, `"mutation":`) {
						t.Fatalf("%v: summary identity/report or omitted mutation changed: %s", mode, out)
					}
				} else {
					var rows []providers.TaskMeta
					if err := json.Unmarshal([]byte(out), &rows); err != nil {
						t.Fatal(err)
					}
					if len(rows) != 1 || rows[0].Mutation == nil || rows[0].Mutation.State != providers.MutationError || !reflect.DeepEqual(rows[0].Mutation.Tail, []string{"raw mutation tail"}) {
						t.Fatalf("full JSON lost stale mutation error projection: %s", out)
					}
				}
				after, err := os.ReadFile(path)
				if err != nil || !bytes.Equal(before, after) {
					t.Fatalf("%v changed persisted metadata: %v", mode, err)
				}
			}
		})
	}
}

func TestTaskSummaryWaitSemantics(t *testing.T) {
	if isolate(t) {
		return
	}
	summaryTestEnv(t)
	live := summaryTestMeta("live")
	live.Status, live.RunnerPID, live.RunnerStart = providers.TaskStarting, os.Getpid(), providers.ProcessStart(os.Getpid())
	writeTeamTask(t, live)
	for _, tc := range []struct {
		name        string
		change      func(*providers.TaskMeta)
		processOnly bool
		code        int
	}{
		{"done", func(m *providers.TaskMeta) {}, false, 0},
		{"failed", func(m *providers.TaskMeta) { m.Status = providers.TaskFailed }, false, 1},
		{"unsupported", func(m *providers.TaskMeta) { m.ProtocolVersion = 0 }, false, 1},
		{"protocol", func(m *providers.TaskMeta) { m.Coordination.Error = "bad frame" }, false, 1},
		{"partial", func(m *providers.TaskMeta) { m.Report.Status = "partial" }, false, 4},
		{"no-report", func(m *providers.TaskMeta) { m.Report = nil }, false, 4},
		{"blocked", func(m *providers.TaskMeta) { m.Report.Status = "blocked"; m.Report.Blockers = []string{"need input"} }, false, 3},
		{"question", func(m *providers.TaskMeta) {
			m.Status = live.Status
			m.RunnerPID, m.RunnerStart = live.RunnerPID, live.RunnerStart
			m.Coordination.Messages = []providers.TaskMessage{{TaskFrame: providers.TaskFrame{Kind: "question", Question: &providers.TaskQuestion{Text: "need input", Blocking: true}}, ID: "exact-question", Seq: 1}}
		}, false, 3},
		{"timeout", func(m *providers.TaskMeta) {
			m.Status, m.RunnerPID, m.RunnerStart = live.Status, live.RunnerPID, live.RunnerStart
		}, false, 124},
		{"process-only-partial", func(m *providers.TaskMeta) { m.Report.Status = "partial" }, true, 0},
		{"process-only-question", func(m *providers.TaskMeta) {
			m.Status, m.RunnerPID, m.RunnerStart = live.Status, live.RunnerPID, live.RunnerStart
			m.Coordination.Messages = []providers.TaskMessage{{TaskFrame: providers.TaskFrame{Kind: "question", Question: &providers.TaskQuestion{Blocking: true}}, ID: "process-question"}}
		}, true, 124},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := summaryTestMeta("case-" + tc.name)
			tc.change(&m)
			writeTeamTask(t, m)
			for _, mode := range []string{"--json", "--summary"} {
				args := []string{m.ID, mode, "--timeout", "1ms"}
				if tc.processOnly {
					args = append(args, "--process-only")
				}
				out, err := capture(t, func() error { return taskWait(args) })
				if control.ExitCode(err) != tc.code || !strings.HasPrefix(strings.TrimSpace(out), "[") {
					t.Fatalf("%s: exit=%d want=%d", mode, control.ExitCode(err), tc.code)
				}
				if tc.name == "question" && !strings.Contains(out, "exact-question") {
					t.Fatal("blocking question ID lost")
				}
			}
		})
	}
	for _, args := range [][]string{{"missing", "--summary"}, {live.ID, "--summary", "--timeout", "bad"}} {
		_, err := capture(t, func() error { return taskWait(args) })
		if control.ExitCode(err) != 2 {
			t.Fatalf("usage exit=%d", control.ExitCode(err))
		}
	}
	ready := summaryTestMeta("ready")
	writeTeamTask(t, ready)
	out, err := capture(t, func() error { return taskWait([]string{live.ID, ready.ID, "--any", "--summary", "--timeout", "1s"}) })
	var envelope struct {
		Ready   []taskSummary
		Pending []string
	}
	if err != nil || json.Unmarshal([]byte(out), &envelope) != nil || len(envelope.Ready) != 1 || envelope.Ready[0].ID != ready.ID || !reflect.DeepEqual(envelope.Pending, []string{live.ID}) {
		t.Fatal("ready/pending partition changed")
	}
	out, err = capture(t, func() error { return taskWait([]string{live.ID, "--any", "--summary", "--timeout", "1ms"}) })
	if control.ExitCode(err) != 124 || json.Unmarshal([]byte(out), &envelope) != nil || envelope.Ready == nil || len(envelope.Ready) != 0 || !reflect.DeepEqual(envelope.Pending, []string{live.ID}) {
		t.Fatal("--any timeout did not preserve empty ready/pending")
	}
	question := summaryTestMeta("any-question")
	question.Status, question.RunnerPID, question.RunnerStart = live.Status, live.RunnerPID, live.RunnerStart
	question.Coordination.Messages = []providers.TaskMessage{{TaskFrame: providers.TaskFrame{Kind: "question", Question: &providers.TaskQuestion{Blocking: true}}, ID: "any-exact-question"}}
	writeTeamTask(t, question)
	out, err = capture(t, func() error { return taskWait([]string{live.ID, question.ID, "--any", "--summary", "--timeout", "1s"}) })
	if control.ExitCode(err) != 3 || json.Unmarshal([]byte(out), &envelope) != nil || len(envelope.Ready) != 1 || envelope.Ready[0].ID != question.ID || len(envelope.Ready[0].Questions) != 1 || envelope.Ready[0].Questions[0].ID != "any-exact-question" || !reflect.DeepEqual(envelope.Pending, []string{live.ID}) {
		t.Fatal("question did not wake --any with exit 3 and exact ID")
	}
	for _, phase := range []string{"guard", "check"} {
		t.Run(phase, func(t *testing.T) {
			m := summaryTestMeta("pending-" + phase)
			m.RunnerPID, m.RunnerStart = live.RunnerPID, live.RunnerStart
			if phase == "guard" {
				m.Worktree = &providers.TaskWorktree{Path: t.TempDir()}
			} else {
				m.CheckSpec = &providers.TaskCheckSpec{Command: "never-run", Source: providers.CheckSourceTask}
				m.Check = &providers.TaskCheck{State: "running", Started: time.Now()}
			}
			writeTeamTask(t, m)
			_, err := capture(t, func() error { return taskWait([]string{m.ID, "--summary", "--timeout", "1ms"}) })
			if control.ExitCode(err) != 124 {
				t.Fatalf("%s wait returned early: %v", phase, err)
			}
			_, err = capture(t, func() error { return taskWait([]string{m.ID, "--summary", "--process-only", "--timeout", "1ms"}) })
			if err != nil {
				t.Fatalf("%s process-only waited on postprocessing: %v", phase, err)
			}
			stored, err := providers.ReadTask(m.ID)
			if err != nil || stored.Guard != nil || phase == "check" && stored.Check.State != "running" {
				t.Fatal("wait ran guard/check instead of observing")
			}
			if phase == "guard" {
				stored.Guard = &providers.TaskGuard{}
			} else {
				stored.Check.State = "passed"
			}
			writeTeamTask(t, stored)
			_, err = capture(t, func() error { return taskWait([]string{m.ID, "--summary", "--timeout", "1ms"}) })
			if err != nil {
				t.Fatalf("settled %s did not become ready: %v", phase, err)
			}
		})
	}
	old := summaryTestMeta("auto-old")
	old.Profile, old.CLI, old.Engine = "codex", "codex", "codex"
	old.SessionID, old.NativeHome, old.Workdir = "summary-native-session", t.TempDir(), t.TempDir()
	old.AutoLimit, old.AutoContinue = 1, 1
	// An automatic successor resumes the persisted native identity; AutoNext
	// alone is only an index and cannot establish that relationship.
	next := old
	next.ID, next.Prev, next.Again = "auto-next", old.ID, ""
	next.Resume, next.AutoReason = true, "unreported"
	next.AutoContinue, next.AutoRound = 0, 1
	old.AutoNext, old.Report = next.ID, nil
	writeTeamTask(t, old)
	writeTeamTask(t, next)
	out, err = capture(t, func() error { return taskWait([]string{old.ID, "--summary"}) })
	var followed []taskSummary
	if err != nil || json.Unmarshal([]byte(out), &followed) != nil || len(followed) != 1 || followed[0].ID != next.ID || followed[0].Prev != old.ID {
		t.Fatal("wait stopped following the original auto-next chain")
	}
	out, err = capture(t, func() error {
		return taskWait([]string{old.ID, next.ID, "--summary", "--any", "--process-only", "--timeout", "1s"})
	})
	if err != nil || json.Unmarshal([]byte(out), &envelope) != nil || len(envelope.Ready) != 1 || envelope.Ready[0].ID != next.ID || len(envelope.Pending) != 0 {
		t.Fatalf("overlapping automatic chain: exit=%d ready=%d pending=%v", control.ExitCode(err), len(envelope.Ready), envelope.Pending)
	}
	out, err = capture(t, func() error { return taskStatus([]string{old.ID, "--summary"}) })
	var exact taskSummary
	if err != nil || json.Unmarshal([]byte(out), &exact) != nil || exact.ID != old.ID || exact.AutoNext != next.ID {
		t.Fatal("status silently switched to a successor")
	}
	for _, tc := range []struct {
		name   string
		change func(*providers.TaskMeta)
	}{
		{"manual-successor", func(m *providers.TaskMeta) { m.AutoReason = "" }},
		{"wrong-session-successor", func(m *providers.TaskMeta) { m.SessionID = "another-native-session" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			invalid := next
			tc.change(&invalid)
			writeTeamTask(t, invalid)
			out, err := capture(t, func() error { return taskWait([]string{old.ID, "--summary", "--timeout", "1s"}) })
			var rows []taskSummary
			if control.ExitCode(err) != 4 || json.Unmarshal([]byte(out), &rows) != nil || len(rows) != 1 || rows[0].ID != old.ID {
				t.Fatalf("wait followed an invalid indexed successor: %q %v", out, err)
			}
		})
	}
}

// Opt-in stdin measurement: only counts production Go DTO bytes. Never saves
// or prints the supplied task metadata, report, paths or transcript.
func TestTaskSummaryMeasuredPayload(t *testing.T) {
	if os.Getenv("ARGO_TASK_SUMMARY_METRICS") != "1" {
		t.Skip("explicit stdin measurement")
	}
	summaryTestEnv(t)
	raw, err := io.ReadAll(os.Stdin)
	if err != nil {
		t.Fatal(err)
	}
	var meta providers.TaskMeta
	if err := json.Unmarshal(raw, &meta); err != nil {
		t.Fatal(err)
	}
	if !meta.Ended() || meta.AutoNext != "" {
		t.Fatal("measurement requires one settled exact execution")
	}
	writeTeamTask(t, meta)
	var status, wait, anyResult bytes.Buffer
	if err := json.NewEncoder(&status).Encode(summarizeTask(meta)); err != nil {
		t.Fatal(err)
	}
	if err := json.NewEncoder(&wait).Encode(summarizeTasks([]providers.TaskMeta{meta})); err != nil {
		t.Fatal(err)
	}
	if err := json.NewEncoder(&anyResult).Encode(map[string]any{"ready": summarizeTasks([]providers.TaskMeta{meta}), "pending": []string{}}); err != nil {
		t.Fatal(err)
	}
	metric := map[string]any{"input_status_bytes": len(raw), "summary_status_bytes": status.Len(), "summary_wait_bytes": wait.Len(), "summary_any_bytes": anyResult.Len()}
	for _, call := range []struct {
		name     string
		fn       func() error
		expected []byte
	}{
		{"status", func() error { return taskStatus([]string{meta.ID, "--summary"}) }, status.Bytes()},
		{"wait", func() error { return taskWait([]string{meta.ID, "--summary", "--timeout", "1ms"}) }, wait.Bytes()},
		{"any", func() error { return taskWait([]string{meta.ID, "--summary", "--any", "--timeout", "1ms"}) }, anyResult.Bytes()},
	} {
		text, err := capture(t, call.fn)
		if err != nil || text != string(call.expected) {
			t.Fatalf("%s CLI/DTO mismatch", call.name)
		}
	}
	encoded, _ := json.Marshal(metric)
	fmt.Println("TASK_SUMMARY_METRICS " + string(encoded))
}
