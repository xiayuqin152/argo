package sessions

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
)

func boundedIdentity() model.TerminalAgentIdentity {
	return model.TerminalAgentIdentity{Engine: "claude", Run: "test-run", Session: "native-session"}
}

func boundedPage(t *testing.T, engine, path, cursor, direction string) BoundedChatPage {
	t.Helper()
	identity := boundedIdentity()
	identity.Engine = engine
	p, err := ReadBoundedChatPage(context.Background(), engine, path, cursor, direction, identity)
	if err != nil {
		t.Fatal(err)
	}
	var wire bytes.Buffer
	if err := json.NewEncoder(&wire).Encode(p); err != nil {
		t.Fatal(err)
	}
	if wire.Len() > 1<<20 || !json.Valid(wire.Bytes()) || !p.Bounded || p.ByteLimit != 1<<20 {
		t.Fatalf("wire bound/marker: bytes=%d bounded=%v limit=%d", wire.Len(), p.Bounded, p.ByteLimit)
	}
	return p
}

func walkBounded(t *testing.T, engine, path string, forward bool) ([]BoundedChatItem, int) {
	t.Helper()
	cursor, direction := "", "before"
	if forward {
		cursor, direction = "0:0", "after"
	}
	var all []BoundedChatItem
	seen := map[string]bool{}
	for pages := 1; pages <= 1000; pages++ {
		p := boundedPage(t, engine, path, cursor, direction)
		if forward && p.Start != cursor || !forward && cursor != "" && p.End != cursor {
			t.Fatalf("disconnected span: cursor=%s span=%s/%s", cursor, p.Start, p.End)
		}
		for _, item := range p.Items {
			if seen[item.Cursor] {
				t.Fatalf("duplicate block %s", item.Cursor)
			}
			seen[item.Cursor] = true
		}
		if forward {
			all = append(all, p.Items...)
		} else {
			all = append(p.Items, all...)
		}
		if forward && !p.Newer || !forward && !p.Older {
			return all, pages
		}
		next := p.Start
		if forward {
			next = p.End
		}
		if next == cursor {
			t.Fatalf("page did not advance: %s", cursor)
		}
		cursor = next
	}
	t.Fatal("pagination did not terminate")
	return nil, 0
}

