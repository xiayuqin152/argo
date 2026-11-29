package sessions

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

// pageTranscript writes n user/assistant turns, each answer followed by a
// tool call and its (large, undecoded) output, and returns the record start
// offset of every assistant answer.
func pageTranscript(t *testing.T, path string, n int, prefix string) map[int]int64 {
	t.Helper()
	var b strings.Builder
	b.WriteString(prefix)
	answers := map[int]int64{}
	add := func(record map[string]any) {
		b.WriteString(claudeJSONL(t, record))
	}
	for i := 0; i < n; i++ {
		at := fmt.Sprintf("2026-11-01T10:%02d:%02dZ", i/60, i%60)
		add(claudeRecord("user", fmt.Sprintf("问题 %d", i), at))
		answers[i] = int64(b.Len())
		add(claudeRecord("assistant", fmt.Sprintf("回答 %d", i), at))
		add(claudeBlocks("assistant", at, map[string]any{"type": "tool_use", "id": fmt.Sprintf("t%d", i), "name": "Bash", "input": map[string]any{"command": fmt.Sprintf("go test ./pkg%d", i)}}))
		add(claudeBlocks("user", at, map[string]any{"type": "tool_result", "tool_use_id": fmt.Sprintf("t%d", i), "content": strings.Repeat("输出", 2000)}))
	}
	writeFile(t, path, b.String())
	return answers
}

func pageTexts(p Page) []string {
	entries, _ := p.Entries()
	out := make([]string, len(entries))
	for i, e := range entries {
		out[i] = e.Text
	}
	return out
}

