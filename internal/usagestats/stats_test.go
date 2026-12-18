package usagestats

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/providers"
)

func fixedNow() time.Time {
	return time.Date(2026, 11, 2, 12, 0, 0, 0, time.FixedZone("CST", 8*3600))
}

func writeFile(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
}

func appendFile(t *testing.T, path, text string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(text); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

func line(v any) string {
	b, _ := json.Marshal(v)
	return string(b) + "\n"
}

func claudeRecord(id, stamp, cwd, model string, input, output, read, write int64) string {
	return line(map[string]any{
		"type": "assistant", "timestamp": stamp, "cwd": cwd, "uuid": "u-" + id,
		"message": map[string]any{
			"id": id, "model": model,
			"usage": map[string]any{
				"input_tokens": input, "output_tokens": output,
				"cache_read_input_tokens": read, "cache_creation_input_tokens": write,
			},
		},
	})
}

func codexMeta(stamp, cwd, model string) string {
	return line(map[string]any{"type": "session_meta", "timestamp": stamp, "payload": map[string]any{"id": "codex-session", "cwd": cwd, "model": model}})
}

func codexTurn(stamp, cwd, model string) string {
	return line(map[string]any{"type": "turn_context", "timestamp": stamp, "payload": map[string]any{"cwd": cwd, "model": model}})
}

func codexTokens(stamp string, input, cached, output int64) string {
	return line(map[string]any{
		"type": "event_msg", "timestamp": stamp,
		"payload": map[string]any{"type": "token_count", "info": map[string]any{"last_token_usage": map[string]any{
			"input_tokens": input, "cached_input_tokens": cached, "output_tokens": output,
			"total_tokens": input + output,
		}}},
	})
}

// codexTokensCumulative adds the cumulative total_token_usage snapshot Codex
// writes alongside each per-call delta. A repeated snapshot is one call.
func codexTokensCumulative(stamp string, input, cached, output, cumInput, cumCached, cumOutput int64) string {
	return line(map[string]any{
		"type": "event_msg", "timestamp": stamp,
		"payload": map[string]any{"type": "token_count", "info": map[string]any{
			"last_token_usage": map[string]any{
				"input_tokens": input, "cached_input_tokens": cached,
				"output_tokens": output, "total_tokens": input + output,
			},
			"total_token_usage": map[string]any{
				"input_tokens": cumInput, "cached_input_tokens": cumCached,
				"output_tokens": cumOutput, "total_tokens": cumInput + cumOutput,
			},
		}},
	})
}

func newTestService(t *testing.T, claudeHome, codexHome, config string) *Service {
	t.Helper()
	state := filepath.Join(t.TempDir(), "state", "usage-stats.json")
	svc, err := New(Options{
		StateFile:  state,
		ConfigFile: config,
		Location:   fixedNow().Location(),
		Now:        fixedNow,
		Homes: []Home{
			{Path: claudeHome, Engine: "claude", Label: "Claude Code"},
			{Path: codexHome, Engine: "codex", Label: "Codex"},
		},
		Projects: func() ([]Project, error) {
			return []Project{
				{Name: "项目 A", Roots: []string{"/work/proj-a"}},
				{Name: "项目 B", Roots: []string{"/work/proj-b"}},
			}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return svc
}

func scan(t *testing.T, svc *Service) {
	t.Helper()
	if err := svc.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestSummaryAggregatesNativeTranscripts(t *testing.T) {
	base := t.TempDir()
	claude, codex := filepath.Join(base, "claude"), filepath.Join(base, "codex")
	cf := filepath.Join(claude, "projects", "-work-proj-a", "s1.jsonl")
	xf := filepath.Join(codex, "sessions", "2026", "11", "02", "rollout-s1.jsonl")
	writeFile(t, cf,
		// The same native message repeated: it is one model call.
		claudeRecord("msg-1", "2026-11-02T10:00:00+08:00", "/work/proj-a", "claude-sonnet-4-5-20250929", 1000, 500, 3000, 2000)+
			claudeRecord("msg-1", "2026-11-02T10:00:00+08:00", "/work/proj-a", "claude-sonnet-4-5-20250929", 1000, 500, 3000, 2000)+
			// Yesterday and an unattributed directory.
			claudeRecord("msg-2", "2026-11-01T10:00:00+08:00", "/work/elsewhere", "claude-sonnet-4-5-20250929", 100, 50, 0, 0),
	)
	writeFile(t, xf,
		codexMeta("2026-11-02T10:00:00+08:00", "/work/proj-b", "gpt-5-codex")+
			codexTurn("2026-11-02T10:00:00+08:00", "/work/proj-b", "gpt-5-codex")+
			codexTokens("2026-11-02T11:00:00+08:00", 2000, 500, 300)+
			codexTokens("2026-11-01T11:00:00+08:00", 200, 0, 20),
	)
	config := filepath.Join(base, "config.json")
	writeFile(t, config, `{"usage":{"currency":"USD","pricing":{`+
		`"claude-sonnet-4-5":{"input":3,"output":15,"cache_read":0.3,"cache_write":3.75},`+
		`"gpt-5-codex":{"input":1,"output":4,"cache_read":0.1}`+
		`}}}`)

	svc := newTestService(t, claude, codex, config)
	scan(t, svc)
	got := svc.Summary(7)

	if got.Today.Input != 2500 || got.Today.Output != 800 || got.Today.CacheRead != 3500 || got.Today.CacheWrite != 2000 || got.Today.Requests != 2 || got.Today.Total != 8800 {
		t.Fatalf("today bucket: %+v", got.Today)
	}
	if got.Totals.Total != 9170 || got.Totals.Requests != 4 {
		t.Fatalf("period total: %+v", got.Totals)
	}
	if len(got.Daily) != 7 || got.Daily[6].Date != "2026-11-02" || got.Daily[6].Total != 8800 || got.Daily[5].Total != 370 {
		t.Fatalf("daily: %+v", got.Daily)
	}
	if got.ByCLI[0].Name != "Claude Code" || got.ByCLI[0].Total != 6650 || got.ByCLI[1].Name != "Codex" || got.ByCLI[1].Total != 2520 {
		t.Fatalf("by cli: %+v", got.ByCLI)
	}
	if got.ByModel[0].Name != "claude-sonnet-4-5-20250929" || got.ByModel[0].Total != 6650 || got.ByModel[1].Name != "gpt-5-codex" || got.ByModel[1].Total != 2520 {
		t.Fatalf("by model: %+v", got.ByModel)
	}
	ws := map[string]int64{}
	for _, r := range got.ByWorkspace {
		ws[r.Name] = r.Total
	}
	if ws["项目 A"] != 6500 || ws["项目 B"] != 2520 || ws["其他"] != 150 {
		t.Fatalf("by workspace: %+v", got.ByWorkspace)
	}
	if !got.Pricing.Configured || got.Pricing.Currency != "USD" || got.Today.Cost == nil {
		t.Fatalf("pricing: %+v", got.Pricing)
	}
	// Claude 0.0189 + Codex 0.00275.
	if diff := math.Abs(*got.Today.Cost - 0.02165); diff > 1e-9 {
		t.Fatalf("cost = %v", *got.Today.Cost)
	}
}

func TestIncrementalAppendTruncateAndRotation(t *testing.T) {
	base := t.TempDir()
	claude, codex := filepath.Join(base, "claude"), filepath.Join(base, "codex")
	cf := filepath.Join(claude, "projects", "-work", "s1.jsonl")
	filler := line(map[string]any{"type": "user", "timestamp": "2026-11-02T09:00:00+08:00", "message": map[string]any{"role": "user", "content": strings.Repeat("x", 5000)}})
	writeFile(t, cf, filler+claudeRecord("a", "2026-11-02T10:00:00+08:00", "/work/proj-a", "m1", 10, 1, 0, 0))
	svc := newTestService(t, claude, codex, "")
	scan(t, svc)
	if got := svc.Summary(1).Today; got.Requests != 1 || got.Input != 10 {
		t.Fatalf("first scan: %+v", got)
	}

	// Append after a >4 KiB prefix: the scanner reads only the new record.
	appendFile(t, cf, claudeRecord("b", "2026-11-02T11:00:00+08:00", "/work/proj-a", "m1", 20, 2, 0, 0))
	scan(t, svc)
	if got := svc.Summary(1).Today; got.Requests != 2 || got.Input != 30 {
		t.Fatalf("append: %+v", got)
	}

	// Truncate: the old contribution is replaced, never added to.
	writeFile(t, cf, claudeRecord("c", "2026-11-02T11:30:00+08:00", "/work/proj-a", "m1", 7, 0, 0, 0))
	scan(t, svc)
	if got := svc.Summary(1).Today; got.Requests != 1 || got.Input != 7 {
		t.Fatalf("truncate: %+v", got)
	}

	// A rewrite can leave the entire first 4 KiB intact. Check both the
	// historical index and the direct read of the very same transcript.
	old := claudeRecord("d", "2026-11-02T11:40:00+08:00", "/work/proj-a", "m1", 8, 0, 0, 0)
	writeFile(t, cf, filler+old)
	bumpMTime(t, cf, 1)
	scan(t, svc)
	if got := svc.Summary(1).Today; got.Input != 8 {
		t.Fatalf("pre-rotation: %+v", got)
	}
	if got, err := svc.UsageOfFiles("claude", []string{cf}); err != nil || got.Input != 8 {
		t.Fatalf("pre-rotation session: %+v, %v", got, err)
	}
	replacement := claudeRecord("e", "2026-11-02T11:41:00+08:00", "/work/proj-a", "m1", 9, 0, 0, 0)
	if len(replacement) != len(old) {
		t.Fatalf("test fixture must keep the same size: %d != %d", len(replacement), len(old))
	}
	writeFile(t, cf, filler+replacement)
	// Guarantee a visible mtime change even on a coarse filesystem.
	bumpMTime(t, cf, 2)
	scan(t, svc)
	if got := svc.Summary(1).Today; got.Requests != 1 || got.Input != 9 {
		t.Errorf("rotation: %+v", got)
	}
	if got, err := svc.UsageOfFiles("claude", []string{cf}); err != nil || got.Input != 9 || got.Requests != 1 {
		t.Errorf("session rotation: %+v, %v", got, err)
	}
}

func bumpMTime(t *testing.T, path string, seconds int) {
	t.Helper()
	stamp := time.Now().Add(time.Duration(seconds) * time.Second)
	if err := os.Chtimes(path, stamp, stamp); err != nil {
		t.Fatal(err)
	}
}

func TestCachePersistsAndDeduplicatesAcrossFiles(t *testing.T) {
	base := t.TempDir()
	claude, codex := filepath.Join(base, "claude"), filepath.Join(base, "codex")
	dir := filepath.Join(claude, "projects", "-work", "s1")
	cf := filepath.Join(dir, "main.jsonl")
	other := filepath.Join(dir, "subagents", "agent-one.jsonl")
	// The same native message copied into two transcripts is one call.
	rec := claudeRecord("shared", "2026-11-02T10:00:00+08:00", "/work/proj-a", "m1", 100, 10, 0, 0)
	writeFile(t, cf, rec)
	writeFile(t, other, rec)
	state := filepath.Join(t.TempDir(), "state", "usage-stats.json")
	opts := Options{
		StateFile: state, Location: fixedNow().Location(), Now: fixedNow,
		Homes: []Home{{Path: claude, Engine: "claude", Label: "Claude Code"}, {Path: codex, Engine: "codex", Label: "Codex"}},
	}
	svc, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	scan(t, svc)
	if got := svc.Summary(1).Today; got.Requests != 1 || got.Input != 100 {
		t.Fatalf("cross-file dedup: %+v", got)
	}
	b, err := os.ReadFile(state)
	if err != nil {
		t.Fatal(err)
	}
	var cache cacheFile
	if err := json.Unmarshal(b, &cache); err != nil {
		t.Fatal(err)
	}
	if len(cache.Files) != 2 {
		t.Fatalf("cache files: %d", len(cache.Files))
	}
	for path, st := range cache.Files {
		if st.Offset == 0 {
			t.Fatalf("%s has no offset", path)
		}
	}

	// A fresh process reuses the offsets; appending still counts exactly once.
	svc2, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	appendFile(t, cf, claudeRecord("new", "2026-11-02T11:00:00+08:00", "/work/proj-a", "m1", 50, 5, 0, 0))
	scan(t, svc2)
	if got := svc2.Summary(1).Today; got.Requests != 2 || got.Input != 150 {
		t.Fatalf("cache reload: %+v", got)
	}
}

func TestCrossDayBoundaryUsesLocalTimezone(t *testing.T) {
	base := t.TempDir()
	claude, codex := filepath.Join(base, "claude"), filepath.Join(base, "codex")
	cf := filepath.Join(claude, "projects", "-work", "s1.jsonl")
	writeFile(t, cf,
		claudeRecord("before", "2026-11-01T15:59:59Z", "/work/proj-a", "m1", 1, 0, 0, 0)+
			claudeRecord("after", "2026-11-01T16:00:00Z", "/work/proj-a", "m1", 2, 0, 0, 0),
	)
	svc := newTestService(t, claude, codex, "")
	scan(t, svc)
	got := svc.Summary(2)
	if got.Daily[0].Date != "2026-11-01" || got.Daily[0].Input != 1 {
		t.Fatalf("before midnight: %+v", got.Daily[0])
	}
	if got.Daily[1].Date != "2026-11-02" || got.Daily[1].Input != 2 {
		t.Fatalf("after midnight: %+v", got.Daily[1])
	}
}

func TestRangeSelectsLocalCalendarDays(t *testing.T) {
	base := t.TempDir()
	claude, codex := filepath.Join(base, "claude"), filepath.Join(base, "codex")
	cf := filepath.Join(claude, "projects", "-work", "s1.jsonl")
	writeFile(t, cf,
		claudeRecord("d1", "2026-11-01T10:00:00+08:00", "/work/proj-a", "m1", 1, 0, 0, 0)+
			claudeRecord("d2", "2026-11-02T10:00:00+08:00", "/work/proj-a", "m1", 2, 0, 0, 0),
	)
	svc := newTestService(t, claude, codex, "")
	scan(t, svc)
	loc := fixedNow().Location()
	from := time.Date(2026, 11, 1, 12, 0, 0, 0, loc)
	to := time.Date(2026, 11, 2, 0, 0, 0, 0, loc)
	got := svc.Range(from, to)
	if got.Totals.Input != 1 || len(got.Daily) != 1 || got.Daily[0].Date != "2026-11-01" {
		t.Fatalf("range ending at midnight: %+v", got)
	}
	got = svc.Range(from, to.Add(24*time.Hour))
	if got.Totals.Input != 3 || len(got.Daily) != 2 {
		t.Fatalf("two-day range: %+v", got)
	}
}

func TestRangeOutOfRetentionAndEmptyIntervals(t *testing.T) {
	base := t.TempDir()
	claude, codex := filepath.Join(base, "claude"), filepath.Join(base, "codex")
	cf := filepath.Join(claude, "projects", "-work", "s1.jsonl")
	// fixedNow is 2026-11-02 12:00 +08:00; 31-day retention starts at 2026-10-03.
	writeFile(t, cf,
		claudeRecord("earliest", "2026-10-03T10:00:00+08:00", "/work/proj-a", "claude-sonnet-4-5-20250929", 1000, 500, 0, 0)+
			claudeRecord("second", "2026-10-04T10:00:00+08:00", "/work/elsewhere", "claude-sonnet-4-5-20250929", 200, 100, 0, 0)+
			claudeRecord("today", "2026-11-02T10:00:00+08:00", "/work/proj-a", "claude-sonnet-4-5-20250929", 300, 50, 0, 0),
	)
	config := filepath.Join(base, "config.json")
	writeFile(t, config, `{"usage":{"currency":"USD","pricing":{"claude-sonnet-4-5":{"input":3,"output":15}}}}`)

	svc := newTestService(t, claude, codex, config)
	defer svc.Close()
	scan(t, svc)
	loc := fixedNow().Location()

	assertEmpty := func(name string, got Summary) {
		t.Helper()
		if got.Days != 0 || got.FirstDay != "" || got.TodayDate != "2026-11-02" || len(got.Daily) != 0 {
			t.Fatalf("%s: span = days:%d firstDay:%q todayDate:%q daily:%d", name, got.Days, got.FirstDay, got.TodayDate, len(got.Daily))
		}
		if got.Totals != (Bucket{}) || got.Today != (Bucket{}) {
			t.Fatalf("%s: totals=%+v today=%+v, want zero buckets", name, got.Totals, got.Today)
		}
		if len(got.ByCLI) != 0 || len(got.ByModel) != 0 || len(got.ByWorkspace) != 0 || len(got.ByAgent) != 0 || len(got.ByOther) != 0 {
			t.Fatalf("%s: non-empty rankings cli=%d model=%d ws=%d agent=%d other=%d", name, len(got.ByCLI), len(got.ByModel), len(got.ByWorkspace), len(got.ByAgent), len(got.ByOther))
		}
	}

	// Wholly before retention (must not fabricate earliest day's usage).
	assertEmpty("before-retention", svc.Range(
		time.Date(2026, 9, 1, 0, 0, 0, 0, loc),
		time.Date(2026, 9, 2, 0, 0, 0, 0, loc),
	))
	assertEmpty("ending-at-earliest-midnight", svc.RangeWithin(
		time.Date(2026, 10, 1, 0, 0, 0, 0, loc),
		time.Date(2026, 10, 3, 0, 0, 0, 0, loc),
		[]string{"/work/proj-a"},
	))
	// Pre-1970 / zero times must not wrap uint32 day numbers.
	assertEmpty("pre-1970", svc.Range(
		time.Time{},
		time.Date(1969, 12, 31, 12, 0, 0, 0, loc),
	))
	// Wholly in the future.
	assertEmpty("future-next-day", svc.Range(
		time.Date(2026, 11, 3, 0, 0, 0, 0, loc),
		time.Date(2026, 11, 4, 0, 0, 0, 0, loc),
	))
	assertEmpty("future-far", svc.Range(
		time.Date(2026, 11, 10, 0, 0, 0, 0, loc),
		time.Date(2026, 11, 11, 0, 0, 0, 0, loc),
	))
	// Empty and inverted half-open ranges.
	midnight := time.Date(2026, 11, 2, 0, 0, 0, 0, loc)
	noon := time.Date(2026, 11, 2, 12, 0, 0, 0, loc)
	assertEmpty("empty-midnight", svc.Range(midnight, midnight))
	assertEmpty("empty-noon", svc.Range(noon, noon))
	assertEmpty("inverted", svc.Range(noon, midnight))

	// Partially overlapping retention start returns only [earliest, last].
	partial := svc.Range(
		time.Date(2026, 9, 25, 0, 0, 0, 0, loc),
		time.Date(2026, 10, 5, 0, 0, 0, 0, loc),
	)
	if partial.Days != 2 || partial.FirstDay != "2026-10-03" || len(partial.Daily) != 2 ||
		partial.Daily[0].Date != "2026-10-03" || partial.Daily[1].Date != "2026-10-04" ||
		partial.Totals.Input != 1200 || partial.Totals.Output != 600 || partial.Totals.Requests != 2 || partial.Totals.Cost == nil {
		t.Fatalf("partial overlap before retention: %+v", partial)
	}

	// Pre-1970 start extending into retention clamps firstDay to earliest without wraparound.
	fromZero := svc.Range(time.Time{}, time.Date(2026, 10, 4, 0, 0, 0, 0, loc))
	if fromZero.Days != 1 || fromZero.FirstDay != "2026-10-03" || len(fromZero.Daily) != 1 ||
		fromZero.Totals.Input != 1000 || fromZero.Totals.Output != 500 || fromZero.Totals.Cost == nil {
		t.Fatalf("zero-time start overlapping retention: %+v", fromZero)
	}

	// Partially overlapping future clamps lastDay to today.
	futureOverlap := svc.Range(
		time.Date(2026, 11, 2, 0, 0, 0, 0, loc),
		time.Date(2026, 11, 5, 0, 0, 0, 0, loc),
	)
	if futureOverlap.Days != 1 || futureOverlap.FirstDay != "2026-11-02" || len(futureOverlap.Daily) != 1 ||
		futureOverlap.Totals.Input != 300 || futureOverlap.Totals.Output != 50 || futureOverlap.Totals.Cost == nil {
		t.Fatalf("partial overlap into future: %+v", futureOverlap)
	}
}

func TestCodexTokenCountWithoutSplitUsesTotal(t *testing.T) {
	base := t.TempDir()
	claude, codex := filepath.Join(base, "claude"), filepath.Join(base, "codex")
	xf := filepath.Join(codex, "sessions", "2026", "11", "02", "rollout-s1.jsonl")
	writeFile(t, xf,
		codexMeta("2026-11-02T10:00:00+08:00", "/work/proj-b", "gpt-5")+
			line(map[string]any{"type": "event_msg", "timestamp": "2026-11-02T11:00:00+08:00", "payload": map[string]any{
				"type": "token_count", "info": map[string]any{"last_token_usage": map[string]any{"total_tokens": 1234}},
			}}),
	)
	svc := newTestService(t, claude, codex, "")
	scan(t, svc)
	if got := svc.Summary(1).Today; got.Input != 1234 || got.Output != 0 {
		t.Fatalf("total-only codex record: %+v", got)
	}
}

func TestCodexRepeatedSnapshotAcrossFilesAndDays(t *testing.T) {
	base := t.TempDir()
	claude, codex := filepath.Join(base, "claude"), filepath.Join(base, "codex")
	a := filepath.Join(codex, "sessions", "2026", "11", "02", "rollout-a.jsonl")
	b := filepath.Join(codex, "sessions", "2026", "11", "02", "rollout-b.jsonl")
	// A: one call before midnight, its duplicate just after midnight (same
	// cumulative snapshot), then a real new call. B is a separate session with
	// the same cumulative numbers as A's last call: file-local history must
	// not make B look like a duplicate.
	writeFile(t, a,
		codexMeta("2026-11-01T23:00:00+08:00", "/work/proj-b", "gpt-5-codex")+
			codexTokensCumulative("2026-11-01T23:59:00+08:00", 500, 0, 50, 500, 0, 50)+
			codexTokensCumulative("2026-11-02T00:00:00+08:00", 500, 0, 50, 500, 0, 50)+
			codexTokensCumulative("2026-11-02T10:00:00+08:00", 500, 0, 50, 1000, 0, 100))
	writeFile(t, b,
		codexMeta("2026-11-02T11:00:00+08:00", "/work/proj-b", "gpt-5-codex")+
			codexTokensCumulative("2026-11-02T11:00:00+08:00", 1000, 0, 100, 1000, 0, 100)+
			codexTokensCumulative("2026-11-02T11:01:00+08:00", 1000, 0, 100, 1000, 0, 100))

	svc := newTestService(t, claude, codex, "")
	scan(t, svc)
	got := svc.Summary(2)
	if got.Daily[0].Date != "2026-11-01" || got.Daily[0].Requests != 1 || got.Daily[0].Input != 500 || got.Daily[0].Output != 50 {
		t.Fatalf("before midnight: %+v", got.Daily[0])
	}
	if got.Daily[1].Date != "2026-11-02" || got.Daily[1].Requests != 2 || got.Daily[1].Input != 1500 || got.Daily[1].Output != 150 {
		t.Fatalf("after midnight and second file: %+v", got.Daily[1])
	}
	if got.Totals.Requests != 3 || got.Totals.Total != 2200 {
		t.Fatalf("totals: %+v", got.Totals)
	}
}

func TestCodexSubagentCacheUpgrade(t *testing.T) {
	claude, home := t.TempDir(), t.TempDir()
	dir := filepath.Join(home, "sessions", "2026", "11", "02")
	root, child := filepath.Join(dir, "rollout-root.jsonl"), filepath.Join(dir, "rollout-child.jsonl")
	other := filepath.Join(claude, "projects", "p", "main.jsonl")
	const stamp = "2026-11-02T10:00:00+08:00"
	parentCall := `{"ordinal":2,` + codexTokensCumulative(stamp, 10, 5, 7, 10, 5, 7)[1:]
	writeFile(t, root, codexMeta(stamp, "/root", "A")+parentCall)
	writeFile(t, child, line(map[string]any{"type": "session_meta", "payload": map[string]any{
		"id": "child", "parent_thread_id": "codex-session", "model": "B", "subagent_history_start_ordinal": 10,
	}})+parentCall)
	writeFile(t, other, claudeRecord("m", stamp, "/other", "C", 1, 2, 3, 4))
	s := newTestService(t, claude, home, "")
	scan(t, s)
	s.Close()
	reopen := func() *Service {
		t.Helper()
		svc, err := New(s.opts)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(svc.Close)
		return svc
	}
	// The compact Claude IDs remain usable across these versions. Codex
	// indexes can contain inherited calls, replays, missing cache splits
	// or head-only checkpoints without tail verification.
	for _, version := range []int{7, 8, 9, 10, 11, 12} {
		old := readCacheFile(t, s.statePath)
		old.Version = version
		if version == 7 {
			old.Files[child].Buckets, old.Files[child].Codex = old.Files[root].Buckets, old.Files[root].Codex
		} else {
			b := &old.Files[root].Buckets[0]
			b.Input, b.CacheRead = b.Input+b.CacheRead, 0
		}
		data, err := json.Marshal(old)
		if err != nil {
			t.Fatal(err)
		}
		writeFile(t, s.statePath, string(data))
		upgraded := reopen()
		if cached := upgraded.loadCache(upgraded.loc, upgraded.tz); cached[other] == nil || cached[child] != nil || cached[root] != nil {
			t.Fatalf("v%d: expected to reuse only the Claude cursor, got %v", version, cached)
		}
		scan(t, upgraded)
		if got := upgraded.Summary(1).Totals; got.Requests != 2 || got.Total != 27 || got.CacheRead != 8 || len(upgraded.files[child].Buckets) != 0 {
			t.Fatalf("v%d: stale charge survived rebuild: %+v", version, got)
		}
		upgraded.Close()
		if saved := readCacheFile(t, s.statePath); saved.Version != cacheVersion || len(saved.Files[other].IDs) != 1 {
			t.Fatalf("v%d: missing upgraded header or compact Claude ID", version)
		}
	}
	resumed := reopen()
	scan(t, resumed)
	if !resumed.lastCacheSave.IsZero() {
		t.Fatal("unchanged index rebuilt twice")
	}
	// Resume past the header. An unnumbered copy is inherited, while
	// the boundary call belongs to B even at the parent's same total.
	own := `{"ordinal":10,` + codexTokensCumulative(stamp, 12, 1, 5, 12, 1, 5)[1:]
	appendFile(t, child, codexTokensCumulative(stamp, 8, 0, 1, 8, 0, 1)+own)
	scan(t, resumed)
	got, err := resumed.SessionUsage("codex", home, "", "child")
	buckets := resumed.files[child].Buckets
	if err != nil || got.Input != 11 || got.CacheRead != 1 || got.Output != 5 || got.Requests != 1 ||
		len(buckets) != 1 || buckets[0].Model != "B" || buckets[0].Requests != 1 || resumed.Summary(1).Totals.Total != 44 {
		t.Fatalf("child after append: %+v buckets=%+v err=%v", got, buckets, err)
	}
}

func codexUsageRecord(stamp, last, total string) string {
	return `{"type":"event_msg","timestamp":"` + stamp + `","payload":{"type":"token_count","info":{"last_token_usage":` + last + `,"total_token_usage":` + total + `}}}` + "\n"
}

func TestCodexMissingPrefixOnRestart(t *testing.T) {
	const at = "2026-11-02T00:00:01+08:00"
	const sum = `{"input_tokens":17,"output_tokens":3,"cached_input_tokens":7,"cache_write_input_tokens":3}`
	const split = `{"cached_input_tokens":3,"cache_write_input_tokens":1}`
	amount := codexUsageRecord(at, `{"input_tokens":7,"output_tokens":1}`, sum)
	detail := codexUsageRecord(at, split, sum)
	estimate := codexUsageRecord(at, split, `{"input_tokens":17,"output_tokens":3}`)
	input := codexUsageRecord(at, `{"input_tokens":7}`, sum)
	output := codexUsageRecord(at, `{"output_tokens":1}`, sum)
	cfg := writePriceConfig(t, `{"usage":{"pricing":{"B":{"input":11000000,"output":13000000,"cache_read":17000000,"cache_write":19000000}}}}`)
	for _, tc := range []struct{ name, first, second string }{
		{"split first", detail, amount},
		{"amount first", amount, detail},
		{"provisional input", estimate, amount},
		{"input then output", estimate, input + output},
		{"output then input", estimate, output + input},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			path := filepath.Join(home, "sessions", "rollout-root.jsonl")
			writeFile(t, path, codexMeta(at, "/b", "B")+tc.first)
			s := newTestService(t, t.TempDir(), home, cfg)
			scan(t, s)
			s.Close()
			saved := readCacheFile(t, s.statePath)
			if saved.Version != cacheVersion || saved.Files[path].Codex == nil {
				t.Fatal("missing cursor for the first observation")
			}
			appendFile(t, path, tc.second)
			info, err := os.Stat(path)
			if err != nil || classify(path, saved.Files[path], info, fixedNow().AddDate(0, 0, -30)) != actionAppend {
				t.Fatalf("expected a current-version append, stat=%v", err)
			}
			for _, version := range []int{9, 10, 11, 12, cacheVersion} {
				// Reopen the same first observation for each version. The
				// older versions must rebuild, the current one must resume.
				saved.Version = version
				data, err := json.Marshal(saved)
				if err != nil {
					t.Fatal(err)
				}
				writeFile(t, s.statePath, string(data))
				for pass := 0; pass < 2; pass++ {
					s, err = New(s.opts)
					if err != nil {
						t.Fatal(err)
					}
					scan(t, s)
					session, err := s.UsageOfFiles("codex", []string{path})
					for _, b := range []Bucket{s.Summary(1).Totals, session.Bucket} {
						if err != nil || b.Requests != 1 || b.Total != 8 || b.Input != 3 || b.Output != 1 ||
							b.CacheRead != 3 || b.CacheWrite != 1 || b.Cost == nil || *b.Cost != 116 || b.CostPartial {
							t.Fatalf("v%d pass %d: bill=%s err=%v", version, pass, line(b), err)
						}
					}
					s.Close()
					if pass == 1 && !s.lastCacheSave.IsZero() {
						t.Fatalf("v%d: unchanged file was rebuilt", version)
					}
				}
			}
		})
	}
}

func TestCodexReplayAndLateRepricing(t *testing.T) {
	const yesterday, today = "2026-11-01T23:59:59+08:00", "2026-11-02T00:00:01+08:00"
	const raw = `{"input_tokens":10,"output_tokens":2}`
	const b = `{"input_tokens":7,"output_tokens":1,"cached_input_tokens":3,"cache_write_input_tokens":1}`
	const detail = `{"input_tokens":10,"output_tokens":2,"cached_input_tokens":4,"cache_write_input_tokens":2}`
	const prices = `{"usage":{"pricing":{
		"A":{"input":1000000,"output":2000000,"cache_read":3000000,"cache_write":5000000},
		"B":{"input":11000000,"output":13000000,"cache_read":17000000,"cache_write":19000000}
	}}}`
	config := writePriceConfig(t, prices)
	home := t.TempDir()
	path := filepath.Join(home, "sessions", "rollout-root.jsonl")
	numbered := func(n, record string) string { return `{"ordinal":` + n + "," + record[1:] }
	writeFile(t, path, codexMeta(yesterday, "/a", "A")+numbered("5", codexUsageRecord(yesterday, raw, "null"))+codexTurn(today, "/b", "B"))
	s := newTestService(t, t.TempDir(), home, config)
	check := func(requests, total int64, aCost, bCost float64) {
		t.Helper()
		scan(t, s)
		d := s.Summary(2)
		session, err := s.UsageOfFiles("codex", []string{path})
		if err != nil || d.Daily[0].Requests != 1 || d.Daily[0].Cost == nil || *d.Daily[0].Cost != aCost ||
			bCost != 0 && (d.Today.Cost == nil || *d.Today.Cost != bCost) {
			t.Fatalf("daily charges %s err=%v", line(d.Daily), err)
		}
		for _, v := range []Bucket{d.Totals, session.Bucket} {
			if v.Requests != requests || v.Total != total || v.Cost == nil || *v.Cost != aCost+bCost || v.CostPartial {
				t.Fatalf("unexpected bill %s", line(v))
			}
		}
	}
	check(1, 12, 14, 0)
	// The first call gains a total only after B has already advanced.
	// Replaying both must preserve their models and the higher balance.
	second := numbered("7", codexUsageRecord(today, b, `{"total_tokens":20}`))
	appendFile(t, path, second)
	check(2, 20, 14, 116)
	appendFile(t, path, numbered("5", codexUsageRecord(today, raw, raw))+
		second+
		numbered("8", codexUsageRecord(today, raw, raw))+codexUsageRecord(today, b, `{"total_tokens":28}`))
	check(3, 28, 14, 232)
	s.Close()
	var err error
	s, err = New(s.opts)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	late := `{"type":"token_usage_record","timestamp":"` + today + `","payload":{"response_id":"a","usage":` + detail + `,"thread_token_usage":{"total_tokens":12}}}` + "\n"
	appendFile(t, path, late+late)
	check(3, 28, 30, 232)
	replaceFileKeepingMTime(t, config, strings.Replace(prices, `"cache_read":3000000`, `"cache_read":7000000`, 1))
	check(3, 28, 46, 232)
	appendFile(t, path, `{"type":"token_usage_record","payload":{"response_id":"a","usage":{"cached_input_tokens":0}}}`+"\n")
	check(3, 28, 22, 232)
}

func TestCodexSameInodeRegrowthAndCTime(t *testing.T) {
	const at = "2026-11-02T10:00:00+08:00"
	home := t.TempDir()
	path := filepath.Join(home, "sessions", "rollout-regrowth.jsonl")
	// Header exceeds headBytes (4096) so a head-only hash cannot distinguish
	// a same-inode truncate-and-regrowth that keeps the header intact.
	header := `{"type":"session_meta","timestamp":"` + at + `","payload":{"id":"root","cwd":"/a","model":"A","pad":"` + strings.Repeat("x", 4600) + `"}}` + "\n"
	tail := `{"type":"response_item","timestamp":"` + at + `","payload":{"type":"message","pad":"` + strings.Repeat("z", 120) + `"}}` + "\n"
	firstCall := codexUsageRecord(at, `{"input_tokens":10,"output_tokens":2}`, `{"input_tokens":10,"output_tokens":2,"total_tokens":12}`)
	secondCall := codexUsageRecord(at, `{"input_tokens":20,"output_tokens":5}`, `{"input_tokens":20,"output_tokens":5,"total_tokens":25}`)
	thirdCall := codexUsageRecord(at, `{"input_tokens":30,"output_tokens":5}`, `{"input_tokens":30,"output_tokens":5,"total_tokens":35}`)

	writeFile(t, path, header+firstCall+tail)
	beforeInfo, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	s := newTestService(t, t.TempDir(), home, "")
	check := func(svc *Service, wantReq, wantIn, wantOut int64) {
		t.Helper()
		scan(t, svc)
		daily := svc.Summary(1).Today
		session, err := svc.UsageOfFiles("codex", []string{path})
		if err != nil || daily.Requests != wantReq || daily.Input != wantIn || daily.Output != wantOut || session.Bucket != daily {
			t.Fatalf("daily=%+v session=%+v err=%v, want req=%d in=%d out=%d", daily, session.Bucket, err, wantReq, wantIn, wantOut)
		}
	}
	check(s, 1, 10, 2)
	s.Close()

	saved := readCacheFile(t, s.statePath)
	st := saved.Files[path]
	if st == nil || st.CTime == 0 || st.CTime != providers.StampTranscript(beforeInfo).CTime {
		t.Fatalf("missing or wrong CTime in cache: %+v want %d", st, providers.StampTranscript(beforeInfo).CTime)
	}
	// Verify appendFileState matches fileStateWire byte-for-byte with non-zero CTime.
	wantWire, err := json.Marshal(fileStateWire{
		Engine: st.Engine, Label: st.Label, Identity: st.Identity, Offset: st.Offset, Size: st.Size,
		MTimeNS: st.MTime.UnixNano(), CTimeNS: st.CTime, Head: st.Head, Model: st.Model, CWD: st.CWD,
		Buckets: st.Buckets, Errors: st.Errors, Codex: st.Codex, Claude: st.Claude,
	})
	if err != nil {
		t.Fatal(err)
	}
	gotWire, _, err := appendFileState(nil, st, nil)
	if err != nil || !bytes.Equal(gotWire, wantWire) {
		t.Fatalf("appendFileState CTime parity mismatch (err=%v):\n got: %s\nwant: %s", err, gotWire, wantWire)
	}
	// classifySlow must fail closed when the file cannot be read.
	if got := classifySlow(filepath.Join(t.TempDir(), "missing.jsonl"), st); got != actionReset {
		t.Fatalf("classifySlow on missing file = %v, want actionReset", got)
	}

	// Truncate in place and regrow past the old EOF with the exact same >4 KiB header.
	writeFile(t, path, header+secondCall+tail+tail)
	regrownInfo, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(beforeInfo, regrownInfo) || regrownInfo.Size() <= beforeInfo.Size() {
		t.Fatalf("expected same-inode regrowth: before=%d after=%d same=%v", beforeInfo.Size(), regrownInfo.Size(), os.SameFile(beforeInfo, regrownInfo))
	}
	if got := classify(path, st, regrownInfo, fixedNow().AddDate(0, 0, -30)); got != actionReset {
		t.Fatalf("classify after same-inode regrowth = %v, want actionReset", got)
	}

	reopened, err := New(s.opts)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	check(reopened, 1, 20, 5)

	// Same-inode, same-size, same-mtime rewrite must invalidate via CTime in classifyFast.
	sameSizeContent := header + thirdCall + tail + tail
	if int64(len(sameSizeContent)) != regrownInfo.Size() {
		t.Fatalf("same-size fixture length mismatch: %d != %d", len(sameSizeContent), regrownInfo.Size())
	}
	writeFile(t, path, sameSizeContent)
	if err := os.Chtimes(path, regrownInfo.ModTime(), regrownInfo.ModTime()); err != nil {
		t.Fatal(err)
	}
	editedInfo, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(regrownInfo, editedInfo) || editedInfo.Size() != regrownInfo.Size() || !editedInfo.ModTime().Equal(regrownInfo.ModTime()) {
		t.Fatalf("expected same inode/size/mtime edit")
	}
	if got, ok := classifyFast(reopened.files[path], editedInfo, fixedNow().AddDate(0, 0, -30)); !ok || got != actionReset {
		t.Fatalf("classifyFast on CTime-only rewrite = (%v, %v), want (actionReset, true)", got, ok)
	}
	check(reopened, 1, 30, 5)

	// Warm in-memory index and session UsageScanner must both detect regrowth.
	fourthCall := codexUsageRecord(at, `{"input_tokens":40,"output_tokens":5}`, `{"input_tokens":40,"output_tokens":5,"total_tokens":45}`)
	writeFile(t, path, header+fourthCall+tail+tail+tail)
	check(reopened, 1, 40, 5)
}

func TestCodexSparseOrdinalRestartAndAnonymousReplay(t *testing.T) {
	const at = "2026-11-02T00:00:01+08:00"
	const a = `{"input_tokens":10,"output_tokens":2,"cached_input_tokens":4,"cache_write_input_tokens":2}`
	const b = `{"input_tokens":7,"output_tokens":1,"cached_input_tokens":3,"cache_write_input_tokens":1}`
	cfg := writePriceConfig(t, `{"usage":{"pricing":{
		"A":{"input":1000000,"output":2000000,"cache_read":3000000,"cache_write":5000000},
		"B":{"input":11000000,"output":13000000,"cache_read":17000000,"cache_write":19000000}
	}}}`)
	numbered := func(n, record string) string { return `{"ordinal":` + n + "," + record[1:] }

	t.Run("sparse ordinal 5 7 5 across restart", func(t *testing.T) {
		home := t.TempDir()
		path := filepath.Join(home, "sessions", "rollout-root.jsonl")
		five := numbered("5", codexUsageRecord(at, a, "null"))
		seven := numbered("7", codexUsageRecord(at, b, "null"))
		nine := numbered("9", codexUsageRecord(at, a, "null")) // identical amounts, independent call
		writeFile(t, path, codexMeta(at, "/a", "A")+five+codexTurn(at, "/b", "B")+seven)
		s := newTestService(t, t.TempDir(), home, cfg)
		scan(t, s)
		s.Close()
		appendFile(t, path, five)
		reopened, err := New(s.opts)
		if err != nil {
			t.Fatal(err)
		}
		defer reopened.Close()
		scan(t, reopened)
		session, err := reopened.UsageOfFiles("codex", []string{path})
		for _, got := range []Bucket{reopened.Summary(1).Totals, session.Bucket} {
			if err != nil || got.Requests != 2 || got.Total != 20 || got.Cost == nil || *got.Cost != 146 || got.CostPartial {
				t.Fatalf("after 5,7,5 restart: bill=%s err=%v", line(got), err)
			}
		}
		// An independent call with identical amounts on a fresh ordinal must not be merged.
		appendFile(t, path, codexTurn(at, "/a", "A")+nine)
		scan(t, reopened)
		if got := reopened.Summary(1).Totals; got.Requests != 3 || got.Total != 32 || got.Cost == nil || *got.Cost != 176 {
			t.Fatalf("independent identical call merged: %s", line(got))
		}
	})

	t.Run("three anonymous replays across restart", func(t *testing.T) {
		home := t.TempDir()
		path := filepath.Join(home, "sessions", "rollout-anon.jsonl")
		first := codexUsageRecord(at, a, a)
		second := codexUsageRecord(at, b, `{"total_tokens":20}`)
		third := codexUsageRecord(at, b, `{"total_tokens":28}`)
		writeFile(t, path, codexMeta(at, "/a", "A")+first+codexTurn(at, "/b", "B")+second+third)
		s := newTestService(t, t.TempDir(), home, cfg)
		scan(t, s)
		s.Close()
		appendFile(t, path, first+second+third)
		reopened, err := New(s.opts)
		if err != nil {
			t.Fatal(err)
		}
		defer reopened.Close()
		scan(t, reopened)
		session, err := reopened.UsageOfFiles("codex", []string{path})
		for _, got := range []Bucket{reopened.Summary(1).Totals, session.Bucket} {
			if err != nil || got.Requests != 3 || got.Total != 28 || got.Cost == nil || *got.Cost != 262 || got.CostPartial {
				t.Fatalf("anonymous replay doubled: bill=%s err=%v", line(got), err)
			}
		}
	})

	t.Run("v11 stale 20-token missing-prefix cache upgrades without append", func(t *testing.T) {
		home := t.TempDir()
		path := filepath.Join(home, "sessions", "rollout-prefix.jsonl")
		const sum = `{"input_tokens":17,"output_tokens":3,"cached_input_tokens":7,"cache_write_input_tokens":3}`
		detail := codexUsageRecord(at, `{"cached_input_tokens":3,"cache_write_input_tokens":1}`, sum)
		amount := codexUsageRecord(at, `{"input_tokens":7,"output_tokens":1}`, sum)
		writeFile(t, path, codexMeta(at, "/b", "B")+detail+amount)
		s := newTestService(t, t.TempDir(), home, cfg)
		scan(t, s)
		s.Close()
		// Corrupt the saved cache as an old v11 index that misbilled 20 tokens.
		saved := readCacheFile(t, s.statePath)
		saved.Version = 11
		saved.Files[path].Buckets[0].Input = 13
		saved.Files[path].Buckets[0].Output = 3
		raw, err := json.Marshal(saved)
		if err != nil {
			t.Fatal(err)
		}
		writeFile(t, s.statePath, string(raw))
		upgraded, err := New(s.opts)
		if err != nil {
			t.Fatal(err)
		}
		defer upgraded.Close()
		scan(t, upgraded)
		if got := upgraded.Summary(1).Totals; got.Requests != 1 || got.Total != 8 || got.Input != 3 || got.Output != 1 ||
			got.CacheRead != 3 || got.CacheWrite != 1 || got.Cost == nil || *got.Cost != 116 {
			t.Fatalf("stale v11 20-token entry survived upgrade: %s", line(got))
		}
	})

	t.Run("resumed same-total response correction", func(t *testing.T) {
		home := t.TempDir()
		path := filepath.Join(home, "sessions", "rollout-same-total.jsonl")
		resp := func(id, usage string) string {
			return `{"type":"token_usage_record","timestamp":"` + at + `","payload":{"response_id":"` + id + `","usage":` + usage + `,"thread_token_usage":{"total_tokens":12}}}` + "\n"
		}
		writeFile(t, path, codexMeta(at, "/a", "A")+resp("one", a)+resp("two", a))
		s := newTestService(t, t.TempDir(), home, cfg)
		scan(t, s)
		if got := s.Summary(1).Totals; got.Requests != 2 || got.CacheRead != 8 || got.Cost == nil || *got.Cost != 60 {
			t.Fatalf("initial same-total: %s", line(got))
		}
		s.Close()
		appendFile(t, path, resp("one", `{"cached_input_tokens":0}`))
		reopened, err := New(s.opts)
		if err != nil {
			t.Fatal(err)
		}
		defer reopened.Close()
		scan(t, reopened)
		// Clearing "one"'s 4 cache reads moves 4 tokens from 3->1 (-8), leaving "two" intact: 60 -> 52.
		if got := reopened.Summary(1).Totals; got.Requests != 2 || got.CacheRead != 4 || got.Cost == nil || *got.Cost != 52 {
			t.Fatalf("same-total resumed correction lost: %s", line(got))
		}
	})
}

func TestCodexFlatCursorUpgrade(t *testing.T) {
	s := newTestService(t, t.TempDir(), t.TempDir(), "")
	defer s.Close()
	// Early v8 can have an extra charge even when the final call is complete.
	writeFile(t, s.statePath, `{"version":8,"tz":"CST","files":{
		"old":{"e":"codex","ct":{"t":40,"q":2}},
		"noTotal":{"e":"codex"},
		"other":{"e":"claude"}
	}}`)
	if c := s.loadCache(s.loc, s.tz); c["old"] != nil || c["noTotal"] != nil || c["other"] == nil {
		t.Fatalf("unexpected cursors after upgrade: %v", c)
	}
}

func TestCodexReplayWhileNextCallPending(t *testing.T) {
	const before = "2026-11-01T23:59:52+08:00"
	const after = "2026-11-02T00:00:02+08:00"
	const first = `{"input_tokens":16,"output_tokens":7,"cached_input_tokens":4,"cache_write_input_tokens":3,"total_tokens":23}`
	const total = `{"total_tokens":40}`
	a := codexUsageRecord(before, first, first)
	pending := codexUsageRecord(after, `{"cached_input_tokens":6,"cache_write_input_tokens":2}`, total)
	b := codexUsageRecord(after, `{"input_tokens":13,"output_tokens":4}`, total)
	home := t.TempDir()
	path := filepath.Join(home, "sessions", "2026", "11", "01", "rollout-root.jsonl")
	pad := line(map[string]string{"type": "response_item", "data": strings.Repeat("x", headBytes)})
	writeFile(t, path, codexMeta(before, "/a", "A")+pad+a+codexTurn(after, "/b", "B")+pending)
	cfg := writePriceConfig(t, `{"usage":{"pricing":{
		"A":{"input":1000000,"output":2000000,"cache_read":3000000,"cache_write":5000000},
		"B":{"input":11000000,"output":13000000,"cache_read":17000000,"cache_write":19000000}
	}}}`)
	s := newTestService(t, t.TempDir(), home, cfg)
	check := func(requests, tokens int64, yesterday, today float64) {
		t.Helper()
		scan(t, s)
		got := s.Summary(2)
		session, err := s.SessionUsage("codex", home, "", "root")
		if err != nil {
			t.Fatal(err)
		}
		for _, g := range []Bucket{got.Totals, session.Bucket} {
			if g.Requests != requests || g.Total != tokens || g.Cost == nil || *g.Cost != yesterday+today || g.CostPartial {
				t.Fatalf("want requests=%d tokens=%d cost=%g, got %+v", requests, tokens, yesterday+today, g)
			}
		}
		if d := got.Daily[0]; d.Requests != 1 || d.Total != 23 || d.Cost == nil || *d.Cost != yesterday {
			t.Fatalf("previous charge moved: %+v", got.Daily)
		}
	}
	check(1, 23, 50, 0)
	s.Close()
	var err error
	s, err = New(s.opts)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	check(1, 23, 50, 0)
	if !s.lastCacheSave.IsZero() {
		t.Fatal("unchanged pending cursor was rebuilt")
	}
	appendFile(t, path, a+pending+a+codexTurn(after, "/c", "A"))
	check(1, 23, 50, 0)
	// A provisional estimate and output still leave B's input pending.
	appendFile(t, path, codexUsageRecord(after, `{"total_tokens":17}`, total)+a)
	check(2, 40, 50, 187)
	clearSplit := codexUsageRecord(after, `{"cached_input_tokens":0,"cache_write_input_tokens":0}`, total)
	appendFile(t, path, clearSplit+a+pending+codexUsageRecord(after, `{"output_tokens":4}`, total)+a)
	check(2, 27, 50, 52)
	// A late correction belongs to yesterday's A. B still owns its split.
	previous := s.files[path].Codex
	appendFile(t, path, codexUsageRecord(after, `{"cached_input_tokens":0}`, `{"total_tokens":23}`))
	check(2, 27, 42, 52)
	if previous.Charged == nil || previous.Charged.CacheRead != 4 {
		t.Fatal("correction changed the previous index snapshot")
	}
	// Restore A's split, then finish B without repeating either charge.
	appendFile(t, path, a+b+b)
	check(2, 40, 50, 247)
	if s.files[path].Codex.Charged != nil {
		t.Fatal("completed call retained the preceding charge")
	}
	for _, bucket := range s.files[path].Buckets {
		if bucket.Model == "A" && bucket.CWD != "/a" || bucket.Model == "B" && bucket.CWD != "/b" {
			t.Fatalf("wrong directory: %+v", bucket)
		}
	}
	// Clear B's split, then charge and refine a new call under A.
	appendFile(t, path, clearSplit)
	check(2, 40, 50, 195)
	appendFile(t, path, codexTokensCumulative(after, 3, 1, 2, 32, 5, 13))
	check(3, 45, 50, 204)
	appendFile(t, path, codexTokensCumulative(after, 3, 0, 2, 32, 4, 13))
	check(3, 45, 50, 202)
}

func TestCodexLateDetailAcrossScans(t *testing.T) {
	const before = "2026-11-01T23:59:59+08:00"
	const after = "2026-11-02T00:00:01+08:00"
	const compact = `{"total_tokens":17}`
	const full = `{"input_tokens":10,"cached_input_tokens":5,"cache_write_input_tokens":2,"output_tokens":7,"total_tokens":17}`
	const partial = `{"input_tokens":10,"cached_input_tokens":5,"output_tokens":7,"total_tokens":17}`
	const split = `{"cached_input_tokens":5,"cache_write_input_tokens":2}`
	const measured = `{"input_tokens":10,"output_tokens":7,"total_tokens":17}`
	for _, tc := range []struct {
		name, first, firstTotal, detail, total string
		initialRequests                        int64
	}{
		{"compact", compact, compact, full, compact, 1},
		{"expanded", compact, compact, full, full, 1},
		{"cache_write", partial, partial, full, full, 1},
		{"cache_before_input", split, compact, measured, measured, 0},
		{"cache_with_measured_total", split, measured, measured, measured, 1},
		{"write_from_total", `{"cached_input_tokens":5}`, compact, measured, full, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			path := filepath.Join(home, "sessions", "2026", "11", "02", "rollout-s1.jsonl")
			pad := line(map[string]string{"type": "response_item", "data": strings.Repeat("x", headBytes)})
			writeFile(t, path, pad+codexTurn(before, "/work/proj-a", "A"))
			cfg := writePriceConfig(t, `{"usage":{"pricing":{"A":{"input":1000000,"output":2000000,"cache_read":3000000,"cache_write":5000000},"B":{"input":11000000}}}}`)
			// A restart can separate the initial selection from the first call.
			seed := newTestService(t, t.TempDir(), home, cfg)
			scan(t, seed)
			seed.Close()
			warm, err := New(seed.opts)
			if err != nil {
				t.Fatal(err)
			}
			defer warm.Close()
			appendFile(t, path, codexUsageRecord(before, tc.first, tc.firstTotal))
			scan(t, warm)
			if initial, err := warm.SessionUsage("codex", home, "", "s1"); err != nil || initial.Total != 17*tc.initialRequests || initial.Requests != tc.initialRequests ||
				warm.Summary(2).Totals.Requests != tc.initialRequests {
				t.Fatalf("initial session: %+v history=%+v err=%v", initial, warm.Summary(2).Totals, err)
			}
			// Persist a cursor after the model and cwd changed, inside an unfinished replay.
			detail := codexUsageRecord(after, tc.detail, tc.total)
			appendFile(t, path, codexTurn(after, "/work/proj-b", "B")+detail[:20])
			scan(t, warm)
			if err := warm.Flush(); err != nil {
				t.Fatal(err)
			}
			resumed, err := New(warm.opts)
			if err != nil {
				t.Fatal(err)
			}
			defer resumed.Close()
			scan(t, resumed)
			if !resumed.lastCacheSave.IsZero() || resumed.files[path].Offset != warm.files[path].Offset {
				t.Fatal("restart did not reuse the cursor before the partial line")
			}
			appendFile(t, path, detail[20:]+codexUsageRecord(after, partial, compact)+detail)
			info, err := os.Stat(path)
			if err != nil || classify(path, warm.files[path], info, fixedNow().AddDate(0, 0, -30)) != actionAppend {
				t.Fatalf("expected incremental read: %v", err)
			}
			cold := newTestService(t, t.TempDir(), home, cfg)
			defer cold.Close()
			for _, svc := range []*Service{warm, resumed, cold} {
				scan(t, svc)
				got := svc.Summary(2)
				buckets := svc.files[path].Buckets
				if len(buckets) != 1 || buckets[0].Model != "A" || buckets[0].CWD != "/work/proj-a" ||
					got.Daily[0].Total != 17 || got.Today.Requests != 0 {
					t.Fatalf("moved original charge: %+v days=%+v", buckets, got.Daily)
				}
				session, err := svc.SessionUsage("codex", home, "", "s1")
				if err != nil {
					t.Fatal(err)
				}
				for _, b := range []Bucket{got.Totals, session.Bucket} {
					if b.Input != 3 || b.Output != 7 || b.CacheRead != 5 || b.CacheWrite != 2 ||
						b.Total != 17 || b.Requests != 1 || b.Cost == nil || *b.Cost != 42 {
						t.Fatalf("refined charge: %+v", b)
					}
				}
			}
			// Equal raw input on a larger cumulative total is a new call.
			appendFile(t, path, codexTokensCumulative(after, 10, 0, 0, 20, 5, 7))
			scan(t, resumed)
			if got := resumed.Summary(2).Totals; got.Total != 27 || got.Requests != 2 || got.Cost == nil || *got.Cost != 152 {
				t.Fatalf("next call at B's price: %+v", got)
			}
		})
	}
}

func TestCodexLateDetailWithoutTimestamp(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, "sessions", "2026", "11", "02", "rollout-s1.jsonl")
	pad := line(map[string]string{"type": "response_item", "data": strings.Repeat("x", headBytes)})
	writeFile(t, path, pad+codexTokensCumulative("", 10, 0, 7, 10, 0, 7))
	s := newTestService(t, t.TempDir(), home, "")
	defer s.Close()
	scanAt := func(at time.Time) {
		t.Helper()
		if err := os.Chtimes(path, at, at); err != nil {
			t.Fatal(err)
		}
		scan(t, s)
	}
	scanAt(fixedNow().AddDate(0, 0, -1))
	appendFile(t, path, codexTokensCumulative("2026-11-02T03:04:05+08:00", 10, 5, 7, 10, 5, 7))
	scanAt(fixedNow())
	if d := s.Summary(2).Daily; d[0].Input != 5 || d[0].CacheRead != 5 || d[1].Input != 0 || d[1].CacheRead != 0 {
		t.Fatalf("late detail split across days: %+v", d)
	}
}

func TestCodexCacheReplayAcrossRestarts(t *testing.T) {
	const before = "2026-11-01T23:59:59+08:00"
	const after = "2026-11-02T00:00:01+08:00"
	count := func(stamp, usage string) string {
		return `{"type":"event_msg","timestamp":"` + stamp + `","payload":{"type":"token_count","info":{"last_token_usage":` + usage + `,"total_token_usage":{"total_tokens":17}}}}` + "\n"
	}
	home := t.TempDir()
	path := filepath.Join(home, "sessions", "2026", "11", "02", "rollout-root.jsonl")
	pad := line(map[string]string{"type": "response_item", "data": strings.Repeat("x", headBytes)})
	writeFile(t, path, pad+codexTurn(before, "/a", "A")+count(before, `{"total_tokens":17}`)+codexTurn(after, "/b", "B"))
	svc := newTestService(t, t.TempDir(), home, "")
	scan(t, svc)
	svc.Close()
	for _, step := range []struct {
		usage string
		want  [4]int64
	}{
		{`{"total_tokens":17,"cached_input_tokens":5,"cache_write_input_tokens":2}`, [4]int64{17}},
		{`{"input_tokens":10,"output_tokens":7}`, [4]int64{3, 7, 5, 2}},
		{`{"total_tokens":17,"input_tokens":0,"output_tokens":0,"cached_input_tokens":0}`, [4]int64{3, 7, 5, 2}},
		{`{"input_tokens":10,"output_tokens":7,"cached_input_tokens":0}`, [4]int64{8, 7, 0, 2}},
		{`{"cache_write_input_tokens":0}`, [4]int64{10, 7, 0, 0}},
	} {
		saved := readCacheFile(t, svc.statePath).Files[path]
		appendFile(t, path, count(after, step.usage))
		info, err := os.Stat(path)
		if err != nil || saved == nil || classify(path, saved, info, fixedNow().AddDate(0, 0, -30)) != actionAppend {
			t.Fatalf("expected incremental read after restart, err=%v", err)
		}
		resumed, err := New(svc.opts)
		if err != nil {
			t.Fatal(err)
		}
		scan(t, resumed)
		got := resumed.Summary(2)
		session, err := resumed.SessionUsage("codex", home, "", "root")
		resumed.Close()
		if err != nil || !session.Found || got.Today.Requests != 0 || len(got.ByModel) != 1 || got.ByModel[0].Name != "A" {
			t.Fatalf("wrong attribution: %+v err=%v", got, err)
		}
		for _, b := range []Bucket{got.Totals, session.Bucket} {
			if b.Total != 17 || b.Requests != 1 || [4]int64{b.Input, b.Output, b.CacheRead, b.CacheWrite} != step.want {
				t.Fatalf("%s: %+v want=%v", step.usage, b, step.want)
			}
		}
	}
}

func TestCodexCumulativeCacheAcrossRestarts(t *testing.T) {
	const before = "2026-11-01T23:59:59+08:00"
	const after = "2026-11-02T00:00:01+08:00"
	const first = `{"input_tokens":16,"output_tokens":7,"cached_input_tokens":4,"cache_write_input_tokens":3,"total_tokens":23}`
	const last = `{"input_tokens":10,"output_tokens":7,"total_tokens":17}`
	count := func(at, usage, total string) string {
		return `{"type":"event_msg","timestamp":"` + at + `","payload":{"type":"token_count","info":{"last_token_usage":` + usage + `,"total_token_usage":` + total + `}}}` + "\n"
	}
	home := t.TempDir()
	path := filepath.Join(home, "sessions", "2026", "11", "02", "rollout-root.jsonl")
	writeFile(t, path, codexMeta(before, "/a", "A")+line(map[string]string{"type": "response_item", "data": strings.Repeat("x", headBytes)})+
		count(before, first, first)+codexTurn(after, "/b", "B")+count(after, last, `{"total_tokens":40}`)+codexTurn(after, "/c", "C"))
	svc := newTestService(t, t.TempDir(), home, "")
	scan(t, svc)
	svc.Close()
	for _, tc := range []struct {
		total string
		want  [4]int64
	}{
		{`{"total_tokens":40,"cached_input_tokens":9,"cache_write_input_tokens":5}`, [4]int64{3, 7, 5, 2}},
		{`{"total_tokens":40,"cached_input_tokens":4}`, [4]int64{8, 7, 0, 2}},
		{`{"total_tokens":40,"cache_write_input_tokens":3}`, [4]int64{10, 7, 0, 0}},
	} {
		appendFile(t, path, count(after, last, tc.total))
		reopened, err := New(svc.opts)
		if err != nil {
			t.Fatal(err)
		}
		scan(t, reopened)
		got := reopened.Summary(2)
		session, err := reopened.SessionUsage("codex", home, "", "root")
		reopened.Close()
		b := got.Today
		if err != nil || got.Totals.Requests != 2 || got.Totals.Total != 40 || len(got.ByModel) != 2 ||
			b.Requests != 1 || [4]int64{b.Input, b.Output, b.CacheRead, b.CacheWrite} != tc.want ||
			session.Input != 9+b.Input || session.CacheRead != 4+b.CacheRead || session.CacheWrite != 3+b.CacheWrite {
			t.Fatalf("replay %s: day=%+v models=%+v session=%+v err=%v", tc.total, b, got.ByModel, session, err)
		}
	}
}

func TestCodexSnapshotSurvivesIncrementalCache(t *testing.T) {
	base := t.TempDir()
	codex := filepath.Join(base, "codex")
	xf := filepath.Join(codex, "sessions", "2026", "11", "02", "rollout-s1.jsonl")
	tokenCount := func(stamp string, last, total map[string]int64) string {
		return line(map[string]any{"type": "event_msg", "timestamp": stamp, "payload": map[string]any{
			"type": "token_count", "info": map[string]any{"last_token_usage": last, "total_token_usage": total},
		}})
	}
	first := map[string]int64{
		"input_tokens": 1000, "cached_input_tokens": 200, "cache_write_input_tokens": 500,
		"output_tokens": 100, "total_tokens": 1100,
	}
	// Pad beyond headBytes so subsequent polls take the append path.
	pad := line(map[string]any{"type": "response_item", "payload": strings.Repeat("x", headBytes)})
	writeFile(t, xf, pad+codexMeta("2026-11-02T10:00:00+08:00", "/work/proj-b", "gpt-5-codex")+
		tokenCount("2026-11-02T10:00:00+08:00", first, first))
	config := writePriceConfig(t, `{"usage":{"pricing":{
		"gpt-5-codex":{"input":2000000,"cache_read":1000000,"cache_write":4000000,"output":8000000},
		"model-b":{"input":20000000,"cache_read":10000000,"cache_write":40000000,"output":80000000}
	}}}`)
	svc := newTestService(t, filepath.Join(base, "claude"), codex, config)
	scan(t, svc)
	if err := svc.Flush(); err != nil {
		t.Fatal(err)
	}

	// Recreate v5's bucket with the cache write counted as ordinary input.
	// The transcript still matches the stored size, modification time and offset.
	old := readCacheFile(t, svc.statePath)
	old.Version = 5
	old.Files[xf].Buckets[0].Input = 800
	old.Files[xf].Buckets[0].CacheWrite = 0
	b, err := json.Marshal(old)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, svc.statePath, string(b))

	assertUsage := func(svc *Service, want Bucket, cost float64) {
		t.Helper()
		check := func(source string, got Bucket) {
			t.Helper()
			if got.Cost == nil {
				t.Fatalf("%s has no price: %+v", source, got)
			}
			if *got.Cost != cost {
				t.Fatalf("%s cost = %g, want %g", source, *got.Cost, cost)
			}
			got.Cost = nil
			if got != want {
				t.Fatalf("%s cache-write totals: %+v, want %+v", source, got, want)
			}
		}
		check("index", svc.Summary(1).Today)
		session, err := svc.SessionUsage("codex", codex, "/work/proj-b", "s1")
		if err != nil || !session.Found || session.Currency != "USD" {
			t.Fatalf("session bill: %+v, err=%v", session, err)
		}
		check("session", session.Bucket)
	}
	wantFirst := Bucket{Input: 300, CacheRead: 200, CacheWrite: 500, Output: 100, Total: 1100, Requests: 1}
	upgraded, err := New(svc.opts)
	if err != nil {
		t.Fatal(err)
	}
	scan(t, upgraded)
	assertUsage(upgraded, wantFirst, 3600)
	if err := upgraded.Flush(); err != nil {
		t.Fatal(err)
	}
	rebuilt := readCacheFile(t, svc.statePath)
	if rebuilt.Version != cacheVersion {
		t.Fatalf("rebuilt cache version = %d, want %d", rebuilt.Version, cacheVersion)
	}

	// A fresh process loads the stored snapshot; an appended duplicate after
	// the previous offset must still be skipped.
	svc2, err := New(svc.opts)
	if err != nil {
		t.Fatal(err)
	}
	appendFile(t, xf, line(map[string]any{"type": "event_msg", "timestamp": "2026-11-02T10:01:00+08:00",
		"payload": map[string]any{"type": "thread_settings_applied", "thread_settings": map[string]any{"model": "model-b"}}})+
		tokenCount("2026-11-02T10:01:00+08:00", first, first))
	info, err := os.Stat(xf)
	if err != nil {
		t.Fatal(err)
	}
	if action := classify(xf, rebuilt.Files[xf], info, fixedNow().AddDate(0, 0, -30)); action != actionAppend {
		t.Fatalf("expected incremental append, got %v", action)
	}
	scan(t, svc2)
	assertUsage(svc2, wantFirst, 3600)

	// A real advance is billed at model B's tenfold price.
	last := map[string]int64{
		"input_tokens": 500, "cached_input_tokens": 100, "cache_write_input_tokens": 300,
		"output_tokens": 50, "total_tokens": 550,
	}
	total := map[string]int64{
		"input_tokens": 1500, "cached_input_tokens": 300, "cache_write_input_tokens": 800,
		"output_tokens": 150, "total_tokens": 1650,
	}
	appendFile(t, xf, tokenCount("2026-11-02T10:02:00+08:00", last, total))
	scan(t, svc2)
	assertUsage(svc2, Bucket{Input: 400, CacheRead: 300, CacheWrite: 800, Output: 150, Total: 1650, Requests: 2}, 22600)
}