func TestClaudeChildReceiptRequiresOneResult(t *testing.T) {
	path := filepath.Join(t.TempDir(), "native.jsonl")
	const receipt = `{"agentId":"child-1","status":"async_launched"}`
	const result = `{"type":"tool_result","tool_use_id":"call-1","content":"started"}`
	for _, tc := range []struct {
		blocks, wantID string
		wantStatus     model.Status
	}{
		{result, "child-1", model.Active},
		{result + "," + strings.Replace(result, "call-1", "call-2", 1), "", ""},
		{`{"type":"text","text":"child-1"}`, "", ""},
	} {
		line := fmt.Sprintf(`{"type":"user","message":{"content":[%s]},"toolUseResult":%s}`, tc.blocks, receipt)
		var record map[string]any
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(line+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		direct := providers.ChatRecord("claude", record)
		items, _ := walkBounded(t, "claude", path, true)
		if len(items) == 0 || len(direct) != len(items) {
			t.Fatalf("rows %d vs %d", len(direct), len(items))
		}
		for i, item := range items {
			for _, it := range []providers.ChatItem{direct[i], item.ChatItem} {
				if it.ChildID != tc.wantID || it.ChildStatus != tc.wantStatus {
					t.Fatalf("incorrect dispatch receipt for %s: %+v", tc.blocks, it)
				}
			}
		}
	}
}

func TestBoundedChatClaudeEditReceipts(t *testing.T) {
	path := filepath.Join(t.TempDir(), "edits.jsonl")
	call := func(id string) any {
		return claudeBlocks("assistant", id, map[string]any{"type": "tool_use", "id": id, "name": "Write",
			"input": map[string]any{"file_path": "x", "content": "proposed\n"}})
	}
	block := func(id string) any {
		return map[string]any{"type": "tool_result", "tool_use_id": id, "content": "done"}
	}
	applied := claudeBlocks("user", "applied", block("new"))
	applied["tool_use_result"] = map[string]any{"filePath": "x", "type": "update", "structuredPatch": []any{
		map[string]any{"oldStart": 9, "oldLines": 1, "newStart": 9, "newLines": 1, "lines": []any{"-before", "+after"}},
	}}
	ambiguous := claudeBlocks("user", "mixed", block("a"), block("b"))
	ambiguous["toolUseResult"] = applied["tool_use_result"]
	writeFile(t, path, claudeJSONL(t, call("old"), claudeBlocks("user", "legacy", block("old")), call("new"), applied, ambiguous))
	const want = "--- a/x\n+++ b/x\n@@ -9,1 +9,1 @@\n-before\n+after\n"
	legacy, err := ReadChatPageAfter(t.Context(), "claude", path, 0)
	if err != nil || len(legacy.Records) != 5 || len(legacy.Records[3].Chat) != 1 || legacy.Records[3].Chat[0].Diff != want {
		t.Fatalf("legacy record projection: %+v, %v", legacy.Records, err)
	}
	for _, forward := range []bool{false, true} {
		items, pages := walkBounded(t, "claude", path, forward)
		if pages != 1 || len(items) != 6 || !strings.Contains(items[0].Text, "proposed") || !strings.Contains(items[0].Diff, "+proposed") ||
			items[1].Diff != "" || items[2].Text != items[0].Text || items[3].Call != "new" || items[3].Diff != want ||
			items[4].Diff != "" || items[5].Diff != "" {
			t.Fatalf("forward=%v: %+v", forward, items)
		}
	}
}

func TestBoundedChatLargeUserHistoryAndTail(t *testing.T) {
	path := filepath.Join(t.TempDir(), "native.jsonl")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	encoder := json.NewEncoder(f)
	text := strings.Repeat("u", 256<<10)
	for i := range 70 {
		if err := encoder.Encode(map[string]any{"type": "user", "uuid": fmt.Sprintf("u-%02d", i), "message": map[string]any{"content": text}}); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	for _, forward := range []bool{false, true} {
		items, pages := walkBounded(t, "claude", path, forward)
		if pages < 2 || len(items) != 70 {
			t.Fatalf("history forward=%v: %d blocks in %d pages", forward, len(items), pages)
		}
		for i, item := range items {
			if item.ID != fmt.Sprintf("u-%02d", i) || item.Role != "user" || !item.Truncated || !slices.Contains(item.TruncatedFields, "text") || !strings.HasPrefix(text, strings.TrimSuffix(item.Text, "…")) {
				t.Fatalf("block %d: id=%s role=%s truncated=%v fields=%v", i, item.ID, item.Role, item.Truncated, item.TruncatedFields)
			}
		}
	}
	tail := boundedPage(t, "claude", path, "", "before")
	poll := boundedPage(t, "claude", path, tail.End, "after")
	if len(poll.Items) != 0 || poll.Start != poll.End || poll.Newer {
		t.Fatalf("complete tail poll: %+v", poll)
	}
	appendFile(t, path, `{"type":"user","uuid":"appended","message":{"content":"new tail"}}`+"\n")
	poll = boundedPage(t, "claude", path, tail.End, "after")
	if len(poll.Items) != 1 || poll.Items[0].ID != "appended" || poll.Newer {
		t.Fatalf("appended tail was not reachable: %+v", poll)
	}
}

func TestBoundedChatSingle901BlockRecordBothDirections(t *testing.T) {
	for _, prefix := range []string{"", "\n{\"type\":\"progress\"}\n"} {
		path := filepath.Join(t.TempDir(), "native.jsonl")
		blocks := make([]any, 901)
		for i := range blocks {
			blocks[i] = map[string]any{"type": "text", "text": fmt.Sprintf("Block%03d", i)}
		}
		record := claudeBlocks("assistant", "2026-11-15T00:00:00Z", blocks...)
		record["uuid"] = "multi"
		writeFile(t, path, prefix+claudeJSONL(t, record)+"\n")
		for _, forward := range []bool{false, true} {
			items, pages := walkBounded(t, "claude", path, forward)
			if len(items) != 901 || pages < 4 {
				t.Fatalf("901-block record: forward=%v blocks=%d pages=%d", forward, len(items), pages)
			}
			for i, item := range items {
				if item.Text != fmt.Sprintf("Block%03d", i) || item.ID != fmt.Sprintf("multi:%d", i) || item.Cursor != fmt.Sprintf("%d:%d", len(prefix), i) || item.Offset != int64(len(prefix)) || item.Truncated {
					t.Fatalf("block %d lost/changed: %+v", i, item)
				}
			}
		}
		at := fmt.Sprintf("%d:450", len(prefix))
		around := boundedPage(t, "claude", path, at, "around")
		if around.Items[0].ID != "multi:450" || around.Start != at {
			t.Fatalf("around block: %+v", around)
		}
		before := boundedPage(t, "claude", path, at, "before")
		if before.Items[len(before.Items)-1].ID != "multi:449" || before.End != at {
			t.Fatalf("exclusive before block: %+v", before)
		}
	}
}

func TestBoundedChatOversizedRecordAndToolMetadata(t *testing.T) {
	path := filepath.Join(t.TempDir(), "claude.jsonl")
	// This record exceeds the legacy 8 MiB limit and must still yield its block.
	huge := claudeBlocks("user", "2026-11-15T00:00:00Z", map[string]any{"type": "text", "text": strings.Repeat("x", maxRecord+1024)}, map[string]any{"type": "text", "text": "reachable after huge text"})
	large := strings.Repeat("m", 70<<10)
	tool := claudeBlocks("assistant", large, map[string]any{"type": "tool_use", "id": large, "name": large, "input": map[string]any{"value": strings.Repeat("<&界", 30<<10)}})
	tool["uuid"], tool["cwd"] = large, "/"+large
	result := claudeBlocks("user", "2026-11-15T00:00:01Z", map[string]any{"type": "tool_result", "tool_use_id": "call", "content": strings.Repeat("o", 1<<20), "is_error": true}, map[string]any{"type": "text", "text": "reachable after huge result"})
	writeFile(t, path, claudeJSONL(t, huge, tool, result))
	for _, forward := range []bool{false, true} {
		items, _ := walkBounded(t, "claude", path, forward)
		if len(items) != 5 || !items[0].Truncated || items[1].Text != "reachable after huge text" || !items[3].Truncated || !items[3].Failed || items[4].Text != "reachable after huge result" {
			t.Fatalf("oversized blocks skipped/lost: forward=%v count=%d", forward, len(items))
		}
		for _, name := range []string{"id", "name", "call", "at", "cwd", "text"} {
			if !slices.Contains(items[2].TruncatedFields, name) {
				t.Fatalf("unmarked large metadata %s: %v", name, items[2].TruncatedFields)
			}
		}
	}
	path = filepath.Join(t.TempDir(), "codex.jsonl")
	content := strings.Repeat("界<&>\u2028\u2029\"", 20<<10)
	writeFile(t, path, claudeJSONL(t,
		map[string]any{"type": "response_item", "payload": map[string]any{"type": "custom_tool_call", "id": "patch", "name": "apply_patch", "call_id": "c", "input": content}},
		map[string]any{"type": "response_item", "payload": map[string]any{"type": "custom_tool_call_output", "id": "out", "call_id": "c", "output": map[string]any{"output": content, "metadata": map[string]any{"exit_code": 17}}}},
		map[string]any{"type": "response_item", "payload": map[string]any{"type": "message", "id": "next", "role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": "next block"}}}},
	))
	items, _ := walkBounded(t, "codex", path, true)
	if len(items) != 3 || !slices.Contains(items[0].TruncatedFields, "text") || !slices.Contains(items[0].TruncatedFields, "diff") || !slices.Contains(items[1].TruncatedFields, "output") || !items[1].Failed || items[1].Exit == nil || *items[1].Exit != 17 || items[2].Text != "next block" {
		t.Fatalf("tool semantics/continuation lost: count=%d", len(items))
	}
}

