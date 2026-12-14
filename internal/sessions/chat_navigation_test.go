package sessions

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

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

func TestChatNavigationSmallBudgetProgressAndContinuation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.jsonl")
	first := claudeJSONL(t, claudeRecord("user", "needle", ""))
	line := claudeJSONL(t, claudeRecord("assistant", "padding", ""))
	writeFile(t, path, first+strings.Repeat(line, 80))
	budget := int64(len(line) * 9)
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
		if span.Start == 0 || at != 0 && span.End != at || span.End-span.Start < budget || span.End-span.Start > budget+int64(len(line)) {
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
