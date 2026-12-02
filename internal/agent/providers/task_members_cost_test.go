package providers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
)

func TestTaskThinkingTelemetryKeepsRecordState(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	meta := TaskMeta{ID: "telemetry", CLI: "claude", Engine: "claude", Workdir: dir, Status: TaskDone, Created: at}
	task := writeTaskFixture(t, meta, "prompt")
	// These records have no modeled state. A field on one of them must not
	// leak into the following assistant record when its decode map is reused.
	heartbeat := `{"type":"system","subtype":"thinking_tokens","estimated_tokens":3,"parent_tool_use_id":"child"}` + "\n"
	prefix := strings.Repeat(heartbeat, 512)
	answer := fmt.Sprintf(`{"type":"assistant","timestamp":%q,"message":{"content":[{"type":"text","text":"fixture answer"}]}}`+"\n", at.Format(time.RFC3339))
	// A timestamp on this otherwise unused subtype is still activity.
	stamp := fmt.Sprintf(`{"type":"system","subtype":"thinking_tokens","timestamp":%q}`+"\n", at.Add(time.Minute).Format(time.RFC3339))
	data := prefix + answer + stamp
	path := filepath.Join(task, "events.jsonl")
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	member := &taskMember{readOnly: true}
	if err := member.refresh(meta.ID, "lead"); err != nil {
		t.Fatal(err)
	}
	if len(member.agent.Entries) != 1 || lastAssistant(member.agent) != "fixture answer" || member.agent.Entries[0].NativeID != taskRecordID(0, int64(len(prefix))) {
		t.Fatal("telemetry changed the answer or its byte-based identity")
	}
	if !member.agent.Seen.Equal(at.Add(time.Minute)) || member.events.offset != int64(len(data)) {
		t.Fatal("timestamped activity or the consumed byte offset was lost")
	}
	if err := member.refresh(meta.ID, "lead"); err != nil || len(member.agent.Entries) != 1 {
		t.Fatal("unchanged refresh duplicated a record")
	}
	more := []byte(heartbeat + answer)
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.Write(more)
	f.Close()
	if err != nil {
		t.Fatal(err)
	}
	if err := member.refresh(meta.ID, "lead"); err != nil || member.events.offset != int64(len(data)+len(more)) {
		t.Fatal("appended records did not continue at the prior byte offset")
	}
}

func TestTaskThinkingTelemetryKeepsParseWarnings(t *testing.T) {
	if isolate(t) {
		return
	}
	for name, record := range map[string]string{
		"malformed":      `{"type":"system","subtype":"thinking_tokens",broken` + "\n",
		"numberOverflow": `{"type":"system","subtype":"thinking_tokens","estimated_tokens":1e400}` + "\n",
		"oversized":      `{"type":"system","subtype":"thinking_tokens","padding":"` + strings.Repeat("x", maxRecord) + "\"}\n",
	} {
		t.Run(name, func(t *testing.T) {
			dir := taskTestEnvironment(t)
			meta := TaskMeta{ID: "bad-telemetry", CLI: "claude", Engine: "claude", Workdir: dir, Status: TaskDone, Created: time.Now()}
			task := writeTaskFixture(t, meta, "prompt")
			if err := os.WriteFile(filepath.Join(task, "events.jsonl"), []byte(record), 0600); err != nil {
				t.Fatal(err)
			}
			member := &taskMember{readOnly: true}
			if err := member.refresh(meta.ID, "lead"); err == nil {
				t.Fatal("unused telemetry hid a native record warning")
			}
		})
	}
}