func TestBoundedChatToolFieldTruncation(t *testing.T) {
	// The reader masks a long hex run before clipping. The preview then
	// fits the byte cap, but the affected fields must still be reported.
	long := strings.Repeat("a", 65537)
	path := filepath.Join(t.TempDir(), "fields.jsonl")
	writeFile(t, path, claudeJSONL(t,
		map[string]any{"type": "response_item", "payload": map[string]any{"type": "custom_tool_call", "name": "apply_patch", "input": "+ " + long + "\n"}},
		map[string]any{"type": "response_item", "payload": map[string]any{"type": "function_call_output", "output": map[string]any{"output": long, "exit_code": 3}}},
	))
	items := boundedPage(t, "codex", path, "", "before").Items
	if len(items) != 2 || items[0].Text != "+ ***\n" || items[0].Diff != items[0].Text || !items[0].Truncated ||
		!slices.Equal(items[0].TruncatedFields, []string{"text", "diff"}) || !items[1].Failed || items[1].Output != "***" ||
		!slices.Equal(items[1].TruncatedFields, []string{"output"}) {
		t.Fatal("lost field truncation or tool failure")
	}
	result := claudeBlocks("user", "edit", map[string]any{"type": "tool_result", "tool_use_id": "c", "content": "ok"})
	result["toolUseResult"] = map[string]any{"filePath": "x", "structuredPatch": []any{
		map[string]any{"oldStart": 1, "oldLines": 1, "newStart": 1, "newLines": 1, "lines": []any{"-old", "+ " + long}},
	}}
	writeFile(t, path, claudeJSONL(t, result))
	items = boundedPage(t, "claude", path, "", "before").Items
	if len(items) != 1 || items[0].Text != "ok" || !strings.HasSuffix(items[0].Diff, "+ ***\n") ||
		!items[0].Truncated || !slices.Equal(items[0].TruncatedFields, []string{"diff"}) {
		t.Fatal("expected only the applied diff to be shortened")
	}
}

func TestBoundedChatJSONEscapingAndMaskBeforeCut(t *testing.T) {
	path := filepath.Join(t.TempDir(), "unicode.jsonl")
	text := strings.Repeat("界<&>\u2028\u2029\"", 5000)
	var data strings.Builder
	for i := range 35 {
		data.WriteString(claudeJSONL(t, claudeRecord("user", text, fmt.Sprint(i))))
	}
	writeFile(t, path, data.String())
	for _, forward := range []bool{false, true} {
		items, pages := walkBounded(t, "claude", path, forward)
		if len(items) != 35 || pages < 2 {
			t.Fatalf("Unicode pages: %d blocks in %d pages", len(items), pages)
		}
		for _, item := range items {
			encoded, _ := json.Marshal(item.Text)
			if len(encoded) > 64<<10 || !utf8.ValidString(item.Text) || !strings.HasPrefix(text, strings.TrimSuffix(item.Text, "…")) || !item.Truncated || !bytes.Contains(encoded, []byte(`\u003c`)) {
				t.Fatalf("Unicode/HTML byte accounting: bytes=%d truncated=%v", len(encoded), item.Truncated)
			}
		}
	}
	secret := "sk-abcdefghijkLMNOPQRST0123456789"
	text = strings.Repeat("z", (64<<10)-12) + " " + secret + strings.Repeat(" ", 100)
	writeFile(t, path, claudeJSONL(t, claudeRecord("user", text, "masked")))
	p := boundedPage(t, "claude", path, "0:0", "after")
	if len(p.Items) != 1 || !p.Items[0].Truncated || strings.Contains(p.Items[0].Text, "sk-") {
		t.Fatal("new byte cut exposed a credential prefix")
	}
}

func TestBoundedChatEmptyScanPagesAndPartialTail(t *testing.T) {
	path := filepath.Join(t.TempDir(), "empty.jsonl")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	// Real 64 MiB scan boundaries, without allocating giant padding strings or
	// decoding irrelevant native progress records. Both directions must advance.
	chunk := strings.Repeat("p", 1<<20)
	padding := func() {
		t.Helper()
		if _, err := f.WriteString(`{"type":"progress","padding":"`); err != nil {
			t.Fatal(err)
		}
		for range 64 {
			if _, err := f.WriteString(chunk); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := f.WriteString("\"}\n\n"); err != nil {
			t.Fatal(err)
		}
	}
	padding()
	if _, err := f.WriteString(claudeJSONL(t, claudeRecord("user", "middle", "middle"))); err != nil {
		t.Fatal(err)
	}
	padding()
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	p := boundedPage(t, "claude", path, "0:0", "after")
	if len(p.Items) != 0 || !p.Newer || p.End == "0:0" || p.Skipped != 0 {
		t.Fatalf("empty forward page didn't advance: %+v", p)
	}
	p = boundedPage(t, "claude", path, p.End, "after")
	if len(p.Items) != 1 || p.Items[0].Text != "middle" {
		t.Fatal("middle block unreachable after empty forward page")
	}
	p = boundedPage(t, "claude", path, "", "before")
	if len(p.Items) != 0 || !p.Older || p.Start == p.End || p.Skipped != 0 {
		t.Fatalf("empty backward page didn't advance: %+v", p)
	}
	p = boundedPage(t, "claude", path, p.Start, "before")
	if len(p.Items) != 1 || p.Items[0].Text != "middle" {
		t.Fatal("middle block unreachable after empty backward page")
	}
	path = filepath.Join(t.TempDir(), "partial.jsonl")
	writeFile(t, path, "\n{\"type\":\"progress\"}\n")
	p = boundedPage(t, "claude", path, "0:0", "after")
	end := p.End
	appendFile(t, path, `{"type":"user","uuid":"partial","message":{"content":"completed later"}}`)
	p = boundedPage(t, "claude", path, end, "after")
	if p.End != end || len(p.Items) != 0 {
		t.Fatal("incomplete JSONL line was consumed")
	}
	appendFile(t, path, "\n")
	p = boundedPage(t, "claude", path, end, "after")
	if len(p.Items) != 1 || p.Items[0].ID != "partial" || p.End == end {
		t.Fatal("completed trailing line was lost")
	}
}

func TestBoundedChatInvalidCursorsAndCancellation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "native.jsonl")
	line := claudeJSONL(t, claudeBlocks("assistant", "now", map[string]any{"type": "text", "text": "a"}, map[string]any{"type": "text", "text": "b"}))
	writeFile(t, path, line+`{"type":"user"`)
	for _, raw := range []string{"0", "-1:0", "0:-1", "+0:0", "0:1:2", "0:x", "1:0", "0:2", fmt.Sprintf("%d:1", len(line)), fmt.Sprintf("%d:0", len(line)+1), "9223372036854775808:0", "0:9999999999999999999999"} {
		_, err := ReadBoundedChatPage(context.Background(), "claude", path, raw, "after", boundedIdentity())
		if !errors.Is(err, ErrBadCursor) {
			t.Fatalf("invalid cursor %q: %v", raw, err)
		}
	}
	p := boundedPage(t, "claude", path, "0:0", "before")
	if len(p.Items) != 0 || p.Older || p.Start != "0:0" || p.End != "0:0" {
		t.Fatalf("before BOF opened tail: %+v", p)
	}
	p = boundedPage(t, "claude", path, fmt.Sprintf("%d:0", len(line)), "around")
	if len(p.Items) != 2 {
		t.Fatal("around EOF did not open tail")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := ReadBoundedChatPage(ctx, "claude", path, "0:0", "after", boundedIdentity()); !errors.Is(err, context.Canceled) {
		t.Fatal("cancelled read continued", err)
	}
}

