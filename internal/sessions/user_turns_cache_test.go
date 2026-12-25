package sessions

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"loom/internal/perfmode"
)

func resetUserTurnsCacheForTest() {
	chatUserTurnsCache.clear()
}

func assertCachedMatchesDirect(t *testing.T, engine, path string) {
	t.Helper()
	want, wantSize, wantErr := readChatUserTurnsDirect(t.Context(), engine, path)
	if wantErr != nil {
		t.Fatalf("direct read failed: %v", wantErr)
	}
	// Warm-cache call exercises the incremental path from the previous step.
	got, gotSize, err := ReadChatUserTurns(t.Context(), engine, path)
	if err != nil {
		t.Fatalf("warm cached read failed: %v", err)
	}
	if gotSize != wantSize || !reflect.DeepEqual(got, want) {
		t.Fatalf("warm cached mismatch:\n got=%+v size=%d\nwant=%+v size=%d", got, gotSize, want, wantSize)
	}
	// Cold cached call proves the result does not depend on prior tape state.
	resetUserTurnsCacheForTest()
	cold, coldSize, err := ReadChatUserTurns(t.Context(), engine, path)
	if err != nil {
		t.Fatalf("cold cached read failed: %v", err)
	}
	if coldSize != wantSize || !reflect.DeepEqual(cold, want) {
		t.Fatalf("cold cached mismatch:\n got=%+v size=%d\nwant=%+v size=%d", cold, coldSize, want, wantSize)
	}
}

func appendUserTurnsLines(t *testing.T, path string, lines ...string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	for _, line := range lines {
		if _, err := f.WriteString(line + "\n"); err != nil {
			t.Fatal(err)
		}
	}
}

func TestReadChatUserTurnsCacheDifferentialClaude(t *testing.T) {
	resetUserTurnsCacheForTest()
	t.Cleanup(resetUserTurnsCacheForTest)
	path := filepath.Join(t.TempDir(), "claude.jsonl")
	const at = "2026-12-01T10:00:00Z"
	stop := personaUserLine(t, "stop", "s", "/w", at, "", testPersonaStop, false)
	relay := personaUserLine(t, "relay", "s", "/w", at, testRelayHead, "forwarded", false)
	queued := humanQueuedNativeLine(t, "q-1", "s", "/w", at, "Queued prompt")
	queuedStop := personaQueuedNativeLine(t, "q-stop", "s", "/w", at, testRelayHead, testPersonaStop)

	steps := [][]string{
		{`{"type":"user","uuid":"u1","timestamp":"` + at + `","message":{"role":"user","content":"First prompt"}}`},
		{`{"type":"assistant","uuid":"a1","parentUuid":"u1","message":{"role":"assistant","content":[{"type":"text","text":"Working"},{"type":"tool_use","id":"t1","name":"Bash","input":{"command":"ls"}}]}}`},
		{`{"type":"user","uuid":"r1","parentUuid":"a1","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"` + strings.Repeat("output ", 64) + `"}]}}`},
		{`{"type":"assistant","uuid":"a2","parentUuid":"r1","message":{"role":"assistant","content":"First final answer"}}`},
		{`{"type":"user","uuid":"u2","timestamp":"` + at + `","message":{"role":"user","content":[{"type":"text","text":"Part one"},{"type":"text","text":"Part two"}]}}`},
		{`{"type":"assistant","uuid":"a3","parentUuid":"u2","message":{"content":"Second answer"}}`},
		{queued},
		{`{"type":"user","uuid":"q-1","message":{"role":"user","content":"Queued prompt"}}`},
		{`{"type":"assistant","parentUuid":"q-1","message":{"content":"Queued answer"}}`},
		{`{"type":"assistant","uuid":"call2","parentUuid":"q-1","message":{"content":[{"type":"tool_use","id":"t2"},{"type":"tool_use","id":"t3"}]}}`},
		{`{"type":"user","uuid":"res2","parentUuid":"call2","message":{"content":[{"type":"tool_result","tool_use_id":"t2","content":"ok2"}]}}`},
		{`{"type":"assistant","uuid":"step2","parentUuid":"res2","message":{"content":[{"type":"tool_use","id":"t4"},{"type":"text","text":"step2"}]}}`},
		{`{"type":"user","uuid":"res4","parentUuid":"step2","message":{"content":[{"type":"tool_result","tool_use_id":"t4","content":"ok4"}]}}`},
		{`{"type":"assistant","uuid":"final2","parentUuid":"res4","message":{"content":"Final queued answer"}}`},
		{`{"type":"user","uuid":"u3","message":{"role":"user","content":"Third prompt"}}`},
		{`{"type":"assistant","uuid":"a4","parentUuid":"u3","message":{"content":"Step before compact"}}`},
		{`{"type":"system","subtype":"compact_boundary","uuid":"cb1","parentUuid":null,"logicalParentUuid":"a4"}`},
		{`{"type":"user","uuid":"cs1","parentUuid":"cb1","isCompactSummary":true,"message":{"role":"user","content":"Summary"}}`},
		{`{"type":"assistant","uuid":"a5","parentUuid":"cs1","message":{"content":"Compacted final"}}`},
		{stop},
		{`{"type":"user","uuid":"u4","queueTranscriptOnly":true,"message":{"content":"Transcript-only prompt"}}`},
		{`{"type":"assistant","parentUuid":"u4","message":{"content":"Transcript-only answer"}}`},
		{relay},
		{`{"type":"user","uuid":"u5","isVisibleInTranscriptOnly":true,"message":{"content":"Visible prompt"}}`},
		{`{"type":"assistant","parentUuid":"u5","message":{"content":"Visible answer"}}`},
		{queuedStop},
		{`{"type":"assistant","parentUuid":"q-stop","message":{"content":"Stop acknowledgement"}}`},
	}
	for i, lines := range steps {
		appendUserTurnsLines(t, path, lines...)
		t.Run(fmt.Sprintf("step-%02d", i), func(t *testing.T) {
			assertCachedMatchesDirect(t, "claude", path)
		})
	}
}

