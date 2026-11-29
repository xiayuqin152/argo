package providers

import (
	"os"
	"strings"
	"testing"
	"time"
)

// FT129-02: TaskAgents answers from the task's own transcript and never
// converges the record (a running task whose runner is gone stays running
// for the reconciler that owns it); an ended task has no hint.
func TestTaskAgentsStuckIsReadOnly(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	gone := exitedTaskPID(t)
	old := time.Now().Add(-time.Hour)
	writeTaskFixture(t, TaskMeta{ID: "lost", CLI: "dscc", Engine: "claude", Autonomy: AutonomyFull, Workdir: dir, Status: TaskRunning, Created: old, Started: &old, RunnerPID: gone, PID: gone}, "p")
	var lines []string
	for i := 0; i < 6; i++ {
		at := time.Now().Add(time.Duration(i-10) * time.Second).UTC().Format(time.RFC3339Nano)
		id := "toolu_" + string(rune('a'+i))
		lines = append(lines,
			`{"type":"assistant","message":{"role":"assistant","content":[{"type":"tool_use","id":"`+id+`","name":"Bash","input":{"command":"go test ./x"}}]},"parent_tool_use_id":null,"timestamp":"`+at+`"}`,
			`{"type":"user","message":{"role":"user","content":[{"type":"tool_result","content":"Exit code 1\nFAIL\tx","is_error":true,"tool_use_id":"`+id+`"}]},"parent_tool_use_id":null,"timestamp":"`+at+`"}`)
	}
	events, _ := TaskFile("lost", "events.jsonl")
	if err := os.WriteFile(events, []byte(strings.Join(lines, "\n")+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	var agents TaskAgents
	st, err := agents.Stuck("lost")
	if err != nil || st == nil || st.Reason != "loop" || st.Failures != 6 || st.Action != "跑测试 ./x" {
		t.Fatalf("stuck: %+v %v", st, err)
	}
	if !strings.HasPrefix(st.Line(), "疑似原地打转：跑测试 ./x 失败 6 次（自 ") {
		t.Fatalf("line: %q", st.Line())
	}
	// A start that timed out long ago is the reconciler's to fail, not the
	// query's.
	writeTaskFixture(t, TaskMeta{ID: "late", CLI: "dscc", Engine: "claude", Autonomy: AutonomyFull, Workdir: dir, Status: TaskStarting, Created: old}, "p")
	if st, err := agents.Stuck("late"); err != nil || st != nil {
		t.Fatalf("starting: %+v %v", st, err)
	}
	for _, id := range []string{"lost", "late"} {
		if m := mustRead(t, id); m.Ended() {
			t.Fatalf("the query converged %s: %s", id, m.Status)
		}
	}
	done := time.Now()
	writeTaskFixture(t, TaskMeta{ID: "lost", CLI: "dscc", Engine: "claude", Autonomy: AutonomyFull, Workdir: dir, Status: TaskDone, Created: old, Finished: &done}, "p")
	if st, err := agents.Stuck("lost"); err != nil || st != nil {
		t.Fatalf("ended: %+v %v", st, err)
	}
}

// A Codex worker's failing commands count too: `codex exec --json` 0.163
// reports each as item.completed command_execution with exit_code and
// status failed (task_admission-evidence/stream-shape-codex-0.163.jsonl).
func TestCodexTaskLoopIsSeen(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	now := time.Now()
	writeTaskFixture(t, TaskMeta{ID: "cx", CLI: "codex", Engine: "codex", Autonomy: AutonomyFull, Workdir: dir, Status: TaskRunning, Created: now, Started: &now, RunnerPID: os.Getpid(), RunnerStart: ProcessStart(os.Getpid())}, "p")
	var lines []string
	for i := 0; i < 6; i++ {
		id := "item_" + string(rune('a'+i))
		lines = append(lines,
			`{"type":"item.started","item":{"id":"`+id+`","type":"command_execution","command":"/bin/bash -lc 'go test ./x'","aggregated_output":"","exit_code":null,"status":"in_progress"}}`,
			`{"type":"item.completed","item":{"id":"`+id+`","type":"command_execution","command":"/bin/bash -lc 'go test ./x'","aggregated_output":"FAIL","exit_code":1,"status":"failed"}}`)
	}
	events, _ := TaskFile("cx", "events.jsonl")
	if err := os.WriteFile(events, []byte(strings.Join(lines, "\n")+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	var agents TaskAgents
	if st, err := agents.Stuck("cx"); err != nil || st == nil || st.Reason != "loop" || st.Failures != 6 {
		t.Fatalf("codex loop: %+v %v", st, err)
	}
}