func TestBoundedChatIdentityEnvelopeAndEmptyCursorGrowth(t *testing.T) {
	path := filepath.Join(t.TempDir(), "native.jsonl")
	line := claudeJSONL(t, claudeRecord("user", "visible", "now"))
	writeFile(t, path, line)
	p := boundedPage(t, "claude", path, "0:0", "after")
	var wire bytes.Buffer
	if err := json.NewEncoder(&wire).Encode(p); err != nil {
		t.Fatal(err)
	}
	identity := boundedIdentity()
	padding := `{"type":"progress","padding":"` + strings.Repeat("p", 4000) + "\"}\n"
	// Fill the exact observed wire boundary after size grows, accounting for
	// the change from newer:false to newer:true (one byte). Advancing end over
	// the empty record would then overflow an otherwise valid full page.
	digits := len(fmt.Sprint(len(line)+len(padding))) - len(fmt.Sprint(len(line)))
	identity.Session = strings.Repeat("s", (1<<20)-wire.Len()+len(identity.Session)-digits+1)
	appendFile(t, path, padding)
	p, err := ReadBoundedChatPage(context.Background(), "claude", path, "0:0", "after", identity)
	if err != nil || len(p.Items) != 1 || p.Items[0].Text != "visible" || !p.Newer || p.End != fmt.Sprintf("%d:0", len(line)) {
		t.Fatalf("empty span overran full envelope: items=%d end=%s newer=%v err=%v", len(p.Items), p.End, p.Newer, err)
	}
	wire.Reset()
	if err := json.NewEncoder(&wire).Encode(p); err != nil || wire.Len() > 1<<20 {
		t.Fatalf("identity/cursor bytes not counted: %d %v", wire.Len(), err)
	}
	p, err = ReadBoundedChatPage(context.Background(), "claude", path, p.End, "after", identity)
	if err != nil || len(p.Items) != 0 || p.Newer || p.Start == p.End {
		t.Fatalf("empty record unreachable at full envelope: err=%v", err)
	}
	identity.Session = strings.Repeat("s", 1<<20)
	if _, err := ReadBoundedChatPage(context.Background(), "claude", path, "0:0", "after", identity); err == nil {
		t.Fatal("oversized native-session identity was silently shortened or emitted")
	}
	writeFile(t, path, claudeJSONL(t, claudeRecord("user", strings.Repeat("u", 70<<10), "now")))
	identity.Session = strings.Repeat("s", 1000000)
	p, err = ReadBoundedChatPage(context.Background(), "claude", path, "0:0", "after", identity)
	if err != nil || len(p.Items) != 1 || !p.Items[0].Truncated || len(p.Items[0].Text) >= 48<<10 {
		t.Fatalf("first block did not fit large identity envelope: %v", err)
	}
}

func TestBoundedChatLargeSharedMetadataManyBlocks(t *testing.T) {
	const count = 10000
	path := filepath.Join(t.TempDir(), "shared.jsonl")
	blocks := make([]any, count)
	for i := range blocks {
		blocks[i] = map[string]any{"type": "text", "text": "x"}
	}
	record := map[string]any{"type": "assistant", "uuid": strings.Repeat("i", 1<<20), "message": map[string]any{"content": blocks}}
	line := claudeJSONL(t, record)
	writeFile(t, path, line)
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	first := boundedPage(t, "claude", path, "0:0", "after")
	runtime.ReadMemStats(&after)
	allocated := after.TotalAlloc - before.TotalAlloc
	// Only run the fixed projection. This conservative allocation allowance
	// includes decoding, shared-field masking and the actual encoded page;
	// the old 10+ GiB expansion is never deliberately executed as a negative.
	if allocated > 128<<20 || len(first.Items) != 300 {
		t.Fatalf("shared metadata expanded outside the page: allocated=%d items=%d", allocated, len(first.Items))
	}
	t.Logf("source=%d bytes, blocks=%d, first-page allocated=%d bytes, items=%d", len(line), count, allocated, len(first.Items))
	for _, forward := range []bool{false, true} {
		cursor, direction, expected := "", "before", count
		if forward {
			cursor, direction, expected = "0:0", "after", 0
		}
		for pages := 1; ; pages++ {
			p := boundedPage(t, "claude", path, cursor, direction)
			for step := range p.Items {
				i := step
				if !forward {
					i = len(p.Items) - step - 1
					expected--
				}
				item := p.Items[i]
				if item.Cursor != "0:"+strconv.Itoa(expected) || item.Text != "x" || item.Offset != 0 || !item.Truncated || !slices.Contains(item.TruncatedFields, "id") {
					t.Fatalf("lost/repeated/unmarked shared block: forward=%v expected=%d cursor=%s fields=%v", forward, expected, item.Cursor, item.TruncatedFields)
				}
				if forward {
					expected++
				}
			}
			if forward && !p.Newer || !forward && !p.Older {
				if forward && expected != count || !forward && expected != 0 || pages < 2 {
					t.Fatalf("shared record incomplete: forward=%v expected=%d pages=%d", forward, expected, pages)
				}
				break
			}
			next := p.Start
			if forward {
				next = p.End
			}
			if next == cursor || pages > count/100 {
				t.Fatal("shared record page failed to advance")
			}
			cursor = next
		}
	}
}