func TestReadChatUserTurnsCacheDifferentialCodex(t *testing.T) {
	resetUserTurnsCacheForTest()
	t.Cleanup(resetUserTurnsCacheForTest)
	path := filepath.Join(t.TempDir(), "codex.jsonl")
	steps := [][]string{
		{`{"type":"session_meta","payload":{"id":"cx","cwd":"/work"}}`},
		{`{"type":"turn_context","payload":{"turn_id":"t1"}}`},
		{`{"type":"response_item","payload":{"type":"message","role":"user","id":"u1","content":"First prompt"}}`},
		{`{"type":"response_item","payload":{"type":"message","role":"assistant","id":"a1","phase":"commentary","content":"Looking into it"}}`},
		{`{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"AgentMessage","id":"a1","phase":"commentary","content":[{"type":"Text","text":"Still running"}]}}}`},
		{`{"type":"response_item","payload":{"type":"message","role":"assistant","id":"a2","content":"First final"}}`},
		{`{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"AgentMessage","id":"a2","phase":"final_answer","content":[{"type":"Text","text":"First final"}]}}}`},
		{`{"type":"response_item","payload":{"type":"function_call","name":"send_message_to_user_async","call_id":"n1","arguments":"{\"message\":\"**Notice** one\"}"}}`},
		{`{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"CommandExecution","id":"cmd1","content":"` + strings.Repeat("x", 1024) + `"}}}`},
		{`{"type":"event_msg","payload":{"type":"task_complete","turn_id":"t1"}}`},
		{`{"type":"turn_context","payload":{"turn_id":"t2"}}`},
		{`{"type":"response_item","payload":{"type":"message","role":"user","id":"u2","content":[{"type":"input_text","text":"Second prompt"}]}}`},
		{`{"type":"event_msg","payload":{"type":"item_completed","turn_id":"t1","item":{"type":"AgentMessage","id":"late","phase":"final_answer","content":"Late attribution"}}}`},
		{`{"type":"event_msg","payload":{"type":"task_complete","turn_id":"t2"}}`},
		{`{"type":"turn_context","payload":{"turn_id":"t3"}}`},
		{`{"type":"response_item","payload":{"type":"message","role":"user","id":"u3","content":"Third prompt"}}`},
		{`{"type":"response_item","payload":{"type":"message","role":"assistant","id":"a3","content":"Third final"}}`},
		{`{"type":"event_msg","payload":{"type":"turn_aborted","turn_id":"t3"}}`},
		{`{"type":"response_item","payload":{"type":"message","role":"user","id":"u4","content":"Fourth prompt"}}`},
		{`{"type":"response_item","payload":{"type":"function_call","name":"exec_command","call_id":"c4","arguments":"{}"}}`},
		{`{"type":"response_item","payload":{"type":"message","role":"assistant","id":"a4","content":"Fourth final"}}`},
		{`{"type":"response_item","payload":{"type":"message","role":"user","id":"u1","content":"First prompt"}}`},
		{`{"type":"response_item","payload":{"type":"message","role":"user","id":"u5","content":"Legacy prompt"}}`},
		{`{"type":"response_item","payload":{"type":"message","role":"assistant","id":"a5","content":"Legacy final"}}`},
		{`{"type":"event_msg","metadata":{"compaction_output":true},"payload":{"type":"item_completed","item":{"type":"AgentMessage","id":"cmp","phase":"final_answer","content":"Hidden"}}}`},
	}
	for i, lines := range steps {
		appendUserTurnsLines(t, path, lines...)
		t.Run(fmt.Sprintf("step-%02d", i), func(t *testing.T) {
			assertCachedMatchesDirect(t, "codex", path)
		})
	}
}

