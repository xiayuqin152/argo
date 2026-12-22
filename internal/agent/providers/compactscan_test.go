package providers

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"loom/internal/agent/model"
)

// codexCompaction is the only record shape the count needs; other Codex
// records are represented by the sanitised testdata fixture.
func codexCompactionRecord(id string) object {
	return object{
		"type":      "event_msg",
		"timestamp": "2026-11-10T07:23:12.711Z",
		"payload": object{
			"type": "item_completed",
			"item": object{"type": "ContextCompaction", "id": id},
		},
	}
}

func claudeCompactionRecord() object {
	return object{"type": "system", "subtype": "compact_boundary",
		"timestamp":       "2026-11-10T07:23:12.711Z",
		"compactMetadata": object{"trigger": "manual"}}
}

// TestCompactionScannerCountsTheSanitisedRollout mirrors the user's real
// session: three ContextCompaction events in an otherwise token-only rollout.
func TestCompactionScannerCountsTheSanitisedRollout(t *testing.T) {
	t.Parallel()
	path := filepath.Join("testdata", "codex-manual-compactions.jsonl")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	s := NewCompactionScanner("codex", path, 0)
	got, err := s.Read()
	if err != nil {
		t.Fatalf("first read: %v", err)
	}
	if !got.Known || got.Count != 3 {
		t.Fatalf("compaction count = %+v, want known count 3", got)
	}
	if got.Offset != info.Size() {
		t.Fatalf("offset = %d, want file size %d", got.Offset, info.Size())
	}
	// A second read with nothing appended must not recount or move.
	again, err := s.Read()
	if err != nil || again.Count != 3 || !again.Known || again.Offset != info.Size() {
		t.Fatalf("idle re-read = %+v %v", again, err)
	}
}

// TestCompactionScannerAppendedRecordsAreIncremental: once EOF is reached the
// scanner only counts what was appended, never re-reading the head.
func TestCompactionScannerAppendedRecordsAreIncremental(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "rollout.jsonl")
	writeLines(t, path,
		object{"type": "session_meta", "payload": object{"id": "root", "cwd": dir}},
		codexCompactionRecord("c1"), codexCompactionRecord("c2"))
	s := NewCompactionScanner("codex", path, 0)
	if got, err := s.Read(); err != nil || !got.Known || got.Count != 2 {
		t.Fatalf("first read = %+v %v", got, err)
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.NewEncoder(f).Encode(codexCompactionRecord("c3")); err != nil {
		t.Fatal(err)
	}
	f.Close()
	got, err := s.Read()
	if err != nil || !got.Known || got.Count != 3 {
		t.Fatalf("incremental read = %+v %v", got, err)
	}
}

// TestCompactionScannerByteBudgetStaysUnknownThenResolves: a first scan past
// the byte budget reports unknown; later polls finish the file and the count
// becomes known, without ever reading from offset 0 twice.
func TestCompactionScannerByteBudgetStaysUnknownThenResolves(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "rollout.jsonl")
	records := []any{object{"type": "session_meta", "payload": object{"id": "root", "cwd": dir}}}
	for i := range 6 {
		records = append(records, codexCompactionRecord("c"+string(rune('1'+i))))
	}
	writeLines(t, path, records...)
	// One byte per bounded read: every complete line trips the budget.
	s := newCompactionScannerWith("codex", path, 0, 1, compactScanDeadline)
	first, err := s.Read()
	if err != nil {
		t.Fatalf("bounded read: %v", err)
	}
	if first.Known || first.Count >= 6 || first.Offset == 0 {
		t.Fatalf("bounded first read should be partial and unknown: %+v", first)
	}
	// Repeated bounded reads walk the file forward until EOF.
	var last CompactionCount
	for range 20 {
		last, err = s.Read()
		if err != nil {
			t.Fatalf("continuation: %v", err)
		}
		if last.Known {
			break
		}
	}
	if !last.Known || last.Count != 6 {
		t.Fatalf("after reaching EOF count = %+v, want known 6", last)
	}
}

// TestCompactionScannerDeadlineBoundsWallTime exercises the time budget path,
// which must leave a usable offset rather than blocking on a huge file.
func TestCompactionScannerDeadlineBoundsWallTime(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "rollout.jsonl")
	records := []any{object{"type": "session_meta", "payload": object{"id": "root", "cwd": dir}}}
	for i := range 4 {
		records = append(records, codexCompactionRecord("c"+string(rune('1'+i))))
	}
	writeLines(t, path, records...)
	// A 1 ns deadline always trips before EOF while the byte budget stays high.
	s := newCompactionScannerWith("codex", path, 0, 1<<30, 1)
	got, err := s.Read()
	if err != nil {
		t.Fatalf("deadline read: %v", err)
	}
	if got.Known {
		t.Fatalf("a 1 ns deadline cannot reach EOF: %+v", got)
	}
	if got.Offset <= 0 {
		t.Fatalf("the deadline must leave a usable complete-line offset: %+v", got)
	}
}