func TestBoundedChatProjectionMatchesLegacyFilteredBlocks(t *testing.T) {
	path := filepath.Join(t.TempDir(), "filters.jsonl")
	writeFile(t, path, claudeJSONL(t,
		claudeBlocks("assistant", "2026-11-15T00:00:00Z",
			map[string]any{"type": "text", "text": ""}, map[string]any{"type": "text", "text": "visible"},
			map[string]any{"type": "image"}, map[string]any{"type": "thinking", "thinking": "check"},
			map[string]any{"type": "thinking", "thinking": ""},
			map[string]any{"type": "tool_use", "name": "Write", "id": "call", "input": map[string]any{"file_path": "/work/a", "content": "one\ntwo\n"}},
			map[string]any{"type": "tool_result", "tool_use_id": "call", "content": "", "is_error": true}),
		claudeBlocks("user", "2026-11-15T00:00:01Z", map[string]any{"type": "text", "text": "# AGENTS.md\ninstructions"}, map[string]any{"type": "text", "text": "real user"}),
		map[string]any{"type": "assistant", "isSidechain": true, "uuid": "hidden", "message": map[string]any{"content": []any{map[string]any{"type": "text", "text": "sidechain"}}}},
		map[string]any{"type": "assistant", "isMeta": true, "message": map[string]any{"content": []any{map[string]any{"type": "text", "text": "meta"}}}},
		map[string]any{"type": "assistant", "message": map[string]any{"content": []any{map[string]any{"type": "text", "text": "fallback ID"}}}},
		claudeRecord("assistant", "string content", "2026-11-15T00:00:02Z"),
	))
	legacy, err := ReadChatPageAfter(context.Background(), "claude", path, 0)
	if err != nil {
		t.Fatal(err)
	}
	var want []providers.ChatItem
	for _, record := range legacy.Records {
		want = append(want, record.Chat...)
	}
	if len(want) < 5 {
		t.Fatal("fixture did not exercise projected native blocks")
	}
	wireWant, _ := json.Marshal(want)
	for _, forward := range []bool{false, true} {
		items, _ := walkBounded(t, "claude", path, forward)
		got := make([]providers.ChatItem, len(items))
		for i, item := range items {
			if item.Truncated {
				t.Fatal("short native block unexpectedly truncated")
			}
			got[i] = item.ChatItem
		}
		wireGot, _ := json.Marshal(got)
		if !bytes.Equal(wireGot, wireWant) {
			t.Fatalf("lazy projection changed legacy filtering/native IDs: forward=%v\ngot %s\nwant %s", forward, wireGot, wireWant)
		}
	}
}

func TestBoundedChatSharedProjectionCancellation(t *testing.T) {
	block := map[string]any{"type": "text", "text": "x"}
	blocks := make([]any, 1000000)
	for i := range blocks {
		blocks[i] = block
	}
	// The native array already exists, so cancellation here exercises the
	// block-indexing stage rather than the JSON reader's existing ctx checks.
	record := map[string]any{"type": "assistant", "uuid": strings.Repeat("i", 1<<20), "message": map[string]any{"content": blocks}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	timer := time.AfterFunc(time.Millisecond, cancel)
	defer timer.Stop()
	started := time.Now()
	if _, err := newBoundedChatRecord(ctx, "claude", record); !errors.Is(err, context.Canceled) {
		t.Fatalf("shared projection ignored cancellation: %v", err)
	}
	if elapsed := time.Since(started); elapsed > 3*time.Second {
		t.Fatalf("shared projection cancellation took %s", elapsed)
	}
}

func TestBoundedChatIdlePollAvoidsChunkAllocation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "idle.jsonl")
	writeFile(t, path, claudeJSONL(t,
		claudeRecord("user", "hello", "2026-11-15T00:00:00Z"),
		claudeRecord("assistant", "world", "2026-11-15T00:00:01Z"),
	))
	tail := boundedPage(t, "claude", path, "", "before")
	id := boundedIdentity()
	// Warm up any one-time initialization.
	if _, err := ReadBoundedChatPage(context.Background(), "claude", path, tail.End, "after", id); err != nil {
		t.Fatal(err)
	}
	const iters = 20
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for range iters {
		p, err := ReadBoundedChatPage(context.Background(), "claude", path, tail.End, "after", id)
		if err != nil {
			t.Fatal(err)
		}
		if len(p.Items) != 0 || p.Newer || p.Start != tail.End || p.End != tail.End {
			t.Fatalf("idle poll unexpected page: %+v", p)
		}
	}
	runtime.ReadMemStats(&after)
	bytesPerPoll := (after.TotalAlloc - before.TotalAlloc) / iters
	// Idle EOF poll must not allocate the 256 KiB open/reader chunk buffers.
	if bytesPerPoll >= 64<<10 {
		t.Fatalf("idle poll allocated %d bytes/op, want < 64 KiB", bytesPerPoll)
	}
}

