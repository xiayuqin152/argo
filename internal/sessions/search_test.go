package sessions

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"

	"loom/internal/rgdist/rgtest"
)

func searchRG(t *testing.T) string { return rgtest.Require(t) }

func claudeJSONL(t *testing.T, records ...any) string {
	t.Helper()
	var b strings.Builder
	for _, record := range records {
		raw, err := json.Marshal(record)
		if err != nil {
			t.Fatal(err)
		}
		b.Write(raw)
		b.WriteByte('\n')
	}
	return b.String()
}

func claudeRecord(role, text, at string) map[string]any {
	return map[string]any{
		"type": role, "cwd": "/work/proj", "timestamp": at,
		"uuid":    "uuid-" + role + "-" + strings.ReplaceAll(at, ":", ""),
		"message": map[string]any{"role": role, "content": text},
	}
}

func claudeBlocks(role, at string, blocks ...any) map[string]any {
	return map[string]any{
		"type": role, "cwd": "/work/proj", "timestamp": at,
		"uuid":    "uuid-" + role + "-" + strings.ReplaceAll(at, ":", ""),
		"message": map[string]any{"role": role, "content": blocks},
	}
}

func writeClaudeSession(t *testing.T, home, id string, body string) string {
	t.Helper()
	path := filepath.Join(home, ".claude", "projects", "-work-proj", id+".jsonl")
	writeFile(t, path, body)
	return path
}

func search(t *testing.T, ix *Index, q string, engine string, regex, caseSensitive bool) SearchResult {
	t.Helper()
	res, err := ix.Search(context.Background(), SearchOptions{
		Query: q, Engine: engine, Regex: regex, CaseSensitive: caseSensitive, RG: searchRG(t),
	})
	if err != nil {
		t.Fatalf("search %q: %v", q, err)
	}
	return res
}

func roles(matches []SearchMatch) []string {
	out := make([]string, len(matches))
	for i, m := range matches {
		out[i] = m.Role
	}
	return out
}

// Tool calls, tool results, system records, thinking and harness-injected user
// turns contain the same keyword on purpose: only real conversation text may
// become a snippet.
func TestSearchKeepsOnlyUserAndAssistantText(t *testing.T) {
	ix, home, _ := newIndex(t)
	writeClaudeSession(t, home, "5f0c6a7e-0000-4000-8000-000000000101", claudeJSONL(t,
		claudeRecord("user", "请查 NEEDLE429 的根因", "2026-10-31T10:00:00Z"),
		claudeBlocks("assistant", "2026-10-31T10:00:01Z",
			map[string]any{"type": "thinking", "thinking": "thinking NEEDLE429 secret"},
			map[string]any{"type": "text", "text": "NEEDLE429 来自上游限流"}),
		claudeBlocks("assistant", "2026-10-31T10:00:02Z",
			map[string]any{"type": "tool_use", "id": "t1", "name": "Bash", "input": map[string]any{"command": "grep NEEDLE429 log"}}),
		claudeBlocks("user", "2026-10-31T10:00:03Z",
			map[string]any{"type": "tool_result", "tool_use_id": "t1", "content": "tool NEEDLE429 output"}),
		map[string]any{"type": "system", "timestamp": "2026-10-31T10:00:04Z", "content": "system NEEDLE429"},
		map[string]any{"type": "user", "timestamp": "2026-10-31T10:00:05Z", "isMeta": true, "message": map[string]any{"content": "meta NEEDLE429"}},
		map[string]any{"type": "user", "timestamp": "2026-10-31T10:00:06Z", "isSidechain": true, "message": map[string]any{"content": "side NEEDLE429"}},
		map[string]any{"type": "user", "timestamp": "2026-10-31T10:00:07Z", "message": map[string]any{"content": "<system-reminder>NEEDLE429</system-reminder>"}},
	))
	res := search(t, ix, "needle429", "", false, false)
	if len(res.Sessions) != 1 {
		t.Fatalf("sessions: %+v", res.Sessions)
	}
	matches := res.Sessions[0].Matches
	if got := strings.Join(roles(matches), ","); got != "assistant,user" {
		t.Fatalf("roles = %s (%+v)", got, matches)
	}
	for _, m := range matches {
		low := strings.ToLower(m.Snippet)
		for _, forbidden := range []string{"thinking", "tool", "system", "meta", "side"} {
			if strings.Contains(low, forbidden) {
				t.Fatalf("snippet leaked %q traffic: %q", forbidden, m.Snippet)
			}
		}
		if !strings.Contains(low, "needle429") {
			t.Fatalf("snippet lost the hit: %q", m.Snippet)
		}
	}
	if res.Skipped != 0 || res.Truncated {
		t.Fatalf("unexpected flags: %+v", res)
	}
}

