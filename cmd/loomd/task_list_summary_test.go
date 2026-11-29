package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/providers"
)

func TestTaskListSummaryCLI(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("LOOM_RUN_ID", "")
	now := time.Now()
	parent, level := "delegator", 2
	base := providers.TaskMeta{ID: "family", TaskID: "family", Name: "old", Run: "run", Team: "team", CLI: "codex", Engine: "codex", Profile: "saved-profile", Model: "saved-model", Autonomy: providers.AutonomyFull, Workdir: "/recorded/worktree", ParentTaskID: &parent, Level: &level, Status: providers.TaskStarting, Created: now.Add(-time.Minute), RunnerPID: os.Getpid(), RunnerStart: providers.ProcessStart(os.Getpid()), ProtocolVersion: 1}
	base.Report = &providers.TaskReport{Status: "done", Summary: "short " + strings.Repeat("界", 1000), Changed: []string{"LONG_REPORT_BODY"}, Verified: []providers.VerifiedStep{{Cmd: "LONG_COMMAND_BODY", OK: true}}}
	writeTeamTask(t, base)
	last := base
	last.ID, last.Prev, last.Name, last.Status, last.Created = "round-2", base.ID, "new", providers.TaskDone, now
	last.Outcome = providers.OutcomeReportedDone
	last.ParentTaskID, last.Level = nil, nil
	writeTeamTask(t, last)
	live := base
	live.ID, live.TaskID, live.Created = "live", "live", now.Add(time.Second)
	writeTeamTask(t, live)
	other := last
	other.ID, other.TaskID, other.Run, other.Team = "other", "other", "outside", "outside"
	writeTeamTask(t, other)

	read := func(args ...string) []map[string]any {
		t.Helper()
		out, err := capture(t, func() error { return taskList(args) })
		if err != nil {
			t.Fatal(err)
		}
		var rows []map[string]any
		if err := json.Unmarshal([]byte(out), &rows); err != nil {
			t.Fatal(err)
		}
		return rows
	}
	rows := read("--run", "run", "--team", "team", "--summary")
	if len(rows) != 3 {
		t.Fatalf("rows=%d", len(rows))
	}
	byID := map[string]map[string]any{}
	for _, row := range rows {
		byID[row["id"].(string)] = row
	}
	for _, key := range []string{"cli", "profile", "model", "workdir", "status", "outcome", "run", "parent_task_id", "level", "latest"} {
		if _, ok := byID["family"][key]; !ok {
			t.Fatalf("missing %s", key)
		}
	}
	if byID["family"]["profile"] != "saved-profile" || byID["family"]["model"] != "saved-model" || byID["family"]["parent_task_id"] != parent || byID["family"]["latest"] != "round-2" || byID["round-2"]["parent_task_id"] != nil {
		t.Fatalf("identity projection: %+v", rows)
	}
	for _, row := range rows {
		for _, key := range []string{"prompt", "transcript", "report", "coordination", "guard", "crosscheck"} {
			if _, ok := row[key]; ok {
				t.Fatalf("body %s escaped projection", key)
			}
		}
		data, _ := json.Marshal(row)
		if bytes.Contains(data, []byte("LONG_REPORT_BODY")) || bytes.Contains(data, []byte("LONG_COMMAND_BODY")) || len(row["summary"].(string)) > 1000 {
			t.Fatal("unbounded report content")
		}
	}
	rows = read("--run", "run", "--summary", "--latest")
	if len(rows) != 2 {
		t.Fatalf("latest rows=%d", len(rows))
	}
	rows = read("--run", "run", "--summary", "--active", "--latest")
	if len(rows) != 1 || rows[0]["id"] != "live" {
		t.Fatalf("active must not resurrect an older family round: %+v", rows)
	}
	rows = read("--run", "run", "--json")
	if len(rows) != 3 || rows[0]["report"] == nil {
		t.Fatal("default JSON lost full metadata")
	}
	rows = read("--run", "absent", "--summary", "--latest", "--active")
	if rows == nil || len(rows) != 0 {
		t.Fatalf("empty summary is not []: %+v", rows)
	}
}