func TestBoundedChatChunkBoundaryMultiChunkAndTrailingGarbage(t *testing.T) {
	path := filepath.Join(t.TempDir(), "chunks.jsonl")
	// Pad first record so it ends at the exact pageChunk boundary.
	rec1Prefix := `{"type":"user","uuid":"exact-chunk","timestamp":"2026-11-15T00:00:00Z","message":{"role":"user","content":"`
	rec1Suffix := "\"}}" + "\n"
	padLen := pageChunk - len(rec1Prefix) - len(rec1Suffix)
	if padLen <= 0 {
		t.Fatalf("unexpected padLen %d", padLen)
	}
	rec1 := rec1Prefix + strings.Repeat("a", padLen) + rec1Suffix
	if len(rec1) != pageChunk {
		t.Fatalf("rec1 len = %d, want %d", len(rec1), pageChunk)
	}
	// Multi-chunk valid record (> pageChunk).
	rec2 := claudeJSONL(t, claudeRecord("assistant", strings.Repeat("b", pageChunk+1024), "2026-11-15T00:00:01Z"))
	// Small valid record + small malformed lines (in-buffer json.Unmarshal path).
	rec3 := claudeJSONL(t, claudeRecord("user", "small-valid", "2026-11-15T00:00:02Z"))
	badSmall := strings.Join([]string{
		`{"type":"user","uuid":"bad1","message":{"content":"x"}} trailing`,
		`{"type":"user","uuid":"bad2","message":{"content":"x"}}{"type":"user"}`,
		`   `,
		`[1,2,3]`,
		`null`,
	}, "\n") + "\n"
	// Oversized malformed line with trailing garbage (streaming r.br decoder path).
	badLarge := `{"type":"user","uuid":"bad-large","message":{"content":"` + strings.Repeat("c", pageChunk+512) + `"}} extra` + "\n"
	rec4 := claudeJSONL(t, claudeRecord("assistant", "final-valid", "2026-11-15T00:00:03Z"))

	writeFile(t, path, rec1+rec2+rec3+badSmall+badLarge+rec4)

	wantIDs := []string{"exact-chunk", "uuid-assistant-2026-11-15T000001Z", "uuid-user-2026-11-15T000002Z", "uuid-assistant-2026-11-15T000003Z"}
	for _, forward := range []bool{false, true} {
		items, _ := walkBounded(t, "claude", path, forward)
		gotIDs := make([]string, len(items))
		for i, it := range items {
			gotIDs[i] = it.ID
		}
		if !slices.Equal(gotIDs, wantIDs) {
			t.Fatalf("forward=%v ids=%v, want %v", forward, gotIDs, wantIDs)
		}
	}
}

func TestBoundedChatEncodedSizeExactParityAndZeroIterIdentity(t *testing.T) {
	path := filepath.Join(t.TempDir(), "parity.jsonl")
	writeFile(t, path, claudeJSONL(t,
		claudeRecord("user", "first <tag> & \"quote\"", "2026-11-15T00:00:00Z"),
		claudeRecord("assistant", "second [ref](/tmp/example.txt)", "2026-11-15T00:00:01Z"),
		claudeRecord("user", strings.Repeat("界", 500), "2026-11-15T00:00:02Z"),
	))
	identity := model.TerminalAgentIdentity{
		Engine:  "claude",
		Run:     "run<&>1",
		Session: "sess<>\"&",
		Start:   "2026-11-15",
	}

	// Verify encodedSize matches len(json.Marshal(p))+1 identically across cursor/bool transitions.
	for _, tc := range []struct {
		cursor, dir string
	}{
		{"0:0", "after"},
		{"", "before"},
		{"0:0", "before"},
	} {
		p, err := ReadBoundedChatPage(context.Background(), "claude", path, tc.cursor, tc.dir, identity)
		if err != nil {
			t.Fatalf("cursor=%q dir=%q: %v", tc.cursor, tc.dir, err)
		}
		if p.Items == nil {
			t.Fatalf("cursor=%q dir=%q: Items is nil, want non-nil slice", tc.cursor, tc.dir)
		}
		base := p
		base.Items = []BoundedChatItem{}
		baseWire, err := json.Marshal(base)
		if err != nil {
			t.Fatal(err)
		}
		baseEnv := len(baseWire) + 1 - len(base.Start) - len(base.End) - boolJSONBytes(base.Older) - boolJSONBytes(base.Newer)
		itemBytes := 0
		for _, it := range p.Items {
			b, err := json.Marshal(it)
			if err != nil {
				t.Fatal(err)
			}
			itemBytes += len(b)
		}
		gotSize := p.encodedSize(baseEnv, itemBytes, len(p.Items))
		fullWire, err := json.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		wantSize := len(fullWire) + 1
		if gotSize != wantSize {
			t.Fatalf("cursor=%q dir=%q: encodedSize=%d, want %d", tc.cursor, tc.dir, gotSize, wantSize)
		}
	}

	// Oversized identity on 0-iteration reads (before=0:0 and after=EOF) must fail with errChatIdentityTooLarge.
	tail := boundedPage(t, "claude", path, "", "before")
	oversized := boundedIdentity()
	oversized.Session = strings.Repeat("s", BoundedChatBytes)
	for _, tc := range []struct{ cursor, dir string }{
		{"0:0", "before"},
		{tail.End, "after"},
	} {
		if _, err := ReadBoundedChatPage(context.Background(), "claude", path, tc.cursor, tc.dir, oversized); !errors.Is(err, errChatIdentityTooLarge) {
			t.Fatalf("0-iter oversized (%s %s): err=%v, want errChatIdentityTooLarge", tc.dir, tc.cursor, err)
		}
	}

	// Unmarshalable time.Time in Identity must still propagate on 0-iteration reads.
	badTime := boundedIdentity()
	badTime.Started = time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC)
	if _, err := ReadBoundedChatPage(context.Background(), "claude", path, tail.End, "after", badTime); err == nil {
		t.Fatal("0-iter unmarshalable Identity.Started succeeded, want error")
	}

	// boundedChatItem edge cases: cap==8 with minimal markdown link [](/a) + invalid UTF-8,
	// and unconditional FileRefs clearing on non-message / span-less items.
	mdText := "[](/a)"
	mdItem := BoundedChatItem{
		ChatItem:         providers.ChatItem{Type: "message", Role: "user", Text: mdText},
		referenceSources: chatFileReferenceSources(mdText),
	}
	cutMD := boundedChatItem(mdItem, chatCursor{0, 0}, 8)
	textWire, _ := json.Marshal(cutMD.Text)
	if len(textWire) > 8 || len(cutMD.FileRefs) != 0 || !cutMD.Truncated {
		t.Fatalf("cap=8 markdown link: text=%q bytes=%d refs=%v truncated=%v", cutMD.Text, len(textWire), cutMD.FileRefs, cutMD.Truncated)
	}

	invalidText := "hi\xff[](/a)"
	invalidItem := BoundedChatItem{
		ChatItem:         providers.ChatItem{Type: "message", Role: "user", Text: invalidText},
		referenceSources: chatFileReferenceSources(invalidText),
	}
	cutInv := boundedChatItem(invalidItem, chatCursor{0, 0}, 16)
	invTextWire, _ := json.Marshal(cutInv.Text)
	invRefBytes := 0
	if len(cutInv.FileRefs) > 0 {
		rb, _ := json.Marshal(cutInv.FileRefs)
		invRefBytes = len(`,"fileRefs":`) + len(rb)
	}
	if len(invTextWire)+invRefBytes > 16 {
		t.Fatalf("invalid UTF-8 item exceeded cap 16: textBytes=%d refBytes=%d", len(invTextWire), invRefBytes)
	}

	staleTool := BoundedChatItem{
		ChatItem: providers.ChatItem{Type: "tool", Text: "run"},
		FileRefs: []ChatFileReference{{Path: "/stale", Name: "stale", Origin: "text-reference"}},
	}
	if cleaned := boundedChatItem(staleTool, chatCursor{0, 0}, 64); cleaned.FileRefs != nil {
		t.Fatalf("stale FileRefs not cleared on tool item: %+v", cleaned.FileRefs)
	}
	staleMsg := BoundedChatItem{
		ChatItem:         providers.ChatItem{Type: "message", Role: "user", Text: "no refs"},
		FileRefs:         []ChatFileReference{{Path: "/stale", Name: "stale", Origin: "text-reference"}},
		referenceSources: chatFileReferenceSources("no refs"),
	}
	if cleaned := boundedChatItem(staleMsg, chatCursor{0, 0}, 64); cleaned.FileRefs != nil {
		t.Fatalf("stale FileRefs not cleared on span-less message item: %+v", cleaned.FileRefs)
	}
}

