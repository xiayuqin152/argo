package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/providers"
	"loom/internal/control"
)

// Regression for cli-task-list-swallows-drain-error-as-corrupt-records:
// When ListTasksAfterDrain returns drainErr != nil and listErr == nil (e.g. an
// invalid tasks config while all task records are healthy), argo task list must
// list the readable tasks on stdout, surface the real drainErr without claiming
// task records are corrupted, emit a valid JSON error envelope on stderr for
// --json, exit 1 (CodeFailed), and keep --counts strictly read-only.
func TestTaskListSurfacesDrainErrorInsteadOfCorruptRecords(t *testing.T) {
	if isolate(t) {
		return
	}
	base := t.TempDir()
	t.Setenv("HOME", base)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(base, "cache"))
	t.Setenv("XDG_RUNTIME_DIR", filepath.Join(base, "runtime"))
	t.Setenv("LOOM_RUN_ID", "")

	// Invalid tasks config triggers drainErr when a queued task is present.
	cfgPath, err := providers.ConfigPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, []byte(`{"tasks":"not-an-object"}`), 0600); err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC()
	writeTeamTask(t, providers.TaskMeta{
		ID: "healthy-done", Name: "done-task", CLI: "claude", Engine: "claude",
		Autonomy: providers.AutonomyFull, Workdir: base, Status: providers.TaskDone,
		Finished: &now, Created: now.Add(-time.Minute),
	})
	writeTeamTask(t, providers.TaskMeta{
		ID: "healthy-queued", Name: "queued-task", CLI: "claude", Engine: "claude",
		Autonomy: providers.AutonomyFull, Workdir: base, Status: providers.TaskQueued,
		Created: now,
	})

	// 1) Direct taskList call returns *control.Error{Code: CodeFailed} naming drainErr, not corrupt records.
	out, err := capture(t, func() error { return taskList([]string{"--json"}) })
	var ce *control.Error
	if !errors.As(err, &ce) || ce.Code != control.CodeFailed {
		t.Fatalf("taskList --json err = %v, want *control.Error{Code: CodeFailed}", err)
	}
	if !strings.Contains(ce.Msg, "队列检查失败，未启动排队任务") {
		t.Fatalf("error message lacks drain failure context: %q", ce.Msg)
	}
	if strings.Contains(ce.Msg, "部分后台任务记录无法读取") || strings.Contains(ce.Msg, "损坏") {
		t.Fatalf("error message falsely blames corrupt records: %q", ce.Msg)
	}
	var listed []map[string]any
	if uErr := json.Unmarshal([]byte(out), &listed); uErr != nil || len(listed) != 2 {
		t.Fatalf("stdout JSON should still list 2 healthy tasks: err=%v out=%s", uErr, out)
	}

	// 2) --counts stays read-only (never drains queue, exits 0 with healthy records).
	countsOut, err := capture(t, func() error { return taskList([]string{"--counts"}) })
	if err != nil {
		t.Fatalf("taskList --counts must not trigger queue drain: %v", err)
	}
	if !strings.Contains(countsOut, `"total":2`) {
		t.Fatalf("counts stdout unexpected: %s", countsOut)
	}
}