func TestReadPageWalksBackInWholeRecordsWithoutGapsOrRepeats(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.jsonl")
	pageTranscript(t, path, 50, "")
	// A record the CLI is still writing is not part of a page.
	appendFile(t, path, `{"type":"user","message":{"content":"半条`)
	ctx := context.Background()

	last, err := ReadPage(ctx, "claude", path, 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	info, _ := os.Stat(path)
	if last.End != last.Size || last.Size >= info.Size() || last.Start == 0 {
		t.Fatalf("last page window [%d,%d) size %d file %d", last.Start, last.End, last.Size, info.Size())
	}
	got := pageTexts(last)
	if len(got) < 10 || got[len(got)-1] != "回答 49" {
		t.Fatalf("last page ends with the newest answer: %q", got)
	}
	_, steps := last.Entries()
	if len(steps) == 0 || !strings.Contains(steps[len(steps)-1].Text, "./pkg49") {
		t.Fatalf("tool calls are steps: %+v", steps)
	}

	// Paging back joins up exactly: every message once, in order.
	all := got
	for p := last; p.Start > 0; {
		p, err = ReadPage(ctx, "claude", path, p.Start, 10)
		if err != nil {
			t.Fatal(err)
		}
		all = append(pageTexts(p), all...)
	}
	if len(all) != 100 {
		t.Fatalf("messages = %d, want 100: %q", len(all), all)
	}
	for i := 0; i < 50; i++ {
		if all[2*i] != fmt.Sprintf("问题 %d", i) || all[2*i+1] != fmt.Sprintf("回答 %d", i) {
			t.Fatalf("message %d out of order: %q", i, all[2*i:2*i+2])
		}
	}
}

// The last page must not read the start of a large transcript: an oversized
// record at the very beginning would be counted in Skipped if it were read.
func TestReadPageDoesNotReadBeforeItsWindow(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.jsonl")
	huge := `{"type":"user","message":{"content":"` + strings.Repeat("x", maxRecord+1) + `"}}` + "\n"
	pageTranscript(t, path, 30, huge)
	p, err := ReadPage(context.Background(), "claude", path, 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	if p.Skipped != 0 || p.Start <= int64(len(huge)) {
		t.Fatalf("the last page read back to %d (skipped %d); the huge first record ends at %d", p.Start, p.Skipped, len(huge))
	}
	// Paged all the way back, the oversized record is counted, not decoded.
	for p.Start > 0 {
		next, err := ReadPage(context.Background(), "claude", path, p.Start, 10)
		if err != nil {
			t.Fatal(err)
		}
		p = next
	}
	if p.Skipped != 1 {
		t.Fatalf("first page skipped = %d, want 1", p.Skipped)
	}
}

func TestReadPageAroundOpensAtTheHitAndAfterContinues(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.jsonl")
	answers := pageTranscript(t, path, 80, "")
	ctx := context.Background()
	p, err := ReadPageAround(ctx, "claude", path, answers[20])
	if err != nil {
		t.Fatal(err)
	}
	got := pageTexts(p)
	at := -1
	for i, text := range got {
		if text == "回答 20" {
			at = i
		}
	}
	if at < 1 || at > 7 || p.Start == 0 || p.End >= p.Size {
		t.Fatalf("hit at %d of %q, window [%d,%d) of %d", at, got, p.Start, p.End, p.Size)
	}
	next, err := ReadPageAfter(ctx, "claude", path, p.End, PageMessages)
	if err != nil {
		t.Fatal(err)
	}
	more := pageTexts(next)
	if len(more) == 0 || order(more[0]) != order(got[len(got)-1])+1 {
		t.Fatalf("after %q comes %q", got[len(got)-1], more)
	}
	if next.Start != p.End {
		t.Fatalf("after page starts at %d, want %d", next.Start, p.End)
	}
}

// order is a pageTranscript message's position: 问题 i is 2i, 回答 i 2i+1.
func order(text string) int {
	var i int
	if _, err := fmt.Sscanf(text, "问题 %d", &i); err == nil {
		return 2 * i
	}
	fmt.Sscanf(text, "回答 %d", &i)
	return 2*i + 1
}

func TestReadPageRejectsACursorInsideARecord(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.jsonl")
	answers := pageTranscript(t, path, 3, "")
	for _, read := range []func(int64) error{
		func(at int64) error { _, err := ReadPage(context.Background(), "claude", path, at, 10); return err },
		func(at int64) error {
			_, err := ReadPageAfter(context.Background(), "claude", path, at, 10)
			return err
		},
		func(at int64) error { _, err := ReadPageAround(context.Background(), "claude", path, at); return err },
	} {
		for _, at := range []int64{answers[1] + 3, -1, 1 << 40} {
			if err := read(at); !errors.Is(err, ErrBadCursor) {
				t.Fatalf("cursor %d: %v", at, err)
			}
		}
		if err := read(answers[1]); err != nil {
			t.Fatalf("record boundary: %v", err)
		}
	}
}

func TestReadPageCodexMessagesAndSteps(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	writeFile(t, path, claudeJSONL(t,
		map[string]any{"type": "session_meta", "timestamp": "2026-10-31T12:00:00Z", "payload": map[string]any{"id": "x", "cwd": "/work/proj"}},
		map[string]any{"type": "response_item", "timestamp": "2026-10-31T12:00:01Z", "payload": map[string]any{"type": "message", "id": "c1", "role": "user", "content": []any{map[string]any{"type": "input_text", "text": "<environment_context>cwd</environment_context>"}}}},
		map[string]any{"type": "response_item", "timestamp": "2026-10-31T12:00:01Z", "payload": map[string]any{"type": "message", "id": "u1", "role": "user", "content": []any{map[string]any{"type": "input_text", "text": "查一下 429"}}}},
		map[string]any{"type": "response_item", "timestamp": "2026-10-31T12:00:02Z", "payload": map[string]any{"type": "function_call", "name": "exec_command", "call_id": "k", "arguments": `{"cmd":"rg 429"}`}},
		map[string]any{"type": "response_item", "timestamp": "2026-10-31T12:00:03Z", "payload": map[string]any{"type": "function_call_output", "call_id": "k", "output": "lots"}},
		map[string]any{"type": "response_item", "timestamp": "2026-10-31T12:00:04Z", "payload": map[string]any{"type": "message", "id": "a1", "role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": "根因是限流"}}}},
		map[string]any{"type": "event_msg", "timestamp": "2026-10-31T12:00:04Z", "payload": map[string]any{"type": "item_completed", "item": map[string]any{"type": "AgentMessage", "id": "a1", "content": []any{map[string]any{"type": "output_text", "text": "根因是限流"}}}}},
	))
	p, err := ReadPage(context.Background(), "codex", path, 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	entries, steps := p.Entries()
	if got := pageTexts(p); strings.Join(got, "|") != "查一下 429|根因是限流" {
		t.Fatalf("codex messages: %q", got)
	}
	if entries[0].Role != "user" || entries[1].Role != "assistant" {
		t.Fatalf("roles: %+v", entries)
	}
	if len(steps) != 1 || !strings.Contains(steps[0].Text, "429") {
		t.Fatalf("codex steps: %+v", steps)
	}
	if p.Start != 0 {
		t.Fatalf("a small rollout fits one page: start %d", p.Start)
	}
}

// A record whose CJK text straddles a 256 KiB backward-read chunk is still
// decoded whole: records are cut at newline bytes only.
func TestReadPageKeepsMultiByteTextAcrossChunks(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.jsonl")
	long := strings.Repeat("界", pageChunk/3+7) // > one chunk of 3-byte runes
	writeFile(t, path, claudeJSONL(t, claudeRecord("user", "问", "2026-11-01T10:00:00Z"), claudeRecord("assistant", long, "2026-11-01T10:00:01Z"), claudeRecord("user", "尾", "2026-11-01T10:00:02Z")))
	p, err := ReadPage(context.Background(), "claude", path, 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	got := pageTexts(p)
	if len(got) != 3 || got[0] != "问" || got[2] != "尾" || !utf8.ValidString(got[1]) || !strings.HasPrefix(long, strings.TrimSuffix(got[1], "…")) {
		t.Fatalf("messages: %d, first %q, last %q", len(got), got[0], got[len(got)-1])
	}
}
