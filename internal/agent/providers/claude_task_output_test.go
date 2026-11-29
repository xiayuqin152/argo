package providers

import (
	"path/filepath"
	"testing"
	"time"

	"loom/internal/agent/model"
)

// FT120-01: a background Bash call's result names the file its output goes
// to (the real Claude Code text). Only a file of this user's Claude temp
// directory, under this session and this task id, is kept.
func TestClaudeBackgroundOutputPath(t *testing.T) {
	root := t.TempDir()
	defer func(old func() string) { claudeTaskRoot = old }(claudeTaskRoot)
	claudeTaskRoot = func() string { return root }
	sid := "e1682602-1de9-4531-ad5c-5c9af6f747d1"
	good := filepath.Join(root, "-srv-data-proj", sid, "tasks", "bttyu9bsv.output")
	result := func(path string) string {
		return "Command running in background with ID: bttyu9bsv. Output is being written to: " + path + ". You will be notified when it completes. To check interim output, use Read on that file path."
	}
	for _, c := range []struct {
		name, transcript, text, want string
	}{
		{"main session", "/h/.claude/projects/-srv-data-proj/" + sid + ".jsonl", result(good), good},
		{"a subagent of it", "/h/.claude/projects/-srv-data-proj/" + sid + "/subagents/agent-a1.jsonl", result(good), good},
		{"another session", "/h/.claude/projects/-srv-data-proj/other.jsonl", result(good), ""},
		{"another task id", "/h/.claude/projects/-srv-data-proj/" + sid + ".jsonl", result(filepath.Join(root, "-srv-data-proj", sid, "tasks", "x.output")), ""},
		{"outside the temp root", "/h/.claude/projects/-srv-data-proj/" + sid + ".jsonl", result("/etc/" + sid + "/tasks/bttyu9bsv.output"), ""},
		{"a climb out", "/h/.claude/projects/-srv-data-proj/" + sid + ".jsonl", result(filepath.Join(root, "..", "x", sid, "tasks", "bttyu9bsv.output")), ""},
		{"no path", "/h/.claude/projects/-srv-data-proj/" + sid + ".jsonl", "Command running in background with ID: bttyu9bsv.", ""},
	} {
		if got := claudeTaskOutput(c.transcript, c.text, "bttyu9bsv"); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
	// End to end through the parser: the task keeps the path.
	f := newClaudeFile("/h/.claude/projects/-srv-data-proj/" + sid + ".jsonl")
	a := model.Agent{ID: "root"}
	s := model.Snapshot{Agents: []model.Agent{a}}
	f.applyRecord(object{"type": "assistant", "timestamp": "2026-11-06T10:00:00Z", "uuid": "a1", "message": object{"role": "assistant", "content": []any{
		object{"type": "tool_use", "id": "t1", "name": "Bash", "input": object{"command": "go test ./...", "description": "跑全量测试", "run_in_background": true}}}}}, &a, &s, map[string]string{}, time.Time{})
	f.applyRecord(object{"type": "user", "timestamp": "2026-11-06T10:00:01Z", "uuid": "r1", "toolUseResult": object{"backgroundTaskId": "bttyu9bsv"},
		"message": object{"role": "user", "content": []any{object{"type": "tool_result", "tool_use_id": "t1", "content": result(good)}}}}, &a, &s, map[string]string{}, time.Time{})
	if task := a.Background["bttyu9bsv"]; task.Output != good || task.Description != "跑全量测试" {
		t.Fatalf("task %+v", task)
	}
}
