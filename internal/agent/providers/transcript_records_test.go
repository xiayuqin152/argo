package providers

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Sanitized structure of the Edit result at events.jsonl:4880 in task
// t1114-120610-b587a17a. Its content is short; originalFile makes the real
// record 1,204,176 bytes. Metadata is deliberately not a human transcript.
const claudeToolResultFixture = `{
  "type":"user",
  "message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"edit-1","content":"The file /repo/docs/api.md has been updated successfully.\n中文：变更完成\n报告：research/report.md"}]},
  "session_id":"fixture-session","uuid":"fixture-result",
  "timestamp":"2026-11-14T12:00:00Z","parent_tool_use_id":null,
  "tool_use_result":{
    "filePath":"/repo/docs/api.md","oldString":"old","newString":"new",
    "originalFile":"ORIGINAL_FILE_DETAIL\n",
    "structuredPatch":[{"oldStart":1,"oldLines":1,"newStart":1,"newLines":1,"lines":["-old","+new"]}],
    "userModified":false,"replaceAll":false,"contentNotInModelContext":true
  }
}`

func transcriptRecordFixture(t *testing.T) object {
	t.Helper()
	var record object
	if err := json.Unmarshal([]byte(claudeToolResultFixture), &record); err != nil {
		t.Fatal(err)
	}
	return record
}

func transcriptEventsFile(t *testing.T) (TaskMeta, string) {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	meta := TaskMeta{ID: "record-fixture", Engine: "claude"}
	path, err := TaskFile(meta.ID, "events.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	return meta, path
}

func TestTaskTranscriptLargeClaudeMetadata(t *testing.T) {
	meta, path := transcriptEventsFile(t)
	record := transcriptRecordFixture(t)
	want := renderClaudeEvent(record)
	if !strings.Contains(want, "← The file /repo/docs/api.md") || !strings.Contains(want, "← 中文：变更完成\n") || !strings.Contains(want, "research/report.md") {
		t.Fatalf("fixture lacks human result: %q", want)
	}
	obj(record["tool_use_result"])["originalFile"] = strings.Repeat("ORIGINAL_FILE_DETAIL\n", maxTranscriptChunk/10)
	events := jsonLines(t, record)
	if len(events) <= maxTranscriptChunk {
		t.Fatal("fixture must cross the transcript batch boundary")
	}
	if err := os.WriteFile(path, []byte(events), 0600); err != nil {
		t.Fatal(err)
	}
	var text strings.Builder
	var offset int64
	for calls := 0; ; calls++ {
		if calls > 10 {
			t.Fatal("transcript cursor stalled")
		}
		chunk, next, err := TaskTranscript(meta, offset)
		if err != nil {
			t.Fatal(err)
		}
		text.WriteString(chunk)
		if next == offset {
			break
		}
		offset = next
	}
	if text.String() != want {
		t.Fatalf("human transcript mismatch: got %d bytes, want %d; raw_metadata=%t", text.Len(), len(want), strings.Contains(text.String(), "ORIGINAL_FILE_DETAIL"))
	}
	if offset != int64(len(events)) {
		t.Fatalf("cursor=%d, event bytes=%d", offset, len(events))
	}
	if after, err := os.ReadFile(path); err != nil || string(after) != events {
		t.Fatal("event details changed")
	}
}

func TestTaskTranscriptRecordBoundaries(t *testing.T) {
	t.Run("batch-budget", func(t *testing.T) {
		meta, path := transcriptEventsFile(t)
		record := transcriptRecordFixture(t)
		obj(record["tool_use_result"])["originalFile"] = strings.Repeat("detail", maxTranscriptChunk/2)
		first := jsonLines(t, record)
		second := jsonLines(t, object{"type": "assistant", "message": object{"content": []any{object{"type": "text", "text": "后续进展\n引用：research/report.md"}}}})
		if err := os.WriteFile(path, []byte(first+second), 0600); err != nil {
			t.Fatal(err)
		}
		text, next, err := TaskTranscript(meta, 0)
		if err != nil || next != int64(len(first)) || text != renderClaudeEvent(record) {
			t.Fatalf("first batch: bytes=%d cursor=%d want=%d err=%v", len(text), next, len(first), err)
		}
		text, end, err := TaskTranscript(meta, next)
		if err != nil || end != int64(len(first+second)) || text != "后续进展\n引用：research/report.md\n" {
			t.Fatalf("next batch: %q cursor=%d err=%v", text, end, err)
		}
		if text, again, err := TaskTranscript(meta, end); err != nil || text != "" || again != end {
			t.Fatalf("EOF replay: bytes=%d cursor=%d err=%v", len(text), again, err)
		}
	})
	t.Run("partial-large-tail", func(t *testing.T) {
		meta, path := transcriptEventsFile(t)
		record := transcriptRecordFixture(t)
		obj(record["tool_use_result"])["originalFile"] = strings.Repeat("detail", maxTranscriptChunk/2)
		event := jsonLines(t, record)
		prefix := "worker diagnostic 中文\n"
		if err := os.WriteFile(path, []byte(prefix+strings.TrimSuffix(event, "\n")), 0600); err != nil {
			t.Fatal(err)
		}
		text, offset, err := TaskTranscript(meta, 0)
		if err != nil || text != prefix || offset != int64(len(prefix)) {
			t.Fatalf("partial after complete line: bytes=%d cursor=%d err=%v", len(text), offset, err)
		}
		for range 2 {
			text, next, err := TaskTranscript(meta, offset)
			if err != nil || text != "" || next != offset {
				t.Fatalf("partial record consumed: bytes=%d cursor=%d err=%v", len(text), next, err)
			}
		}
		file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			t.Fatal(err)
		}
		_, writeErr := file.WriteString("\n")
		closeErr := file.Close()
		if writeErr != nil || closeErr != nil {
			t.Fatalf("append: %v; close: %v", writeErr, closeErr)
		}
		text, next, err := TaskTranscript(meta, offset)
		if err != nil || text != renderClaudeEvent(record) || next != int64(len(prefix+event)) {
			t.Fatalf("completed record: bytes=%d cursor=%d err=%v", len(text), next, err)
		}
	})
	t.Run("plain-diagnostics-and-invalid-json", func(t *testing.T) {
		meta, path := transcriptEventsFile(t)
		events := "\n错误：permission denied\n{broken record\n"
		if err := os.WriteFile(path, []byte(events), 0600); err != nil {
			t.Fatal(err)
		}
		for _, offset := range []int64{0, -1, int64(len(events) + 1)} {
			text, next, err := TaskTranscript(meta, offset)
			if err != nil || next != int64(len(events)) || text != "错误：permission denied\n{broken record\n" {
				t.Fatalf("diagnostics at %d: %q cursor=%d err=%v", offset, text, next, err)
			}
		}
	})
	t.Run("large-codex-record", func(t *testing.T) {
		meta, path := transcriptEventsFile(t)
		meta.Engine = "codex"
		record := object{"type": "item.completed", "item": object{"type": "command_execution", "aggregated_output": "中文失败\n报告：research/report.md", "exit_code": 2}, "extra_metadata": strings.Repeat("detail", maxTranscriptChunk/2)}
		events := jsonLines(t, record)
		if err := os.WriteFile(path, []byte(events), 0600); err != nil {
			t.Fatal(err)
		}
		text, next, err := TaskTranscript(meta, 0)
		if err != nil || next != int64(len(events)) || text != "  ← ✗ 退出码 2 中文失败\n  ← 报告：research/report.md\n" {
			t.Fatalf("codex human result: bytes=%d cursor=%d err=%v", len(text), next, err)
		}
	})
}

