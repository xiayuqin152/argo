package sessions

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func BenchmarkChatNavigationLongSession(b *testing.B) {
	path := filepath.Join(b.TempDir(), "long.jsonl")
	f, err := os.Create(path)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { f.Close() })
	w := bufio.NewWriter(f)
	const count = 12000
	reply := strings.Repeat("ordinary reply text ", 100)
	for i := range count {
		if _, err := fmt.Fprintf(w, `{"type":"user","uuid":"u-%d","message":{"content":"prompt %d"}}`+"\n"+
			`{"type":"assistant","uuid":"a-%d","message":{"content":"%s%d"}}`+"\n", i, i, i, reply, i); err != nil {
			b.Fatal(err)
		}
	}
	if err := w.Flush(); err != nil {
		b.Fatal(err)
	}
	ctx := context.Background()
	b.Run("user-turns", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			turns, _, err := ReadChatUserTurns(ctx, "claude", path)
			if err != nil || len(turns) != maxChatUserTurns || turns[len(turns)-1].ID != "u-11999" {
				b.Fatalf("turns=%d err=%v", len(turns), err)
			}
		}
	})
	b.Run("message-search", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_, items, err := ReadChatNavigation(ctx, "claude", path, 0, false, "reply text 9000", "assistant")
			if err != nil || len(items) != 1 || items[0].ID != "a-9000" {
				b.Fatalf("items=%+v err=%v", items, err)
			}
		}
	})
}

func BenchmarkChatUserTurnsOversizedLine(b *testing.B) {
	const latest = `{"type":"user","uuid":"latest","message":{"content":"Most recent prompt"}}` + "\n"
	path := filepath.Join(b.TempDir(), "oversized-line.jsonl")
	f, err := os.Create(path)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { f.Close() })
	if _, err := f.WriteAt([]byte("\n"+latest), 3*userTurnsScanBudget-1); err != nil {
		b.Fatal(err)
	}
	ctx := context.Background()
	b.ReportAllocs()
	for b.Loop() {
		turns, _, err := ReadChatUserTurns(ctx, "claude", path)
		if err != nil || len(turns) != 1 || turns[0].ID != "latest" {
			b.Fatalf("turns=%+v err=%v", turns, err)
		}
	}
}

func TestChatNavigationScansEmptyPagesToFirstMatch(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.jsonl")
	var b strings.Builder
	b.WriteString(claudeJSONL(t, claudeRecord("user", "Early needle question", "")))
	for i := range 950 {
		b.WriteString(claudeJSONL(t, claudeRecord("assistant", fmt.Sprintf("later %d", i), "")))
	}
	writeFile(t, path, b.String())
	for _, role := range []string{"", "user"} {
		p, items, err := ReadChatNavigation(context.Background(), "claude", path, 0, false, "NEEDLE", role)
		if err != nil || len(items) != 1 || items[0].Text != "Early needle question" || items[0].Offset != 0 || p.Start != 0 || p.End != int64(b.Len()) {
			t.Fatalf("early match (%s): span=%+v items=%+v err=%v", role, p, items, err)
		}
	}
	p, items, err := ReadChatNavigation(context.Background(), "claude", path, 0, false, "", "user")
	if err != nil || len(items) != 1 || items[0].Role != "user" || p.Start != 0 {
		t.Fatalf("directory: span=%+v items=%+v err=%v", p, items, err)
	}
	_, items, err = ReadChatNavigation(context.Background(), "claude", path, 0, true, "later 949", "assistant")
	if err != nil || len(items) != 1 || items[0].Text != "later 949" {
		t.Fatalf("forward match: items=%+v err=%v", items, err)
	}
}

func TestChatNavigationAcrossReplays(t *testing.T) {
	const prompt = `{"type":"user","uuid":"q:1","message":{"content":"needle"}}` + "\n"
	const answer = `{"type":"assistant","uuid":"a","message":{"content":[{"type":"text","text":"needle"},{"type":"text","text":"needle"}]}}` + "\n"
	const message = `{"type":"response_item","payload":{"type":"message","role":"assistant","content":"needle"}}` + "\n"
	const event = `{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"AgentMessage","id":"a","content":"needle"}}}` + "\n"
	const progress = `{"type":"response_item","payload":{"type":"message","role":"assistant","id":"a","phase":"commentary","content":"needle"}}` + "\n"
	const notice = `{"type":"response_item","payload":{"type":"function_call","call_id":"a","name":"send_message_to_user_async","arguments":"{\"message\":\"needle\"}"}}` + "\n"
	for _, tc := range []struct {
		engine, group string
		hits, first   int
	}{
		{"claude", prompt + strings.Replace(prompt, "q:1", "q:2", 1) + answer, 4, 0},
		{"codex", message + event + progress + notice, 3, 0},
		{"codex", event + message, 1, len(event)}, // The event identifies the visible message.
	} {
		t.Run(tc.engine, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "chat.jsonl")
			// Reuse the IDs in a nonmatching version, then separate the
			// two matching copies by at least one full page.
			earlier := strings.ReplaceAll(tc.group, "needle", "other")
			prefix := earlier + tc.group + strings.Repeat(earlier, PageMessages)
			at := int64(len(prefix))
			// Replay-only pages must keep advancing the physical cursor.
			writeFile(t, path, prefix+strings.Repeat(tc.group, PageMessages+1))
			if tc.engine == "claude" {
				turns, _, err := ReadChatUserTurns(t.Context(), tc.engine, path)
				if err != nil || len(turns) != 2 || turns[0].NativeID != "q:1" || turns[1].NativeID != "q:2" {
					t.Errorf("merged distinct prompts: %+v err=%v", turns, err)
				}
			}
			span, hits, err := ReadChatNavigation(t.Context(), tc.engine, path, at, true, "needle", "")
			if err != nil || len(hits) != 0 || span.End != span.Size {
				t.Fatalf("forward replay: hits=%d end=%d size=%d err=%v", len(hits), span.End, span.Size, err)
			}
			for _, forward := range []bool{true, false} {
				var start int64
				if forward {
					start = int64(len(earlier))
				}
				_, hits, err = ReadChatNavigation(t.Context(), tc.engine, path, start, forward, "needle", "")
				if err != nil || len(hits) != tc.hits || hits[0].Offset != int64(len(earlier)+tc.first) || hits[len(hits)-1].Offset >= at {
					t.Fatalf("first matches forward=%v: hits=%+v err=%v", forward, hits, err)
				}
			}
		})
	}
}

