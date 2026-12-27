package providers

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// readStreamObjectRef is a reference implementation using only readStreamLineObject
// (the untyped map[string]any helpers) to verify 100% parity of the typed readStream path.
func readStreamObjectRef(path, engine, session string) (streamResult, error) {
	var r streamResult
	f, err := os.Open(path)
	if err != nil {
		return r, err
	}
	defer f.Close()
	var raw bytes.Buffer
	reader := bufio.NewReaderSize(f, 64<<10)
	for {
		line, err := reader.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			readStreamLineObject(line, engine, &session, &r, &raw)
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return r, err
		}
	}
	r.Raw = raw.String()
	return r, nil
}

func assertStreamResultEqual(t *testing.T, label string, got, want streamResult) {
	t.Helper()
	if got.Session != want.Session ||
		got.Result != want.Result ||
		got.IsError != want.IsError ||
		got.Found != want.Found ||
		got.Raw != want.Raw ||
		got.EmptySearches != want.EmptySearches ||
		got.source.invalid != want.source.invalid ||
		got.Tools.Tools != want.Tools.Tools {
		t.Fatalf("%s scalar mismatch:\ngot:  %+v\nwant: %+v", label, got, want)
	}
	if !reflect.DeepEqual(got.Errors, want.Errors) {
		t.Fatalf("%s Errors mismatch:\ngot:  %#v\nwant: %#v", label, got.Errors, want.Errors)
	}
	if !reflect.DeepEqual(got.Assistant, want.Assistant) {
		t.Fatalf("%s Assistant mismatch:\ngot:  %#v\nwant: %#v", label, got.Assistant, want.Assistant)
	}
	if !reflect.DeepEqual(got.Tools.Commands, want.Tools.Commands) {
		t.Fatalf("%s Commands mismatch:\ngot:  %#v\nwant: %#v", label, got.Tools.Commands, want.Tools.Commands)
	}
}