func TestReadChatUserTurnsCacheReturnedSliceIsolation(t *testing.T) {
	resetUserTurnsCacheForTest()
	t.Cleanup(resetUserTurnsCacheForTest)
	path := filepath.Join(t.TempDir(), "claude.jsonl")
	writeFile(t, path,
		`{"type":"user","uuid":"a","message":{"content":"Prompt A"}}`+"\n"+
			`{"type":"assistant","parentUuid":"a","message":{"content":"Answer A"}}`+"\n"+
			`{"type":"user","uuid":"b","message":{"content":"Prompt B"}}`+"\n")
	want, _, err := ReadChatUserTurns(t.Context(), "claude", path)
	if err != nil || len(want) != 2 {
		t.Fatalf("initial read: turns=%+v err=%v", want, err)
	}
	first := append([]ChatUserTurn(nil), want...)
	for i := range want {
		want[i].By = "argo"
		want[i].Reason = "mutated"
		want[i].Error = "mutated"
		want[i].Answer = "mutated"
		want[i].Text = "mutated"
		want[i].ID = "mutated"
	}
	_ = append(want[:1], ChatUserTurn{ID: "extra"})
	again, size, err := ReadChatUserTurns(t.Context(), "claude", path)
	if err != nil {
		t.Fatal(err)
	}
	direct, directSize, err := readChatUserTurnsDirect(t.Context(), "claude", path)
	if err != nil {
		t.Fatal(err)
	}
	if size != directSize || !reflect.DeepEqual(again, direct) || !reflect.DeepEqual(direct, first) {
		t.Fatalf("returned slice mutation leaked into cache:\n again=%+v\n direct=%+v\n first=%+v", again, direct, first)
	}
}