func TestChatNavigationSmallBudgetProgressAndContinuation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.jsonl")
	first := claudeJSONL(t, claudeRecord("user", "needle", ""))
	var padding strings.Builder
	for i := range 80 {
		r := claudeRecord("assistant", "padding", "")
		r["uuid"] = fmt.Sprintf("answer-%02d", i)
		padding.WriteString(claudeJSONL(t, r))
	}
	writeFile(t, path, first+padding.String())
	lineBytes := int64(padding.Len() / 80)
	budget := lineBytes * 9
	// A small budget must read a useful batch of short records, rather than
	// taking one record and repeatedly reading the same 256 KiB chunk.
	p, err := readPageBudget(context.Background(), "claude", path, 0, PageMessages, true, budget)
	if err != nil || len(p.Records) != 9 || p.End-p.Start != budget {
		t.Fatalf("small-budget batch: records=%d bytes=%d err=%v", len(p.Records), p.End-p.Start, err)
	}
	var at int64
	for i := range 12 {
		span, items, err := readChatNavigation(context.Background(), "claude", path, at, false, "needle", "", budget)
		if err != nil {
			t.Fatal(err)
		}
		if len(items) > 0 {
			if i == 0 || len(items) != 1 || items[0].Offset != 0 || span.Start != 0 {
				t.Fatalf("continued hit: page=%d span=%+v items=%+v", i, span, items)
			}
			return
		}
		if span.Start == 0 || at != 0 && span.End != at || span.End-span.Start < budget || span.End-span.Start > budget+lineBytes {
			t.Fatalf("budget cursor: previous=%d span=%+v", at, span)
		}
		at = span.Start
	}
	t.Fatal("continuation did not reach the early hit")
}

func TestChatNavigationExactBlocksAndPreview(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.jsonl")
	blocks := make([]any, 901)
	for i := range blocks {
		blocks[i] = map[string]any{"type": "text", "text": fmt.Sprintf("Block%d %s NEEDLE %s", i, strings.Repeat("前", 80), strings.Repeat("后", 180))}
	}
	writeFile(t, path, claudeJSONL(t, claudeBlocks("assistant", "", blocks...)))
	p, hits, err := ReadChatNavigation(context.Background(), "claude", path, 0, false, "needle", "")
	if err != nil || len(hits) != 901 || p.Start != 0 {
		t.Fatalf("oversized record: hits=%d start=%d err=%v", len(hits), p.Start, err)
	}
	around, err := ReadChatPageAround(context.Background(), "claude", path, hits[400].Offset)
	if err != nil || len(around.Records) != 1 || len(around.Records[0].Chat) != 901 {
		t.Fatalf("around zero: %+v, %v", around, err)
	}
	if hits[400].ID != around.Records[0].Chat[400].ID || !strings.Contains(hits[400].Text, "NEEDLE") || len([]rune(hits[400].Text)) > 162 {
		t.Fatalf("exact identity or preview: %+v", hits[400])
	}
}

func TestChatNavigationCancellation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.jsonl")
	writeFile(t, path, claudeJSONL(t, claudeRecord("user", "hello", "")))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := ReadChatNavigation(ctx, "claude", path, 0, false, "hello", ""); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled scan: %v", err)
	}
	// The unfinished tail can span many chunks before the first full row.
	writeFile(t, path, strings.Repeat("x", 4*pageChunk))
	partial := func() context.Context {
		return &boundedCancelSequenceContext{Context: context.Background(), remaining: 3}
	}
	if _, _, err := ReadChatUserTurns(partial(), "claude", path); !errors.Is(err, context.Canceled) {
		t.Errorf("directory ignored cancellation in unfinished tail: %v", err)
	}
	if _, _, err := ReadChatNavigation(partial(), "claude", path, 0, false, "", ""); !errors.Is(err, context.Canceled) {
		t.Errorf("navigation ignored cancellation in unfinished tail: %v", err)
	}
}

func TestReadPageAroundZeroStartsAtFirstRecord(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.jsonl")
	pageTranscript(t, path, 80, "")
	ctx := context.Background()
	p, err := ReadPageAround(ctx, "claude", path, 0)
	if err != nil || p.Start != 0 || p.End >= p.Size || len(pageTexts(p)) == 0 || pageTexts(p)[0] != "问题 0" {
		t.Fatalf("ordinary around zero: texts=%v span=%+v err=%v", pageTexts(p), p, err)
	}
	next, err := ReadPageAfter(ctx, "claude", path, p.End, PageMessages)
	if err != nil || next.Start != p.End || order(pageTexts(next)[0]) != order(pageTexts(p)[len(pageTexts(p))-1])+1 {
		t.Fatalf("ordinary continuation: %v %v", pageTexts(next), err)
	}
}

