package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/providers"
	"loom/internal/artifact"
)

func TestTaskReportBoundaryDiagnostics(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))
	t.Setenv("LOOM_RUN_ID", "")
	t.Setenv("LOOM_TASK_ID", "")
	workdir := filepath.Join(dir, "work")
	if err := os.MkdirAll(filepath.Join(workdir, "research", "topic"), 0700); err != nil {
		t.Fatal(err)
	}
	body := []byte("private-report-body-sentinel\n")
	outside := filepath.Join(dir, "private-path-sentinel.md")
	if err := os.WriteFile(outside, body, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(workdir, "linked.md")); err != nil {
		t.Fatal(err)
	}
	base := providers.TaskMeta{ID: "boundary-diagnostics", TaskID: "boundary-diagnostics", Workdir: workdir,
		Status: providers.TaskDone, Outcome: providers.OutcomeReportedDone, ProtocolVersion: 1, Created: time.Now(),
		Report: &providers.TaskReport{Status: "done", Summary: "fixture", Changed: []string{}, Commits: []string{}, Verified: []providers.VerifiedStep{{Cmd: "fixture check", OK: true}}, Assumptions: []string{}, Blockers: []string{}}}
	for _, tc := range []struct {
		name, path string
		forbidden  bool
		want       string
	}{
		{"relative-escape", "../private-path-sentinel.md", false, "越界 ../"},
		{"absolute-outside", outside, true, "绝对路径引用在协议层合法"},
		{"symlink-outside", "linked.md", true, "超出本任务授权读取范围"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := base
			m.ReportFile = tc.path
			writeTeamTask(t, m)
			meta, err := providers.TaskFile(m.ID, "meta.json")
			if err != nil {
				t.Fatal(err)
			}
			before, err := os.ReadFile(meta)
			if err != nil {
				t.Fatal(err)
			}
			output, err := capture(t, func() error { return taskRead([]string{m.ID, "--report"}) })
			if err == nil || output != "" || errors.Is(err, artifact.ErrForbidden) != tc.forbidden {
				t.Fatalf("read boundary changed: output=%q err=%v", output, err)
			}
			for _, want := range []string{tc.want, "本任务工作树 research/<topic>/report.md", "相对 report_file", "不授予读取权限"} {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("missing %q in %q", want, err)
				}
			}
			for _, secret := range []string{"private-path-sentinel", string(body)} {
				if strings.Contains(err.Error()+output, secret) {
					t.Fatal("read failure exposed private path or report content")
				}
			}
			after, readErr := os.ReadFile(meta)
			if readErr != nil || !bytes.Equal(before, after) {
				t.Fatal("read diagnostic rewrote task metadata")
			}
			if taskWaitCode([]providers.TaskMeta{m}, false, false) != 0 {
				t.Fatal("unreadable reference changed protocol success semantics")
			}
		})
	}
	if data, err := os.ReadFile(outside); err != nil || !bytes.Equal(data, body) {
		t.Fatal("original report was changed")
	}
	t.Run("missing-relative-report-names-resolved-path-and-root", func(t *testing.T) {
		m := base
		m.ReportFile = "research/topic/missing.md"
		writeTeamTask(t, m)
		output, err := capture(t, func() error { return taskRead([]string{m.ID, "--report"}) })
		if err == nil || output != "" {
			t.Fatalf("missing report unexpectedly readable: output=%q err=%v", output, err)
		}
		for _, want := range []string{`declared report_file="research/topic/missing.md"`, `解析路径="` + filepath.Join(workdir, m.ReportFile) + `"`, `任务工作根="` + workdir + `"`} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("missing %q in %q", want, err)
			}
		}
	})
	local := "research/topic/report.md"
	if _, err := os.Stat(filepath.Join(workdir, local)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("read failure created a replacement report")
	}
	if err := os.WriteFile(filepath.Join(workdir, local), []byte("authorized report\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{local, filepath.Join(workdir, local)} {
		m := base
		m.ReportFile = path
		writeTeamTask(t, m)
		output, err := capture(t, func() error { return taskRead([]string{m.ID, "--report"}) })
		if err != nil || output != "authorized report\n" {
			t.Fatal("authorized relative or absolute report became unreadable")
		}
	}
}