func TestReadChatUserTurnsCacheInvalidation(t *testing.T) {
	resetUserTurnsCacheForTest()
	t.Cleanup(resetUserTurnsCacheForTest)

	t.Run("equal-size in-place rewrite in the middle", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "rewrite.jsonl")
		body := `{"type":"user","uuid":"u1","message":{"content":"Alpha prompt"}}` + "\n" +
			`{"type":"assistant","parentUuid":"u1","message":{"content":"Answer one"}}` + "\n" +
			`{"type":"user","uuid":"u2","message":{"content":"Middle prompt"}}` + "\n"
		writeFile(t, path, body)
		first, _, err := ReadChatUserTurns(t.Context(), "claude", path)
		if err != nil || len(first) != 2 {
			t.Fatalf("initial: %+v err=%v", first, err)
		}
		time.Sleep(5 * time.Millisecond)
		rewritten := strings.Replace(body, "Middle prompt", "Rewrite promp", 1)
		if len(rewritten) != len(body) {
			t.Fatalf("fixture length changed: %d != %d", len(rewritten), len(body))
		}
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		at := strings.Index(body, "Middle prompt")
		f, err := os.OpenFile(path, os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.WriteAt([]byte("Rewrite promp"), int64(at)); err != nil {
			f.Close()
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
		if info2, err := os.Stat(path); err == nil && info2.Size() != info.Size() {
			t.Fatalf("size changed: %d != %d", info2.Size(), info.Size())
		}
		got, size, err := ReadChatUserTurns(t.Context(), "claude", path)
		if err != nil || size != int64(len(body)) || len(got) != 2 || got[1].Text != "Rewrite promp" {
			t.Fatalf("equal-size rewrite not invalidated: turns=%+v size=%d err=%v", got, size, err)
		}
	})

	t.Run("truncate and rewrite", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "truncate.jsonl")
		writeFile(t, path, `{"type":"user","uuid":"old","message":{"content":"Old prompt"}}`+"\n")
		if got, _, err := ReadChatUserTurns(t.Context(), "claude", path); err != nil || len(got) != 1 || got[0].ID != "old" {
			t.Fatalf("initial: %+v err=%v", got, err)
		}
		time.Sleep(5 * time.Millisecond)
		if err := os.Truncate(path, 0); err != nil {
			t.Fatal(err)
		}
		writeFile(t, path, `{"type":"user","uuid":"new","message":{"content":"New prompt"}}`+"\n")
		got, size, err := ReadChatUserTurns(t.Context(), "claude", path)
		if err != nil || size != int64(len(`{"type":"user","uuid":"new","message":{"content":"New prompt"}}`+"\n")) || len(got) != 1 || got[0].ID != "new" {
			t.Fatalf("truncate rewrite not invalidated: %+v size=%d err=%v", got, size, err)
		}
	})

	t.Run("replacement file with a new inode", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "replace.jsonl")
		writeFile(t, path, `{"type":"user","uuid":"a","message":{"content":"First"}}`+"\n")
		if got, _, err := ReadChatUserTurns(t.Context(), "claude", path); err != nil || len(got) != 1 || got[0].ID != "a" {
			t.Fatalf("initial: %+v err=%v", got, err)
		}
		tmp := filepath.Join(dir, "replace.tmp")
		writeFile(t, tmp, `{"type":"user","uuid":"b","message":{"content":"Second"}}`+"\n")
		if err := os.Rename(tmp, path); err != nil {
			t.Fatal(err)
		}
		got, _, err := ReadChatUserTurns(t.Context(), "claude", path)
		if err != nil || len(got) != 1 || got[0].ID != "b" || got[0].Text != "Second" {
			t.Fatalf("replacement not invalidated: %+v err=%v", got, err)
		}
	})

	t.Run("incomplete tail growth reuses complete prefix", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "tail.jsonl")
		firstLine := `{"type":"user","uuid":"u1","message":{"content":"Prompt one"}}` + "\n"
		writeFile(t, path, firstLine)
		if got, size, err := ReadChatUserTurns(t.Context(), "claude", path); err != nil || size != int64(len(firstLine)) || len(got) != 1 || got[0].ID != "u1" {
			t.Fatalf("initial: %+v size=%d err=%v", got, size, err)
		}
		next := `{"type":"user","uuid":"u2","message":{"content":"Prompt two"}}`
		split := len(next) / 2
		appendFile(t, path, next[:split])
		assertCachedMatchesDirect(t, "claude", path)
		appendFile(t, path, next[split:]+"\n")
		got, size, err := ReadChatUserTurns(t.Context(), "claude", path)
		if err != nil || size != int64(len(firstLine)+len(next)+1) || len(got) != 2 || got[1].ID != "u2" {
			t.Fatalf("completed tail: %+v size=%d err=%v", got, size, err)
		}
	})
}

func TestReadChatUserTurnsCacheTapeAndLRUBounds(t *testing.T) {
	tape := &userTurnsTape{}
	accepted := 0
	for i := 0; i < userTurnsCacheMaxEvents; i++ {
		tape.append(&userTurnsEvent{offset: int64(i), kind: evClaudeObserve})
		if tape.overflow {
			break
		}
		accepted++
	}
	if !tape.overflow {
		t.Fatalf("tape did not enforce the byte budget")
	}
	if accepted == 0 || accepted >= userTurnsCacheMaxEvents || len(tape.events) != 0 {
		t.Fatalf("tape overflow state: accepted=%d len=%d overflow=%v", accepted, len(tape.events), tape.overflow)
	}
	small := &userTurnsTape{}
	for i := 0; i < userTurnsCacheMaxEvents; i++ {
		small.append(&userTurnsEvent{offset: int64(i), kind: evClaudeObserve})
		if small.overflow {
			break
		}
	}
	if small.bytes > userTurnsCacheMaxBytes || len(small.events) > userTurnsCacheMaxEvents {
		t.Fatalf("tape exceeded limits: bytes=%d events=%d", small.bytes, len(small.events))
	}

	c := &userTurnsCache{}
	for i := 0; i < userTurnsCacheMaxEntries+20; i++ {
		c.put(&userTurnsCacheEntry{engine: "claude", path: fmt.Sprintf("p-%d", i), size: int64(i + 1)})
	}
	if len(c.items) != userTurnsCacheMaxEntries || c.order.Len() != userTurnsCacheMaxEntries {
		t.Fatalf("normal cache entries=%d order=%d want=%d", len(c.items), c.order.Len(), userTurnsCacheMaxEntries)
	}

	oldMode := os.Getenv(perfmode.EnvVar)
	if err := os.Setenv(perfmode.EnvVar, string(perfmode.Eco)); err != nil {
		t.Fatal(err)
	}
	perfmode.Refresh()
	defer func() {
		if oldMode == "" {
			_ = os.Unsetenv(perfmode.EnvVar)
		} else {
			_ = os.Setenv(perfmode.EnvVar, oldMode)
		}
		perfmode.Refresh()
	}()
	c.put(&userTurnsCacheEntry{engine: "claude", path: "eco-extra"})
	if len(c.items) != ecoUserTurnsCacheMaxEntries || c.order.Len() != ecoUserTurnsCacheMaxEntries {
		t.Fatalf("eco cache entries=%d order=%d want=%d", len(c.items), c.order.Len(), ecoUserTurnsCacheMaxEntries)
	}
}