func TestBoundedChatUserNoticePreservesValidJSON(t *testing.T) {
	// 1. 3600x CJK user notice truncated under a bounded cap stays valid JSON <= cap.
	cjkMsg := strings.Repeat("通", 3600)
	cjkArgs, err := json.Marshal(map[string]any{"message": cjkMsg, "delivery": "async"})
	if err != nil {
		t.Fatal(err)
	}
	rawCJK := BoundedChatItem{
		ChatItem: providers.ChatItem{
			ID: "fc_cjk", Type: "tool", Role: "assistant",
			Name: "send_message_to_user_async", Call: "call_cjk", Text: string(cjkArgs),
		},
	}
	cutCJK := boundedChatItem(rawCJK, chatCursor{0, 0}, 4096)
	wireCJK, err := json.Marshal(cutCJK.Text)
	if err != nil {
		t.Fatal(err)
	}
	if len(wireCJK) > 4096 || !cutCJK.Truncated || !slices.Contains(cutCJK.TruncatedFields, "text") || !json.Valid([]byte(cutCJK.Text)) {
		t.Fatalf("3600x CJK notice bound failed: wireBytes=%d truncated=%v fields=%v valid=%v", len(wireCJK), cutCJK.Truncated, cutCJK.TruncatedFields, json.Valid([]byte(cutCJK.Text)))
	}
	gotMsg, ok := providers.UserNoticeMessage(cutCJK.Name, cutCJK.Text)
	if !ok || !strings.HasSuffix(gotMsg, "…") || !strings.HasPrefix(cjkMsg, strings.TrimSuffix(gotMsg, "…")) {
		t.Fatalf("3600x CJK notice message corrupted: ok=%v len=%d", ok, len(gotMsg))
	}

	// 2. End-to-end ReadBoundedChatPage on >64 KiB CJK notice preserves valid JSON <= 64 KiB.
	path := filepath.Join(t.TempDir(), "codex-long-notice.jsonl")
	hugeCJK := strings.Repeat("知", 25000)
	hugeArgs, _ := json.Marshal(map[string]any{"message": hugeCJK})
	writeFile(t, path, claudeJSONL(t, map[string]any{
		"type": "response_item", "timestamp": "2026-12-01T12:00:00Z",
		"payload": map[string]any{
			"type": "function_call", "id": "fc_huge", "call_id": "call_huge",
			"name": "functions.send_message_to_user_async", "arguments": string(hugeArgs),
		},
	}))
	bp := boundedPage(t, "codex", path, "0:0", "after")
	if len(bp.Items) != 1 || !bp.Items[0].Truncated || !slices.Contains(bp.Items[0].TruncatedFields, "text") {
		t.Fatalf("ReadBoundedChatPage huge notice: %+v", bp.Items)
	}
	wireHuge, _ := json.Marshal(bp.Items[0].Text)
	if len(wireHuge) > boundedChatStringBytes || !json.Valid([]byte(bp.Items[0].Text)) {
		t.Fatalf("ReadBoundedChatPage huge notice JSON invalid or oversized: bytes=%d valid=%v", len(wireHuge), json.Valid([]byte(bp.Items[0].Text)))
	}
	if m, ok := providers.UserNoticeMessage(bp.Items[0].Name, bp.Items[0].Text); !ok || !strings.HasSuffix(m, "…") {
		t.Fatalf("ReadBoundedChatPage huge notice unparseable: ok=%v", ok)
	}

	// 3. Credential straddling the cut boundary is masked BEFORE slicing.
	secret := "sk-abcdefghijkLMNOPQRST0123456789"
	secretMsg := strings.Repeat("a", 200) + " " + secret + " " + strings.Repeat("b", 200)
	secretArgs, _ := json.Marshal(map[string]any{"message": secretMsg})
	cutSecret := boundedChatItem(BoundedChatItem{
		ChatItem: providers.ChatItem{
			ID: "fc_sec", Type: "tool", Role: "assistant",
			Name: "send_message_to_user_async", Text: string(secretArgs),
		},
	}, chatCursor{0, 0}, 235)
	wireSecret, _ := json.Marshal(cutSecret.Text)
	if len(wireSecret) > 235 || !json.Valid([]byte(cutSecret.Text)) || strings.Contains(cutSecret.Text, "sk-") {
		t.Fatalf("credential across cut boundary leaked or invalid JSON: bytes=%d text=%q", len(wireSecret), cutSecret.Text)
	}
	if _, ok := providers.UserNoticeMessage(cutSecret.Name, cutSecret.Text); !ok {
		t.Fatalf("masked notice lost valid envelope: %q", cutSecret.Text)
	}

	// 4. Heavy HTML / quote / control / Unicode-separator escaping stays strictly <= cap.
	htmlMsg := strings.Repeat("<>&\"\\\n\t"+string([]rune{0x2028, 0x2029})+"界", 1500)
	htmlArgs, _ := json.Marshal(map[string]any{"message": htmlMsg})
	cutHTML := boundedChatItem(BoundedChatItem{
		ChatItem: providers.ChatItem{
			ID: "fc_html", Type: "tool", Role: "assistant",
			Name: "functions.send_message_to_user_async", Text: string(htmlArgs),
		},
	}, chatCursor{0, 0}, 1024)
	wireHTML, _ := json.Marshal(cutHTML.Text)
	if len(wireHTML) > 1024 || !json.Valid([]byte(cutHTML.Text)) || !cutHTML.Truncated {
		t.Fatalf("HTML-escaped notice failed: bytes=%d valid=%v truncated=%v", len(wireHTML), json.Valid([]byte(cutHTML.Text)), cutHTML.Truncated)
	}
	if m, ok := providers.UserNoticeMessage(cutHTML.Name, cutHTML.Text); !ok || !strings.HasSuffix(m, "…") || !strings.HasPrefix(htmlMsg, strings.TrimSuffix(m, "…")) {
		t.Fatalf("HTML-escaped notice content mismatch: ok=%v", ok)
	}

	// 5. Tiny caps: cap=23 fits {"message":"…"}; cap=16 and cap=8 fall back cleanly so halving terminates.
	cut23 := boundedChatItem(rawCJK, chatCursor{0, 0}, 23)
	wire23, _ := json.Marshal(cut23.Text)
	if len(wire23) > 23 || cut23.Text != `{"message":"…"}` || !cut23.Truncated {
		t.Fatalf("cap=23 notice: text=%q bytes=%d truncated=%v", cut23.Text, len(wire23), cut23.Truncated)
	}
	for _, tinyCap := range []int{16, 8} {
		cutTiny := boundedChatItem(rawCJK, chatCursor{0, 0}, tinyCap)
		wireTiny, _ := json.Marshal(cutTiny.Text)
		if len(wireTiny) > tinyCap || !cutTiny.Truncated || !slices.Contains(cutTiny.TruncatedFields, "text") {
			t.Fatalf("tinyCap=%d notice fallback failed: text=%q bytes=%d truncated=%v", tinyCap, cutTiny.Text, len(wireTiny), cutTiny.Truncated)
		}
	}
}