// TestCompactionScannerRestartsOnTruncation: a replaced (shorter) file resets
// the count instead of adding the new file's records to the old ones.
func TestCompactionScannerRestartsOnTruncation(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "rollout.jsonl")
	writeLines(t, path,
		object{"type": "session_meta", "payload": object{"id": "root", "cwd": dir}},
		codexCompactionRecord("c1"), codexCompactionRecord("c2"))
	s := NewCompactionScanner("codex", path, 0)
	if got, err := s.Read(); err != nil || !got.Known || got.Count != 2 {
		t.Fatalf("first read = %+v %v", got, err)
	}
	writeLines(t, path,
		object{"type": "session_meta", "payload": object{"id": "root", "cwd": dir}},
		codexCompactionRecord("only"))
	if _, err := s.Read(); err != ErrNativeUsageReset {
		t.Fatalf("truncation error = %v, want ErrNativeUsageReset", err)
	}
	got, err := s.Read()
	if err != nil || !got.Known || got.Count != 1 {
		t.Fatalf("restart count = %+v %v, want 1", got, err)
	}
}

// TestCompactionScannerRecognisesClaudeBoundary uses the same record
// claude.go counts for Usage.Compactions.
func TestCompactionScannerRecognisesClaudeBoundary(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "claude.jsonl")
	writeLines(t, path,
		object{"type": "user", "sessionId": "s1", "cwd": dir},
		claudeCompactionRecord(), claudeCompactionRecord())
	s := NewCompactionScanner("claude", path, 0)
	got, err := s.Read()
	if err != nil || !got.Known || got.Count != 2 {
		t.Fatalf("claude compactions = %+v %v, want 2", got, err)
	}
}

// TestManualUsageCountsCompactionsAcrossTheWholeSession is the end-to-end
// regression for the user's report: the unmanaged Codex popover showed 「—」
// although the rollout held three compactions. manualUsage now runs the
// incremental whole-file scanner instead of only the 2 MiB tail. The
// over-budget unknown path is covered by the scanner's own injected-budget
// tests.
func TestManualUsageCountsCompactionsAcrossTheWholeSession(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "rollout.jsonl")
	records := []any{
		object{"type": "session_meta", "payload": object{"id": "root", "cwd": dir}},
		native("event_msg", object{"type": "token_count", "info": object{
			"last_token_usage":     object{"total_tokens": 100.0},
			"model_context_window": 200000.0,
		}}, 1),
	}
	for i := range 3 {
		records = append(records, codexCompactionRecord("c"+string(rune('1'+i))))
	}
	writeLines(t, path, records...)

	u, ok := manualUsage("codex", path)
	if !ok || u.Context != 100 || u.Window != 200000 {
		t.Fatalf("tail usage lost: %+v %v", u, ok)
	}
	if u.Compactions != 3 || u.CompactionNote != "" {
		t.Fatalf("whole-session compactions = %d note %q, want 3", u.Compactions, u.CompactionNote)
	}
	// A stat-identical re-read returns the cached verdict without rescanning.
	if again, ok := manualUsage("codex", path); !ok || again.Compactions != 3 {
		t.Fatalf("cached re-read = %+v %v, want the same count", again, ok)
	}
}

func TestCompactionScannerIgnoresLookalikes(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "rollout.jsonl")
	writeLines(t, path,
		object{"type": "session_meta", "payload": object{"id": "root", "cwd": dir}},
		// Wrong payload type, wrong nesting, and a plain string mention.
		native("event_msg", object{"type": "token_count", "info": object{"note": "ContextCompaction pending"}}, 1),
		object{"type": "response_item", "payload": object{"type": "ContextCompaction"}},
		object{"type": "user", "message": "we saw a ContextCompaction earlier"},
		codexCompactionRecord("real"))
	s := NewCompactionScanner("codex", path, 0)
	got, err := s.Read()
	if err != nil || !got.Known || got.Count != 1 {
		t.Fatalf("lookalike count = %+v %v, want exactly 1", got, err)
	}
}