func TestSearchSnippetRangesUseRuneOffsetsAndCentreTheHit(t *testing.T) {
	ix, home, _ := newIndex(t)
	prefix := strings.Repeat("甲", 100)
	suffix := strings.Repeat("乙", 100)
	text := prefix + "限流根因" + "中间" + "限流根因" + suffix
	writeClaudeSession(t, home, "5f0c6a7e-0000-4000-8000-000000000102", claudeJSONL(t,
		claudeRecord("user", text, "2026-10-31T11:00:00Z"),
		claudeRecord("assistant", "价格 a+b(c) 规则", "2026-10-31T11:00:01Z"),
	))
	res := search(t, ix, "限流根因", "", false, false)
	if len(res.Sessions) != 1 || len(res.Sessions[0].Matches) != 1 {
		t.Fatalf("sessions: %+v", res.Sessions)
	}
	m := res.Sessions[0].Matches[0]
	if !strings.Contains(m.Snippet, "…") {
		t.Fatalf("a centred snippet in a long message needs ellipses: %q", m.Snippet)
	}
	runes := []rune(m.Snippet)
	if len(runes) > SearchSnippetRunes+2 {
		t.Fatalf("snippet is %d runes: %q", len(runes), m.Snippet)
	}
	if len(m.Ranges) != 2 {
		t.Fatalf("both occurrences inside the window must be highlighted: %+v %q", m.Ranges, m.Snippet)
	}
	for _, r := range m.Ranges {
		if r[0] < 0 || r[1] > len(runes) || r[0] >= r[1] {
			t.Fatalf("range %v outside %d runes", r, len(runes))
		}
		if got := string(runes[r[0]:r[1]]); got != "限流根因" {
			t.Fatalf("range %v decodes to %q, want 限流根因", r, got)
		}
	}

	// Fixed strings must be literal even when they contain regex syntax.
	lit := search(t, ix, "a+b(c)", "", false, false)
	if len(lit.Sessions) != 1 || lit.Sessions[0].Matches[0].Snippet == "" {
		t.Fatalf("literal search: %+v", lit.Sessions)
	}
	rx := search(t, ix, `a\+b\(c\)`, "", true, false)
	if len(rx.Sessions) != 1 || len(rx.Sessions[0].Matches) != 1 {
		t.Fatalf("regex search: %+v", rx.Sessions)
	}
	if _, err := ix.Search(context.Background(), SearchOptions{Query: "(", Regex: true, RG: searchRG(t)}); !errors.Is(err, ErrBadPattern) {
		t.Fatalf("invalid regex error = %v", err)
	}
}

func TestSearchCodexUsesOnlyUserAndAgentMessages(t *testing.T) {
	ix, home, _ := newIndex(t)
	id := "0199aaaa-0000-7000-8000-000000000103"
	path := filepath.Join(home, ".codex", "sessions", "2026", "10", "31", "rollout-"+id+".jsonl")
	writeFile(t, path, claudeJSONL(t,
		map[string]any{"type": "session_meta", "timestamp": "2026-10-31T12:00:00Z", "payload": map[string]any{"id": id, "cwd": "/work/proj"}},
		map[string]any{"type": "response_item", "timestamp": "2026-10-31T12:00:01Z", "payload": map[string]any{"type": "message", "id": "u1", "role": "user", "content": []any{map[string]any{"type": "input_text", "text": "codex NEEDLE codex_keyword"}}}},
		map[string]any{"type": "response_item", "timestamp": "2026-10-31T12:00:02Z", "payload": map[string]any{"type": "message", "id": "a1", "role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": "assistant NEEDLE codex_keyword"}}}},
		// The same assistant message is also written as an event_msg; the id
		// must keep one snippet.
		map[string]any{"type": "event_msg", "timestamp": "2026-10-31T12:00:03Z", "payload": map[string]any{"type": "item_completed", "item": map[string]any{"type": "AgentMessage", "id": "a1", "content": []any{map[string]any{"type": "output_text", "text": "assistant NEEDLE codex_keyword"}}}}},
		map[string]any{"type": "response_item", "timestamp": "2026-10-31T12:00:04Z", "payload": map[string]any{"type": "function_call", "name": "shell", "arguments": `{"cmd":"codex_keyword"}`}},
		map[string]any{"type": "response_item", "timestamp": "2026-10-31T12:00:05Z", "payload": map[string]any{"type": "function_call_output", "output": "codex_keyword"}},
		map[string]any{"type": "response_item", "timestamp": "2026-10-31T12:00:06Z", "payload": map[string]any{"type": "reasoning", "summary": []any{map[string]any{"text": "codex_keyword"}}}},
		map[string]any{"type": "response_item", "timestamp": "2026-10-31T12:00:07Z", "payload": map[string]any{"type": "message", "id": "d1", "role": "developer", "content": "codex_keyword"}},
		map[string]any{"type": "response_item", "timestamp": "2026-10-31T12:00:08Z", "payload": map[string]any{"type": "message", "id": "u2", "role": "user", "content": []any{map[string]any{"type": "input_text", "text": "<environment_context>codex_keyword</environment_context>"}}}},
		map[string]any{"type": "event_msg", "timestamp": "2026-10-31T12:00:09Z", "payload": map[string]any{"type": "user_message", "message": "codex_keyword"}},
	))
	res := search(t, ix, "CODEX_KEYWORD", "codex", false, false)
	if len(res.Sessions) != 1 {
		t.Fatalf("sessions: %+v", res.Sessions)
	}
	m := res.Sessions[0].Matches
	if got := strings.Join(roles(m), ","); got != "assistant,user" {
		t.Fatalf("roles = %s (%+v)", got, m)
	}
	if len(m) != 2 {
		t.Fatalf("the duplicated AgentMessage must not add a snippet: %+v", m)
	}
	if res := search(t, ix, "codex_keyword", "claude", false, false); len(res.Sessions) != 0 {
		t.Fatalf("engine filter: %+v", res.Sessions)
	}
	if res := search(t, ix, "CODEX_KEYWORD", "codex", false, true); len(res.Sessions) != 0 {
		t.Fatalf("case-sensitive search matched: %+v", res.Sessions)
	}
}

