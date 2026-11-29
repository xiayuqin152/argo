package providers

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
)

func thinkingWire(tokens, delta string) string {
	return `{"type":"system","subtype":"thinking_tokens","estimated_tokens":` + tokens + `,"estimated_tokens_delta":` + delta + `,"session_id":"01234567-89ab-cdef-0123-456789abcdef","uuid":"fedcba98-7654-3210-fedc-ba9876543210"}` + "\n"
}

// Keep the previous accepted language as an independent oracle: this fast
// path must never swallow a new field, malformed JSON or non-finite number.
func TestTaskThinkingTelemetryWireContract(t *testing.T) {
	previous := regexp.MustCompile(`^\{"type":"system","subtype":"thinking_tokens",` +
		`"estimated_tokens":(?:0|[1-9][0-9]{0,17}),"estimated_tokens_delta":(?:0|[1-9][0-9]{0,17}),` +
		`"session_id":"[0-9a-f-]{36}","uuid":"[0-9a-f-]{36}"\}\n$`)
	check := func(line []byte) {
		t.Helper()
		if got, want := taskThinkingTelemetry(line), previous.Match(line); got != want {
			t.Fatalf("wire acceptance changed: got %t want %t for %q", got, want, line)
		}
	}
	for _, n := range []string{"0", "1", "999999999999999999", "", "00", "01", "-1", "1.0", "1e400", "9999999999999999999", "null", " 1", "1 "} {
		for _, d := range []string{"0", "12", "999999999999999999", "01", "-1", "1e400"} {
			check([]byte(thinkingWire(n, d)))
		}
	}
	for _, seed := range []string{thinkingWire("0", "1"), thinkingWire("999999999999999999", "999999999999999999")} {
		check([]byte(seed))
		check([]byte(seed + seed))
		for _, field := range []string{`,"timestamp":"2026-01-02T03:04:05Z"`, `,"parent_tool_use_id":"child"`, `,"extra":1e400`} {
			check([]byte(strings.TrimSuffix(seed, "}\n") + field + "}\n"))
		}
		for i := range len(seed) {
			check([]byte(seed[:i]))
			check([]byte(seed[:i] + seed[i+1:]))
			line := []byte(seed)
			for c := 0; c < 256; c++ {
				line[i] = byte(c)
				check(line)
			}
		}
	}
}

func TestTaskThinkingTelemetryWireAppend(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	meta := TaskMeta{ID: "wire-append", CLI: "claude", Engine: "claude", Workdir: dir, Status: TaskRunning, Created: at}
	task := writeTaskFixture(t, meta, "prompt")
	path := filepath.Join(task, "events.jsonl")
	heartbeat := thinkingWire("123", "4")
	answer := fmt.Sprintf(`{"type":"assistant","timestamp":%q,"message":{"content":[{"type":"text","text":"answer"}]}}`+"\n", at.Format(time.RFC3339))
	partial := heartbeat[:len(heartbeat)/2]
	initial := heartbeat + answer + partial
	if err := os.WriteFile(path, []byte(initial), 0600); err != nil {
		t.Fatal(err)
	}
	member := &taskMember{readOnly: true}
	if err := member.refresh(meta.ID, "lead"); err != nil {
		t.Fatal(err)
	}
	if member.events.offset != int64(len(heartbeat)+len(answer)) || len(member.agent.Entries) != 1 || member.agent.Status != model.Active {
		t.Fatalf("partial record consumed or active state lost: offset=%d agent=%+v", member.events.offset, member.agent)
	}
	more := heartbeat[len(partial):] + answer
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.WriteString(more)
	f.Close()
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := member.refresh(meta.ID, "lead"); err != nil {
			t.Fatal(err)
		}
		if member.events.offset != int64(len(initial)+len(more)) || len(member.agent.Entries) != 2 {
			t.Fatalf("append duplicated or lost: offset=%d entries=%d", member.events.offset, len(member.agent.Entries))
		}
	}
	if member.agent.Entries[1].NativeID != taskRecordID(0, int64(2*len(heartbeat)+len(answer))) {
		t.Fatal("append lost byte-based native identity")
	}
}

func TestCodexExecFailureReasonVerdict(t *testing.T) {
	for _, c := range []struct {
		name, status, output, reason string
		code                         any
		failed, wait                 bool
	}{
		{name: "success", status: "completed", code: float64(0), output: "fatal: quoted successful output"},
		{name: "unknown", status: "completed", output: "error: quoted successful output"},
		{name: "status", status: "failed", output: "heading\nfatal: stopped", reason: "fatal: stopped", failed: true},
		{name: "code", status: "completed", code: float64(2), output: "heading\nerror: stopped", reason: "error: stopped", failed: true},
		{name: "timeout", status: "failed", code: float64(124), output: "timed out", reason: "timed out", failed: true, wait: true},
		{name: "silent-negative", status: "failed", code: float64(1), output: " \n"},
	} {
		t.Run(c.name, func(t *testing.T) {
			var a model.Agent
			applyCodexExecEvent(&a, object{"type": "item.completed", "item": object{"type": "command_execution", "command": "go test ./x", "aggregated_output": c.output, "exit_code": c.code, "status": c.status}})
			if len(a.Results) != 1 {
				t.Fatalf("results=%+v", a.Results)
			}
			r := a.Results[0]
			if r.Failed != c.failed || r.Wait != c.wait || r.Error != c.reason {
				t.Fatalf("result=%+v", r)
			}
		})
	}
}
