package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"loom/internal/agent/providers"
)

func TestTaskReadReportReviewRegressions(t *testing.T) {
	directory := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(directory, "state"))
	t.Setenv("LOOM_RUN_ID", "current-run")
	t.Setenv("LOOM_TASK_ID", "")
	workdir := filepath.Join(directory, "work")
	if err := os.MkdirAll(workdir, 0700); err != nil {
		t.Fatal(err)
	}
	body := "已保存的合法声明报告\n"
	if err := os.WriteFile(filepath.Join(workdir, "report.txt"), []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	base := providers.TaskMeta{
		ID: "review-task", TaskID: "review-task", Run: "current-run", Status: providers.TaskDone,
		Workdir: workdir, ReportFile: "report.txt", ProtocolVersion: 1, Created: time.Now(),
		Report: &providers.TaskReport{Status: "partial", Summary: "worker claim", Changed: []string{}, Commits: []string{}, Verified: []providers.VerifiedStep{}, Assumptions: []string{}, Blockers: []string{}},
	}
	for _, scenario := range []struct {
		name   string
		change func(*providers.TaskMeta)
	}{
		{name: "formal-result-control"},
		{name: "valid-progress-declaration", change: func(task *providers.TaskMeta) {
			task.Status = providers.TaskRunning
			task.Report = nil
			task.Coordination = &providers.TaskCoordination{Progress: &providers.TaskMessage{TaskFrame: providers.TaskFrame{Version: 1, Kind: "progress", Summary: "阶段报告已保存", ReportFile: "report.txt"}, Seq: 1}}
		}},
		{name: "unaccepted-result-evidence", change: func(task *providers.TaskMeta) {
			task.Report = nil
			task.Coordination = &providers.TaskCoordination{Error: "earlier malformed frame", Messages: []providers.TaskMessage{{TaskFrame: providers.TaskFrame{Kind: "result", ReportFile: "report.txt", Report: base.Report}, Seq: 2}}}
		}},
		{name: "inherited-report-then-summary-only-progress", change: func(task *providers.TaskMeta) {
			task.Coordination = &providers.TaskCoordination{Messages: []providers.TaskMessage{{TaskFrame: providers.TaskFrame{Kind: "result", Report: base.Report}, Seq: 2}}, Progress: &providers.TaskMessage{TaskFrame: providers.TaskFrame{Kind: "progress", Summary: "追加说明，无新路径"}, Seq: 3}}
		}},
		{name: "foreign-run-positional-id-existing-selector", change: func(task *providers.TaskMeta) { task.Run = "other-run" }},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			task := base
			if scenario.change != nil {
				scenario.change(&task)
			}
			writeTeamTask(t, task)
			output, err := capture(t, func() error { return taskRead([]string{task.ID, "--report"}) })
			if err != nil || output != body {
				t.Fatalf("control output=%q err=%v", output, err)
			}
		})
	}
}