func TestChatNavigationSkipsToolRecordsAndMatchesClaudeAndCodex(t *testing.T) {
	ctx := context.Background()

	// 1. Claude: large tool_use / thinking / tool_result records containing the
	// query string must be skipped without false hits, while mixed-block text
	// preserves exact block index IDs matching ReadChatPageAround.
	claudePath := filepath.Join(t.TempDir(), "claude-nav.jsonl")
	var cb strings.Builder
	cb.WriteString(claudeJSONL(t, claudeRecord("user", "early-hit prompt", "2026-11-01T10:00:00Z")))
	mixedOff := int64(cb.Len())
	cb.WriteString(claudeJSONL(t, map[string]any{
		"type":      "assistant",
		"uuid":      "mix-1",
		"timestamp": "2026-11-01T10:00:01Z",
		"cwd":       "/work/proj",
		"message": map[string]any{
			"role": "assistant",
			"content": []any{
				map[string]any{"type": "thinking", "thinking": "early-hit in thinking " + strings.Repeat("t", 4096)},
				map[string]any{"type": "tool_use", "id": "tu-1", "name": "Write", "input": map[string]any{"file_path": "/work/proj/a.go", "content": "early-hit in write " + strings.Repeat("w", 16384)}},
				map[string]any{"type": "text", "text": "mixed-block-hit answer"},
			},
		},
	}))
	for i := range 60 {
		cb.WriteString(claudeJSONL(t, claudeBlocks("assistant", "2026-11-01T10:01:00Z",
			map[string]any{"type": "thinking", "thinking": "early-hit thinking " + strings.Repeat("x", 4096)},
			map[string]any{"type": "tool_use", "id": fmt.Sprintf("t%d", i), "name": "Edit", "input": map[string]any{
				"file_path": "/work/proj/file.go", "old_string": "early-hit " + strings.Repeat("o", 4096), "new_string": "early-hit " + strings.Repeat("n", 4096),
			}},
		)))
		cb.WriteString(claudeJSONL(t, claudeBlocks("user", "2026-11-01T10:01:01Z",
			map[string]any{"type": "tool_result", "tool_use_id": fmt.Sprintf("t%d", i), "content": "early-hit output " + strings.Repeat("r", 8192)},
		)))
	}
	writeFile(t, claudePath, cb.String())

	span, hits, err := ReadChatNavigation(ctx, "claude", claudePath, 0, false, "early-hit", "")
	if err != nil || len(hits) != 1 || hits[0].Offset != 0 || hits[0].Text != "early-hit prompt" || span.Start != 0 {
		t.Fatalf("claude nav early-hit: span=%+v hits=%+v err=%v", span, hits, err)
	}
	_, mixedHits, err := ReadChatNavigation(ctx, "claude", claudePath, 0, false, "mixed-block-hit", "assistant")
	if err != nil || len(mixedHits) != 1 || mixedHits[0].Offset != mixedOff || mixedHits[0].ID != "mix-1:2" || mixedHits[0].Cwd != "/work/proj" {
		t.Fatalf("claude nav mixed block: hits=%+v err=%v", mixedHits, err)
	}
	around, err := ReadChatPageAround(ctx, "claude", claudePath, mixedOff)
	if err != nil {
		t.Fatal(err)
	}
	matchedAroundID := false
	for _, rec := range around.Records {
		if rec.Offset != mixedOff {
			continue
		}
		for _, it := range rec.Chat {
			if it.ID == mixedHits[0].ID && it.Text == "mixed-block-hit answer" {
				matchedAroundID = true
			}
		}
	}
	if !matchedAroundID {
		t.Fatalf("nav mixed-block ID %q did not match ReadChatPageAround: %+v", mixedHits[0].ID, around.Records)
	}

	// 2. Codex: tool/reasoning/command records are skipped at head; messages match cleanly.
	codexPath := filepath.Join(t.TempDir(), "codex-nav.jsonl")
	var xb strings.Builder
	xb.WriteString(claudeJSONL(t, map[string]any{"type": "session_meta", "timestamp": "2026-11-01T10:00:00Z", "payload": map[string]any{"id": "cx", "cwd": "/work/cx"}}))
	userOff := int64(xb.Len())
	xb.WriteString(claudeJSONL(t, map[string]any{"type": "response_item", "timestamp": "2026-11-01T10:00:01Z", "payload": map[string]any{"type": "message", "id": "cu1", "role": "user", "cwd": "/work/cx", "content": []any{map[string]any{"type": "input_text", "text": "codex-early-hit"}}}}))
	for i := range 60 {
		xb.WriteString(claudeJSONL(t, map[string]any{"type": "response_item", "timestamp": "2026-11-01T10:00:02Z", "payload": map[string]any{"type": "reasoning", "summary": []any{map[string]any{"text": "codex-early-hit reasoning " + strings.Repeat("z", 4096)}}}}))
		xb.WriteString(claudeJSONL(t, map[string]any{"type": "response_item", "timestamp": "2026-11-01T10:00:03Z", "payload": map[string]any{"type": "function_call", "name": "exec_command", "call_id": fmt.Sprintf("c%d", i), "arguments": `{"cmd":"codex-early-hit"}`}}))
		xb.WriteString(claudeJSONL(t, map[string]any{"type": "response_item", "timestamp": "2026-11-01T10:00:04Z", "payload": map[string]any{"type": "function_call_output", "call_id": fmt.Sprintf("c%d", i), "output": "codex-early-hit " + strings.Repeat("o", 8192)}}))
	}
	asstOff := int64(xb.Len())
	xb.WriteString(claudeJSONL(t, map[string]any{"type": "response_item", "timestamp": "2026-11-01T10:01:00Z", "payload": map[string]any{"type": "message", "id": "ca1", "role": "assistant", "cwd": "/work/cx", "content": []any{map[string]any{"type": "output_text", "text": "codex-final-reply"}}}}))
	writeFile(t, codexPath, xb.String())

	_, cxHits, err := ReadChatNavigation(ctx, "codex", codexPath, 0, false, "codex-early-hit", "")
	if err != nil || len(cxHits) != 1 || cxHits[0].Offset != userOff || cxHits[0].ID != "cu1" || cxHits[0].Role != "user" {
		t.Fatalf("codex nav backward: hits=%+v err=%v", cxHits, err)
	}
	_, cxFwd, err := ReadChatNavigation(ctx, "codex", codexPath, 0, true, "codex-final-reply", "assistant")
	if err != nil || len(cxFwd) != 1 || cxFwd[0].Offset != asstOff || cxFwd[0].ID != "ca1" {
		t.Fatalf("codex nav forward: hits=%+v err=%v", cxFwd, err)
	}

	// 3. Unicode case-folding (Turkish dotted capital İ -> i + combining dot) must not panic.
	unicodePath := filepath.Join(t.TempDir(), "unicode-nav.jsonl")
	writeFile(t, unicodePath, claudeJSONL(t, claudeRecord("assistant", strings.Repeat("İ", 50)+"needle"+strings.Repeat("後", 180), "2026-11-01T10:00:00Z")))
	_, uHits, err := ReadChatNavigation(ctx, "claude", unicodePath, 0, false, "needle", "")
	if err != nil || len(uHits) != 1 || !strings.Contains(uHits[0].Text, "needle") {
		t.Fatalf("unicode case-fold nav: hits=%+v err=%v", uHits, err)
	}
}