func TestUserTurnsCacheClaudeBrokenRootRecord(t *testing.T) {
	resetUserTurnsCacheForTest()
	t.Cleanup(resetUserTurnsCacheForTest)
	path := filepath.Join(t.TempDir(), "broken-root.jsonl")

	// A non user/assistant record with a uuid but no parentUuid or
	// logicalParentUuid must still break a pending answer chain once tools are
	// populated, instead of leaving the reply for the queued prompt to claim.
	const attachment = `{"type":"attachment","uuid":"att","attachment":{"type":"queued_command","commandMode":"prompt","origin":{"kind":"human"},"source_uuid":"X","prompt":"Queued prompt"}}`
	const root = `{"type":"system","uuid":"X"}`
	const toolResult = `{"type":"user","uuid":"T","parentUuid":null,"message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu1","content":"ok"}]}}`
	const replyX = `{"type":"assistant","uuid":"d","parentUuid":"X","message":{"content":"Reply X"}}`
	const replyT = `{"type":"assistant","uuid":"e","parentUuid":"T","message":{"content":"Reply T"}}`

	appendUserTurnsLines(t, path, attachment, root, toolResult)
	assertCachedMatchesDirect(t, "claude", path)

	appendUserTurnsLines(t, path, replyX, replyT)
	assertCachedMatchesDirect(t, "claude", path)

	want, _, err := readChatUserTurnsDirect(t.Context(), "claude", path)
	if err != nil {
		t.Fatal(err)
	}
	got, _, err := ReadChatUserTurns(t.Context(), "claude", path)
	if err != nil {
		t.Fatal(err)
	}
	if len(want) != 1 || want[0].NativeID != "X" || want[0].Answer != "" {
		t.Fatalf("direct broken-root result = %+v, want one turn with empty answer", want)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("cached broken-root result = %+v, want %+v", got, want)
	}
}

func TestReadChatUserTurnsCacheScanWindowShifts(t *testing.T) {
	resetUserTurnsCacheForTest()
	t.Cleanup(resetUserTurnsCacheForTest)
	path := filepath.Join(t.TempDir(), "window.jsonl")
	var body strings.Builder
	for i := 0; i < 8; i++ {
		fmt.Fprintf(&body, `{"type":"user","uuid":"u%d","message":{"content":"Prompt %d"}}`+"\n", i, i)
	}
	writeFile(t, path, body.String())
	for i := 0; i < 4; i++ {
		appendUserTurnsLines(t, path, fmt.Sprintf(`{"type":"assistant","uuid":"a%d","message":{"content":"Answer %d"}}`, i, i))
		assertCachedMatchesDirect(t, "claude", path)
	}
}

func TestReadChatUserTurnsCacheIncrementalCapAndReplay(t *testing.T) {
	resetUserTurnsCacheForTest()
	t.Cleanup(resetUserTurnsCacheForTest)
	path := filepath.Join(t.TempDir(), "cap.jsonl")
	for i := 0; i < 205; i++ {
		appendUserTurnsLines(t, path,
			fmt.Sprintf(`{"type":"user","uuid":"u%d","message":{"content":"Prompt %d"}}`, i, i),
			fmt.Sprintf(`{"type":"assistant","uuid":"a%d","parentUuid":"u%d","message":{"content":"Answer %d"}}`, i, i, i),
		)
		if i%23 == 0 || i >= 198 {
			assertCachedMatchesDirect(t, "claude", path)
		}
	}
	// A later duplicate of an older turn and a late answer still match the
	// uncached reverse scan across the 200-turn stop boundary.
	appendUserTurnsLines(t, path,
		`{"type":"user","uuid":"u4","message":{"content":"Prompt 4 replay"}}`,
		`{"type":"assistant","parentUuid":"u4","message":{"content":"Late replay answer"}}`,
	)
	assertCachedMatchesDirect(t, "claude", path)
}