// A forked Codex session starts with the parent's `compacted` records copied
// in (no events), so only the thread's own ContextCompaction events are its
// compactions. Across the 108 unforked rollouts of a real ~/.codex with any
// compaction, `compacted` records and ContextCompaction events matched
// one-to-one; forked ones (ordinal ≤ 3 seeds, subagents) are why a
// `compacted` count alone overshoots.
func TestCompactionScannerSkipsInheritedHistoryOfAFork(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "rollout.jsonl")
	writeLines(t, path,
		object{"type": "session_meta", "payload": object{"id": "fork", "forked_from_id": "parent", "cwd": dir}},
		object{"type": "compacted", "payload": object{"message": "", "replacement_history": []any{}, "window_number": 4.0}},
		object{"type": "compacted", "payload": object{"message": "", "replacement_history": []any{}, "window_number": 5.0}},
		codexCompactionRecord("own-1"),
		codexCompactionRecord("own-2"))
	got, err := NewCompactionScanner("codex", path, 0).Read()
	if err != nil || !got.Known || got.Count != 2 {
		t.Fatalf("fork count = %+v %v, want its own 2 compactions", got, err)
	}
}

// The unmanaged scan and the managed collector must agree on one transcript:
// the popover of a hand-started CLI and of an Argo-started one read the same
// number from the same file.
func TestCompactionScannerAgreesWithTheManagedCollectors(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	codexPath := filepath.Join(dir, "codex.jsonl")
	codexLines := []any{
		object{"type": "session_meta", "payload": object{"id": "root", "cwd": dir}},
		native("event_msg", object{"type": "token_count", "info": object{"last_token_usage": object{"total_tokens": 100.0}}}, 1),
	}
	for i := range 4 {
		codexLines = append(codexLines, codexCompactionRecord("c"+string(rune('1'+i))))
	}
	writeLines(t, codexPath, codexLines...)
	c := newCodexCollector(model.Agent{ID: "root", Status: model.Unknown})
	if err := c.parse(codexPath, "root"); err != nil {
		t.Fatal(err)
	}
	scanned, err := NewCompactionScanner("codex", codexPath, 0).Read()
	if err != nil || !scanned.Known || scanned.Count != 4 || c.agents["root"].Usage.Compactions != 4 {
		t.Fatalf("codex: scan %+v %v, managed %d, want both 4", scanned, err, c.agents["root"].Usage.Compactions)
	}

	claudePath := filepath.Join(dir, "claude.jsonl")
	writeLines(t, claudePath,
		claudePrompt("2026-11-01T10:00:00Z", "first"),
		claudeRec("system", "2026-11-01T10:02:40Z", nil, object{"subtype": "compact_boundary", "compactMetadata": object{"trigger": "manual"}}),
		claudeRec("user", "2026-11-01T10:02:41Z", object{"role": "user", "content": "This session is being continued"}, object{"isCompactSummary": true}),
		claudePrompt("2026-11-01T10:03:00Z", "second"),
		claudeRec("system", "2026-11-01T10:05:00Z", nil, object{"subtype": "compact_boundary", "compactMetadata": object{"trigger": "auto"}}),
		claudeRec("user", "2026-11-01T10:05:01Z", object{"role": "user", "content": "This session is being continued"}, object{"isCompactSummary": true}))
	agent := &model.Agent{ID: "root"}
	if err := parseClaude(claudePath, agent, &model.Snapshot{}, map[string]string{}); err != nil {
		t.Fatal(err)
	}
	scanned, err = NewCompactionScanner("claude", claudePath, 0).Read()
	if err != nil || !scanned.Known || scanned.Count != 2 || agent.Usage.Compactions != 2 {
		t.Fatalf("claude: scan %+v %v, managed %d, want both 2 (summary messages are not counted again)", scanned, err, agent.Usage.Compactions)
	}
}

func TestCompactionScannerClaudeIgnoresSidechainAndSubagentBoundaries(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "claude-sidechain.jsonl")
	writeLines(t, path,
		claudePrompt("2026-11-01T10:00:00Z", "root prompt"),
		claudeRec("system", "2026-11-01T10:01:00Z", nil, object{"subtype": "compact_boundary", "isSidechain": true}),
		claudeRec("system", "2026-11-01T10:02:00Z", nil, object{"subtype": "compact_boundary", "parent_tool_use_id": "toolu_1"}),
		claudeRec("system", "2026-11-01T10:03:00Z", nil, object{"subtype": "compact_boundary"}),
		claudeRec("system", "2026-11-01T10:04:00Z", nil, object{"subtype": "compact_boundary", "isSidechain": true, "parent_tool_use_id": "toolu_2"}),
	)
	agent := &model.Agent{ID: "root"}
	if err := parseClaude(path, agent, &model.Snapshot{}, map[string]string{}); err != nil {
		t.Fatal(err)
	}
	scanned, err := NewCompactionScanner("claude", path, 0).Read()
	if err != nil || !scanned.Known || scanned.Count != 1 || agent.Usage.Compactions != 1 {
		t.Fatalf("claude sidechain compactions: scan=%+v err=%v managed=%d, want both 1", scanned, err, agent.Usage.Compactions)
	}
}