func TestChatNavigationCodexUserNoticeSearch(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "codex-notice-nav.jsonl")
	var b strings.Builder
	addRaw := func(line string) int64 {
		off := int64(b.Len())
		b.WriteString(line)
		b.WriteByte('\n')
		return off
	}

	addRaw(`{"type":"session_meta","timestamp":"2026-12-01T10:00:00Z","payload":{"id":"cx-notice","cwd":"/work/cx"}}`)
	addRaw(`{"type":"response_item","timestamp":"2026-12-01T10:00:01Z","payload":{"type":"message","id":"u-1","role":"user","cwd":"/work/cx","content":[{"type":"input_text","text":"Start deployment"}]}}`)

	// Valid user notices: bare name, functions-prefixed name, namespace:"functions", custom_tool_call with input,
	// and arguments-before-name > 4096 bytes.
	offBare := addRaw(`{"type":"response_item","timestamp":"2026-12-01T10:00:02Z","payload":{"type":"function_call","id":"fc_bare","call_id":"call_bare","name":"send_message_to_user_async","cwd":"/work/cx","arguments":"{\"message\":\"Progress NOTICE_ALPHA_TOKEN ready\"}"}}`)
	offFn := addRaw(`{"type":"response_item","timestamp":"2026-12-01T10:00:03Z","payload":{"type":"function_call","id":"fc_fn","call_id":"call_fn","name":"functions.send_message_to_user_async","cwd":"/work/cx","arguments":"{\"message\":\"Progress NOTICE_BETA_TOKEN ready\"}"}}`)
	offNS := addRaw(`{"type":"response_item","timestamp":"2026-12-01T10:00:04Z","payload":{"type":"function_call","id":"fc_ns","call_id":"call_ns","name":"send_message_to_user_async","namespace":"functions","cwd":"/work/cx","arguments":"{\"message\":\"Progress NOTICE_NS_TOKEN ready\"}"}}`)
	offCustom := addRaw(`{"type":"response_item","timestamp":"2026-12-01T10:00:05Z","payload":{"type":"custom_tool_call","id":"ctc_1","call_id":"call_ctc","name":"send_message_to_user_async","cwd":"/work/cx","input":"{\"message\":\"Custom NOTICE_CUSTOM_TOKEN ok\"}"}}`)
	longPadding := strings.Repeat("p", 4500)
	offLateName := addRaw(`{"type":"response_item","timestamp":"2026-12-01T10:00:06Z","payload":{"type":"function_call","id":"fc_late","call_id":"call_late","arguments":"{\"message\":\"` + longPadding + ` LATE_NAME_NEEDLE\"}","name":"send_message_to_user_async"}}`)

	// Excluded non-allowlisted names and invalid argument shapes.
	addRaw(`{"type":"response_item","timestamp":"2026-12-01T10:00:07Z","payload":{"type":"function_call","id":"fc_mcp","call_id":"call_mcp","name":"mcp__team__send_message_to_user_async","arguments":"{\"message\":\"EXCLUDED_TOKEN mcp\"}"}}`)
	addRaw(`{"type":"response_item","timestamp":"2026-12-01T10:00:08Z","payload":{"type":"function_call","id":"fc_other_ns","call_id":"call_other_ns","name":"send_message_to_user_async","namespace":"team","arguments":"{\"message\":\"EXCLUDED_TOKEN team\"}"}}`)
	addRaw(`{"type":"response_item","timestamp":"2026-12-01T10:00:09Z","payload":{"type":"function_call","id":"fc_child","call_id":"call_child","name":"send_message","arguments":"{\"target\":\"worker\",\"message\":\"EXCLUDED_TOKEN child\"}"}}`)
	addRaw(`{"type":"response_item","timestamp":"2026-12-01T10:00:10Z","payload":{"type":"function_call","id":"fc_badjson","call_id":"call_badjson","name":"send_message_to_user_async","arguments":"{\"message\":\"EXCLUDED_TOKEN broken"}}`)
	addRaw(`{"type":"response_item","timestamp":"2026-12-01T10:00:11Z","payload":{"type":"function_call","id":"fc_arr","call_id":"call_arr","name":"send_message_to_user_async","arguments":"[\"EXCLUDED_TOKEN\"]"}}`)
	addRaw(`{"type":"response_item","timestamp":"2026-12-01T10:00:12Z","payload":{"type":"function_call","id":"fc_null","call_id":"call_null","name":"send_message_to_user_async","arguments":"null"}}`)
	addRaw(`{"type":"response_item","timestamp":"2026-12-01T10:00:13Z","payload":{"type":"function_call","id":"fc_num","call_id":"call_num","name":"send_message_to_user_async","arguments":"{\"message\":42}"}}`)
	addRaw(`{"type":"response_item","timestamp":"2026-12-01T10:00:14Z","payload":{"type":"function_call","id":"fc_blank","call_id":"call_blank","name":"send_message_to_user_async","arguments":"{\"message\":\" \\n\\t \"}"}}`)
	addRaw(`{"type":"response_item","timestamp":"2026-12-01T10:00:15Z","payload":{"type":"function_call","id":"fc_case","call_id":"call_case","name":"send_message_to_user_async","arguments":"{\"Message\":\"EXCLUDED_TOKEN case\"}"}}`)

	// Notice-only second user turn (for ReadChatUserTurns answer extraction).
	addRaw(`{"type":"response_item","timestamp":"2026-12-01T10:01:00Z","payload":{"type":"message","id":"u-2","role":"user","cwd":"/work/cx","content":[{"type":"input_text","text":"Any update?"}]}}`)
	addRaw(`{"type":"response_item","timestamp":"2026-12-01T10:01:05Z","payload":{"type":"function_call","id":"fc_turn2","call_id":"call_turn2","name":"functions.send_message_to_user_async","arguments":"{\"message\":\"**All checks passed** cleanly.\"}"}}`)

	writeFile(t, path, b.String())

	for _, tc := range []struct {
		query  string
		wantID string
		wantAt int64
	}{
		{"NOTICE_ALPHA_TOKEN", "fc_bare", offBare},
		{"NOTICE_BETA_TOKEN", "fc_fn", offFn},
		{"NOTICE_NS_TOKEN", "fc_ns", offNS},
		{"NOTICE_CUSTOM_TOKEN", "ctc_1", offCustom},
		{"LATE_NAME_NEEDLE", "fc_late", offLateName},
	} {
		for _, forward := range []bool{false, true} {
			for _, role := range []string{"", "assistant"} {
				_, hits, err := ReadChatNavigation(ctx, "codex", path, 0, forward, tc.query, role)
				if err != nil || len(hits) != 1 {
					t.Fatalf("query=%s forward=%v role=%q: hits=%+v err=%v", tc.query, forward, role, hits, err)
				}
				hit := hits[0]
				if hit.ID != tc.wantID || hit.Offset != tc.wantAt || hit.Type != "message" || hit.Role != "assistant" || hit.Name != "" || hit.Call != "" {
					t.Fatalf("query=%s unexpected hit: %+v", tc.query, hit)
				}
				if !strings.Contains(hit.Text, tc.query) {
					t.Fatalf("query=%s snippet missing query: %q", tc.query, hit.Text)
				}
			}
			// Must be rejected on role=user.
			_, userHits, err := ReadChatNavigation(ctx, "codex", path, 0, forward, tc.query, "user")
			if err != nil || len(userHits) != 0 {
				t.Fatalf("query=%s role=user should return 0 hits, got %+v err=%v", tc.query, userHits, err)
			}
		}
		// Verify ID matches ReadChatPageAround item ID (so frontend locateMessage finds .chat-user-notice[data-id]).
		around, err := ReadChatPageAround(ctx, "codex", path, tc.wantAt)
		if err != nil {
			t.Fatal(err)
		}
		matched := false
		for _, rec := range around.Records {
			if rec.Offset != tc.wantAt {
				continue
			}
			for _, it := range rec.Chat {
				if it.ID == tc.wantID && it.Type == "tool" {
					matched = true
				}
			}
		}
		if !matched {
			t.Fatalf("query=%s hit ID %q did not match ReadChatPageAround at offset %d", tc.query, tc.wantID, tc.wantAt)
		}
	}

	// Non-allowlisted names and malformed/blank/non-string args must never match.
	_, excludedHits, err := ReadChatNavigation(ctx, "codex", path, 0, true, "EXCLUDED_TOKEN", "")
	if err != nil || len(excludedHits) != 0 {
		t.Fatalf("excluded notices matched: %+v err=%v", excludedHits, err)
	}

	// Direct Page.ChatNavigation projection over ReadChatPageAfter admits user notices.
	fullPage, err := ReadChatPageAfter(ctx, "codex", path, 0)
	if err != nil {
		t.Fatal(err)
	}
	directHits := fullPage.ChatNavigation("NOTICE_BETA_TOKEN", "assistant")
	if len(directHits) != 1 || directHits[0].ID != "fc_fn" || directHits[0].Type != "message" || directHits[0].Role != "assistant" || directHits[0].Name != "" || directHits[0].Call != "" {
		t.Fatalf("Page.ChatNavigation direct hit = %+v", directHits)
	}
	if len(fullPage.ChatNavigation("NOTICE_BETA_TOKEN", "user")) != 0 {
		t.Fatal("Page.ChatNavigation admitted user notice under role=user")
	}
	if len(fullPage.ChatNavigation("EXCLUDED_TOKEN", "")) != 0 {
		t.Fatal("Page.ChatNavigation admitted excluded notice")
	}

	// ReadChatUserTurns extracts notice-only assistant reply as turn Answer.
	turns, _, err := ReadChatUserTurns(ctx, "codex", path)
	if err != nil {
		t.Fatal(err)
	}
	if len(turns) != 2 || turns[1].ID != "u-2" || turns[1].Answer != "All checks passed cleanly." {
		t.Fatalf("ReadChatUserTurns notice-only turn = %+v", turns)
	}
}

