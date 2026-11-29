package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/testisolate"
)

// A background task runner is detached from serve (setsid). Restarting loomd
// while the task runs must not kill it or lose the task record; after the
// restart the same `task wait`/status observe the real ending.
func TestE2ETaskRunnerSurvivesServeRestart(t *testing.T) {
	e := newE2E(t)
	bin := filepath.Join(e.base, "bin")
	if err := os.MkdirAll(bin, 0700); err != nil {
		t.Fatal(err)
	}
	frame := e2eTaskFrame("result", map[string]any{"report": e2eTaskReport()})
	events := teamLines(t,
		map[string]any{"type": "assistant", "message": map[string]any{"content": []any{map[string]any{"type": "text", "text": frame}}}},
		map[string]any{"type": "result", "is_error": false, "result": frame})
	script := "#!/bin/sh\ncat >/dev/null\nsleep 2\ncat <<'LOOMEOF'\n" + events + "LOOMEOF\n"
	if err := os.WriteFile(filepath.Join(bin, "claude"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	for i, kv := range e.env {
		if strings.HasPrefix(kv, "PATH=") {
			e.env[i] = "PATH=" + testisolate.Path(bin)
		}
	}
	e.env = append(e.env, "LOOM_CLI_PATH="+bin)
	if err := os.WriteFile(filepath.Join(e.base, "config", "loom", "config.json"),
		[]byte(`{"gateway":{"listen":"127.0.0.1:0"},"tasks":{"maxCPU":1,"maxMem":1},"profiles":[{"name":"CC","command":"claude","engine":"claude"}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	e.startDaemon()
	e.token = strings.TrimSpace(mustLoomd(t, e, "token"))
	out, code := e.loomdIn(nil, "task", "start", "--cli", "CC", "--autonomy", "readonly", "-w", e.base, "survive restart")
	if code != 0 {
		t.Fatalf("start: %d %s", code, out)
	}
	id := strings.TrimSpace(strings.SplitN(out, "\n", 2)[0])
	status := func() map[string]any {
		t.Helper()
		out, code := e.loomdIn(nil, "task", "status", id, "--json")
		if code != 0 {
			t.Fatalf("status: %d %s", code, out)
		}
		var v map[string]any
		if err := json.Unmarshal([]byte(out), &v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	deadline := time.Now().Add(10 * time.Second)
	for status()["status"] != "running" {
		if time.Now().After(deadline) {
			t.Fatalf("task never started: %+v", status())
		}
		time.Sleep(50 * time.Millisecond)
	}
	// Restart serve (the task runner is a separate setsid process).
	if out, err := e.loomd("stop"); err != nil {
		t.Fatalf("stop: %v %s", err, out)
	}
	e.startDaemon()
	e.token = strings.TrimSpace(mustLoomd(t, e, "token"))
	if got := status()["status"]; got != "running" && got != "starting" {
		t.Fatalf("status after restart = %v", got)
	}
	out, code = e.loomdIn(nil, "task", "wait", id, "--timeout", "20", "--json")
	if code != 0 {
		t.Fatalf("wait after restart: %d %s", code, out)
	}
	if got := status(); got["status"] != "done" || got["outcome"] != "reported_done" {
		t.Fatalf("final status after restart = %+v", got)
	}
}

// One damaged task record must not hide the readable ones. The CLI prints the
// broken id and file path on stderr, lists the rest, and exits 1.
func TestE2ETaskListSkipsCorruptRecords(t *testing.T) {
	e := newE2E(t)
	tasks := filepath.Join(e.state, "loom", "tasks")
	goodDir, badDir := filepath.Join(tasks, "good-task"), filepath.Join(tasks, "broken-task")
	for _, dir := range []string{goodDir, badDir} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	good, _ := json.Marshal(map[string]any{
		"id": "good-task", "name": "好任务", "status": "done", "cli": "claude", "engine": "claude",
		"autonomy": "full", "workdir": "/tmp", "created": time.Now().UTC(),
	})
	if err := os.WriteFile(filepath.Join(goodDir, "meta.json"), good, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(badDir, "meta.json"), []byte(`{"id":`), 0600); err != nil {
		t.Fatal(err)
	}
	out, code := e.loomdIn(nil, "task", "list")
	if code != 1 {
		t.Fatalf("task list exit = %d\n%s", code, out)
	}
	for _, want := range []string{"good-task", "good-task", "broken-task", filepath.Join(badDir, "meta.json"), "跳过损坏的任务记录"} {
		if !strings.Contains(out, want) {
			t.Fatalf("task list output lacks %q:\n%s", want, out)
		}
	}
}