func TestTaskTranscriptUnterminatedTail(t *testing.T) {
	const prefix = "worker diagnostic\n"
	const truncated = `{"type":"result"`
	large := truncated + `,"padding":"` + strings.Repeat("x", maxTranscriptChunk) + `"}`
	for _, tc := range []struct {
		name, status, tail, want string
		wantNext                 int
	}{
		{"ended-large-json", TaskDone, large, prefix + "■ 结束\n", len(prefix) + len(large)},
		{"running-large-json", TaskRunning, large, prefix, len(prefix)},
		{"running-truncated-json", TaskRunning, truncated, prefix, len(prefix)},
		{"ended-truncated-json", TaskCrashed, truncated, prefix, len(prefix)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			meta, path := transcriptEventsFile(t)
			meta.Status = tc.status
			if err := os.WriteFile(path, []byte(prefix+tc.tail), 0600); err != nil {
				t.Fatal(err)
			}
			text, next, err := TaskTranscript(meta, 0)
			if err != nil || text != tc.want || next != int64(tc.wantNext) {
				t.Fatalf("tail read: bytes=%d want=%d cursor=%d want=%d err=%v", len(text), len(tc.want), next, tc.wantNext, err)
			}
			if text, again, err := TaskTranscript(meta, next); err != nil || text != "" || again != next {
				t.Fatalf("tail replay: bytes=%d cursor=%d want=%d err=%v", len(text), again, next, err)
			}
		})
	}
}

func TestTaskTranscriptClaudeSemanticContent(t *testing.T) {
	meta, path := transcriptEventsFile(t)
	record := transcriptRecordFixture(t)
	part := obj(arr(nested(record["message"], "content"))[0])
	part["is_error"] = true
	part["content"] = []any{object{"type": "text", "text": "失败：编译错误\n详情：research/build.log"}, object{"type": "image", "data": "not-human-text"}, object{"type": "text", "text": "退出码 2"}}
	events := jsonLines(t,
		object{"type": "assistant", "message": object{"content": []any{object{"type": "tool_use", "name": "Edit", "input": object{"file_path": "/repo/docs/api.md"}}, object{"type": "text", "text": "进展：正在验收\n报告：research/report.md"}}}},
		record,
		object{"type": "result", "is_error": true, "duration_ms": 2000, "result": "验证失败：research/build.log"})
	if err := os.WriteFile(path, []byte(events), 0600); err != nil {
		t.Fatal(err)
	}
	text, next, err := TaskTranscript(meta, 0)
	want := "→ Edit /repo/docs/api.md\n进展：正在验收\n报告：research/report.md\n  ← ✗ 失败：编译错误\n  ← ✗ 详情：research/build.log\n  ← ✗ 退出码 2\n■ 出错结束，用时 2 秒：验证失败：research/build.log\n"
	if err != nil || next != int64(len(events)) || text != want {
		t.Fatalf("semantic content: %q cursor=%d err=%v", text, next, err)
	}
}