func TestReadChatUserTurnsClaudeBranches(t *testing.T) {
	const at = "2026-11-29T10:00:03Z"
	const prompt = `{"type":"user","uuid":"a","message":{"content":"First"}}` + "\n"
	const follow = `{"type":"user","uuid":"b","message":{"content":"Second"}}` + "\n"
	const bridge = `{"data":{},"type":"system","message":"step","uuid":"link","parentUuid":"a"}` + "\n"
	const linked = `{"type":"assistant","parentUuid":"link","message":{"content":"First reply"}}` + "\n"
	const orphan = `{"type":"assistant","parentUuid":"missing","message":{"content":"Receipt"}}` + "\n"
	const first = `{"type":"assistant","message":{"content":"First reply"}}` + "\n"
	const second = `{"type":"assistant","message":{"content":"Second reply"}}` + "\n"
	queue := humanQueuedNativeLine(t, "b", "s", "/w", at, "Second")
	stop := personaUserLine(t, "stop", "s", "/w", at, "", testPersonaStop, false)
	relay := personaQueuedNativeLine(t, "relay", "s", "/w", at, testRelayHead, "Forwarded")
	for _, tc := range []struct{ name, body, wantSecond string }{
		{"late via system bridge", prompt + follow + stop + bridge + linked, ""},
		{"orphan after relay", prompt + queue + first + relay + orphan, ""},
		{"broken link", prompt + queue + first + orphan, ""},
		{"queue only", humanQueuedNativeLine(t, "a", "s", "/w", at, "First") + first + queue + second, "Second reply"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "chat.jsonl")
			writeFile(t, path, tc.body)
			got, _, err := ReadChatUserTurns(t.Context(), "claude", path)
			if err != nil || len(got) != 2 || got[0].Answer != "First reply" || got[1].Answer != tc.wantSecond {
				t.Fatalf("turns=%+v err=%v", got, err)
			}
		})
	}
}

func TestReadChatUserTurnsClaudeParentOutsideWindow(t *testing.T) {
	path := filepath.Join(t.TempDir(), "chat.jsonl")
	var body strings.Builder
	for i := range maxChatUserTurns + 1 {
		fmt.Fprintf(&body, `{"type":"user","uuid":"u%d","message":{"content":"Ask"}}`+"\n", i)
	}
	body.WriteString(`{"type":"assistant","parentUuid":"u0","message":{"content":"Late"}}` + "\n")
	writeFile(t, path, body.String())
	got, _, err := ReadChatUserTurns(t.Context(), "claude", path)
	if err != nil || len(got) != maxChatUserTurns || got[0].NativeID != "u1" {
		t.Fatalf("turns=%d err=%v", len(got), err)
	}
	for _, turn := range got {
		if turn.Answer != "" {
			t.Errorf("late reply assigned to %s", turn.NativeID)
		}
	}
}

func TestReadChatUserTurnsCodexLateAnswer(t *testing.T) {
	path := filepath.Join(t.TempDir(), "chat.jsonl")
	writeFile(t, path, `{"type":"event_msg","payload":{"type":"task_started","turn_id":"one"}}
{"type":"response_item","payload":{"type":"message","role":"user","id":"a","content":"First"}}
{"type":"response_item","payload":{"type":"message","role":"assistant","content":"First reply"}}
{"type":"response_item","payload":{"type":"message","role":"user","id":"b","content":"Follow-up"}}
{"type":"event_msg","payload":{"type":"task_complete","turn_id":"one"}}
{"type":"turn_context","payload":{"turn_id":"two"}}
{"type":"response_item","payload":{"type":"message","role":"user","id":"c","content":"Second"}}
{"type":"event_msg","payload":{"type":"item_completed","turn_id":"two","item":{"type":"AgentMessage","content":"Old **format**"}}}
{"type":"event_msg","payload":{"type":"item_completed","turn_id":"one","item":{"type":"AgentMessage","phase":"final_answer","content":"Late"}}}
{"type":"event_msg","payload":{"type":"task_complete","turn_id":"two"}}
`)
	got, _, err := ReadChatUserTurns(t.Context(), "codex", path)
	if err != nil || len(got) != 3 || got[0].Answer != "First reply" || got[1].Answer != "Late" || got[2].Answer != "Old format" {
		t.Fatalf("turns=%+v err=%v", got, err)
	}
}

