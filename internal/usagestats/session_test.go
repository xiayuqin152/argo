package usagestats

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeLines(t *testing.T, path string, lines ...string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
}

func appendLines(t *testing.T, path string, lines ...string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(strings.Join(lines, "\n") + "\n"); err != nil {
		t.Fatal(err)
	}
}

const (
	sid       = "11111111-2222-3333-4444-555555555555"
	codexSID  = "019a0000-0000-7000-8000-000000000001"
	claudeMsg = `{"type":"assistant","timestamp":"2026-11-06T02:00:00Z","cwd":"/w","message":{"id":"%s","model":"claude-sonnet-4-5","usage":{"input_tokens":%d,"output_tokens":%d,"cache_read_input_tokens":%d,"cache_creation_input_tokens":%d}}}`
)

func claudeLine(id string, in, out, read, write int) string {
	return fmt.Sprintf(claudeMsg, id, in, out, read, write)
}

// FT56-04: one race member's own session, read with the usage statistics'
// parser and price table: the main transcript plus its subagents, a reply
// split over several lines counted once, Codex cached input taken out of
// input (FT48), and an incremental re-read after the transcript grows.
func TestSessionUsageReadsOneSessionWithTheSamePricing(t *testing.T) {
	home := t.TempDir()
	main := filepath.Join(home, "projects", "-w", sid+".jsonl")
	writeLines(t, main,
		claudeLine("m1", 100, 10, 1000, 50),
		claudeLine("m1", 100, 20, 1000, 50), // the same reply, output grew: +10
		`{"type":"user","message":{"content":"hi"}}`,
	)
	sub := filepath.Join(home, "projects", "-w", sid, "subagents", "agent-a.jsonl")
	writeLines(t, sub, claudeLine("m1", 100, 10, 1000, 50), claudeLine("s1", 5, 5, 0, 0))
	writeLines(t, filepath.Join(home, "projects", "-w", "other.jsonl"), claudeLine("x", 9999, 9999, 0, 0)) // another session
	cfg := writePriceConfig(t, `{"usage":{"currency":"USD","pricing":{"claude-sonnet-4-5":{"input":3,"output":15,"cache_read":0.3,"cache_write":3.75}}}}`)
	svc, err := New(Options{StateFile: filepath.Join(t.TempDir(), "s.json"), ConfigFile: cfg, Homes: []Home{}})
	if err != nil {
		t.Fatal(err)
	}

	got, err := svc.SessionUsage("claude", home, "/w", sid)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Found || got.Input != 105 || got.Output != 25 || got.CacheRead != 1000 || got.CacheWrite != 50 || got.Requests != 2 || got.Total != 1180 {
		t.Fatalf("claude usage = %+v", got)
	}
	want := (105*3 + 25*15 + 1000*0.3 + 50*3.75) / 1e6
	if got.Cost == nil || *got.Cost != want || got.CostPartial || got.Currency != "USD" {
		t.Fatalf("cost = %v partial %v currency %q, want %v", got.Cost, got.CostPartial, got.Currency, want)
	}

	appendLines(t, main, claudeLine("m2", 1, 1, 0, 0), strings.Replace(claudeLine("m3", 2, 2, 0, 0), "claude-sonnet-4-5", "kimi-k2", 1))
	got, err = svc.SessionUsage("claude", home, "/w", sid)
	if err != nil {
		t.Fatal(err)
	}
	if got.Input != 108 || got.Requests != 4 || got.Cost == nil || !got.CostPartial || len(got.Unpriced) != 1 || got.Unpriced[0] != "kimi-k2" {
		t.Fatalf("after the transcript grew: %+v", got)
	}
	// Reading the copy alone must still include the shared message.
	if got, err := svc.UsageOfFiles("claude", []string{sub}); err != nil || got.Input != 105 || got.Output != 15 || got.Requests != 2 {
		t.Fatalf("standalone copy: %+v, %v", got, err)
	}

	codexHome := t.TempDir()
	token := func(in, cached, out, total int) string {
		return fmt.Sprintf(`{"timestamp":"2026-11-06T02:00:00Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":%d,"cached_input_tokens":%d,"output_tokens":%d,"total_tokens":%d},"total_token_usage":{"input_tokens":%d,"cached_input_tokens":%d,"output_tokens":%d,"total_tokens":%d}}}}`, in, cached, out, in+out, in, cached, out, total)
	}
	writeLines(t, filepath.Join(codexHome, "sessions", "2026", "11", "06", "rollout-2026-11-06T02-00-00-"+codexSID+".jsonl"),
		`{"type":"session_meta","payload":{"id":"`+codexSID+`","cwd":"/w","model":"gpt-6.1"}}`,
		token(1000, 800, 50, 1050),
		token(1000, 800, 50, 1050), // a repeated token_count: the same cumulative total, no new call
	)
	got, err = svc.SessionUsage("codex", codexHome, "/w", codexSID)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Found || got.Input != 200 || got.CacheRead != 800 || got.Output != 50 || got.Requests != 1 || got.Cost != nil || len(got.Unpriced) != 1 {
		t.Fatalf("codex usage = %+v", got)
	}

	for _, tc := range []struct{ engine, home, session string }{
		{"claude", home, ""}, {"claude", home, "99999999-0000-0000-0000-000000000000"}, {"codex", codexHome, "nope"}, {"gemini", home, sid},
	} {
		if got, err := svc.SessionUsage(tc.engine, tc.home, "/w", tc.session); err != nil || got.Found || got.Total != 0 {
			t.Fatalf("%+v: %+v %v; want not found", tc, got, err)
		}
	}
}