// While the first scan of a big transcript is still reading it in pieces,
// the popover gets a sentence with the progress, not an internal budget text;
// a replaced file says it counts again; and a known count carries no note.
func TestCompactionPendingNote(t *testing.T) {
	t.Parallel()
	got := compactionPendingNote(30, 100, false)
	if got != "会话记录较大，正在分段统计压缩次数（已读 30%）" {
		t.Fatalf("pending note = %q", got)
	}
	if got := compactionPendingNote(100, 100, false); !strings.Contains(got, "99%") {
		t.Fatalf("an unfinished scan never claims 100%%: %q", got)
	}
	if got := compactionPendingNote(0, 100, true); got != "会话记录刚被替换，正在重新统计压缩次数" {
		t.Fatalf("restart note = %q", got)
	}
	if got := compactionPendingNote(0, 0, false); got != "正在统计压缩次数" {
		t.Fatalf("empty file note = %q", got)
	}
}

// Many polls of one transcript (terminal listings of several browser tabs)
// share one scanner: the count stays exact and never doubles, and the shared
// cache entry is never written while another poll reads it (run with -race).
// All polls of a file are released together so they overlap.
func TestManualUsageConcurrentPollsShareTheScanner(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	for f := range 20 {
		path := filepath.Join(dir, "rollout-"+string(rune('a'+f))+".jsonl")
		records := []any{
			object{"type": "session_meta", "payload": object{"id": "root", "cwd": dir}},
			native("event_msg", object{"type": "token_count", "info": object{"last_token_usage": object{"total_tokens": 100.0}, "model_context_window": 200000.0}}, 1),
		}
		for i := range 5 {
			records = append(records, codexCompactionRecord("c"+string(rune('1'+i))))
		}
		writeLines(t, path, records...)
		var wg sync.WaitGroup
		start := make(chan struct{})
		counts := make([]int, 16)
		for i := range counts {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				u, _ := manualUsage("codex", path)
				counts[i] = u.Compactions
			}()
		}
		close(start)
		wg.Wait()
		for i, n := range counts {
			if n != 5 {
				t.Fatalf("file %d poll %d saw %d compactions, want 5", f, i, n)
			}
		}
	}
}

// End to end: a transcript whose first scan is still in progress reaches the
// popover as 「—」 (Compactions -1) with the progress sentence, then resolves
// to the exact count once the pieces reach EOF.
func TestManualUsageShowsProgressUntilTheBigTranscriptIsCounted(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "rollout.jsonl")
	records := []any{
		object{"type": "session_meta", "payload": object{"id": "root", "cwd": dir}},
		native("event_msg", object{"type": "token_count", "info": object{"last_token_usage": object{"total_tokens": 100.0}, "model_context_window": 200000.0}}, 1),
	}
	for i := range 4 {
		records = append(records, codexCompactionRecord("c"+string(rune('1'+i))))
	}
	writeLines(t, path, records...)
	// One byte per bounded read stands in for a transcript far over budget.
	manualCache.Lock()
	manualCache.files["codex\x00"+path] = &manualFileEntry{scanner: newCompactionScannerWith("codex", path, 0, 1, compactScanDeadline)}
	manualCache.Unlock()

	first, ok := manualUsage("codex", path)
	if !ok || first.Compactions != -1 || !strings.Contains(first.CompactionNote, "正在分段统计压缩次数") || strings.Contains(first.CompactionNote, "扫描") {
		t.Fatalf("in-progress usage = %+v %v", first, ok)
	}
	var last model.Usage
	for range 20 {
		if last, _ = manualUsage("codex", path); last.Compactions >= 0 {
			break
		}
	}
	if last.Compactions != 4 || last.CompactionNote != "" {
		t.Fatalf("after the pieces reach EOF: compactions %d note %q, want 4 and no note", last.Compactions, last.CompactionNote)
	}
}

// A Codex command's output is one record of several MiB. When it follows the
// latest token_count, that record is beyond the first 2 MiB tail; the popover
// must still show the context, the window and the compactions instead of
// nothing (the page then has no usage at all).
func TestManualUsageFindsAccountingBehindAHugeRecord(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "rollout.jsonl")
	writeLines(t, path,
		object{"type": "session_meta", "payload": object{"id": "root", "cwd": dir}},
		native("event_msg", object{"type": "token_count", "info": object{"last_token_usage": object{"total_tokens": 4321.0}, "model_context_window": 200000.0}}, 1),
		codexCompactionRecord("c1"),
		object{"type": "event_msg", "payload": object{"type": "item_completed", "item": object{"type": "CommandExecution", "aggregated_output": strings.Repeat("x", 3<<20)}}})
	u, ok := manualUsage("codex", path)
	if !ok || u.Context != 4321 || u.Window != 200000 || u.Compactions != 1 {
		t.Fatalf("usage behind a 3 MiB record = %+v %v, want context 4321, window 200000, 1 compaction", u, ok)
	}
}