func TestDiscoverHomesMarksUndeclaredWrapper(t *testing.T) {
	base := t.TempDir()
	t.Setenv("HOME", filepath.Join(base, "home"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "config"))
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("CODEX_HOME", "")
	t.Setenv("PATH", filepath.Join(base, "bin"))
	t.Setenv("LOOM_CLI_PATH", filepath.Join(base, "noci"))
	for _, p := range []string{"bin", "noci", "home", "config/loom"} {
		if err := os.MkdirAll(filepath.Join(base, p), 0700); err != nil {
			t.Fatal(err)
		}
	}
	wrapper := filepath.Join(base, "bin", "gemcc")
	writeFile(t, wrapper, "#!/bin/sh\nexport CLAUDE_CONFIG_DIR=\"$HOME/.claude-gemini\"\nexec claude \"$@\"\n")
	if err := os.Chmod(wrapper, 0700); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(base, "config", "loom", "config.json"), `{"profiles":[`+
		`{"name":"Work Claude","engine":"claude","command":"claude","native_home":"/tmp/native-work"},`+
		`{"name":"Gem","engine":"claude","command":"gemcc"}]}`)

	homes, uncovered, warnings := discoverHomes()
	if len(warnings) != 0 {
		t.Fatalf("warnings: %v", warnings)
	}
	found := false
	for _, home := range homes {
		if home.Path == "/tmp/native-work" && home.Label == "Work Claude" {
			found = true
		}
	}
	if !found {
		t.Fatalf("declared native_home missing: %+v", homes)
	}
	if len(uncovered) != 1 || uncovered[0].Name != "Gem" || !strings.Contains(uncovered[0].Reason, "native_home") {
		t.Fatalf("uncovered: %+v", uncovered)
	}
}

