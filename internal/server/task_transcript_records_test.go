package server

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/providers"
)

// Exercise the shared team transcript handler directly: no HTTP listener,
// ptyd, native CLI, browser, or UI is started.
func TestTaskTranscriptLargeRecordHandler(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	meta := providers.TaskMeta{ID: "large-record", TaskID: "large-record", Engine: "claude", CLI: "claude", Status: providers.TaskDone, Created: time.Now(), Attempts: 1}
	record := map[string]any{"type": "user", "message": map[string]any{"content": []any{map[string]any{"type": "tool_result", "content": "中文工具结果\n详情：research/report.md", "is_error": true}}}, "tool_use_result": map[string]any{"originalFile": strings.Repeat("FILE_DETAIL", 200000)}}
	first, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	first = append(first, '\n')
	tail := "worker diagnostic: exit 2\n"
	events := string(first) + tail + `{"type":"result"}`
	protocolTaskFixture(t, meta, events)
	s := &Server{}
	read := func(query string) transcriptView {
		t.Helper()
		request := httptest.NewRequest("GET", "/api/tasks/large-record/transcript"+query, nil)
		request.SetPathValue("id", meta.ID)
		response := httptest.NewRecorder()
		s.taskTranscript(response, request)
		if response.Code != 200 {
			t.Fatalf("transcript HTTP %d: %s", response.Code, response.Body.String())
		}
		var result transcriptView
		if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	firstPage := read("?since=100&generation=0")
	if firstPage.Generation != 1 || firstPage.Next != int64(len(first)) || firstPage.Text != "  ← ✗ 中文工具结果\n  ← ✗ 详情：research/report.md\n" || !firstPage.Ended {
		t.Fatalf("generation reset/first page: text_bytes=%d next=%d generation=%d", len(firstPage.Text), firstPage.Next, firstPage.Generation)
	}
	lastPage := read(fmt.Sprintf("?since=%d&generation=1", firstPage.Next))
	if lastPage.Next != int64(len(events)) || lastPage.Text != tail+"■ 结束\n" {
		t.Fatalf("second page: %+v", lastPage)
	}
	end := read(fmt.Sprintf("?since=%d&generation=1", lastPage.Next))
	if end.Next != lastPage.Next || end.Text != "" {
		t.Fatalf("EOF: %+v", end)
	}
	path, err := providers.TaskFile(meta.ID, "events.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	if after, err := os.ReadFile(path); err != nil || string(after) != events {
		t.Fatal("handler changed raw event details")
	}
}
