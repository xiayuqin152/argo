package sessions

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
)

func TestChatEventsProjectedAndExcludedFromUserTurnsAndNavigation(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	// Claude transcript mixing real turns, compact_boundary, local_command,
	// user command-name + array local-command-stdout/stderr, and harness noise.
	claudePath := filepath.Join(dir, "claude.jsonl")
	claudeLines := []string{
		`{"type":"user","uuid":"u1","cwd":"/work","timestamp":"2026-12-08T01:00:00Z","message":{"role":"user","content":"Fix login bug"}}`,
		`{"type":"assistant","uuid":"a1","cwd":"/work","timestamp":"2026-12-08T01:00:05Z","message":{"role":"assistant","content":[{"type":"text","text":"Working on it."}]}}`,
		`{"type":"user","uuid":"caveat","isMeta":true,"timestamp":"2026-12-08T01:01:00Z","message":{"role":"user","content":"<local-command-caveat>drop me</local-command-caveat>"}}`,
		`{"type":"user","uuid":"cmd1","cwd":"/work","timestamp":"2026-12-08T01:01:01Z","message":{"role":"user","content":"<command-name>/compact</command-name>\n<command-args>focus auth</command-args>"}}`,
		`{"type":"system","subtype":"compact_boundary","uuid":"cb1","cwd":"/work","timestamp":"2026-12-08T01:01:02Z","compactMetadata":{"trigger":"manual","preTokens":64000}}`,
		`{"type":"system","subtype":"local_command","uuid":"lc1","cwd":"/work","timestamp":"2026-12-08T01:01:03Z","content":"<local-command-stdout>\u001b[2mCompacted\u001b[22m</local-command-stdout>\n<forked-skill-launch>ignored</forked-skill-launch>"}`,
		`{"type":"user","uuid":"arr1","cwd":"/work","timestamp":"2026-12-08T01:01:04Z","message":{"role":"user","content":[{"type":"text","text":"<local-command-stderr>Bad option</local-command-stderr>"},{"type":"text","text":"<system-reminder>never show</system-reminder>"}]}}`,
		`{"type":"system","subtype":"turn_duration","uuid":"td1","timestamp":"2026-12-08T01:01:05Z","durationMs":10}`,
		`{"type":"system","subtype":"api_error","uuid":"ae1","timestamp":"2026-12-08T01:01:06Z","retryAttempt":1,"maxRetries":3}`,
	}
	if err := os.WriteFile(claudePath, []byte(strings.Join(claudeLines, "\n")+"\n"), 0600); err != nil {
		t.Fatal(err)
	}

	// Ordinary ReadChatPageAfter
	page, err := ReadChatPageAfter(context.Background(), "claude", claudePath, 0)
	if err != nil {
		t.Fatal(err)
	}
	var events []providers.ChatItem
	for _, rec := range page.Records {
		for _, it := range rec.Chat {
			if it.Type == "event" {
				events = append(events, it)
			}
		}
	}
	if len(events) != 4 {
		t.Fatalf("ReadChatPage claude events = %+v, want 4", events)
	}
	if events[0].Name != "command" || events[0].Text != "/compact focus auth" || events[0].Role != "system" || events[0].Cwd != "" || events[0].Failed {
		t.Fatalf("event[0] = %+v", events[0])
	}
	if events[1].Name != "compact" || events[1].Text != "已手动压缩上下文 · 压缩前 6.4 万" || events[1].Cwd != "" {
		t.Fatalf("event[1] = %+v", events[1])
	}
	if events[2].Name != "command_output" || events[2].Text != "Compacted" || events[2].Failed || events[2].Cwd != "" {
		t.Fatalf("event[2] = %+v", events[2])
	}
	if events[3].Name != "command_output" || events[3].Text != "Bad option" || !events[3].Failed || events[3].Cwd != "" {
		t.Fatalf("event[3] = %+v", events[3])
	}

	// Bounded ReadBoundedChatPage (verifies multi-block user array admission too!)
	id := model.TerminalAgentIdentity{Run: "r1", Engine: "claude", Session: "s1"}
	bp, err := ReadBoundedChatPage(context.Background(), "claude", claudePath, "0:0", "after", id)
	if err != nil {
		t.Fatal(err)
	}
	var boundedEvents []BoundedChatItem
	for _, it := range bp.Items {
		if it.Type == "event" {
			boundedEvents = append(boundedEvents, it)
		}
	}
	if len(boundedEvents) != 4 || boundedEvents[3].Name != "command_output" || boundedEvents[3].Text != "Bad option" || !boundedEvents[3].Failed || boundedEvents[3].Cwd != "" {
		t.Fatalf("ReadBoundedChatPage claude events = %+v, want 4 including array stderr", boundedEvents)
	}

	// ReadChatUserTurns MUST ignore all event records and harness wrappers!
	turns, _, err := ReadChatUserTurns(context.Background(), "claude", claudePath)
	if err != nil {
		t.Fatal(err)
	}
	if len(turns) != 1 || turns[0].Text != "Fix login bug" {
		t.Fatalf("ReadChatUserTurns leaked events: %+v", turns)
	}

	// ReadChatNavigation MUST only return message items (user/assistant), never events!
	_, navAll, err := ReadChatNavigation(context.Background(), "claude", claudePath, 0, true, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(navAll) != 2 || navAll[0].Role != "user" || navAll[1].Role != "assistant" {
		t.Fatalf("ReadChatNavigation leaked events: %+v", navAll)
	}
	_, navSearch, err := ReadChatNavigation(context.Background(), "claude", claudePath, 0, true, "压缩", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(navSearch) != 0 {
		t.Fatalf("ReadChatNavigation matched event text: %+v", navSearch)
	}

	// Codex transcript with all 3 compact record types (compacted emits 0 items and never leaks replacement_history)
	codexPath := filepath.Join(dir, "codex.jsonl")
	codexLines := []string{
		`{"type":"response_item","timestamp":"2026-12-08T02:00:00Z","payload":{"type":"message","id":"u1","role":"user","content":[{"type":"input_text","text":"Explain cache"}]}}`,
		`{"type":"response_item","timestamp":"2026-12-08T02:00:05Z","payload":{"type":"message","id":"a1","role":"assistant","content":[{"type":"output_text","text":"Here is how it works."}]}}`,
		`{"type":"event_msg","timestamp":"2026-12-08T02:01:00Z","payload":{"type":"item_completed","item":{"type":"ContextCompaction","id":"c1"}}}`,
		`{"type":"event_msg","timestamp":"2026-12-08T02:01:01Z","payload":{"type":"context_compacted","id":"c2"}}`,
		`{"type":"compacted","timestamp":"2026-12-08T02:01:02Z","payload":{"id":"c3","replacement_history":[{"text":"SECRET_HISTORY"}]}}`,
	}
	if err := os.WriteFile(codexPath, []byte(strings.Join(codexLines, "\n")+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cPage, err := ReadChatPageAfter(context.Background(), "codex", codexPath, 0)
	if err != nil {
		t.Fatal(err)
	}
	var cEvents []providers.ChatItem
	for _, rec := range cPage.Records {
		for _, it := range rec.Chat {
			if strings.Contains(it.Text, "SECRET_HISTORY") {
				t.Fatalf("compacted replacement_history leaked: %+v", it)
			}
			if it.Type == "event" {
				cEvents = append(cEvents, it)
			}
		}
	}
	if len(cEvents) != 2 {
		t.Fatalf("codex ReadChatPage events = %+v, want 2 (excluding compacted)", cEvents)
	}
	for i, ev := range cEvents {
		if ev.Role != "system" || ev.Name != "compact" || ev.Text != "已压缩上下文" || ev.Cwd != "" {
			t.Fatalf("codex event[%d] = %+v", i, ev)
		}
	}
	cBounded, err := ReadBoundedChatPage(context.Background(), "codex", codexPath, "0:0", "after", model.TerminalAgentIdentity{Run: "r2", Engine: "codex", Session: "s2"})
	if err != nil {
		t.Fatal(err)
	}
	evCount := 0
	for _, it := range cBounded.Items {
		if strings.Contains(it.Text, "SECRET_HISTORY") {
			t.Fatalf("bounded compacted replacement_history leaked: %+v", it)
		}
		if it.Type == "event" {
			evCount++
		}
	}
	if evCount != 2 {
		t.Fatalf("codex ReadBoundedChatPage event count = %d, want 2 (excluding compacted)", evCount)
	}
	cTurns, _, err := ReadChatUserTurns(context.Background(), "codex", codexPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(cTurns) != 1 || cTurns[0].Text != "Explain cache" {
		t.Fatalf("codex ReadChatUserTurns leaked events: %+v", cTurns)
	}
	_, cNav, err := ReadChatNavigation(context.Background(), "codex", codexPath, 0, true, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(cNav) != 2 {
		t.Fatalf("codex ReadChatNavigation leaked events: %+v", cNav)
	}
}

func TestCodexCompactionSequenceAndNegativeControl(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	sessDir := filepath.Join(home, "sessions", "2026", "12", "08")
	if err := os.MkdirAll(sessDir, 0700); err != nil {
		t.Fatal(err)
	}
	sid := "019a0000-0000-4000-8000-000000000088"
	path := filepath.Join(sessDir, "rollout-2026-12-08T03-00-00-"+sid+".jsonl")

	handoffHeader := "## Handoff Summary\n### Completed\n- Verified build\n### Next Steps\n- Finish cleanup\n"
	compactionBody := handoffHeader + "COMPACTION_INTERNAL_ONLY " + strings.Repeat("s", 7956-len(handoffHeader)-len("COMPACTION_INTERNAL_ONLY "))
	visibleHandoff := handoffHeader + "USER_REQUESTED_HANDOFF_VISIBLE"
	quote := func(s string) string {
		b, _ := json.Marshal(s)
		return string(b)
	}

	lines := []string{
		`{"type":"session_meta","timestamp":"2026-12-08T03:00:00.000Z","payload":{"id":"` + sid + `","cwd":"/work/demo","originator":"codex_cli_rs"}}`,
		`{"type":"response_item","timestamp":"2026-12-08T03:00:01.000Z","payload":{"type":"message","id":"u-start","role":"user","content":[{"type":"input_text","text":"Run full refactor and verify"}]}}`,
		`{"type":"response_item","timestamp":"2026-12-08T03:00:02.000Z","payload":{"type":"function_call","id":"fc-1","call_id":"call-1","name":"exec_command","arguments":"{\"cmd\":\"go test ./...\"}"}}`,
		`{"type":"response_item","timestamp":"2026-12-08T03:00:03.000Z","payload":{"type":"function_call_output","id":"fco-1","call_id":"call-1","output":"ok"}}`,
		`{"type":"response_item","timestamp":"2026-12-08T03:00:04.000Z","metadata":{"compaction_output":true},"payload":{"type":"reasoning","id":"cmp-reason","summary":[{"type":"summary_text","text":"COMPACTION_REASONING_HIDDEN"}]}}`,
		`{"type":"response_item","timestamp":"2026-12-08T03:00:04.005Z","metadata":{"compaction_output":true},"payload":{"type":"message","id":"cmp-msg","role":"assistant","phase":"final_answer","content":[{"type":"output_text","text":` + quote(compactionBody) + `}]}}`,
		`{"type":"compacted","timestamp":"2026-12-08T03:00:04.016Z","payload":{"id":"cmp-raw","message":"","replacement_history":[{"text":"COMPACTION_REPLACEMENT_SECRET"}]}}`,
		`{"type":"event_msg","timestamp":"2026-12-08T03:00:04.022Z","payload":{"type":"item_completed","item":{"type":"ContextCompaction","id":"cmp-ev"}}}`,
		`{"type":"response_item","timestamp":"2026-12-08T03:00:05.000Z","payload":{"type":"function_call","id":"fc-2","call_id":"call-2","name":"exec_command","arguments":"{\"cmd\":\"go vet ./...\"}"}}`,
		`{"type":"response_item","timestamp":"2026-12-08T03:00:06.000Z","payload":{"type":"message","id":"a-progress","role":"assistant","content":[{"type":"output_text","text":"Continuing after compaction."}]}}`,
		// Negative control: user asks for a handoff doc with identical headings (NO compaction_output).
		`{"type":"response_item","timestamp":"2026-12-08T03:00:10.000Z","payload":{"type":"message","id":"u-handoff","role":"user","content":[{"type":"input_text","text":"Please write a handoff document"}]}}`,
		`{"type":"response_item","timestamp":"2026-12-08T03:00:11.000Z","payload":{"type":"message","id":"a-handoff","role":"assistant","content":[{"type":"output_text","text":` + quote(visibleHandoff) + `}]}}`,
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0600); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	page, err := ReadChatPageAfter(ctx, "codex", path, 0)
	if err != nil {
		t.Fatal(err)
	}
	compactCount := 0
	sawProgress := false
	sawVisibleHandoff := false
	for _, rec := range page.Records {
		for _, it := range rec.Chat {
			if strings.Contains(it.Text, "COMPACTION_INTERNAL_ONLY") ||
				strings.Contains(it.Text, "COMPACTION_REASONING_HIDDEN") ||
				strings.Contains(it.Text, "COMPACTION_REPLACEMENT_SECRET") {
				t.Fatalf("ReadChatPageAfter leaked compaction internals: %+v", it)
			}
			if it.Type == "event" && it.Name == "compact" {
				compactCount++
			}
			if it.ID == "a-progress" && it.Text == "Continuing after compaction." {
				sawProgress = true
			}
			if it.ID == "a-handoff" && strings.Contains(it.Text, "USER_REQUESTED_HANDOFF_VISIBLE") {
				sawVisibleHandoff = true
			}
		}
	}
	if compactCount != 1 || !sawProgress || !sawVisibleHandoff {
		t.Fatalf("ReadChatPageAfter: compactCount=%d sawProgress=%v sawVisibleHandoff=%v", compactCount, sawProgress, sawVisibleHandoff)
	}

	bp, err := ReadBoundedChatPage(ctx, "codex", path, "0:0", "after", model.TerminalAgentIdentity{Run: "r8", Engine: "codex", Session: sid})
	if err != nil {
		t.Fatal(err)
	}
	bCompact := 0
	bVisibleHandoff := false
	for _, it := range bp.Items {
		if strings.Contains(it.Text, "COMPACTION_INTERNAL_ONLY") ||
			strings.Contains(it.Text, "COMPACTION_REASONING_HIDDEN") ||
			strings.Contains(it.Text, "COMPACTION_REPLACEMENT_SECRET") {
			t.Fatalf("ReadBoundedChatPage leaked compaction internals: %+v", it)
		}
		if it.Type == "event" && it.Name == "compact" {
			bCompact++
		}
		if it.ID == "a-handoff" && strings.Contains(it.Text, "USER_REQUESTED_HANDOFF_VISIBLE") {
			bVisibleHandoff = true
		}
	}
	if bCompact != 1 || !bVisibleHandoff {
		t.Fatalf("ReadBoundedChatPage: bCompact=%d bVisibleHandoff=%v", bCompact, bVisibleHandoff)
	}

	// Session index FirstReply must skip compaction_output and pick the real assistant reply.
	ix := New(Options{CodexHomes: []string{home}, CacheDir: t.TempDir()})
	list, err := ix.List(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 {
		t.Fatalf("indexed sessions = %+v, want 1", list)
	}
	if strings.Contains(list[0].FirstReply, "COMPACTION_INTERNAL_ONLY") || list[0].FirstReply != "Continuing after compaction." {
		t.Fatalf("session FirstReply = %q, want %q", list[0].FirstReply, "Continuing after compaction.")
	}
}