func TestTaskMembersOutputMDReadOnceAndInvalidation(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	at := time.Date(2026, 2, 1, 10, 0, 0, 0, time.UTC)
	meta := TaskMeta{ID: "output-once", CLI: "claude", Engine: "claude", Workdir: dir, Status: TaskDone, Attempts: 1, Created: at}
	task := writeTaskFixture(t, meta, "prompt")
	// First refresh: ended task without events.jsonl and without output.md -> caches outputReadStamp.
	member := &taskMember{readOnly: true}
	if err := member.refresh(meta.ID, "lead"); err != nil {
		t.Fatal(err)
	}
	if member.stamp == "" || member.outputReadStamp != member.stamp {
		t.Fatalf("expected outputReadStamp=%q, got %q", member.stamp, member.outputReadStamp)
	}
	if lastAssistant(member.agent) != "" {
		t.Fatalf("unexpected assistant entry: %+v", member.agent.Entries)
	}
	// Adding output.md without changing meta.json stamp must not trigger a re-read.
	outPath := filepath.Join(task, "output.md")
	if err := os.WriteFile(outPath, []byte("late output without meta change"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := member.refresh(meta.ID, "lead"); err != nil {
		t.Fatal(err)
	}
	if lastAssistant(member.agent) != "" {
		t.Fatalf("output.md was re-read despite unchanged meta stamp: %+v", member.agent.Entries)
	}

	// Updating meta.json invalidates stamp and triggers reading output.md.
	finished := at.Add(time.Minute)
	meta.Finished = &finished
	raw, err := json.Marshal(meta)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(task, "meta.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	if err := member.refresh(meta.ID, "lead"); err != nil {
		t.Fatal(err)
	}
	if got := lastAssistant(member.agent); got != "late output without meta change" {
		t.Fatalf("after meta change, assistant = %q", got)
	}

	// Generation change resets outputReadStamp and re-reads output.md for the new attempt.
	meta.Attempts = 2
	raw, err = json.Marshal(meta)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(task, "meta.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(outPath, []byte("attempt 2 answer"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := member.refresh(meta.ID, "lead"); err != nil {
		t.Fatal(err)
	}
	if got := lastAssistant(member.agent); got != "attempt 2 answer" {
		t.Fatalf("after generation change, assistant = %q", got)
	}

	// Transient permission error on output.md must not cache outputReadStamp.
	if os.Geteuid() != 0 {
		meta.Attempts = 3
		raw, err = json.Marshal(meta)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(task, "meta.json"), raw, 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(outPath, 0000); err != nil {
			t.Fatal(err)
		}
		if err := member.refresh(meta.ID, "lead"); err != nil {
			_ = os.Chmod(outPath, 0600)
			t.Fatal(err)
		}
		if member.outputReadStamp != "" {
			_ = os.Chmod(outPath, 0600)
			t.Fatalf("permission error cached outputReadStamp=%q", member.outputReadStamp)
		}
		if err := os.Chmod(outPath, 0600); err != nil {
			t.Fatal(err)
		}
		if err := member.refresh(meta.ID, "lead"); err != nil {
			t.Fatal(err)
		}
		if got := lastAssistant(member.agent); got != "attempt 2 answer" {
			t.Fatalf("did not recover after output.md became readable: %q", got)
		}
	}
}

func TestTaskMembersReadOnlyMissingMeta(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	// First read of a nonexistent readOnly task must return ErrNotExist without creating a lock file.
	member := &taskMember{readOnly: true}
	err := member.refresh("does-not-exist", "lead")
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing task err = %v, want os.ErrNotExist", err)
	}
	tasksDir, err := TasksDir()
	if err != nil {
		t.Fatal(err)
	}
	if _, statErr := os.Stat(filepath.Join(tasksDir, "does-not-exist")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("readOnly missing task created task dir or lock: %v", statErr)
	}

	// Subsequent read after meta.json is deleted must also return ErrNotExist (not swallowed) and clear stamp.
	meta := TaskMeta{ID: "vanish-task", CLI: "claude", Engine: "claude", Workdir: dir, Status: TaskDone, Created: time.Now()}
	task := writeTaskFixture(t, meta, "prompt")
	ro := &taskMember{readOnly: true}
	if err := ro.refresh(meta.ID, "lead"); err != nil {
		t.Fatal(err)
	}
	if ro.stamp == "" {
		t.Fatal("expected populated stamp after initial read")
	}
	if err := os.Remove(filepath.Join(task, "meta.json")); err != nil {
		t.Fatal(err)
	}
	if err := ro.refresh(meta.ID, "lead"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("deleted meta.json err = %v, want os.ErrNotExist", err)
	}
	if ro.stamp != "" {
		t.Fatalf("expected cleared stamp after failed read, got %q", ro.stamp)
	}

	// Cancelled context on an ended non-readOnly task must still honor cancellation.
	meta2 := TaskMeta{ID: "cancel-ended", CLI: "claude", Engine: "claude", Workdir: dir, Status: TaskDone, Created: time.Now()}
	writeTaskFixture(t, meta2, "prompt")
	rw := &taskMember{}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := rw.refreshContents(ctx, meta2.ID, "lead", true); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled ended task err = %v, want context.Canceled", err)
	}
}