func TestReadStreamTypedParityAndEdgeCases(t *testing.T) {
	t.Parallel()
	bigPayload := strings.Repeat("abcdefghij", 10000) // ~100 KiB (> 64 KiB bufio buffer)

	claudeLines := []string{
		`not-json wrapper banner`,
		`123`,
		`["array-line"]`,
		`"bare-string"`,
		`null`,
		// Normal session + assistant text + Bash foreground + Read (non-Bash) + thinking block.
		`{"type":"assistant","session_id":"s1","timestamp":"2026-11-06T10:00:00Z","message":{"role":"assistant","content":[{"type":"thinking","thinking":"` + strings.Repeat("t", 1024) + `","signature":"sig"},{"type":"text","text":"hello world"},{"type":"tool_use","id":"b1","name":"Bash","input":{"command":"go test ./a"}},{"type":"tool_use","id":"r1","name":"Read","input":{"file_path":"/tmp/big","extra":"` + strings.Repeat("x", 2048) + `"}}]}}`,
		// User tool_result with huge content (>64KiB ErrBufferFull line) completing b1 and r1.
		`{"type":"user","session_id":"s1","timestamp":"2026-11-06T10:00:05Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"b1","is_error":false,"content":"` + bigPayload + `"},{"type":"tool_result","tool_use_id":"r1","is_error":true,"content":"err"}]}}`,
		// Slice reuse test: next message has only 1 part with omitted fields; must NOT inherit b1/r1 fields.
		`{"type":"assistant","session_id":"s1","timestamp":"2026-11-06T10:00:06Z","message":{"role":"assistant","content":[{"type":"text","text":"after-big"}]}}`,
		// Assistant string content (including empty string) + non-assistant role + isApiErrorMessage.
		`{"type":"assistant","session_id":"s1","message":{"role":"assistant","content":"string content"}}`,
		`{"type":"assistant","session_id":"s1","message":{"role":"assistant","content":""}}`,
		`{"type":"assistant","session_id":"s1","message":{"role":"user","content":[{"type":"text","text":"wrong role"}]}}`,
		`{"type":"assistant","session_id":"s1","isApiErrorMessage":true,"message":{"role":"assistant","content":[{"type":"text","text":"api err text"}]}}`,
		// Polymorphic WebSearch toolUseResult / tool_use_result rules:
		// 1) Empty {} in toolUseResult shadows tool_use_result (must NOT count).
		`{"type":"user","session_id":"s1","toolUseResult":{},"tool_use_result":{"searchCount":0},"message":{"role":"user","content":[]}}`,
		// 2) String in toolUseResult falls back to tool_use_result (MUST count).
		`{"type":"user","session_id":"s1","toolUseResult":"plain string","tool_use_result":{"searchCount":0},"message":{"role":"user","content":[]}}`,
		// 3) Null in toolUseResult falls back to tool_use_result on subagent record too (MUST count).
		`{"type":"user","session_id":"s1","parent_tool_use_id":"sub1","toolUseResult":null,"tool_use_result":{"searchCount":0},"message":{"role":"user","content":[]}}`,
		// 4) Non-empty searchCount > 0 (must NOT count).
		`{"type":"user","session_id":"s1","toolUseResult":{"searchCount":3},"message":{"role":"user","content":[]}}`,
		// Duplicate tool_use ID with Background: true followed by non-background with same ID.
		`{"type":"assistant","session_id":"s1","timestamp":"2026-11-06T10:00:07Z","message":{"role":"assistant","content":[{"type":"tool_use","id":"bg-dup","name":"Bash","input":{"command":"sleep 10","run_in_background":true}}]}}`,
		`{"type":"assistant","session_id":"s1","timestamp":"2026-11-06T10:00:08Z","message":{"role":"assistant","content":[{"type":"tool_use","id":"bg-dup","name":"Bash","input":{"command":"echo later"}}]}}`,
		`{"type":"user","session_id":"s1","timestamp":"2026-11-06T10:00:09Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"bg-dup","is_error":false,"content":"started"}]}}`,
		// Interleaved fallback (*json.UnmarshalTypeError) for tool_use and tool_result to verify cmdIndex consistency.
		`{"type":"assistant","session_id":"s1","timestamp":"2026-11-06T10:00:10Z","message":{"role":123,"content":[{"type":"tool_use","id":"fb1","name":"Bash","input":{"command":"echo from-fallback"}}]}}`,
		`{"type":"user","session_id":"s1","timestamp":"2026-11-06T10:00:12Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"fb1","is_error":true,"content":"failed"}]}}`,
		`{"type":"assistant","session_id":"s1","timestamp":"2026-11-06T10:00:13Z","message":{"role":"assistant","content":[{"type":"tool_use","id":"fb2","name":"Bash","input":{"command":"echo typed-to-fallback"}}]}}`,
		`{"type":"user","session_id":"s1","timestamp":"2026-11-06T10:00:15Z","toolUseResult":{"searchCount":"not-a-num"},"message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"fb2","is_error":false,"content":"ok"}]}}`,
		// Final line WITHOUT trailing newline (and >64KiB with ErrBufferFull + EOF).
		`{"type":"result","session_id":"s1","is_error":true,"subtype":"error_during_execution","result":"final-err","ignored":"` + bigPayload + `"}`,
	}

	claudePath := filepath.Join(t.TempDir(), "claude.jsonl")
	if err := os.WriteFile(claudePath, []byte(strings.Join(claudeLines, "\n")), 0600); err != nil {
		t.Fatal(err)
	}
	gotClaude, err := readStream(claudePath, "claude", "s1")
	if err != nil {
		t.Fatal(err)
	}
	wantClaude, err := readStreamObjectRef(claudePath, "claude", "s1")
	if err != nil {
		t.Fatal(err)
	}
	assertStreamResultEqual(t, "claude", gotClaude, wantClaude)
	if gotClaude.EmptySearches != 2 {
		t.Fatalf("claude EmptySearches = %d, want 2", gotClaude.EmptySearches)
	}
	if !gotClaude.Found || !gotClaude.IsError || gotClaude.Result != "final-err" {
		t.Fatalf("claude final line without newline lost: %+v", gotClaude)
	}
	// Verify bg-dup stayed Done=false, fb1 failed via fallback->typed, fb2 succeeded via typed->fallback.
	if len(gotClaude.Tools.Commands) != 5 {
		t.Fatalf("claude commands count = %d, want 5: %+v", len(gotClaude.Tools.Commands), gotClaude.Tools.Commands)
	}
	if gotClaude.Tools.Commands[1].Done || gotClaude.Tools.Commands[2].Done {
		t.Fatalf("bg-dup commands should remain Done=false: %+v", gotClaude.Tools.Commands[1:3])
	}
	if !gotClaude.Tools.Commands[3].Done || !gotClaude.Tools.Commands[3].Failed || gotClaude.Tools.Commands[3].Duration != 2*time.Second {
		t.Fatalf("fb1 fallback->typed mismatch: %+v", gotClaude.Tools.Commands[3])
	}
	if !gotClaude.Tools.Commands[4].Done || gotClaude.Tools.Commands[4].Failed || gotClaude.Tools.Commands[4].Duration != 2*time.Second {
		t.Fatalf("fb2 typed->fallback mismatch: %+v", gotClaude.Tools.Commands[4])
	}

	codexLines := []string{
		`wrapper stderr line`,
		`{"type":"thread.started","thread_id":"th-1"}`,
		`{"type":"item.completed","item":{"type":"command_execution","id":"c1","command":"/bin/bash -lc 'go test ./pkg'","cwd":"file:///repo/sub","duration":{"secs":2,"nanos":500000000},"exit_code":0,"status":"completed","aggregated_output":"` + bigPayload + `"}}`,
		`{"type":"item.completed","item":{"type":"command_execution","id":"c2","command":["bash","-lc","make check"],"cwd":"/repo","duration":"not-obj","status":"failed"}}`,
		`{"type":"item.completed","item":{"type":"command_execution","id":"c3","command":["git","status"],"exit_code":3}}`,
		`{"type":"item.completed","item":{"type":"file_change","id":"fc1","changes":[{"path":"a.go","diff":"` + strings.Repeat("d", 4096) + `"}]}}`,
		`{"type":"item.completed","item":{"type":"mcp_tool_call","id":"m1"}}`,
		`{"type":"item.completed","item":{"type":"web_search","id":"w1"}}`,
		`{"type":"item.completed","item":{"type":"agent_message","id":"am1","text":"codex reply"}}`,
		`{"type":"item.completed","isApiErrorMessage":true,"item":{"type":"agent_message","id":"am2","text":"ignored api err"}}`,
		`{"type":"item.completed","item":{"type":"agent_message","id":"am3","text":123}}`,
		`{"type":"item.completed","item":{"type":"error","message":"item err"}}`,
		`{"type":"error","message":"top err"}`,
		`{"type":"error","message":{"nested":"not-a-string"}}`,
		`{"type":"turn.failed","error":{"message":"turn boom"}}`,
		`{"type":"turn.failed","error":"not-an-obj"}`,
		// Fallback on type error inside Codex item.
		`{"type":"item.completed","item":{"type":"command_execution","id":"c4","command":"echo fb","exit_code":"bad"}}`,
		// Final short line without trailing newline.
		`{"type":"turn.completed"}`,
	}

	codexPath := filepath.Join(t.TempDir(), "codex.jsonl")
	if err := os.WriteFile(codexPath, []byte(strings.Join(codexLines, "\n")), 0600); err != nil {
		t.Fatal(err)
	}
	gotCodex, err := readStream(codexPath, "codex", "th-1")
	if err != nil {
		t.Fatal(err)
	}
	wantCodex, err := readStreamObjectRef(codexPath, "codex", "th-1")
	if err != nil {
		t.Fatal(err)
	}
	assertStreamResultEqual(t, "codex", gotCodex, wantCodex)
	if len(gotCodex.Tools.Commands) != 4 || gotCodex.Tools.Commands[0].Cwd != "/repo/sub" || gotCodex.Tools.Commands[0].Duration != 2500*time.Millisecond {
		t.Fatalf("codex command fields: %+v", gotCodex.Tools.Commands)
	}
	if !gotCodex.Found || gotCodex.IsError {
		t.Fatalf("codex final line without newline lost: %+v", gotCodex)
	}
}

