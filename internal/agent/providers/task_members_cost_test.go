package providers

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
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
