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

func TestTaskReadLargeClaudeRecord(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("LOOM_RUN_ID", "")
	t.Setenv("LOOM_TASK_ID", "")
	meta := providers.TaskMeta{ID: "claude-large", TaskID: "claude-large", Engine: "claude", CLI: "claude", Status: providers.TaskDone, Created: time.Now()}
	path, err := providers.TaskFile(meta.ID, "events.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(meta)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(filepath.Dir(path), "meta.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	var events strings.Builder
	encoder := json.NewEncoder(&events)
	for _, record := range []map[string]any{
		{"type": "user", "message": map[string]any{"role": "user", "content": []any{map[string]any{"type": "tool_result", "content": "已更新 /repo/docs/api.md\n中文多行\n详情：research/report.md"}}}, "tool_use_result": map[string]any{"originalFile": strings.Repeat("FILE_DETAIL", 200000), "structuredPatch": []any{}}},
		{"type": "assistant", "message": map[string]any{"content": []any{map[string]any{"type": "text", "text": "进展：检查完成\n报告：research/report.md"}}}},
		{"type": "result", "is_error": false},
	} {
		if err := encoder.Encode(record); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(path, []byte(events.String()), 0600); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		lines string
		want  string
	}{
		{"0", "  ← 已更新 /repo/docs/api.md\n  ← 中文多行\n  ← 详情：research/report.md\n进展：检查完成\n报告：research/report.md\n■ 结束\n"},
		{"2", "报告：research/report.md\n■ 结束\n"},
	} {
		text, err := capture(t, func() error { return taskRead([]string{meta.ID, "-n", test.lines}) })
		if err != nil || text != test.want {
			t.Fatalf("task read -n %s: bytes=%d want=%d err=%v", test.lines, len(text), len(test.want), err)
		}
	}
	if after, err := os.ReadFile(path); err != nil || string(after) != events.String() {
		t.Fatal("CLI changed raw event details")
	}
}

func legacyTailLines(text string, lines int) string {
	if lines > 0 {
		all := strings.Split(strings.TrimRight(text, "\n"), "\n")
		if len(all) > lines {
			return strings.Join(all[len(all)-lines:], "\n") + "\n"
		}
	}
	return text
}

func TestTaskTailLinesParity(t *testing.T) {
	inputs := []string{
		"",
		"\n",
		"\n\n",
		"a",
		"a\nb",
		"a\nb\n",
		"a\nb\n\n",
		"\na\nb\n",
		"a\n\nb\n",
		"\n\n\na",
		"第一行\n第二行 \U00020000\n第三行\n",
		"第一行\n第二行\n第三行",
		"a\nb\nc\nd\ne\n",
	}
	lineCounts := []int{-1, 0, 1, 2, 3, 4, 5, 10}
	for _, text := range inputs {
		for _, lines := range lineCounts {
			var got strings.Builder
			writeTailLines(&got, text, lines)
			want := legacyTailLines(text, lines)
			if got.String() != want {
				t.Errorf("writeTailLines(%q, %d) = %q, want %q", text, lines, got.String(), want)
			}
		}
	}
}
