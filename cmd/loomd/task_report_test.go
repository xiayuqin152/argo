package main

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"loom/internal/agent/providers"
	"loom/internal/artifact"
)

func TestTaskReadReport(t *testing.T) {
	if isolate(t) {
		return
	}
	directory := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(directory, "state"))
	t.Setenv("LOOM_RUN_ID", "")
	t.Setenv("LOOM_TASK_ID", "")
	workdir := filepath.Join(directory, "work")
	if err := os.MkdirAll(workdir, 0700); err != nil {
		t.Fatal(err)
	}
	text := strings.Repeat("完整报告 中文\n", 80)
	put := func(path string, data []byte) {
		t.Helper()
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	put(filepath.Join(workdir, "report.md"), []byte(text))
	put(filepath.Join(workdir, "draft.md"), []byte("草稿"))
	put(filepath.Join(workdir, "plain.txt"), []byte(text))
	put(filepath.Join(workdir, "empty"), nil)
	put(filepath.Join(workdir, "bad.md"), []byte{0xff, 0xfe})
	put(filepath.Join(workdir, "nul.md"), []byte{'a', 0})
	outside := filepath.Join(directory, "secret.md")
	put(outside, []byte("DO NOT READ"))
	if err := os.Symlink(outside, filepath.Join(workdir, "escape.md")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Dir(outside), filepath.Join(workdir, "escape-dir")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("report.md", filepath.Join(workdir, "inside.md")); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(workdir, "pipe.md"), 0600); err != nil {
		t.Fatal(err)
	}
	large, err := os.Create(filepath.Join(workdir, "large.md"))
	if err != nil {
		t.Fatal(err)
	}
	if err := large.Truncate(artifact.MaxBytes + 1); err != nil {
		t.Fatal(err)
	}
	large.Close()
	base := providers.TaskMeta{ID: "report-task", TaskID: "report-task", Name: "report", Status: providers.TaskDone,
		Workdir: workdir, ReportFile: "report.md", ProtocolVersion: 1, Created: time.Now(),
		Report: &providers.TaskReport{Status: "done", Summary: "worker claim"}}
	for _, test := range []struct {
		name   string
		change func(*providers.TaskMeta)
		want   string
		error  string
	}{
		{name: "full-text", want: text},
		{name: "plain-text", change: func(task *providers.TaskMeta) { task.ReportFile = "plain.txt" }, want: text},
		{name: "empty-text", change: func(task *providers.TaskMeta) { task.ReportFile = "empty" }, want: ""},
		{name: "internal-symlink", change: func(task *providers.TaskMeta) { task.ReportFile = "inside.md" }, want: text},
		{name: "absolute-workdir-report", change: func(task *providers.TaskMeta) { task.ReportFile = filepath.Join(workdir, "report.md") }, want: text},
		{name: "no-declaration", change: func(task *providers.TaskMeta) { task.ReportFile = "" }, error: "no declared report_file"},
		{name: "progress-only", change: func(task *providers.TaskMeta) { task.Report = nil }, want: text},
		{name: "missing-file", change: func(task *providers.TaskMeta) { task.ReportFile = "missing.md" }, error: "cannot read"},
		{name: "escape-relative", change: func(task *providers.TaskMeta) { task.ReportFile = "../secret.md" }, error: "invalid report_file"},
		{name: "escape-absolute", change: func(task *providers.TaskMeta) { task.ReportFile = outside }, error: "cannot read"},
		{name: "escape-symlink", change: func(task *providers.TaskMeta) { task.ReportFile = "escape.md" }, error: "cannot read"},
		{name: "escape-parent-symlink", change: func(task *providers.TaskMeta) { task.ReportFile = "escape-dir/secret.md" }, error: "cannot read"},
		{name: "large", change: func(task *providers.TaskMeta) { task.ReportFile = "large.md" }, error: "20 MiB"},
		{name: "invalid-utf8", change: func(task *providers.TaskMeta) { task.ReportFile = "bad.md" }, error: "UTF-8"},
		{name: "nul", change: func(task *providers.TaskMeta) { task.ReportFile = "nul.md" }, error: "cannot read"},
		{name: "directory", change: func(task *providers.TaskMeta) { task.ReportFile = workdir }, error: "cannot read"},
		{name: "fifo", change: func(task *providers.TaskMeta) { task.ReportFile = "pipe.md" }, error: "cannot read"},
		{name: "metadata-over-message-history", change: func(task *providers.TaskMeta) {
			task.ReportFile = "draft.md"
			task.Coordination = &providers.TaskCoordination{Messages: []providers.TaskMessage{
				{TaskFrame: providers.TaskFrame{Kind: "result", ReportFile: "report.md"}, Seq: 1},
			}, Progress: &providers.TaskMessage{TaskFrame: providers.TaskFrame{Kind: "progress", ReportFile: "draft.md"}, Seq: 2}}
		}, want: "草稿"},
		{name: "inherited-declaration", change: func(task *providers.TaskMeta) {
			task.Coordination = &providers.TaskCoordination{Messages: []providers.TaskMessage{
				{TaskFrame: providers.TaskFrame{Kind: "result"}, Seq: 2},
			}, Progress: &providers.TaskMessage{TaskFrame: providers.TaskFrame{Kind: "progress", ReportFile: "report.md"}, Seq: 1}}
		}, want: text},
		{name: "late-progress-metadata", change: func(task *providers.TaskMeta) {
			task.Coordination = &providers.TaskCoordination{Messages: []providers.TaskMessage{
				{TaskFrame: providers.TaskFrame{Kind: "result"}, Seq: 1},
			}, Progress: &providers.TaskMessage{TaskFrame: providers.TaskFrame{Kind: "progress", ReportFile: "draft.md"}, Seq: 2}}
		}, want: text},
		{name: "protocol-rejected-result", change: func(task *providers.TaskMeta) {
			task.Report = nil
			task.Coordination = &providers.TaskCoordination{Error: "invalid frame"}
		}, want: text},
		{name: "late-protocol-error", change: func(task *providers.TaskMeta) {
			task.Coordination = &providers.TaskCoordination{Error: "multiple result frames"}
		}, want: text},
	} {
		t.Run(test.name, func(t *testing.T) {
			task := base
			if test.change != nil {
				test.change(&task)
			}
			writeTeamTask(t, task)
			output, err := capture(t, func() error { return taskRead([]string{task.ID, "--report"}) })
			if test.error != "" {
				if err == nil || !strings.Contains(err.Error(), test.error) || output != "" {
					t.Fatalf("output=%q error=%v; want %q", output, err, test.error)
				}
			} else if err != nil || output != test.want {
				t.Fatalf("output=%q error=%v", output, err)
			}
		})
	}
	writeTeamTask(t, base)
	for _, args := range [][]string{
		{"--family", base.ID, "--report"}, {"--name", base.Name, "--report"},
	} {
		output, err := capture(t, func() error { return taskRead(args) })
		if err != nil || output != text {
			t.Fatalf("selector %v: %q %v", args, output, err)
		}
	}
	for _, flags := range [][]string{{"-n", "0"}, {"-f=false"}, {"extra-path.md"}} {
		args := append([]string{base.ID, "--report"}, flags...)
		output, err := capture(t, func() error { return taskRead(args) })
		if err == nil || output != "" {
			t.Fatalf("incompatible args %v: %q %v", args, output, err)
		}
	}
	stateReport, err := providers.TaskFile(base.ID, "report.md")
	if err != nil {
		t.Fatal(err)
	}
	put(stateReport, []byte(text))
	base.ReportFile = stateReport
	writeTeamTask(t, base)
	output, err := capture(t, func() error { return taskRead([]string{base.ID, "--report"}) })
	if err != nil || output != text {
		t.Fatalf("own task directory: %q %v", output, err)
	}
}