func TestReadChatUserTurnsCodexFinalAgentMessage(t *testing.T) {
	path := filepath.Join(t.TempDir(), "codex-answers.jsonl")
	writeFile(t, path, strings.Join([]string{
		`{"type":"response_item","payload":{"type":"message","id":"u1","role":"user","content":[{"type":"input_text","text":"Run checks"}]}}`,
		`{"type":"response_item","payload":{"type":"function_call","name":"send_message_to_user_async","arguments":"{\"message\":\"Checking now\"}"}}`,
		`{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"AgentMessage","phase":"final_answer","content":[{"type":"Text","text":"**Checks**"},{"type":"reasoning","text":"hidden"},{"type":"Text","text":"passed"}]}}}`,
		`{"type":"response_item","payload":{"type":"message","id":"u2","role":"user","content":[{"type":"input_text","text":"Run again"}]}}`,
		`{"type":"response_item","payload":{"type":"function_call","name":"send_message_to_user_async","arguments":"{\"message\":\"Retrying\"}"}}`,
		`{"type":"response_item","payload":{"type":"message","role":"assistant","phase":"commentary","content":[{"type":"output_text","text":"Looking into it"}]}}`,
		`{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"AgentMessage","phase":"commentary","content":[{"type":"Text","text":"Still running"}]}}}`,
		`{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"AgentMessage","phase":"final_answer","delivery":"async","content":[{"type":"Text","text":"Async echo"}]}}}`,
		`{"type":"event_msg","metadata":{"compaction_output":true},"payload":{"type":"item_completed","item":{"type":"AgentMessage","phase":"final_answer","content":[{"type":"Text","text":"Internal summary"}]}}}`,
		`{"type":"response_item","payload":{"type":"message","id":"u3","role":"user","content":[{"type":"input_text","text":"Status?"}]}}`,
		// Exercise the cross-chunk read with the item beyond the record head.
		`{"type":"event_msg","payload":{"type":"item_completed",` + strings.Repeat(" ", pageChunk) + `"item":{"type":"AgentMessage","phase":"final","content":[{"type":"output_text","text":"Done"}]}}}`,
		`{"type":"response_item","payload":{"type":"message","id":"u4","role":"user","content":[{"type":"input_text","text":"Ship?"}]}}`,
		`{"payload":{"item":{"type":"AgentMessage","phase":"final_answer","content":"Ready"},"type":"item_completed"},"type":"event_msg"}`,
		`{"type":"response_item","payload":{"type":"function_call","name":"send_message_to_user_async","arguments":"{\"message\":\"Late notice\"}"}}`,
	}, "\n")+"\n")

	turns, _, err := ReadChatUserTurns(context.Background(), "codex", path)
	if err != nil {
		t.Fatal(err)
	}
	if len(turns) != 4 {
		t.Fatalf("got %d turns, want 4", len(turns))
	}
	if got := turns[0].Answer; got != "Checks passed" {
		t.Errorf("final answer = %q, want %q", got, "Checks passed")
	}
	if got := turns[1].Answer; got != "Retrying" {
		t.Errorf("notice-only answer = %q, want %q", got, "Retrying")
	}
	if got := turns[2].Answer; got != "Done" {
		t.Errorf("cross-chunk answer = %q, want %q", got, "Done")
	}
	if got := turns[3].Answer; got != "Ready" {
		t.Errorf("late notice hid final answer: %q", got)
	}
	_, hits, err := ReadChatNavigation(context.Background(), "codex", path, 0, false, "passed", "assistant")
	if err != nil || len(hits) != 0 {
		t.Fatalf("event leaked into navigation: hits=%+v err=%v", hits, err)
	}
}

func TestCodexLegacyStringMessages(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.jsonl")
	writeFile(t, path, `{"type":"response_item","payload":{"type":"message","role":"user","content":"<environment_context>ignored</environment_context>"}}
{"type":"response_item","payload":{"type":"message","role":"user","id":"u","content":"Check status"}}
{"type":"response_item","payload":{"type":"message","role":"assistant","id":"a","content":"All clear"}}
`)
	ctx := context.Background()
	turns, _, err := ReadChatUserTurns(ctx, "codex", path)
	if err != nil || len(turns) != 1 || turns[0].NativeID != "u" || turns[0].Text != "Check status" || turns[0].Answer != "All clear" {
		t.Errorf("legacy turns = %+v, err=%v", turns, err)
	}
	_, items, err := ReadChatNavigation(ctx, "codex", path, 0, true, "", "")
	if err != nil || len(items) != 2 || items[0].Text != "Check status" || items[1].Text != "All clear" {
		t.Errorf("legacy navigation = %+v, err=%v", items, err)
	}
}

func TestCodexReplayKeepsAnswerWithOriginalPrompt(t *testing.T) {
	const user = `{"type":"response_item","payload":{"type":"message","role":"user","id":"%s","content":"Again?"}}` + "\n"
	const first = `{"type":"response_item","payload":{"type":"message","role":"assistant","id":"a1","content":"First"}}` + "\n"
	const second = `{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"AgentMessage","phase":"final_answer","id":"a2","content":"Second"}}}` + "\n"
	const notice = `{"type":"response_item","payload":{"type":"function_call","name":"send_message_to_user_async","call_id":"n","arguments":"{\"message\":\"Update\"}"}}` + "\n"
	const turn = `{"type":"turn_context","payload":{"turn_id":"current"}}` + "\n"
	const done = `{"type":"event_msg","payload":{"type":"task_complete","turn_id":"current"}}` + "\n"
	progress := strings.Replace(second, "final_answer", "commentary", 1)
	foreign := strings.Replace(done, "current", "other", 1)
	anonymous := strings.Replace(first, `"id":"a1",`, "", 1)
	replay := strings.NewReplacer("a2", "a1", "Second", "First").Replace(second)
	path := filepath.Join(t.TempDir(), "replay.jsonl")
	ctx := context.Background()
	for _, tc := range []struct{ name, next, want string }{
		{"notice after replay", second + fmt.Sprintf(user, "u2") + notice, "Second"},
		{"replayed answer", second + first, "Second"},
		{"unanswered repeat", first, ""},
		{"replayed prompt before answer", fmt.Sprintf(user, "u1") + second, "Second"},
		{"notice only", notice + fmt.Sprintf(user, "u2"), "Update"},
		{"replayed notice", fmt.Sprintf(user, "u1") + first + strings.Replace(notice, `"n"`, `"old"`, 1), ""},
		{"paired replay", replay + anonymous, ""},
		{"encrypted representation", anonymous + strings.Replace(first, `"First"`, `[{"type":"encrypted_content"}]`, 1) + replay, ""},
		{"invisible representation", replay + strings.Replace(first, `"First"`, `"\u001b[31m"`, 1) + anonymous, ""},
		{"empty progress", anonymous + strings.Replace(progress, "Second", "", 1) + replay, ""},
		{"visible progress", anonymous + progress + replay, "First"},
		{"new answer after replay", first + replay + anonymous, "First"},
		{"same context", turn + anonymous + turn + replay, ""},
		{"foreign ending reordered", turn + anonymous + `{"payload":{"type":"task_complete","turn_id":"other"},"type":"event_msg"}` + "\n" + replay, ""},
		{"tool call", turn + anonymous + `{"type":"response_item","payload":{"type":"function_call","name":"exec_command"}}` + "\n" + replay, "First"},
		{"tool completion", turn + anonymous + `{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"CommandExecution"}}}` + "\n" + replay, "First"},
		{"compaction call", turn + anonymous + `{"type":"response_item","payload":{"type":"function_call","name":"exec_command"},"metadata":{"compaction_output":true}}` + "\n" + replay, ""},
		{"foreign completion", turn + anonymous + foreign + replay, ""},
		{"foreign abort", turn + anonymous + strings.Replace(foreign, "task_complete", "turn_aborted", 1) + replay, ""},
		{"foreign end between contexts", turn + anonymous + foreign + turn + replay, ""},
		{"own end between contexts", turn + anonymous + done + turn + replay, "First"},
		{"multiple completions", turn + anonymous + foreign + done + replay, "First"},
		{"unknown context", anonymous + foreign + replay, "First"},
		{"own completion", turn + anonymous + done + replay, "First"},
		{"legacy completion", turn + anonymous + strings.Replace(done, "current", "", 1) + replay, "First"},
		{"different context", turn + anonymous + strings.Replace(turn, "current", "next", 1) + replay, "First"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := fmt.Sprintf(user, "u1") + strings.Replace(notice, `"n"`, `"old"`, 1) + first
			writeFile(t, path, before+fmt.Sprintf(user, "u2")+tc.next)
			turns, _, err := ReadChatUserTurns(ctx, "codex", path)
			if err != nil || len(turns) != 2 || turns[0].NativeID != "u1" || turns[0].Offset != 0 || turns[0].Answer != "First" ||
				turns[1].NativeID != "u2" || turns[1].Offset != int64(len(before)) || turns[1].Answer != tc.want {
				t.Fatalf("turns = %+v, err=%v", turns, err)
			}
		})
	}
}

