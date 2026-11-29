package providers

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestTaskCodexJSONReuseRecordBoundaries(t *testing.T) {
	base := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
	id := "json-reuse-boundaries"
	dir, err := taskDir(id)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	parent, level := "", 1
	meta := TaskMeta{ID: id, TaskID: "fixture-family", Run: "fixture-run", CLI: "codex", Engine: "codex",
		Name: "nonempty assignment", Profile: "fixture", Status: TaskDone, Created: time.Now().Add(-time.Minute),
		ParentTaskID: &parent, Level: &level, ProtocolVersion: TaskProtocolVersion,
		Coordination: &TaskCoordination{NativeComplete: true}}
	if err := writeTask(meta); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "prompt.md"), []byte("nonempty isolated assignment"), 0600); err != nil {
		t.Fatal(err)
	}
	var member taskMember
	member.readOnly = true
	var contents string
	var trace []json.RawMessage
	capture := func(label string, bad int, partial bool) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "events.jsonl"), []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
		err := member.refresh(id, "root")
		if bad == 0 && err != nil || bad > 0 && (err == nil || !strings.Contains(err.Error(), "格式损坏")) {
			t.Fatalf("%s unexpected parse result: %v", label, err)
		}
		if member.events.bad != bad {
			t.Fatalf("%s bad records=%d want %d", label, member.events.bad, bad)
		}
		wantOffset := int64(len(contents))
		if partial {
			wantOffset = int64(strings.LastIndex(contents, "\n") + 1)
		}
		if member.events.offset != wantOffset {
			t.Fatalf("%s offset=%d want %d", label, member.events.offset, wantOffset)
		}
		errorText := ""
		if err != nil {
			errorText = err.Error()
		}
		record, err := json.Marshal(struct {
			Label  string
			Member any
			Meta   TaskMeta
			Offset int64
			Bad    int
			Error  string
		}{label, member.agent, member.meta, member.events.offset, member.events.bad, errorText})
		if err != nil {
			t.Fatal(err)
		}
		trace = append(trace, record)
	}
	contents = `{"type":"item.completed","item":{"type":"agent_message","id":"a","text":"first"},"error":{"message":"stale-error"},"usage":{"input_tokens":99}}` + "\n" +
		`{"item":{"type":"agent_message","text":"must-not-inherit-type"}}` + "\n" + `{"type":"error"}` + "\n"
	capture("missing-top-level-fields", 0, false)
	if len(member.agent.Entries) != 1 || member.agent.Entries[0].Text != "first" {
		t.Fatalf("missing keys inherited a prior event: %+v", member.agent.Entries)
	}
	firstID := member.agent.Entries[0].NativeID
	contents += `{"type":"turn.completed","usage":{"input_tokens":17,"output_tokens":3}}` + "\n" +
		`{"type":"turn.completed","usage":{"input_tokens":5}}` + "\n" + `{"type":"turn.completed"}` + "\n"
	capture("missing-usage-fields", 0, false)
	if member.agent.Usage.Context != 5 {
		t.Fatalf("usage retained a missing field: %+v", member.agent.Usage)
	}
	contents += `{"type":"item.completed","item":{"type":"command_execution","id":"failed","command":"false","exit_code":2,"status":"failed","aggregated_output":"synthetic command failure"}}` + "\n" +
		`{"type":"item.completed","item":{"type":"command_execution","id":"ok","command":"go test ./fixture","status":"completed"}}` + "\n" +
		`{"type":"item.completed","item":{"type":"file_change","status":"completed","changes":[{"path":"fixture.go","kind":"update"}]}}` + "\n" +
		`{"type":"item.completed","item":{"type":"file_change","status":"completed"}}` + "\n" +
		`{"type":"item.completed","item":{"type":"web_search","query":"synthetic query"}}` + "\n" +
		`{"type":"turn.failed","error":{"message":"synthetic turn failure"}}` + "\n" + `{"type":"turn.failed"}` + "\n"
	capture("different-event-types-and-failures", 0, false)
	if len(member.agent.Changes) != 1 || member.agent.Changes[0].Path != "fixture.go" || len(member.agent.Results) != 2 {
		t.Fatalf("lost change/command results: changes=%+v results=%+v", member.agent.Changes, member.agent.Results)
	}
	if !member.agent.Results[0].Failed || member.agent.Results[1].Failed || member.agent.Results[1].Error != "" {
		t.Fatal("a missing exit/error field retained the prior command failure")
	}
	contents += "{\"type\":\n" + `{"type":"item.completed","item":{"type":"agent_message","text":"tail"`
	capture("malformed-line-and-incomplete-tail", 1, true)
	if lastAssistant(member.agent) != "first" {
		t.Fatal("partial JSON changed the assistant reply")
	}
	contents += "}}\n"
	capture("completed-tail", 1, false)
	if lastAssistant(member.agent) != "tail" || member.agent.Entries[0].NativeID != firstID {
		t.Fatal("tail completion lost stable record identity")
	}
	contents += "[]\nnull\n" + `{"type":"item.completed","item":5}` + "\n"
	capture("invalid-record-type-and-missing-item-shape", 2, false)
	// A new member owns a new parse. Its decoding must not mutate records
	// retained by the earlier member, or carry the earlier map into a load.
	frozen := member.agent.Clone()
	independent := taskMember{readOnly: true}
	if err := independent.refresh(id, "root"); err == nil || !strings.Contains(err.Error(), "格式损坏") {
		t.Fatalf("independent parse lost the malformed-record warning: %v", err)
	}
	if !reflect.DeepEqual(frozen, member.agent) || lastAssistant(independent.agent) != lastAssistant(member.agent) || independent.events.offset != member.events.offset {
		t.Fatal("independent parse changed stored values or produced a different agent")
	}
	meta.Attempts = 1
	if err := writeTask(meta); err != nil {
		t.Fatal(err)
	}
	contents = `{"type":"item.completed","item":{"type":"agent_message","id":"retry","text":"new generation"}}` + "\n"
	capture("new-generation", 0, false)
	if member.generation != 1 || len(member.agent.Entries) != 1 || lastAssistant(member.agent) != "new generation" || member.agent.Entries[0].NativeID == firstID {
		t.Fatal("new generation retained the prior reply, identity or warning")
	}
	if out := os.Getenv("JSON_REUSE_TRACE_OUT"); out != "" {
		data, err := json.MarshalIndent(trace, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		data = []byte(strings.ReplaceAll(string(data), base, "<fixture>"))
		if err := os.WriteFile(out, append(data, '\n'), 0600); err != nil {
			t.Fatal(err)
		}
	}
}
