package main

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"loom/internal/agent/providers"
)

func TestTaskReadFollowDrainsFinalGeneration(t *testing.T) {
	if isolate(t) {
		return
	}
	inboxEnvironment(t)
	meta := providers.TaskMeta{ID: "follow", ProtocolVersion: 1, Engine: "codex", Status: providers.TaskRunning, PID: os.Getpid(), Created: time.Now()}
	writeTeamTask(t, meta)
	path, err := providers.TaskFile(meta.ID, "events.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("ready\n"), 0600); err != nil {
		t.Fatal(err)
	}
	// A retry can finish between two polls. Its first record alone fills
	// the read budget, and the last record has no terminating newline.
	events := `{"type":"thread.started","thread_id":"new","padding":"` + strings.Repeat("x", 1<<20) + "\"}\n" + `{"type":"turn.completed"}`
	if err := os.WriteFile(path+".next", []byte(events), 0600); err != nil {
		t.Fatal(err)
	}
	bin := sharedLoomd(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	cmd := exec.CommandContext(ctx, bin, "task", "read", meta.ID, "-f")
	defer cancel()
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if t.Failed() {
			cancel()
		}
		if err := cmd.Wait(); err != nil {
			t.Error(err)
		}
	}()
	reader := bufio.NewReader(stdout)
	if line, err := reader.ReadString('\n'); err != nil || line != "ready\n" {
		t.Fatalf("initial read: %q %v", line, err)
	}
	// Publish the new log and its generation under the runner's lock.
	lock, err := os.OpenFile(filepath.Join(filepath.Dir(path), "lock"), os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path+".next", path); err != nil {
		t.Fatal(err)
	}
	meta.Status, meta.Attempts = providers.TaskDone, 1
	writeTeamTask(t, meta)
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	out, err := io.ReadAll(reader)
	if err != nil || !strings.HasPrefix(string(out), "\n[retry generation 1]\n▶ 会话 new\n■ 本轮结束\n") || strings.Count(string(out), "■ 本轮结束") != 1 {
		t.Fatalf("follow lost final generation: %q %v", out, err)
	}
}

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