func TestCodexNavigationUsesWholeMessageID(t *testing.T) {
	const question = `{"type":"response_item","payload":{"type":"message","role":"user","id":"p:1","content":"Again?"}}` + "\n"
	path := filepath.Join(t.TempDir(), "ids.jsonl")
	third := strings.Replace(question, "p:1", ":p:3", 1)
	writeFile(t, path, question+strings.Replace(question, "p:1", "p:2", 1)+third+question+third)
	ctx := context.Background()
	turns, _, err := ReadChatUserTurns(ctx, "codex", path)
	if err != nil || len(turns) != 3 || turns[0].NativeID != "p:1" || turns[1].NativeID != "p:2" || turns[2].NativeID != ":p:3" {
		t.Errorf("turns = %+v, err=%v", turns, err)
	}
	for _, forward := range []bool{false, true} {
		_, hits, err := ReadChatNavigation(ctx, "codex", path, 0, forward, "Again?", "user")
		if err != nil || len(hits) != 3 || hits[0].Offset != 0 || hits[1].ID != "p:2" || hits[1].Offset != int64(len(question)) || hits[2].ID != ":p:3" {
			t.Errorf("forward=%v hits=%+v err=%v", forward, hits, err)
		}
	}
}

func TestChatNavigationExcludesCodexCompactionOutput(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "codex-compaction-nav.jsonl")
	handoff := "## Handoff Summary\n### Next Steps\n"
	compactionSummary := handoff + "COMPACTION_NAV_HIDDEN " + strings.Repeat("x", 7900)
	visibleHandoff := handoff + "HANDOFF_NAV_VISIBLE"

	writeFile(t, path, strings.Join([]string{
		`{"type":"response_item","timestamp":"2026-12-01T11:00:00Z","payload":{"type":"message","id":"u1","role":"user","content":[{"type":"input_text","text":"Work on task"}]}}`,
		`{"type":"response_item","timestamp":"2026-12-01T11:00:01Z","metadata":{"compaction_output":true},"payload":{"type":"reasoning","id":"r1","summary":[{"type":"summary_text","text":"COMPACTION_NAV_HIDDEN reasoning"}]}}`,
		`{"type":"response_item","timestamp":"2026-12-01T11:00:02Z","metadata":{"compaction_output":true},"payload":{"type":"message","id":"cmp1","role":"assistant","content":[{"type":"output_text","text":"` + strings.ReplaceAll(compactionSummary, "\n", `\n`) + `"}]}}`,
		`{"type":"response_item","timestamp":"2026-12-01T11:00:03Z","payload":{"type":"message","id":"a1","role":"assistant","content":[{"type":"output_text","text":"Real turn answer."}]}}`,
		`{"type":"response_item","timestamp":"2026-12-01T11:00:04Z","payload":{"type":"message","id":"u2","role":"user","content":[{"type":"input_text","text":"Write a handoff document"}]}}`,
		`{"type":"response_item","timestamp":"2026-12-01T11:00:05Z","payload":{"type":"message","id":"a2","role":"assistant","content":[{"type":"output_text","text":"` + strings.ReplaceAll(visibleHandoff, "\n", `\n`) + `"}]}}`,
	}, "\n")+"\n")

	for _, forward := range []bool{false, true} {
		_, hiddenHits, err := ReadChatNavigation(ctx, "codex", path, 0, forward, "COMPACTION_NAV_HIDDEN", "")
		if err != nil || len(hiddenHits) != 0 {
			t.Fatalf("compaction_output leaked into navigation (forward=%v): %+v err=%v", forward, hiddenHits, err)
		}
		_, visibleHits, err := ReadChatNavigation(ctx, "codex", path, 0, forward, "HANDOFF_NAV_VISIBLE", "assistant")
		if err != nil || len(visibleHits) != 1 || visibleHits[0].ID != "a2" {
			t.Fatalf("negative-control handoff doc missing (forward=%v): %+v err=%v", forward, visibleHits, err)
		}
	}

	// ReadChatUserTurns must skip compaction_output when computing turn Answer.
	turns, _, err := ReadChatUserTurns(ctx, "codex", path)
	if err != nil {
		t.Fatal(err)
	}
	if len(turns) != 2 || turns[0].Answer != "Real turn answer." || !strings.Contains(turns[1].Answer, "HANDOFF_NAV_VISIBLE") {
		t.Fatalf("ReadChatUserTurns answers = %+v", turns)
	}
}

func TestCodexNavigationMixedAssistantBlocks(t *testing.T) {
	const prefix = `{"type":"response_item","payload":{"type":"message","id":"q","role":"user","content":"Check"}}` + "\n"
	const answer = `{"type":"response_item","payload":{"type":"message","id":":a:1","role":"assistant","content":[{"type":"output_text","text":"One"},{"type":"text","text":"Two"},{"type":"reasoning","text":"private"},{"type":"Text","text":"Three"},{"type":"output_text","text":""}]}}` + "\n"
	const want = "One\nTwo\nThree"
	path := filepath.Join(t.TempDir(), "answers.jsonl")
	writeFile(t, path, prefix+answer)
	ctx := t.Context()
	p := boundedPage(t, "codex", path, "", "before")
	if len(p.Items) != 2 || p.Items[1].ID != ":a:1" || p.Items[1].Text != want {
		t.Errorf("bounded dropped assistant blocks: %+v", p.Items)
	}
	for _, forward := range []bool{false, true} {
		_, hits, err := ReadChatNavigation(ctx, "codex", path, 0, forward, "Two", "assistant")
		if err != nil || len(hits) != 1 || hits[0].Text != want || hits[0].ID != ":a:1" || hits[0].Offset != int64(len(prefix)) {
			t.Errorf("navigation dropped assistant blocks: forward=%v hits=%+v err=%v", forward, hits, err)
		}
	}
	around, err := ReadChatPageAround(ctx, "codex", path, int64(len(prefix)))
	if err != nil || len(around.Records) != 2 || len(around.Records[1].Chat) != 1 || around.Records[1].Chat[0].Text != want {
		t.Errorf("around dropped assistant blocks: %+v err=%v", around.Records, err)
	}
}