type cancelAfterErrCallsContext struct {
	context.Context
	cancelAt int
	calls    int
}

func (c *cancelAfterErrCallsContext) Err() error {
	c.calls++
	if c.calls >= c.cancelAt {
		return context.Canceled
	}
	return nil
}

func TestBoundedUserNoticeJSONCancellationExitsImmediately(t *testing.T) {
	rawBytes, err := json.Marshal(map[string]any{"message": strings.Repeat("a", 2000)})
	if err != nil {
		t.Fatal(err)
	}
	raw := string(rawBytes)
	const cap = 1000

	// Sanity check: uncanceled call succeeds and truncates within cap.
	got, truncated, handled := boundedUserNoticeJSON(context.Background(), "send_message_to_user_async", raw, cap)
	if !handled || !truncated || !json.Valid([]byte(got)) {
		t.Fatalf("uncanceled boundedUserNoticeJSON: handled=%v truncated=%v valid=%v", handled, truncated, json.Valid([]byte(got)))
	}

	// Already-canceled context aborts on the entry check.
	preCanceled := &cancelAfterErrCallsContext{Context: context.Background(), cancelAt: 1}
	got, truncated, handled = boundedUserNoticeJSON(preCanceled, "send_message_to_user_async", raw, cap)
	if handled || truncated || got != "" || preCanceled.calls != 1 {
		t.Fatalf("pre-canceled boundedUserNoticeJSON: got=%q truncated=%v handled=%v calls=%d", got, truncated, handled, preCanceled.calls)
	}

	// Mid-loop cancellation: calls 1..3 cover the entry check and initial
	// jsonStringBytes(ctx, raw) (<4096 bytes), so call 4 is the first
	// jsonStringBytes(ctx, encoded) inside the verification loop.
	// boundedUserNoticeJSON must exit immediately instead of spinning O(len(prefix)).
	midLoop := &cancelAfterErrCallsContext{Context: context.Background(), cancelAt: 4}
	got, truncated, handled = boundedUserNoticeJSON(midLoop, "send_message_to_user_async", raw, cap)
	if handled || truncated || got != "" {
		t.Fatalf("mid-loop canceled boundedUserNoticeJSON: got=%q truncated=%v handled=%v", got, truncated, handled)
	}
	if midLoop.calls != 4 {
		t.Fatalf("mid-loop canceled boundedUserNoticeJSON spun: Err() calls=%d, want 4", midLoop.calls)
	}
}
