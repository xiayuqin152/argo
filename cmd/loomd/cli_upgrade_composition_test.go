package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/providers"
)

// Exercise the real top-level routing with only help and private task metadata.
// No daemon, native CLI or UI command is started.
func TestCLIUpgradeComposition(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("LOOM_RUN_ID", "")
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--help"}, "argo ptyd restart"},
		{[]string{"ptyd", "restart", "--help"}, "将结束这个终端服务的全部终端，包括确认期间新建的终端"},
		{[]string{"task", "--help"}, "--summary"},
	} {
		out, err := capture(t, func() error { return run(tc.args) })
		if commandExitCode(err) != 0 || err != nil && !errors.Is(err, flag.ErrHelp) || !strings.Contains(out, tc.want) {
			t.Fatalf("args=%v err=%v output=%s", tc.args, err, out)
		}
	}
	writeTeamTask(t, providers.TaskMeta{
		ID: "composed-ended", TaskID: "composed-ended", Run: "composed-run",
		Status: providers.TaskDone, Outcome: providers.OutcomeReportedDone,
		Created: time.Now(), ProtocolVersion: 1,
	})
	out, err := capture(t, func() error {
		return run([]string{"task", "list", "--run", "composed-run", "--summary", "--latest", "--active"})
	})
	if err != nil || strings.TrimSpace(out) != "[]" {
		t.Fatalf("top-level summary/latest/active: err=%v output=%s", err, out)
	}
	var ui bytes.Buffer
	if code := uiMain([]string{"--help"}, &ui, &ui); code != 0 || !strings.Contains(ui.String(), "reported current theme") {
		t.Fatalf("theme CLI help: exit=%d output=%s", code, ui.String())
	}
}

// Check the new operator guidance against the real top-level flag routes.
// Task records and configuration are private; restart uses the accepted fake.
func TestCLIOperatorSummaryGuidance(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("LOOM_RUN_ID", "")
	guide, err := providers.LeadPrompt()
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"task list --run <本团队 run> --summary", "wait/status --summary", "隐含紧凑 JSON", "--any", "--timeout", "--process-only", "准确 execution", "原报告、verified 与问题正文", "summary 的 reported_done 只是汇报，不是验收"} {
		if !strings.Contains(guide, want) {
			t.Fatalf("built-in operator guidance missing %q", want)
		}
	}
	m := summaryTestMeta("operator-execution")
	m.Run = "operator-run"
	writeTeamTask(t, m)
	for _, tc := range []struct {
		name, shape string
		args        []string
		full        bool
	}{
		{"list", "array", []string{"list", "--run", m.Run, "--summary"}, false},
		{"status", "object", []string{"status", m.ID, "--summary"}, false},
		{"wait", "array", []string{"wait", m.ID, "--summary", "--timeout", "1s"}, false},
		{"any", "any", []string{"wait", m.ID, "--any", "--summary", "--timeout", "1s"}, false},
		{"full-status", "object", []string{"status", m.ID, "--json"}, true},
		{"full-wait", "array", []string{"wait", m.ID, "--json", "--timeout", "1s"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := capture(t, func() error { return run(append([]string{"task"}, tc.args...)) })
			if err != nil || strings.Contains(out, "VERIFIED_COMMAND_BODY") != tc.full {
				t.Fatalf("flag route/full-output contract: %v", err)
			}
			var row map[string]any
			if tc.shape == "object" {
				if err := json.Unmarshal([]byte(out), &row); err != nil {
					t.Fatal(err)
				}
			} else {
				var rows []map[string]any
				if tc.shape == "any" {
					var envelope struct {
						Ready   []map[string]any
						Pending []string
					}
					if json.Unmarshal([]byte(out), &envelope) != nil || envelope.Pending == nil || len(envelope.Pending) != 0 {
						t.Fatal("--any envelope changed")
					}
					rows = envelope.Ready
				} else if err := json.Unmarshal([]byte(out), &rows); err != nil {
					t.Fatal(err)
				}
				if len(rows) != 1 {
					t.Fatal("flag route returned the wrong execution set")
				}
				row = rows[0]
			}
			if row["id"] != m.ID || row["task_id"] != m.TaskID || row["outcome"] != providers.OutcomeReportedDone {
				t.Fatal("top-level routing changed execution identity/outcome")
			}
		})
	}
	m.Report.Status = "partial"
	writeTeamTask(t, m)
	for _, mode := range []string{"--json", "--summary"} {
		_, err := capture(t, func() error { return run([]string{"task", "wait", m.ID, mode, "--timeout", "1s"}) })
		if commandExitCode(err) != 4 {
			t.Fatal("operator mode changed strict partial exit code")
		}
	}
	fake := newPTYDRestartFixture()
	fake.preview(t) // no confirmation: no stop/spawn, including an empty daemon
}