func TestReadChatUserTurnsClaudeCompactionLogicalParent(t *testing.T) {
	ctx := context.Background()

	t.Run("multi-compaction mid-turn preserves final answer", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "multi-compact.jsonl")
		writeFile(t, path, strings.Join([]string{
			`{"type":"user","uuid":"u1","message":{"role":"user","content":"Fix the bug"}}`,
			`{"type":"assistant","uuid":"a1","parentUuid":"u1","message":{"role":"assistant","content":[{"type":"text","text":"Working on it"},{"type":"tool_use","id":"t1","name":"Bash","input":{"command":"go test"}}]}}`,
			`{"type":"user","uuid":"r1","parentUuid":"a1","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"ok"}]}}`,
			`{"type":"system","subtype":"compact_boundary","uuid":"cb1","parentUuid":null,"logicalParentUuid":"r1","compactMetadata":{"trigger":"auto"}}`,
			`{"type":"user","uuid":"cs1","parentUuid":"cb1","isCompactSummary":true,"message":{"role":"user","content":"Summary 1"}}`,
			`{"type":"system","subtype":"compact_boundary","uuid":"cb2","parentUuid":null,"logicalParentUuid":"cs1","compactMetadata":{"trigger":"auto"}}`,
			`{"type":"user","uuid":"cs2","parentUuid":"cb2","isCompactSummary":true,"message":{"role":"user","content":"Summary 2"}}`,
			`{"type":"assistant","uuid":"a2","parentUuid":"cs2","message":{"role":"assistant","content":[{"type":"text","text":"Final compacted answer"}]}}`,
		}, "\n")+"\n")

		turns, _, err := ReadChatUserTurns(ctx, "claude", path)
		if err != nil {
			t.Fatal(err)
		}
		if len(turns) != 1 || turns[0].NativeID != "u1" || turns[0].Answer != "Final compacted answer" {
			t.Fatalf("turns = %+v, want 1 turn with Answer=%q", turns, "Final compacted answer")
		}
	})

	t.Run("claimOrdinary falls back on logicalParentUuid with or without parentUuid", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			boundary string
		}{
			{"null parentUuid", `{"type":"system","subtype":"compact_boundary","uuid":"cb1","parentUuid":null,"logicalParentUuid":"u1"}`},
			{"omitted parentUuid", `{"type":"system","subtype":"compact_boundary","uuid":"cb1","logicalParentUuid":"u1"}`},
			{"nested prefix before type", `{"data":{},"type":"system","subtype":"compact_boundary","uuid":"cb1","parentUuid":null,"logicalParentUuid":"u1"}`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "direct-compact.jsonl")
				writeFile(t, path, strings.Join([]string{
					`{"type":"user","uuid":"u1","message":{"role":"user","content":"Summarize repo"}}`,
					tc.boundary,
					`{"type":"user","uuid":"cs1","parentUuid":"cb1","isCompactSummary":true,"message":{"role":"user","content":"Compacted"}}`,
					`{"type":"assistant","uuid":"a2","parentUuid":"cs1","message":{"role":"assistant","content":"Direct compacted answer"}}`,
				}, "\n")+"\n")

				turns, _, err := ReadChatUserTurns(ctx, "claude", path)
				if err != nil {
					t.Fatal(err)
				}
				if len(turns) != 1 || turns[0].NativeID != "u1" || turns[0].Answer != "Direct compacted answer" {
					t.Fatalf("turns = %+v, want Answer=%q", turns, "Direct compacted answer")
				}
			})
		}
	})

	t.Run("chunk-split logicalParentUuid and broken logicalParent isolation", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "chunk-split.jsonl")
		// Position the chunk boundary (size - pageChunk) directly through the middle of
		// `"logicalParentUuid"` so reverse-chunk scanning exercises the split-key path.
		const splitPrefix = `"logicalPar`
		const splitSuffix = `entUuid":"u1"}` + "\n"
		afterSplit := strings.Join([]string{
			`{"type":"user","uuid":"cs1","parentUuid":"cb1","isCompactSummary":true,"message":{"role":"user","content":"Summary 1"}}`,
			`{"type":"assistant","uuid":"a1","parentUuid":"cs1","message":{"role":"assistant","content":"First answer"}}`,
			`{"type":"user","uuid":"u2","message":{"role":"user","content":"Second turn"}}`,
			`{"type":"system","subtype":"compact_boundary","uuid":"cb2","parentUuid":null,"logicalParentUuid":"missing-ancestor"}`,
			`{"type":"user","uuid":"cs2","parentUuid":"cb2","isCompactSummary":true,"message":{"role":"user","content":"Summary 2"}}`,
			`{"type":"assistant","uuid":"a2","parentUuid":"cs2","message":{"role":"assistant","content":"Orphan compacted answer"}}`,
		}, "\n") + "\n"
		padNeed := pageChunk - len(splitSuffix) - len(afterSplit)
		if padNeed < 0 {
			t.Fatalf("unexpectedly small pageChunk: %d", pageChunk)
		}
		tailFiller := `{"type":"progress","uuid":"pad","data":"` + strings.Repeat("p", padNeed-len(`{"type":"progress","uuid":"pad","data":""}`+"\n")) + `"}` + "\n"
		body := `{"type":"user","uuid":"u1","message":{"role":"user","content":"First turn"}}` + "\n" +
			`{"type":"system","subtype":"compact_boundary","uuid":"cb1",` + splitPrefix + splitSuffix +
			tailFiller + afterSplit
		if gotTail := len(splitSuffix) + len(tailFiller) + len(afterSplit); gotTail != pageChunk {
			t.Fatalf("tail len = %d, want exact pageChunk %d", gotTail, pageChunk)
		}
		writeFile(t, path, body)

		turns, _, err := ReadChatUserTurns(ctx, "claude", path)
		if err != nil {
			t.Fatal(err)
		}
		if len(turns) != 2 || turns[0].Answer != "First answer" || turns[1].Answer != "" {
			t.Fatalf("turns = %+v, want turn[0]=%q turn[1]=%q", turns, "First answer", "")
		}
	})

	t.Run("mayHaveChatParent detects logicalParentUuid including split and escaped keys", func(t *testing.T) {
		for _, tc := range []struct {
			frag string
			want bool
		}{
			{`{"type":"system","logicalParentUuid":"r1"}`, true},
			{`{"type":"system","logicalPar`, true},
			{"{\"type\":\"system\",\"\\" + "u006cogicalParentUuid\":\"r1\"}", true},
			{`{"type":"system","uuid":"cb1"}`, false},
		} {
			if got := mayHaveChatParent([]byte(tc.frag)); got != tc.want {
				t.Errorf("mayHaveChatParent(%q) = %v, want %v", tc.frag, got, tc.want)
			}
		}
	})
}
