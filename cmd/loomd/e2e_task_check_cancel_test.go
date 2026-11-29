package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/providers"
)

// BG192-01 from the CLI: status and a timed-out wait say the check waits
// (and how to cancel it); `task check cancel` gives it up once, then says it
// is no longer queued.
func TestE2ETaskCheckCancel(t *testing.T) {
	e := newE2E(t)
	t.Parallel()
	done, queued := time.Now(), time.Now().UTC()
	m := providers.TaskMeta{
		ID: "tq", TaskID: "tq", ProtocolVersion: providers.TaskProtocolVersion, Engine: "claude", CLI: "claude", Profile: "CC", Autonomy: "full",
		Workdir: e.base, Status: providers.TaskDone, Outcome: providers.OutcomeReportedDone, Created: done, Finished: &done,
		RunnerPID: os.Getpid(), RunnerStart: providers.ProcessStart(os.Getpid()),
		Coordination: &providers.TaskCoordination{Messages: []providers.TaskMessage{}, NativeComplete: true},
		Report:       &providers.TaskReport{Status: "done", Summary: "ok", Verified: []providers.VerifiedStep{{Cmd: "make test", OK: true}}},
		CheckSpec:    &providers.TaskCheckSpec{Command: "make test", Source: providers.CheckSourceTask},
		Check:        &providers.TaskCheck{Command: "make test", State: providers.CheckStateRunning, Queued: &queued, QueueMessage: "等复核名额（已运行 2/2）"},
	}
	dir := filepath.Join(e.state, "loom", "tasks", "tq")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(m)
	for name, body := range map[string][]byte{"meta.json": b, "prompt.md": []byte("x")} {
		if err := os.WriteFile(filepath.Join(dir, name), body, 0600); err != nil {
			t.Fatal(err)
		}
	}
	const queuedLine = "argo check: 排队中（等复核名额（已运行 2/2））· 取消：argo task check cancel tq"
	if out, code := e.loomdIn(nil, "task", "status", "tq"); code != 0 || !strings.Contains(out, queuedLine) {
		t.Fatalf("status: %d\n%s", code, out)
	}
	if out, code := e.loomdIn(nil, "task", "wait", "tq", "--timeout", "1"); code != 124 || !strings.Contains(out, queuedLine) {
		t.Fatalf("wait while queued: %d\n%s", code, out)
	}
	if out, code := e.loomdIn(nil, "task", "check", "cancel", "tq"); code != 0 || !strings.Contains(out, "argo check: cancelled · make test · 已取消：没有运行") {
		t.Fatalf("cancel: %d\n%s", code, out)
	}
	if out, code := e.loomdIn(nil, "task", "check", "cancel", "tq"); code != 1 || !strings.Contains(out, "没有在排队") {
		t.Fatalf("cancel again: %d\n%s", code, out)
	}
	if out, code := e.loomdIn(nil, "task", "wait", "tq", "--timeout", "5"); code != 0 || !strings.Contains(out, "argo check: cancelled") {
		t.Fatalf("wait after cancel: %d\n%s", code, out)
	}
}