func TestTaskListSummaryProjectionAndSelection(t *testing.T) {
	at := time.Now()
	lead := ""
	tasks := []providers.TaskMeta{
		{ID: "z", TaskID: "f", Created: at, Status: providers.TaskDone, Outcome: providers.OutcomeProtocolError, ParentTaskID: &lead, Report: &providers.TaskReport{Status: "done"}},
		{ID: "a", TaskID: "f", Created: at, Status: providers.TaskRunning},
		{ID: "legacy", Created: at, Status: providers.TaskQueued},
	}
	latest := taskListLatest(tasks)
	if latest["f"] != "z" || latest["legacy"] != "legacy" {
		t.Fatal(latest)
	}
	if taskListMatches(tasks[1], latest, true, true) || !taskListMatches(tasks[2], latest, true, true) {
		t.Fatal("latest must be computed before active filtering")
	}
	rows := taskListSummaries(tasks, latest)
	if rows[0].Outcome != providers.OutcomeProtocolError || rows[0].Status != providers.TaskDone || rows[0].ParentTaskID == nil || *rows[0].ParentTaskID != "" || rows[1].ParentTaskID != nil || rows[1].Model != "" {
		t.Fatal("status/model/unknown ancestry was inferred")
	}
}

func TestTaskListSummaryRefreshAndDamage(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("LOOM_RUN_ID", "")
	writeTeamTask(t, providers.TaskMeta{ID: "lost", Name: "lost", Run: "run", Status: providers.TaskStarting, Created: time.Now().Add(-time.Hour)})
	out, err := capture(t, func() error { return taskList([]string{"--run", "run", "--summary", "--active"}) })
	if err != nil || strings.TrimSpace(out) != "[]" {
		t.Fatalf("refresh did not remove ended task: %q %v", out, err)
	}
	path, _ := providers.TaskFile("lost", "meta.json")
	if err := os.WriteFile(path, []byte("broken"), 0600); err != nil {
		t.Fatal(err)
	}
	out, err = capture(t, func() error { return taskList([]string{"--run", "run", "--summary"}) })
	if err == nil || strings.TrimSpace(out) != "[]" {
		t.Fatalf("damaged record became success: %q %v", out, err)
	}
}

// Explicit performance probe: receive one already captured CLI snapshot over
// stdin, never query services or emit any task content. Not part of normal runs.
func TestTaskListSummaryMeasuredCorpus(t *testing.T) {
	if os.Getenv("ARGO_TASK_LIST_METRICS") != "1" {
		t.Skip("explicit stdin-only measurement")
	}
	raw, err := io.ReadAll(os.Stdin)
	if err != nil {
		t.Fatal(err)
	}
	var tasks []providers.TaskMeta
	at := time.Now()
	if err := json.Unmarshal(raw, &tasks); err != nil {
		t.Fatal(err)
	}
	fullParse := time.Since(at)
	latest := taskListLatest(tasks)
	metric := map[string]any{"tasks": len(tasks), "full_bytes": len(raw), "full_go_parse_ms": float64(fullParse.Nanoseconds()) / 1e6}
	for _, mode := range []string{"summary", "latest", "active_latest"} {
		selected := make([]providers.TaskMeta, 0, len(tasks))
		for _, task := range tasks {
			if taskListMatches(task, latest, mode == "active_latest", mode != "summary") {
				selected = append(selected, task)
			}
		}
		var buf bytes.Buffer
		at = time.Now()
		if err := json.NewEncoder(&buf).Encode(taskListSummaries(selected, latest)); err != nil {
			t.Fatal(err)
		}
		encode := time.Since(at)
		var decoded []taskListSummary
		at = time.Now()
		if err := json.Unmarshal(buf.Bytes(), &decoded); err != nil {
			t.Fatal(err)
		}
		metric[mode] = map[string]any{"rows": len(decoded), "bytes": buf.Len(), "projection_encode_ms": float64(encode.Nanoseconds()) / 1e6, "go_parse_ms": float64(time.Since(at).Nanoseconds()) / 1e6}
	}
	data, _ := json.Marshal(metric)
	fmt.Println("TASK_LIST_METRICS " + string(data))
}