func TestReadChatUserTurnsCacheTapeOverflowDegrades(t *testing.T) {
	resetUserTurnsCacheForTest()
	t.Cleanup(resetUserTurnsCacheForTest)
	path := filepath.Join(t.TempDir(), "overflow.jsonl")
	var b strings.Builder
	b.WriteString(`{"type":"user","uuid":"u","message":{"content":"Prompt"}}` + "\n")
	b.WriteString(`{"type":"assistant","uuid":"a","parentUuid":"u","message":{"content":"Answer"}}` + "\n")
	for i := 0; i < 14000; i++ {
		fmt.Fprintf(&b, `{"type":"progress","uuid":"p-%d","parentUuid":"a","data":{}}`+"\n", i)
	}
	writeFile(t, path, b.String())

	want, wantSize, err := readChatUserTurnsDirect(t.Context(), "claude", path)
	if err != nil {
		t.Fatal(err)
	}
	got, gotSize, err := ReadChatUserTurns(t.Context(), "claude", path)
	if err != nil || gotSize != wantSize || !reflect.DeepEqual(got, want) {
		t.Fatalf("overflow result mismatch: got=%+v size=%d err=%v want=%+v size=%d", got, gotSize, err, want, wantSize)
	}
	if ent := chatUserTurnsCache.get("claude", path); ent != nil {
		t.Fatalf("overflowing tape was stored in cache: events=%d", len(ent.events))
	}
	// The next call still returns the same result without a cached tape.
	again, againSize, err := ReadChatUserTurns(t.Context(), "claude", path)
	if err != nil || againSize != wantSize || !reflect.DeepEqual(again, want) {
		t.Fatalf("repeat overflow read mismatch: %+v size=%d err=%v", again, againSize, err)
	}
}

func BenchmarkReadChatUserTurnsStreamingAppend(b *testing.B) {
	dir := b.TempDir()
	path := filepath.Join(dir, "stream.jsonl")
	f, err := os.Create(path)
	if err != nil {
		b.Fatal(err)
	}
	w := bufio.NewWriterSize(f, 1<<20)
	for i := 0; i < 30; i++ {
		fmt.Fprintf(w, `{"type":"user","uuid":"u-%d","message":{"content":"Prompt %d"}}`+"\n", i, i)
		fmt.Fprintf(w, `{"type":"assistant","uuid":"a-%d","parentUuid":"u-%d","message":{"content":"Answer %d"}}`+"\n", i, i, i)
	}
	payload := strings.Repeat("tool output line ", 64<<10) // ~1 MiB
	for i := 0; i < 32; i++ {
		fmt.Fprintf(w, `{"type":"user","uuid":"tool-%d","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t-%d","content":"%s"}]}}`+"\n", i, i, payload)
	}
	if err := w.Flush(); err != nil {
		b.Fatal(err)
	}
	if err := f.Close(); err != nil {
		b.Fatal(err)
	}
	ctx := context.Background()
	if turns, _, err := ReadChatUserTurns(ctx, "claude", path); err != nil || len(turns) != 30 {
		b.Fatalf("warmup turns=%d err=%v", len(turns), err)
	}
	appendFile := func(i int) {
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
		if err != nil {
			b.Fatal(err)
		}
		line := fmt.Sprintf(`{"type":"system","subtype":"progress","data":"%s"}`+"\n", strings.Repeat("s", 2000))
		if _, err := f.WriteString(line); err != nil {
			f.Close()
			b.Fatal(err)
		}
		if err := f.Close(); err != nil {
			b.Fatal(err)
		}
	}
	b.ReportAllocs()
	b.ResetTimer()
	i := 0
	for b.Loop() {
		appendFile(i)
		i++
		turns, _, err := ReadChatUserTurns(ctx, "claude", path)
		if err != nil || len(turns) != 30 {
			b.Fatalf("turns=%d err=%v", len(turns), err)
		}
	}
}