func TestScanCleansTemporaryCacheFilesFromACrash(t *testing.T) {
	dir := t.TempDir()
	stale := filepath.Join(dir, ".usage-123")
	if err := os.WriteFile(stale, []byte("partial"), 0600); err != nil {
		t.Fatal(err)
	}
	keep := filepath.Join(dir, "usage-stats.json")
	if err := os.WriteFile(keep, []byte(`{"version":1,"files":{}}`), 0600); err != nil {
		t.Fatal(err)
	}
	s, err := New(Options{StateFile: keep, Homes: []Home{}, Now: time.Now})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stale); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale usage temp survived: %v", err)
	}
	if _, err := os.Stat(keep); err != nil {
		t.Fatalf("usage cache was removed: %v", err)
	}
}

// S4: the periodic scan follows demand. A page summary request marks the
// service present; after the page stops asking, an idle service stops walking
// the transcript tree.
func TestPeriodicScanFollowsDemand(t *testing.T) {
	now := fixedNow()
	svc, err := New(Options{
		StateFile: filepath.Join(t.TempDir(), "usage-stats.json"),
		Location:  now.Location(),
		Now:       func() time.Time { return now },
		Homes:     []Home{},
	})
	if err != nil {
		t.Fatal(err)
	}
	if svc.interested() {
		t.Fatal("a fresh service is not reading anything")
	}
	mux := http.NewServeMux()
	svc.Register(mux)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/api/usage/summary?days=7", nil))
	if rec.Code != http.StatusOK || !svc.interested() {
		t.Fatalf("a summary request must mark the service present: %d", rec.Code)
	}
	now = now.Add(presentTTL - time.Second)
	if !svc.interested() {
		t.Fatal("demand expired early")
	}
	now = now.Add(2 * time.Second)
	if svc.interested() {
		t.Fatal("demand outlived presentTTL")
	}
}