type repeatByteReader struct {
	b    byte
	left int
}

func (r *repeatByteReader) Read(p []byte) (int, error) {
	if r.left <= 0 {
		return 0, io.EOF
	}
	n := min(len(p), r.left)
	for i := range n {
		p[i] = r.b
	}
	r.left -= n
	return n, nil
}

type cancelAfterBytesReader struct {
	io.Reader
	limit  int64
	read   int64
	cancel context.CancelFunc
}

func (r *cancelAfterBytesReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	r.read += int64(n)
	if r.read >= r.limit && r.cancel != nil {
		r.cancel()
		r.cancel = nil
	}
	return n, err
}

func TestReadTaskTranscriptOversizedLines(t *testing.T) {
	t.Parallel()
	const prefix = "before oversized\n"
	const openJSON = `{"type":"assistant","message":{"content":[{"type":"text","text":"must-not-render"}]},"pad":"`
	const closeJSON = "\"}\n"
	const padLen = maxTaskStreamRecord + 2<<20
	const suffix = `{"type":"assistant","message":{"content":[{"type":"text","text":"after oversized"}]}}` + "\n"

	oversizedLen := int64(len(openJSON) + padLen + len(closeJSON))

	t.Run("complete-oversized-line-and-subsequent-lines", func(t *testing.T) {
		src := io.MultiReader(
			strings.NewReader(prefix),
			strings.NewReader(openJSON),
			&repeatByteReader{b: 'x', left: padLen},
			strings.NewReader(closeJSON),
			strings.NewReader(suffix),
		)
		text, next, err := readTaskTranscript(context.Background(), TaskMeta{Engine: "claude", Status: TaskRunning}, src, 0)
		wantText := prefix + oversizedTranscriptPlaceholder
		wantNext := int64(len(prefix)) + oversizedLen
		if err != nil || text != wantText || next != wantNext {
			t.Fatalf("batch 1: text=%q want=%q next=%d want=%d err=%v", text, wantText, next, wantNext, err)
		}
		// Next read starting at next parses the subsequent line cleanly.
		text2, next2, err := readTaskTranscript(context.Background(), TaskMeta{Engine: "claude", Status: TaskRunning}, strings.NewReader(suffix), next)
		wantEnd := wantNext + int64(len(suffix))
		if err != nil || text2 != "after oversized\n" || next2 != wantEnd {
			t.Fatalf("batch 2: text=%q next=%d want=%d err=%v", text2, next2, wantEnd, err)
		}
	})

	t.Run("unterminated-oversized-eof-tail", func(t *testing.T) {
		const tailOpen = `{"type":"result","pad":"`
		const tailClose = `"}`
		tailLen := int64(len(tailOpen) + padLen + len(tailClose))

		for _, tc := range []struct {
			name     string
			status   string
			wantText string
			wantNext int64
		}{
			{"running-keeps-partial-unconsumed", TaskRunning, prefix, int64(len(prefix))},
			{"ended-advances-with-placeholder", TaskDone, prefix + oversizedTranscriptPlaceholder, int64(len(prefix)) + tailLen},
		} {
			t.Run(tc.name, func(t *testing.T) {
				src := io.MultiReader(
					strings.NewReader(prefix),
					strings.NewReader(tailOpen),
					&repeatByteReader{b: 'x', left: padLen},
					strings.NewReader(tailClose),
				)
				text, next, err := readTaskTranscript(context.Background(), TaskMeta{Engine: "claude", Status: tc.status}, src, 0)
				if err != nil || text != tc.wantText || next != tc.wantNext {
					t.Fatalf("tail (%s): text=%q want=%q next=%d want=%d err=%v", tc.status, text, tc.wantText, next, tc.wantNext, err)
				}
			})
		}
	})

	t.Run("cancel-during-oversized-discard", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		total := int64(maxTaskStreamRecord + 32<<20)
		cancelAt := int64(maxTaskStreamRecord + 1<<20)
		src := &cancelAfterBytesReader{
			Reader: io.MultiReader(&repeatByteReader{b: 'x', left: int(total)}, strings.NewReader("\n")),
			limit:  cancelAt,
			cancel: cancel,
		}
		text, next, err := readTaskTranscript(ctx, TaskMeta{Engine: "claude", Status: TaskDone}, src, 11)
		if !errors.Is(err, context.Canceled) || text != "" || next != 11 {
			t.Fatalf("cancel during discard: text=%q next=%d err=%v", text, next, err)
		}
		if src.read >= total {
			t.Fatalf("discard did not stop promptly on cancel: read=%d/%d", src.read, total)
		}
	})
}