func TestTaskMembersClaudeNilLinksSubagent(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	at := time.Date(2026, 2, 1, 12, 0, 0, 0, time.UTC)
	meta := TaskMeta{ID: "nil-links-subagent", CLI: "claude", Engine: "claude", Workdir: dir, Status: TaskDone, Created: at}
	task := writeTaskFixture(t, meta, "prompt")
	// A Claude task event with tool_result carrying toolUseResult.agentId exercises
	// applyRecord's links[childID] = title branch with links == nil.
	toolCall := fmt.Sprintf(`{"type":"assistant","timestamp":%q,"message":{"role":"assistant","content":[{"type":"tool_use","id":"tu1","name":"Agent","input":{"description":"child work"}}]}}`+"\n", at.Format(time.RFC3339))
	toolResult := fmt.Sprintf(`{"type":"user","timestamp":%q,"toolUseResult":{"agentId":"sub-42","status":"completed"},"message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu1","content":"done"}]}}`+"\n", at.Add(time.Second).Format(time.RFC3339))
	if err := os.WriteFile(filepath.Join(task, "events.jsonl"), []byte(toolCall+toolResult), 0600); err != nil {
		t.Fatal(err)
	}
	member := &taskMember{readOnly: true}
	if err := member.refresh(meta.ID, "lead"); err != nil {
		t.Fatalf("refresh with subagent tool_result and nil links failed: %v", err)
	}
}

func TestTaskMembersThinkingTelemetryZeroAlloc(t *testing.T) {
	valid := []byte(`{"type":"system","subtype":"thinking_tokens","estimated_tokens":123,"estimated_tokens_delta":45,"session_id":"01234567-89ab-cdef-0123-456789abcdef","uuid":"fedcba98-7654-3210-fedc-ba9876543210"}` + "\n")
	if !taskThinkingTelemetry(valid) {
		t.Fatal("valid thinking telemetry rejected")
	}
	for _, bad := range []string{
		`{"type":"system","subtype":"thinking_tokens","estimated_tokens":01,"estimated_tokens_delta":45,"session_id":"01234567-89ab-cdef-0123-456789abcdef","uuid":"fedcba98-7654-3210-fedc-ba9876543210"}` + "\n",
		`{"type":"system","subtype":"thinking_tokens","estimated_tokens":123,"estimated_tokens_delta":45,"session_id":"01234567-89ab-cdef-0123-456789abcde","uuid":"fedcba98-7654-3210-fedc-ba9876543210"}` + "\n",
		`{"type":"system","subtype":"thinking_tokens","estimated_tokens":123,"estimated_tokens_delta":45,"session_id":"01234567-89ab-cdef-0123-456789abcdef","uuid":"fedcba98-7654-3210-fedc-ba9876543210","extra":1}` + "\n",
	} {
		if taskThinkingTelemetry([]byte(bad)) {
			t.Fatalf("invalid thinking telemetry accepted: %s", bad)
		}
	}
	if allocs := testing.AllocsPerRun(100, func() { _ = taskThinkingTelemetry(valid) }); allocs != 0 {
		t.Fatalf("taskThinkingTelemetry allocs = %v, want 0", allocs)
	}
	// hasEntry skips Clean/ClipMasked when no entry has the requested role.
	a := model.Agent{Entries: []model.Entry{{Role: "assistant", Text: "hello"}}}
	if hasEntry(a, "error", "boom") {
		t.Fatal("hasEntry matched wrong role")
	}
	a.Entries = append(a.Entries, model.Entry{Role: "error", Text: "boom"})
	if !hasEntry(a, "error", "boom") {
		t.Fatal("hasEntry missed matching role")
	}
}