func TestSearchCodexAsyncNotices(t *testing.T) {
	ix, home, _ := newIndex(t)
	const id = "0199aaaa-0000-7000-8000-000000000104"
	const message = "First paragraph.\n\nLater reference."
	const notice = "send_message_to_user_async"
	path := filepath.Join(home, ".codex", "sessions", "2026", "10", "31", "rollout-"+id+".jsonl")
	marshal := func(v any) string {
		t.Helper()
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	args := marshal(map[string]string{"message": message, "private": "argument-only"})
	call := func(name, ns, callID, arguments string) string {
		return fmt.Sprintf(`{"type":"response_item","payload":{"type":"function_call","name":%q,"call_id":%q,"namespace":%q,"arguments":%s}}`,
			name, callID, ns, marshal(arguments))
	}
	echo := func(callID, text string) string {
		return fmt.Sprintf(`{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"AgentMessage","id":%q,"delivery":"async","content":[{"type":"Text","text":%s}]}}}`,
			callID, marshal(text))
	}
	lines := []string{
		`{"type":"session_meta","payload":{"id":"` + id + `","cwd":"/work/proj"}}`,
		`{"type":"response_item","payload":{"type":"message","role":"user","id":"u","content":"Wait for notice"}}`,
		call(notice, "functions", "one", args),
		echo("one", message),
		call(notice, "functions", "one", args), // replay of the same call
		fmt.Sprintf(`{"type":"response_item","payload":{"input":%s,"call_id":"two","name":"functions.%s","type":"custom_tool_call"}}`, marshal(args), notice),
		echo("two", message),
		call("request_user_input_async", "functions", "ask", args),
		echo("ask", message+" question-echo-only"),
		call(notice, "other", "other-namespace", args),
		call("shell", "functions", "shell", marshal(map[string]string{"message": message, "name": notice})),
		call(notice, "functions", "bad-args", marshal(map[string]any{"message": []string{message}})),
	}
	writeFile(t, path, strings.Join(lines, "\n")+"\n")
	result := search(t, ix, "Later reference", "codex", false, false)
	if len(result.Sessions) != 1 || len(result.Sessions[0].Matches) != 2 {
		t.Fatalf("want two distinct notices despite identical text and replay: %+v", result.Sessions)
	}
	matches := result.Sessions[0].Matches
	if matches[0].Offset == matches[1].Offset {
		t.Errorf("notices resolved to the same record: %+v", matches)
	}
	for _, m := range matches {
		if m.Role != "assistant" || !strings.Contains(m.Snippet, "Later reference") || !strings.Contains(m.Snippet, "First paragraph") {
			t.Errorf("want visible multiline assistant prose: %+v", m)
		}
	}
	for _, query := range []string{"question-echo-only", "argument-only"} {
		if got := search(t, ix, query, "codex", false, false); len(got.Sessions) != 0 {
			t.Errorf("internal text %q became searchable: %+v", query, got.Sessions)
		}
	}
}

func TestSearchSkipsOversizedLines(t *testing.T) {
	ix, home, _ := newIndex(t)
	huge := strings.Repeat("x", maxSearchLine) + "OVERSIZE"
	writeClaudeSession(t, home, "5f0c6a7e-0000-4000-8000-000000000104", claudeJSONL(t,
		claudeRecord("user", "small prompt", "2026-10-31T13:00:00Z"),
		claudeRecord("assistant", huge, "2026-10-31T13:00:01Z"),
	))
	res := search(t, ix, "OVERSIZE", "", false, false)
	if len(res.Sessions) != 0 {
		t.Fatalf("oversized line became a snippet: %+v", res.Sessions)
	}
	if res.Skipped != 1 {
		t.Fatalf("skipped = %d, want 1", res.Skipped)
	}
}

func TestSearchTimeoutReturnsPartialAndReapsRipgrep(t *testing.T) {
	ix, home, _ := newIndex(t)
	path := writeClaudeSession(t, home, "5f0c6a7e-0000-4000-8000-000000000105", claudeJSONL(t,
		claudeRecord("user", "timeout NEEDLE", "2026-10-31T14:00:00Z"),
	))
	line, err := json.Marshal(claudeRecord("user", "timeout NEEDLE", "2026-10-31T14:00:00Z"))
	if err != nil {
		t.Fatal(err)
	}
	event, err := json.Marshal(map[string]any{
		"type": "match",
		"data": map[string]any{
			"path": map[string]any{"text": path}, "lines": map[string]any{"text": string(line) + "\n"},
			"line_number": float64(1), "absolute_offset": float64(0),
			"submatches": []any{},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	pidFile := filepath.Join(t.TempDir(), "rg.pid")
	t.Setenv("LOOM_SEARCH_PID_FILE", pidFile)
	script := filepath.Join(t.TempDir(), "slow-rg")
	body := fmt.Sprintf("#!/bin/sh\necho $$ > \"$LOOM_SEARCH_PID_FILE\"\nprintf '%%s\\n' '%s'\nexec sleep 30\n", event)
	if err := os.WriteFile(script, []byte(body), 0700); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 800*time.Millisecond)
	defer cancel()
	res, err := ix.Search(ctx, SearchOptions{Query: "NEEDLE", RG: script})
	if err != nil {
		t.Fatalf("timeout search: %v", err)
	}
	if !res.Truncated {
		t.Fatalf("timeout must set truncated: %+v", res)
	}
	if len(res.Sessions) != 1 || len(res.Sessions[0].Matches) != 1 {
		t.Fatalf("partial result: %+v", res.Sessions)
	}

	pid := waitPID(t, pidFile)
	deadline := time.Now().Add(3 * time.Second)
	for {
		if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("ripgrep child %d is still alive after the timeout", pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestSearchCancelReturnsCancelledAndReapsRipgrep(t *testing.T) {
	ix, home, _ := newIndex(t)
	writeClaudeSession(t, home, "5f0c6a7e-0000-4000-8000-000000000106", claudeJSONL(t,
		claudeRecord("user", "cancel NEEDLE", "2026-10-31T15:00:00Z"),
	))
	pidFile := filepath.Join(t.TempDir(), "rg.pid")
	t.Setenv("LOOM_SEARCH_PID_FILE", pidFile)
	script := filepath.Join(t.TempDir(), "slow-rg")
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho $$ > \"$LOOM_SEARCH_PID_FILE\"\nexec sleep 30\n"), 0700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(300 * time.Millisecond)
		cancel()
	}()
	_, err := ix.Search(ctx, SearchOptions{Query: "NEEDLE", RG: script})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel error = %v", err)
	}
	pid := waitPID(t, pidFile)
	deadline := time.Now().Add(3 * time.Second)
	for {
		if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("ripgrep child %d is still alive after cancellation", pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func waitPID(t *testing.T, path string) int {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		b, err := os.ReadFile(path)
		if err == nil {
			var pid int
			if _, err := fmt.Sscanf(strings.TrimSpace(string(b)), "%d", &pid); err == nil && pid > 0 {
				return pid
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("the search child did not start: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestAddHomeIncludesProfileNativeHome(t *testing.T) {
	ix, home, _ := newIndex(t)
	writeClaudeSession(t, home, "5f0c6a7e-0000-4000-8000-000000000107", claudeJSONL(t,
		claudeRecord("user", "默认目录", "2026-10-31T16:00:00Z"),
	))
	extra := filepath.Join(t.TempDir(), "wrapper-claude")
	writeFile(t, filepath.Join(extra, "projects", "-p", "sid.jsonl"), claudeJSONL(t,
		claudeRecord("user", "包装目录", "2026-10-31T16:00:01Z"),
	))
	ix.AddHome("claude", extra)
	list, err := ix.List(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 {
		t.Fatalf("profile native_home was not indexed: %+v", list)
	}
}

func TestSearchOrdersSessionsByUpdatedAndCoversBothEngines(t *testing.T) {
	ix, home, _ := newIndex(t)
	mkClaude := func(id, at string) string {
		return writeClaudeSession(t, home, id, claudeJSONL(t,
			claudeRecord("user", "ORDER_NEEDLE happens here", at),
		))
	}
	olderClaude := mkClaude("5f0c6a7e-0000-4000-8000-000000000111", "2026-10-31T10:00:00Z")
	newerClaude := mkClaude("5f0c6a7e-0000-4000-8000-000000000112", "2026-10-31T10:00:00Z")
	codexID := "0199aaaa-0000-7000-8000-000000000113"
	codexPath := filepath.Join(home, ".codex", "sessions", "2026", "10", "31", "rollout-a.jsonl")
	writeFile(t, codexPath, claudeJSONL(t,
		map[string]any{"type": "session_meta", "timestamp": "2026-10-31T10:00:00Z", "payload": map[string]any{"id": codexID, "cwd": "/work/proj"}},
		map[string]any{"type": "response_item", "timestamp": "2026-10-31T10:00:01Z", "payload": map[string]any{"type": "message", "id": "m0", "role": "user", "content": "请排查 codex 构建"}},
		map[string]any{"type": "response_item", "timestamp": "2026-10-31T10:00:02Z", "payload": map[string]any{"type": "message", "id": "m1", "role": "assistant", "content": "ORDER_NEEDLE from codex"}},
	))
	olderCodex := filepath.Join(home, ".codex", "sessions", "2026", "10", "31", "rollout-b.jsonl")
	writeFile(t, olderCodex, claudeJSONL(t,
		map[string]any{"type": "session_meta", "timestamp": "2026-10-30T10:00:00Z", "payload": map[string]any{"id": "0199aaaa-0000-7000-8000-000000000114", "cwd": "/work/proj"}},
		map[string]any{"type": "response_item", "timestamp": "2026-10-30T10:00:01Z", "payload": map[string]any{"type": "message", "id": "m2", "role": "user", "content": "unrelated"}},
	))
	base := time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC)
	for path, at := range map[string]time.Time{
		olderClaude: base.Add(2 * time.Hour),
		newerClaude: base.Add(3 * time.Hour),
		codexPath:   base.Add(1 * time.Hour),
		olderCodex:  base,
	} {
		if err := os.Chtimes(path, at, at); err != nil {
			t.Fatal(err)
		}
	}
	res := search(t, ix, "ORDER_NEEDLE", "", false, false)
	if len(res.Sessions) != 3 {
		t.Fatalf("sessions: %+v", res.Sessions)
	}
	if res.Sessions[0].ID != "5f0c6a7e-0000-4000-8000-000000000112" ||
		res.Sessions[1].ID != "5f0c6a7e-0000-4000-8000-000000000111" || res.Sessions[2].ID != codexID {
		t.Fatalf("order: %+v", []string{res.Sessions[0].ID, res.Sessions[1].ID, res.Sessions[2].ID})
	}
	if res.Sessions[2].Engine != "codex" {
		t.Fatalf("codex session: %+v", res.Sessions[2])
	}
}

// A single transcript line can be arbitrarily large. The reader must cap what
// it buffers; the old json.Decoder allocated the entire rg event first.
func TestReadRGLineCapsTheBufferedLine(t *testing.T) {
	big := strings.Repeat("x", 1<<20)
	r := bufio.NewReaderSize(strings.NewReader(big+"\nnext\n"), 4096)
	line, tooLong, err := readRGLine(r, 64<<10)
	if err != nil || !tooLong || len(line) != 0 {
		t.Fatalf("oversized line: len=%d tooLong=%v err=%v", len(line), tooLong, err)
	}
	line, tooLong, err = readRGLine(r, 64<<10)
	if err != nil || tooLong || string(line) != "next\n" {
		t.Fatalf("next line: %q tooLong=%v err=%v", line, tooLong, err)
	}
}

func TestRGBatchesStayWithinArgvLimits(t *testing.T) {
	paths := make([]string, 0, 4000)
	long := strings.Repeat("d", 200)
	for i := 0; i < 4000; i++ {
		paths = append(paths, fmt.Sprintf("/tmp/%s/path-%04d-%s.jsonl", long, i, strings.Repeat("f", 200)))
	}
	batches := rgBatches(paths)
	if len(batches) < 2 {
		t.Fatalf("4000 long paths produced %d rg invocation(s)", len(batches))
	}
	seen := 0
	for _, b := range batches {
		if len(b) == 0 || len(b) > rgBatchMaxFiles {
			t.Fatalf("batch size %d", len(b))
		}
		bytes := 0
		for _, p := range b {
			bytes += len(p) + 1
		}
		if bytes > rgBatchMaxBytes {
			t.Fatalf("batch bytes %d > %d", bytes, rgBatchMaxBytes)
		}
		seen += len(b)
	}
	if seen != len(paths) {
		t.Fatalf("batches cover %d of %d paths", seen, len(paths))
	}
}

// The old single invocation would pass every path at once. With more sessions
// than one batch may hold, rg is called repeatedly and results merge.
func TestSearchSplitsRGInvocations(t *testing.T) {
	ix, home, _ := newIndex(t)
	const sessions = rgBatchMaxFiles + 40
	for i := 0; i < sessions; i++ {
		id := fmt.Sprintf("5f0c6a7e-0000-4000-8000-%012d", i)
		writeClaudeSession(t, home, id, claudeJSONL(t, claudeRecord("user", "batch needle", "2026-10-31T13:00:00Z")))
	}
	dir := t.TempDir()
	log := filepath.Join(dir, "calls")
	rg := filepath.Join(dir, "rg")
	script := "#!/bin/sh\nn=0\nfor a in \"$@\"; do case \"$a\" in *.jsonl) n=$((n+1));; esac; done\necho \"$n\" >> " + log + "\nexit 1\n"
	if err := os.WriteFile(rg, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := ix.Search(context.Background(), SearchOptions{Query: "batch needle", RG: rg}); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	calls := strings.Fields(string(raw))
	if len(calls) < 2 {
		t.Fatalf("rg was called %d time(s), want at least 2", len(calls))
	}
	for _, n := range calls {
		var count int
		fmt.Sscanf(n, "%d", &count)
		if count <= 0 || count > rgBatchMaxFiles {
			t.Fatalf("one invocation received %s paths", n)
		}
	}
}

// A batch that exits 2 because a transcript vanished must not fail the search
// when another batch already matched (the pre-batching contract).
func TestSearchIgnoresExit2FromABatchWithoutMatches(t *testing.T) {
	ix, home, _ := newIndex(t)
	for i := 0; i < rgBatchMaxFiles+1; i++ {
		id := fmt.Sprintf("5f0c6a7e-0000-4000-8000-%012d", i)
		writeClaudeSession(t, home, id, claudeJSONL(t, claudeRecord("user", "batch exit2 needle", "2026-10-31T13:00:00Z")))
	}
	dir := t.TempDir()
	lineFile := filepath.Join(dir, "line.json")
	line, _ := json.Marshal(claudeRecord("user", "batch exit2 needle", "2026-10-31T13:00:00Z"))
	if err := os.WriteFile(lineFile, line, 0600); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(dir, "first")
	rg := filepath.Join(dir, "rg")
	script := "#!/bin/sh\nfirst=\nfor a in \"$@\"; do case \"$a\" in *.jsonl) [ -z \"$first\" ] && first=$a;; esac; done\n" +
		"if [ ! -f " + marker + " ] && [ -n \"$first\" ]; then\n  : > " + marker + "\n  esc=$(sed 's/\\\\/\\\\\\\\/g; s/\"/\\\\\"/g' " + lineFile + ")\n" +
		"  printf '{\"type\":\"match\",\"data\":{\"path\":{\"text\":\"%s\"},\"lines\":{\"text\":\"%s\"}}}\\n' \"$first\" \"$esc\"\nfi\nexit 2\n"
	if err := os.WriteFile(rg, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	res, err := ix.Search(context.Background(), SearchOptions{Query: "batch exit2 needle", RG: rg})
	if err != nil {
		t.Fatalf("search failed on a vanished file in a later batch: %v", err)
	}
	if len(res.Sessions) != 1 || len(res.Sessions[0].Matches) == 0 {
		t.Fatalf("match from the first batch was lost: %+v", res)
	}
}

func TestRGMatchPath(t *testing.T) {
	cases := []struct {
		input, path string
		ok          bool
	}{
		{`{"type":"match","data":{"path":{"text":"/a/quoted\"name"},"lines":{"text":"large"}}}`, `/a/quoted"name`, true},
		{`{"data":{"lines":{"text":"first"},"path":{"text":"/later"}},"type":"match"}`, `/later`, true},
		{`{"type":"begin","data":{"path":{"text":"/a"}}}`, "", false},
		{`{"type":"match","data":{"other":1}}`, "", false},
	}
	for _, c := range cases {
		got, ok := rgMatchPath([]byte(c.input))
		if got != c.path || ok != c.ok {
			t.Errorf("rgMatchPath(%s) = %q, %v; want %q, %v", c.input, got, ok, c.path, c.ok)
		}
	}
}

func TestReadRGLineIntoEdgeCases(t *testing.T) {
	// Single-chunk limit < reader buffer size must still flag tooLong.
	r := bufio.NewReaderSize(strings.NewReader("0123456789abcdef\nok\n"), 4096)
	var scratch []byte
	line, scratch, tooLong, err := readRGLineInto(r, 8, scratch)
	if err != nil || !tooLong || len(line) != 0 {
		t.Fatalf("single-chunk oversize: line=%q tooLong=%v err=%v", line, tooLong, err)
	}
	line, scratch, tooLong, err = readRGLineInto(r, 8, scratch)
	if err != nil || tooLong || string(line) != "ok\n" {
		t.Fatalf("next line after oversize: line=%q tooLong=%v err=%v", line, tooLong, err)
	}

	// Multi-chunk lines within limit reuse scratch backing capacity.
	r2 := bufio.NewReaderSize(strings.NewReader(strings.Repeat("a", 100)+"\n"+strings.Repeat("b", 120)+"\ntail"), 32)
	line, scratch, tooLong, err = readRGLineInto(r2, 200, nil)
	if err != nil || tooLong || string(line) != strings.Repeat("a", 100)+"\n" {
		t.Fatalf("multi-chunk 1: len=%d tooLong=%v err=%v", len(line), tooLong, err)
	}
	cap1 := cap(scratch)
	line, scratch, tooLong, err = readRGLineInto(r2, 200, scratch)
	if err != nil || tooLong || string(line) != strings.Repeat("b", 120)+"\n" {
		t.Fatalf("multi-chunk 2: len=%d tooLong=%v err=%v", len(line), tooLong, err)
	}
	if cap(scratch) < cap1 {
		t.Fatalf("scratch capacity shrank from %d to %d", cap1, cap(scratch))
	}
	// EOF without trailing newline.
	line, _, tooLong, err = readRGLineInto(r2, 200, scratch)
	if !errors.Is(err, io.EOF) || tooLong || string(line) != "tail" {
		t.Fatalf("eof tail: line=%q tooLong=%v err=%v", line, tooLong, err)
	}
}

func TestRGMatchPathBytesParityAndAllocs(t *testing.T) {
	cases := []struct {
		name  string
		input []byte
	}{
		{"ascii match", []byte(`{"type":"match","data":{"path":{"text":"/tmp/a/b.jsonl"},"lines":{"text":"hello"}}}`)},
		{"utf8 match", []byte(`{"type":"match","data":{"path":{"text":"/tmp/目录/会话.jsonl"},"lines":{"text":"hello"}}}`)},
		{"begin", []byte(`{"type":"begin","data":{"path":{"text":"/tmp/a.jsonl"}}}`)},
		{"end", []byte(`{"type":"end","data":{"path":{"text":"/tmp/a.jsonl"}}}`)},
		{"summary", []byte(`{"type":"summary","data":{"elapsed_total":{"secs":0}}}`)},
		{"context", []byte(`{"type":"context","data":{"path":{"text":"/tmp/a.jsonl"}}}`)},
		{"reordered summary", []byte(`{"data":{"elapsed_total":{"secs":0}},"type":"summary"}`)},
		{"reordered match", []byte(`{"data":{"lines":{"text":"first"},"path":{"text":"/later"}},"type":"match"}`)},
		{"escaped quote", []byte(`{"type":"match","data":{"path":{"text":"/a/quoted\"name"},"lines":{"text":"large"}}}`)},
		{"escaped backslash", []byte(`{"type":"match","data":{"path":{"text":"/a/back\\slash"},"lines":{"text":"large"}}}`)},
		{"control byte", []byte("{\"type\":\"match\",\"data\":{\"path\":{\"text\":\"/a/\x01b\"},\"lines\":{\"text\":\"x\"}}}")},
		{"invalid utf8", []byte("{\"type\":\"match\",\"data\":{\"path\":{\"text\":\"/a/\xffb\"},\"lines\":{\"text\":\"x\"}}}")},
		{"extra key in path object", []byte(`{"type":"match","data":{"path":{"text":"/a/b","bytes":"Lw=="},"lines":{"text":"x"}}}`)},
		{"truncated path", []byte(`{"type":"match","data":{"path":{"text":"/a/b`)},
		{"malformed after quote", []byte(`{"type":"match","data":{"path":{"text":"/a/b"junk}}}`)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wantPath, wantOK := rgMatchPathDecode(tc.input)
			gotBytes, gotOK := rgMatchPathBytes(tc.input)
			if gotOK != wantOK || string(gotBytes) != wantPath {
				t.Fatalf("rgMatchPathBytes = (%q, %v), want (%q, %v)", gotBytes, gotOK, wantPath, wantOK)
			}
			gotStr, gotStrOK := rgMatchPath(tc.input)
			if gotStrOK != wantOK || gotStr != wantPath {
				t.Fatalf("rgMatchPath = (%q, %v), want (%q, %v)", gotStr, gotStrOK, wantPath, wantOK)
			}
		})
	}

	for _, sample := range [][]byte{
		[]byte(`{"type":"match","data":{"path":{"text":"/tmp/a/b.jsonl"},"lines":{"text":"hello"}}}`),
		[]byte(`{"type":"match","data":{"path":{"text":"/tmp/目录/会话.jsonl"},"lines":{"text":"hello"}}}`),
		[]byte(`{"type":"begin","data":{"path":{"text":"/tmp/a.jsonl"}}}`),
		[]byte(`{"type":"end","data":{"path":{"text":"/tmp/a.jsonl"}}}`),
		[]byte(`{"type":"summary","data":{"elapsed_total":{"secs":0}}}`),
		[]byte(`{"type":"context","data":{"path":{"text":"/tmp/a.jsonl"}}}`),
	} {
		allocs := testing.AllocsPerRun(100, func() {
			_, _ = rgMatchPathBytes(sample)
		})
		if allocs != 0 {
			t.Fatalf("rgMatchPathBytes(%s) allocated %v times, want 0", sample, allocs)
		}
	}
}

// legacySearchSnippet is the reference rune-slice implementation for parity checks.
func legacySearchSnippet(text string, re *regexp.Regexp) (string, [][2]int) {
	runes := []rune(text)
	for i, r := range runes {
		if unicode.IsControl(r) {
			runes[i] = ' '
		}
	}
	clean := string(runes)
	byteMatches := re.FindAllStringIndex(clean, -1)
	if len(byteMatches) == 0 {
		return "", nil
	}
	locations := make([][2]int, 0, len(byteMatches))
	lastByte, lastRune := 0, 0
	for _, m := range byteMatches {
		startRune := lastRune + utf8.RuneCountInString(clean[lastByte:m[0]])
		endRune := startRune + utf8.RuneCountInString(clean[m[0]:m[1]])
		locations = append(locations, [2]int{startRune, endRune})
		lastByte, lastRune = m[0], startRune
	}
	hit := locations[0]
	size := SearchSnippetRunes
	if hit[1]-hit[0] > size {
		size = hit[1] - hit[0]
	}
	start := hit[0] - (size-(hit[1]-hit[0]))/2
	if start < 0 {
		start = 0
	}
	end := start + size
	if end > len(runes) {
		end = len(runes)
		start = end - size
		if start < 0 {
			start = 0
		}
	}
	shift := 0
	prefix, suffix := "", ""
	if start > 0 {
		prefix, shift = "…", 1
	}
	if end < len(runes) {
		suffix = "…"
	}
	ranges := make([][2]int, 0, len(locations))
	for _, loc := range locations {
		if loc[0] < start || loc[1] > end {
			continue
		}
		ranges = append(ranges, [2]int{loc[0] - start + shift, loc[1] - start + shift})
	}
	return prefix + string(runes[start:end]) + suffix, ranges
}

func TestSearchSnippetParity(t *testing.T) {
	// cleanSearchSnippetText must be zero-alloc on clean ASCII and UTF-8 text.
	for _, clean := range []string{
		"plain ascii sentence with spaces",
		"包含中文和 emoji 的干净文本 🚀",
	} {
		allocs := testing.AllocsPerRun(100, func() {
			if got := cleanSearchSnippetText(clean); got != clean {
				t.Fatalf("cleanSearchSnippetText modified clean text: %q", got)
			}
		})
		if allocs != 0 {
			t.Fatalf("cleanSearchSnippetText(%q) allocated %v, want 0", clean, allocs)
		}
	}

	// Build a straddling literal test where "abcdef" straddles endByte so "abc" must NOT match.
	// First hit "abc" at rune 100 (len 3): wantBefore=(160-3)/2=78, start=22, end=182.
	// Put "abcdef" starting at rune 179 (179..185 straddles 182; "abc" alone would be 179..182 <= 182!).
	straddle := strings.Repeat("x", 100) + "abc" + strings.Repeat("y", 76) + "abcdef" + strings.Repeat("z", 50)
	// Same setup with Unicode (?i) case-folding: Kelvin sign K (U+212A, 3 bytes) folds to 'k'.
	// Put "abKdef" straddling endByte when searching literal "abkdef abk".
	kelvinStraddle := strings.Repeat("x", 100) + "abk" + strings.Repeat("y", 76) + "abKdef" + strings.Repeat("z", 50)

	cases := []struct {
		name  string
		text  string
		query string
		regex bool
	}{
		{"c0 controls", "a\x00b\tc\nd\re\x1ff\x7fg needle h\ni", "needle", false},
		{"c1 controls", "pre\u0080mid\u0085end\u009f needle tail\u0090", "needle", false},
		{"invalid utf8", "bad\xffbyte\xfe" + strings.Repeat("甲", 90) + "needle" + strings.Repeat("乙", 90) + "\xff", "needle", false},
		{"hit near start", "abc needle " + strings.Repeat("z", 300), "needle", false},
		{"hit near end", strings.Repeat("甲", 250) + "needle" + "尾尾", "needle", false},
		{"hit longer than snippet", strings.Repeat("a", 20) + strings.Repeat("N", 200) + strings.Repeat("b", 20), strings.Repeat("N", 200), false},
		{"straddling literal overlap", straddle, "abcdef abc", false},
		{"unicode case-folding straddle", kelvinStraddle, "abkdef abk", false},
		{"multi literal hits cjk", strings.Repeat("甲", 100) + "限流" + "中" + "根因" + strings.Repeat("乙", 100), "限流 根因", false},
		{"regex start anchor", "prefix foo " + strings.Repeat("x", 200) + " foo", `^prefix foo`, true},
		{"regex end anchor", strings.Repeat("x", 200) + " endtoken", `endtoken$`, true},
		{"regex word boundary", strings.Repeat("a", 90) + " foo foobar foo " + strings.Repeat("b", 90), `\bfoo\b`, true},
		{"regex zero-length a*", strings.Repeat("b", 300), `a*`, true},
		{"regex zero-length a? mixed", strings.Repeat("ba", 150), `a?`, true},
		{"regex zero-length short", "bbbb", `a*`, true},
		{"regex no match", "hello world", `zzz`, true},
		{"literal no match", "hello world", "zzz", false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			q, err := compileSearch(SearchOptions{Query: tc.query, Regex: tc.regex})
			if err != nil {
				t.Fatal(err)
			}
			wantSnip, wantRanges := legacySearchSnippet(tc.text, q.any)
			gotSnip, gotRanges := searchSnippet(tc.text, q.any, q.maxLiteralRunes)
			if gotSnip != wantSnip || !slices.Equal(gotRanges, wantRanges) {
				t.Fatalf("searchSnippet mismatch:\n got: %q %v\nwant: %q %v", gotSnip, gotRanges, wantSnip, wantRanges)
			}
		})
	}
}

func TestSearchCandidatesSkipsIndexScan(t *testing.T) {
	ix, home, _ := newIndex(t)
	id := "5f0c6a7e-7777-4000-8000-000000000001"
	p := writeClaudeSession(t, home, id, claudeJSONL(t,
		claudeRecord("user", "direct CANDIDATE_NEEDLE here", "2026-11-01T10:00:00Z"),
	))
	writeClaudeSession(t, home, "5f0c6a7e-7777-4000-8000-000000000002", claudeJSONL(t,
		claudeRecord("user", "other CANDIDATE_NEEDLE on disk", "2026-11-01T10:00:01Z"),
	))
	res, err := ix.Search(context.Background(), SearchOptions{
		Query: "CANDIDATE_NEEDLE",
		RG:    searchRG(t),
		Candidates: []Session{{
			Engine:     "claude",
			ID:         id,
			Home:       filepath.Join(home, ".claude"),
			Transcript: p,
			CWD:        "/work/proj",
			Updated:    time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC),
			Kind:       KindInteractive,
		}},
	})
	if err != nil {
		t.Fatalf("direct candidate search failed: %v", err)
	}
	if len(res.Sessions) != 1 || res.Sessions[0].ID != id {
		t.Fatalf("candidates result = %+v", res.Sessions)
	}
	if gen := ix.SnapshotGeneration(); gen != 0 {
		t.Fatalf("direct candidate search unexpectedly triggered index scan: generation=%d", gen)
	}
}

func TestSearchCachedHandlesVanishedFilesOnZeroAndNonZeroMatches(t *testing.T) {
	ix, home, _ := newIndex(t)
	keepID := "5f0c6a7e-7777-4000-8000-000000000011"
	goneID := "5f0c6a7e-7777-4000-8000-000000000012"
	writeClaudeSession(t, home, keepID, claudeJSONL(t,
		claudeRecord("user", "kept STILL_HERE message", "2026-11-01T10:00:00Z"),
	))
	gonePath := writeClaudeSession(t, home, goneID, claudeJSONL(t,
		claudeRecord("user", "vanished GONE_ONLY message", "2026-11-01T10:00:01Z"),
	))
	if err := ix.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	// Remove one transcript after the index was cached.
	if err := os.Remove(gonePath); err != nil {
		t.Fatal(err)
	}

	// Non-zero matches with a vanished file in the batch succeeds.
	res, err := ix.Search(context.Background(), SearchOptions{Query: "STILL_HERE", Cached: true, RG: searchRG(t)})
	if err != nil {
		t.Fatalf("cached search with match + vanished file failed: %v", err)
	}
	if len(res.Sessions) != 1 || res.Sessions[0].ID != keepID {
		t.Fatalf("unexpected match result: %+v", res.Sessions)
	}

	// Zero matches with a vanished file in the batch must ALSO succeed (no exit-2 error).
	res, err = ix.Search(context.Background(), SearchOptions{Query: "NO_MATCH_ANYWHERE_XYZ", Cached: true, RG: searchRG(t)})
	if err != nil {
		t.Fatalf("cached zero-match search with vanished file failed: %v", err)
	}
	if len(res.Sessions) != 0 {
		t.Fatalf("expected 0 sessions, got %+v", res.Sessions)
	}

	// All files vanished in the batch must also succeed cleanly.
	if err := os.Remove(filepath.Join(home, ".claude", "projects", "-work-proj", keepID+".jsonl")); err != nil {
		t.Fatal(err)
	}
	res, err = ix.Search(context.Background(), SearchOptions{Query: "STILL_HERE", Cached: true, RG: searchRG(t)})
	if err != nil {
		t.Fatalf("cached search when all files vanished failed: %v", err)
	}
	if len(res.Sessions) != 0 {
		t.Fatalf("expected 0 sessions when all files vanished, got %+v", res.Sessions)
	}
}

func TestSearchRejectsEmptyAndWhitespaceQueries(t *testing.T) {
	ix, home, _ := newIndex(t)
	writeClaudeSession(t, home, "5f0c6a7e-0000-4000-8000-000000000901", claudeJSONL(t,
		claudeRecord("user", "first session body", "2026-11-01T10:00:00Z"),
	))
	writeClaudeSession(t, home, "5f0c6a7e-0000-4000-8000-000000000902", claudeJSONL(t,
		claudeRecord("user", "second session body", "2026-11-01T10:00:01Z"),
	))
	if err := ix.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	rg := searchRG(t)
	for _, tc := range []struct {
		name           string
		query          string
		regex          bool
		identitiesOnly bool
	}{
		{"empty literal identitiesOnly", "", false, true},
		{"empty literal full", "", false, false},
		{"whitespace literal identitiesOnly", "   \t\n ", false, true},
		{"whitespace literal full", "   \t\n ", false, false},
		{"empty regex identitiesOnly", "", true, true},
		{"empty regex full", "", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, err := ix.Search(context.Background(), SearchOptions{
				Query:          tc.query,
				Regex:          tc.regex,
				IdentitiesOnly: tc.identitiesOnly,
				Cached:         true,
				RG:             rg,
			})
			if !errors.Is(err, ErrBadPattern) {
				t.Fatalf("Search(%q, regex=%v, identitiesOnly=%v) = (%+v, %v), want ErrBadPattern", tc.query, tc.regex, tc.identitiesOnly, res, err)
			}
			if len(res.Sessions) != 0 {
				t.Fatalf("rejected search returned sessions: %+v", res.Sessions)
			}
		})
	}
}