func writeRepeatedByte(t *testing.T, w *bufio.Writer, b byte, n int) {
	t.Helper()
	chunk := bytes.Repeat([]byte{b}, 64<<10)
	for n > 0 {
		step := min(n, len(chunk))
		if _, err := w.Write(chunk[:step]); err != nil {
			t.Fatal(err)
		}
		n -= step
	}
}

func TestReadStreamSkipsOversizedLinesAndBoundsRaw(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "events.jsonl")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
	if err != nil {
		t.Fatal(err)
	}
	bw := bufio.NewWriterSize(f, 64<<10)
	// 1. Valid record before oversized lines.
	if _, err := bw.WriteString(`{"type":"assistant","session_id":"s1","message":{"role":"assistant","content":[{"type":"text","text":"before-oversized"}]}}` + "\n"); err != nil {
		t.Fatal(err)
	}
	// 2. Oversized valid JSON (>32 MiB) that must be skipped without decoding.
	if _, err := bw.WriteString(`{"type":"assistant","session_id":"s1","message":{"role":"assistant","content":[{"type":"text","text":"must-not-decode"}]},"pad":"`); err != nil {
		t.Fatal(err)
	}
	writeRepeatedByte(t, bw, 'x', maxTaskStreamRecord+1024)
	if _, err := bw.WriteString("\"}\n"); err != nil {
		t.Fatal(err)
	}
	// 3. Oversized non-JSON line (>32 MiB) that must not be written into r.Raw.
	if _, err := bw.WriteString("oversized-raw-"); err != nil {
		t.Fatal(err)
	}
	writeRepeatedByte(t, bw, 'y', maxTaskStreamRecord+1024)
	if _, err := bw.WriteString("\n"); err != nil {
		t.Fatal(err)
	}
	// 4. Large non-JSON line (2 MiB, <=32 MiB) whose copy into r.Raw must be bounded to maxTaskStreamRaw (1 MiB).
	if _, err := bw.WriteString("RAWHEAD:"); err != nil {
		t.Fatal(err)
	}
	writeRepeatedByte(t, bw, 'r', 2<<20)
	if _, err := bw.WriteString("\n"); err != nil {
		t.Fatal(err)
	}
	// 5. Subsequent valid records after oversized lines.
	if _, err := bw.WriteString(`{"type":"assistant","session_id":"s1","message":{"role":"assistant","content":[{"type":"text","text":"after-oversized"}]}}` + "\n"); err != nil {
		t.Fatal(err)
	}
	if _, err := bw.WriteString(`{"type":"result","session_id":"s1","is_error":false,"result":"done"}` + "\n"); err != nil {
		t.Fatal(err)
	}
	if err := bw.Flush(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	got, err := readStream(path, "claude", "s1")
	if err != nil {
		t.Fatalf("readStream failed: %v", err)
	}
	if got.Oversized != 2 {
		t.Fatalf("Oversized = %d, want 2", got.Oversized)
	}
	wantAssistant := []string{"before-oversized", "after-oversized"}
	if !reflect.DeepEqual(got.Assistant, wantAssistant) {
		t.Fatalf("Assistant = %#v, want %#v", got.Assistant, wantAssistant)
	}
	if !got.Found || got.IsError || got.Result != "done" {
		t.Fatalf("terminal result lost after oversized lines: %+v", got)
	}
	if len(got.Raw) != maxTaskStreamRaw || !strings.HasPrefix(got.Raw, "RAWHEAD:") {
		t.Fatalf("Raw len=%d (want %d), prefix=%q", len(got.Raw), maxTaskStreamRaw, got.Raw[:min(16, len(got.Raw))])
	}

	// Oversized line at EOF without trailing newline.
	eofPath := filepath.Join(dir, "eof.jsonl")
	ef, err := os.OpenFile(eofPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
	if err != nil {
		t.Fatal(err)
	}
	ebw := bufio.NewWriterSize(ef, 64<<10)
	writeRepeatedByte(t, ebw, 'z', maxTaskStreamRecord+512)
	if err := ebw.Flush(); err != nil {
		t.Fatal(err)
	}
	if err := ef.Close(); err != nil {
		t.Fatal(err)
	}
	eofGot, err := readStream(eofPath, "claude", "")
	if err != nil {
		t.Fatalf("readStream eof oversized failed: %v", err)
	}
	if eofGot.Oversized != 1 || eofGot.Raw != "" {
		t.Fatalf("eof oversized = %+v, want Oversized=1 Raw=\"\"", eofGot)
	}
}

func TestFinishTaskRecordsOversizedStreamError(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	meta := TaskMeta{ID: "oversized-finish", Engine: "claude", Status: TaskRunning, ProtocolVersion: TaskProtocolVersion}
	dir := writeTaskFixture(t, meta, "prompt")
	eventsPath := filepath.Join(dir, "events.jsonl")
	f, err := os.OpenFile(eventsPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
	if err != nil {
		t.Fatal(err)
	}
	bw := bufio.NewWriterSize(f, 64<<10)
	if _, err := bw.WriteString(`{"type":"assistant","session_id":"s1","message":{"role":"assistant","content":[{"type":"text","text":"oversized-text"}]},"pad":"`); err != nil {
		t.Fatal(err)
	}
	writeRepeatedByte(t, bw, 'x', maxTaskStreamRecord+1024)
	if _, err := bw.WriteString("\"}\n"); err != nil {
		t.Fatal(err)
	}
	if _, err := bw.WriteString(`{"type":"result","session_id":"s1","is_error":false,"result":"ok"}` + "\n"); err != nil {
		t.Fatal(err)
	}
	if err := bw.Flush(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	finishTask(&meta, nil)
	if meta.Status != TaskDone {
		t.Fatalf("Status = %q, want %q", meta.Status, TaskDone)
	}
	if meta.Coordination == nil || meta.Coordination.Error != taskStreamOversizedError {
		t.Fatalf("Coordination = %+v, want Error=%q", meta.Coordination, taskStreamOversizedError)
	}
	if !strings.Contains(meta.ReportError, taskStreamOversizedError) {
		t.Fatalf("ReportError = %q, want to contain %q", meta.ReportError, taskStreamOversizedError)
	}
	outBytes, err := os.ReadFile(filepath.Join(dir, "output.md"))
	if err != nil {
		t.Fatal(err)
	}
	if string(outBytes) != "ok" {
		t.Fatalf("output.md = %q, want \"ok\" (oversized assistant line must not leak)", string(outBytes))
	}
}

func BenchmarkReadStreamClaude(b *testing.B) {
	dir := b.TempDir()
	path := filepath.Join(dir, "events.jsonl")
	var buf bytes.Buffer
	blob := strings.Repeat("output line with data 0123456789\n", 500) // ~16 KiB
	fmt.Fprintf(&buf, "{\"type\":\"system\",\"session_id\":\"s-bench\"}\n")
	for i := range 200 {
		id := fmt.Sprintf("tu-%d", i)
		use, _ := json.Marshal(map[string]any{
			"type": "assistant", "session_id": "s-bench", "timestamp": "2026-11-06T12:00:00Z",
			"message": map[string]any{"role": "assistant", "content": []any{
				map[string]any{"type": "thinking", "thinking": blob[:2048], "signature": "sig"},
				map[string]any{"type": "tool_use", "id": id, "name": "Bash", "input": map[string]any{"command": fmt.Sprintf("go test ./pkg%d", i)}},
			}},
		})
		res, _ := json.Marshal(map[string]any{
			"type": "user", "session_id": "s-bench", "timestamp": "2026-11-06T12:00:01Z",
			"message": map[string]any{"role": "user", "content": []any{
				map[string]any{"type": "tool_result", "tool_use_id": id, "is_error": false, "content": blob},
			}},
		})
		buf.Write(use)
		buf.WriteByte('\n')
		buf.Write(res)
		buf.WriteByte('\n')
	}
	fmt.Fprintf(&buf, "{\"type\":\"result\",\"session_id\":\"s-bench\",\"is_error\":false,\"result\":\"done\"}\n")
	if err := os.WriteFile(path, buf.Bytes(), 0600); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		r, err := readStream(path, "claude", "s-bench")
		if err != nil || len(r.Tools.Commands) != 200 {
			b.Fatalf("unexpected result: err=%v cmds=%d", err, len(r.Tools.Commands))
		}
	}
}