func TestSessionCacheRetriesAfterOpenFailureWithoutCachingZero(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses chmod 0000 permission check")
	}

	home := t.TempDir()
	main := filepath.Join(home, "projects", "-w", sid+".jsonl")
	writeLines(t, main, claudeLine("m1", 100, 10, 0, 0))
	svc, err := New(Options{StateFile: filepath.Join(t.TempDir(), "s.json"), Homes: []Home{}})
	if err != nil {
		t.Fatal(err)
	}

	// Make transcript unreadable while preserving its (size, mtime).
	if err := os.Chmod(main, 0000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(main, 0600) })

	// First failed read must report the error and not cache (size, mtime).
	got, err := svc.UsageOfFiles("claude", []string{main})
	if err == nil {
		t.Fatalf("first unreadable read: got nil error, usage=%+v", got)
	}
	if got.Total != 0 {
		t.Fatalf("first unreadable read: got total=%d, want 0", got.Total)
	}

	// Second read while still unreadable must continue returning an error.
	got, err = svc.UsageOfFiles("claude", []string{main})
	if err == nil {
		t.Fatalf("second unreadable read: got nil error (cached stale failure), usage=%+v", got)
	}

	// Restore read permission without changing size or mtime; next read must succeed.
	if err := os.Chmod(main, 0600); err != nil {
		t.Fatal(err)
	}
	got, err = svc.UsageOfFiles("claude", []string{main})
	if err != nil {
		t.Fatalf("read after permission restored: %v", err)
	}
	if got.Input != 100 || got.Output != 10 || got.Requests != 1 || got.Total != 110 {
		t.Fatalf("usage after recovery = %+v, want input=100 output=10 requests=1 total=110", got)
	}

	// Grow transcript, make it unreadable, fail once, then restore permissions:
	// incremental read must resume from previous offset with no double-counting.
	appendLines(t, main, claudeLine("m2", 50, 5, 0, 0))
	if err := os.Chmod(main, 0000); err != nil {
		t.Fatal(err)
	}
	got, err = svc.UsageOfFiles("claude", []string{main})
	if err == nil {
		t.Fatalf("grown unreadable read: got nil error, usage=%+v", got)
	}
	if got.Input != 100 || got.Output != 10 || got.Requests != 1 {
		t.Fatalf("grown unreadable read lost prior usage: %+v", got)
	}

	if err := os.Chmod(main, 0600); err != nil {
		t.Fatal(err)
	}
	got, err = svc.UsageOfFiles("claude", []string{main})
	if err != nil {
		t.Fatalf("grown read after recovery: %v", err)
	}
	if got.Input != 150 || got.Output != 15 || got.Requests != 2 || got.Total != 165 {
		t.Fatalf("usage after incremental recovery = %+v, want input=150 output=15 requests=2 total=165", got)
	}

	// If the file is truncated after an error invalidated cached size to -1,
	// checking against scanner.Offset() must reset and re-read from the start.
	if err := os.Chmod(main, 0000); err != nil {
		t.Fatal(err)
	}
	_, _ = svc.UsageOfFiles("claude", []string{main})
	if err := os.Chmod(main, 0600); err != nil {
		t.Fatal(err)
	}
	writeLines(t, main, claudeLine("m3", 7, 3, 0, 0))
	got, err = svc.UsageOfFiles("claude", []string{main})
	if err != nil {
		t.Fatalf("truncated read after failed poll: %v", err)
	}
	if got.Input != 7 || got.Output != 3 || got.Requests != 1 || got.Total != 10 {
		t.Fatalf("usage after truncation = %+v, want input=7 output=3 requests=1 total=10", got)
	}
}