// F10: after an idle period the first summary scans before answering, so the
// user never sees the cache until the next 60 s poll.
func TestSummaryEnsuresFreshDataAfterIdle(t *testing.T) {
	now := fixedNow()
	svc, err := New(Options{
		StateFile: filepath.Join(t.TempDir(), "usage-stats.json"),
		Location:  now.Location(),
		Now:       func() time.Time { return now },
		Homes:     []Home{},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	primed := svc.Summary(7).LastScan
	if primed.IsZero() {
		t.Fatal("the priming scan did not record lastScan")
	}
	// No page for two minutes: no background scan, lastScan is stale.
	now = now.Add(2 * time.Minute)
	svc.EnsureFresh(context.Background())
	after := svc.Summary(7)
	if !after.LastScan.Equal(now) {
		t.Fatalf("EnsureFresh did not scan before the response: lastScan=%v want %v", after.LastScan, now)
	}
	// A second read inside the window reuses that scan.
	now = now.Add(10 * time.Second)
	svc.EnsureFresh(context.Background())
	if got := svc.Summary(7).LastScan; !got.Equal(after.LastScan) {
		t.Fatalf("a fresh scan was repeated unnecessarily: %v -> %v", after.LastScan, got)
	}
}

// F10: when a scan is already running, a reader must not queue behind it; the
// summary reports scanning and the page re-reads.
func TestEnsureFreshDoesNotWaitForRunningScan(t *testing.T) {
	now := fixedNow()
	svc, err := New(Options{
		StateFile: filepath.Join(t.TempDir(), "usage-stats.json"),
		Location:  now.Location(),
		Now:       func() time.Time { return now },
		Homes:     []Home{},
	})
	if err != nil {
		t.Fatal(err)
	}
	svc.mu.Lock()
	svc.scanning = true
	svc.mu.Unlock()
	done := make(chan struct{})
	go func() { svc.EnsureFresh(context.Background()); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("a reader blocked behind an in-flight scan")
	}
	if got := svc.Summary(7).Scanning; !got {
		t.Fatal("the summary must report the in-flight scan")
	}
}

// Independent daemons account for local transcripts. Within one index,
// Claude's message id identifies the copied call, not the session id.
// A Codex cumulative snapshot without a response id is local to its file.
func TestUsageCopiesAcrossHostsAndHomes(t *testing.T) {
	const sid = "aaaaaaaa-0000-0000-0000-000000000013"
	stamp := fixedNow().Format(time.RFC3339)
	var homes []Home
	host := func(name string, output int64) Bucket {
		dir := t.TempDir()
		writeFile(t, filepath.Join(dir, "projects", "-w", sid+".jsonl"),
			claudeRecord("shared", stamp, "/work/proj-a", "A", 0, 100, 0, 0)+
				claudeRecord(name, stamp, "/work/proj-a", "A", 0, output, 0, 0))
		snapshot := codexTokensCumulative(stamp, 10, 2, 3, 10, 2, 3)
		writeFile(t, filepath.Join(dir, "sessions", "rollout-"+sid+".jsonl"),
			codexTurn(stamp, "/work/proj-b", "B")+snapshot+snapshot)
		svc := newTestService(t, dir, dir, "")
		defer svc.Close()
		homes = append(homes, svc.opts.Homes...)
		scan(t, svc)
		return svc.Summary(1).Today
	}
	a, b := host("host-a", 20), host("host-b", 30)
	if a.Requests != 3 || b.Requests != 3 || a.Total != 133 || b.Total != 143 {
		t.Fatalf("independent local reads: a=%+v b=%+v", a, b)
	}
	svc, err := New(Options{StateFile: filepath.Join(t.TempDir(), "usage.json"), Homes: homes, Location: fixedNow().Location(), Now: fixedNow})
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()
	scan(t, svc)
	if got := svc.Summary(1).Today; got.Requests != 5 || got.Total != 176 || got.CacheRead != 4 {
		t.Fatalf("single local index: %+v", got)
	}
}