func TestE2ETaskListDrainErrorTextJSONAndMixedCorrupt(t *testing.T) {
	t.Parallel()
	e := newE2E(t)

	runSplit := func(args ...string) (stdout, stderr string, code int) {
		t.Helper()
		cmd := exec.Command(e.bin, args...)
		cmd.Env = append([]string(nil), e.env...)
		var outBuf, errBuf bytes.Buffer
		cmd.Stdout = &outBuf
		cmd.Stderr = &errBuf
		err := cmd.Run()
		if err != nil {
			var exit *exec.ExitError
			if errors.As(err, &exit) {
				return outBuf.String(), errBuf.String(), exit.ExitCode()
			}
			t.Fatalf("argo %v: %v", args, err)
		}
		return outBuf.String(), errBuf.String(), 0
	}

	// Write invalid tasks config so ListTasksAfterDrain fails with drainErr != nil, listErr == nil.
	cfgDir := filepath.Join(e.base, "config", "loom")
	if err := os.MkdirAll(cfgDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfgDir, "config.json"), []byte(`{"tasks":"bad-config"}`), 0600); err != nil {
		t.Fatal(err)
	}
	tasksDir := filepath.Join(e.state, "loom", "tasks")
	for _, meta := range []map[string]any{
		{
			"id": "ok-done", "name": "完成任务", "status": "done", "cli": "claude", "engine": "claude",
			"autonomy": "full", "workdir": e.base, "created": time.Now().UTC().Add(-time.Minute),
		},
		{
			"id": "ok-queued", "name": "排队任务", "status": "queued", "cli": "claude", "engine": "claude",
			"autonomy": "full", "workdir": e.base, "created": time.Now().UTC(),
		},
	} {
		dir := filepath.Join(tasksDir, meta["id"].(string))
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		b, _ := json.Marshal(meta)
		if err := os.WriteFile(filepath.Join(dir, "meta.json"), b, 0600); err != nil {
			t.Fatal(err)
		}
	}

	// 1) Text mode: stdout lists readable tasks; stderr prints real drainErr once without corrupt-record claim.
	stdout, stderr, code := runSplit("task", "list")
	if code != 1 {
		t.Fatalf("task list exit = %d, want 1\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	if !strings.Contains(stdout, "ok-done") || !strings.Contains(stdout, "ok-queued") {
		t.Fatalf("stdout missing healthy tasks:\n%s", stdout)
	}
	if !strings.Contains(stderr, "队列检查失败，未启动排队任务") || !strings.Contains(stderr, "tasks") {
		t.Fatalf("stderr missing real drain error:\n%s", stderr)
	}
	if strings.Contains(stderr, "部分后台任务记录无法读取") || strings.Contains(stderr, "跳过损坏的任务记录") {
		t.Fatalf("stderr falsely claims corrupt records:\n%s", stderr)
	}
	if lines := strings.Split(strings.TrimSpace(stderr), "\n"); len(lines) != 1 {
		t.Fatalf("expected single concise stderr error line, got %d:\n%s", len(lines), stderr)
	}

	// 2) JSON mode: stdout is pure JSON array; stderr is a pure JSON error envelope containing real drainErr.
	stdout, stderr, code = runSplit("task", "list", "--json")
	if code != 1 {
		t.Fatalf("task list --json exit = %d, want 1\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	var rows []map[string]any
	if err := json.Unmarshal([]byte(stdout), &rows); err != nil || len(rows) != 2 {
		t.Fatalf("stdout JSON invalid: err=%v stdout=%s", err, stdout)
	}
	var env struct {
		Code  int    `json:"code"`
		Error string `json:"error"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(stderr)), &env); err != nil {
		t.Fatalf("stderr must be pure JSON error envelope, got err=%v stderr=%q", err, stderr)
	}
	if env.Code != 1 || !strings.Contains(env.Error, "队列检查失败，未启动排队任务") || strings.Contains(env.Error, "部分后台任务记录无法读取") {
		t.Fatalf("unexpected JSON error envelope: %+v", env)
	}

	// 3) Mixed: add a corrupt task record alongside readable tasks; both corrupt-record and drain diagnostics surface.
	badDir := filepath.Join(tasksDir, "broken-rec")
	if err := os.MkdirAll(badDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(badDir, "meta.json"), []byte(`{"id":`), 0600); err != nil {
		t.Fatal(err)
	}
	stdout, stderr, code = runSplit("task", "list")
	if code != 1 {
		t.Fatalf("mixed task list exit = %d, want 1\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	if !strings.Contains(stdout, "ok-done") {
		t.Fatalf("mixed stdout missing healthy task:\n%s", stdout)
	}
	for _, want := range []string{"跳过损坏的任务记录", "broken-rec", filepath.Join(badDir, "meta.json"), "队列检查失败，未启动排队任务", "部分后台任务记录无法读取"} {
		if !strings.Contains(stderr, want) {
			t.Fatalf("mixed stderr lacks %q:\n%s", want, stderr)
		}
	}
}