func TestSessionCacheKeepsMalformedLineWarningAcrossPolls(t *testing.T) {
	home := t.TempDir()
	main := filepath.Join(home, "projects", "-w", sid+".jsonl")
	writeLines(t, main,
		`{"type":"assistant","usage":BROKEN`,
		claudeLine("m1", 40, 6, 0, 0),
	)
	svc, err := New(Options{StateFile: filepath.Join(t.TempDir(), "s.json"), Homes: []Home{}})
	if err != nil {
		t.Fatal(err)
	}

	for attempt := 1; attempt <= 2; attempt++ {
		got, err := svc.UsageOfFiles("claude", []string{main})
		if err == nil {
			t.Fatalf("poll %d: expected malformed-line warning, got nil", attempt)
		}
		if got.Input != 40 || got.Output != 6 || got.Requests != 1 || got.Total != 46 {
			t.Fatalf("poll %d: usage = %+v, want input=40 output=6 requests=1 total=46", attempt, got)
		}
	}
}

func TestSessionUsageIncludesClaudeWorkflowSubagentsAndSkipsJournal(t *testing.T) {
	home := t.TempDir()
	main := filepath.Join(home, "projects", "-w", sid+".jsonl")
	sub := filepath.Join(home, "projects", "-w", sid, "subagents", "agent-sub.jsonl")
	wfDir := filepath.Join(home, "projects", "-w", sid, "subagents", "workflows", "wf_1")
	wf1 := filepath.Join(wfDir, "agent-w1.jsonl")
	wf2 := filepath.Join(wfDir, "agent-w2.jsonl")
	journal := filepath.Join(wfDir, "journal.jsonl")
	hidden := filepath.Join(wfDir, ".hidden.jsonl")

	writeLines(t, main, claudeLine("m1", 100, 10, 0, 0))
	writeLines(t, sub, claudeLine("s1", 20, 2, 0, 0))
	writeLines(t, wf1, claudeLine("m1", 100, 10, 0, 0), claudeLine("w1", 30, 3, 0, 0))
	writeLines(t, wf2, claudeLine("w2", 40, 4, 0, 0))
	// Journal and hidden files must never be listed or counted.
	writeLines(t, journal, claudeLine("j1", 999, 99, 0, 0))
	writeLines(t, hidden, claudeLine("h1", 888, 88, 0, 0))

	wantPaths := []string{main, sub, wf1, wf2}
	gotSession := SessionTranscripts("claude", home, "/w", sid)
	gotWith := WithSubagents("claude", main)
	for name, got := range map[string][]string{"SessionTranscripts": gotSession, "WithSubagents": gotWith} {
		if len(got) != len(wantPaths) || got[0] != main {
			t.Fatalf("%s = %v, want %v", name, got, wantPaths)
		}
		for i, want := range wantPaths {
			if got[i] != want {
				t.Fatalf("%s[%d] = %q, want %q (all=%v)", name, i, got[i], want, got)
			}
		}
	}

	cfg := writePriceConfig(t, `{"usage":{"currency":"USD","pricing":{"claude-sonnet-4-5":{"input":3,"output":15}}}}`)
	svc, err := New(Options{StateFile: filepath.Join(t.TempDir(), "s.json"), ConfigFile: cfg, Homes: []Home{}})
	if err != nil {
		t.Fatal(err)
	}
	got, err := svc.SessionUsage("claude", home, "/w", sid)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Found || got.Input != 190 || got.Output != 19 || got.Requests != 4 || got.Total != 209 {
		t.Fatalf("SessionUsage = %+v, want input=190 output=19 requests=4 total=209", got)
	}
	wantCost := (190*3 + 19*15) / 1e6
	if got.Cost == nil || *got.Cost != wantCost || got.CostPartial || got.Currency != "USD" {
		t.Fatalf("cost = %v partial=%v currency=%q, want %v", got.Cost, got.CostPartial, got.Currency, wantCost)
	}
}
