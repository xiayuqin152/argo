package usagestats

import (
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

	// Rotate in place to a same-size file: the prefix hash replaces it.
	old := claudeRecord("d", "2026-11-02T11:40:00+08:00", "/work/proj-a", "m1", 8, 0, 0, 0)
	writeFile(t, cf, old)
	bumpMTime(t, cf, 1)
	scan(t, svc)
	if got := svc.Summary(1).Today; got.Input != 8 {
		t.Fatalf("pre-rotation: %+v", got)
	}
	replacement := claudeRecord("e", "2026-11-02T11:41:00+08:00", "/work/proj-a", "m1", 9, 0, 0, 0)
	if len(replacement) != len(old) {
		t.Fatalf("test fixture must keep the same size: %d != %d", len(replacement), len(old))
	}
	writeFile(t, cf, replacement)
	// Guarantee a visible mtime change even on a coarse filesystem.
	bumpMTime(t, cf, 2)
	scan(t, svc)
	if got := svc.Summary(1).Today; got.Requests != 1 || got.Input != 9 {
		t.Fatalf("rotation: %+v", got)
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

func TestCodexSnapshotSurvivesIncrementalCache(t *testing.T) {
	base := t.TempDir()
	claude, codex := filepath.Join(base, "claude"), filepath.Join(base, "codex")
	xf := filepath.Join(codex, "sessions", "2026", "11", "02", "rollout-s1.jsonl")
	writeFile(t, xf,
		codexMeta("2026-11-02T10:00:00+08:00", "/work/proj-b", "gpt-5-codex")+
			codexTokensCumulative("2026-11-02T10:00:00+08:00", 1000, 200, 100, 1000, 200, 100))
	state := filepath.Join(t.TempDir(), "state", "usage-stats.json")
	opts := Options{
		StateFile: state, Location: fixedNow().Location(), Now: fixedNow,
		Homes: []Home{{Path: claude, Engine: "claude", Label: "Claude Code"}, {Path: codex, Engine: "codex", Label: "Codex"}},
		Projects: func() ([]Project, error) {
			return []Project{{Name: "项目 B", Roots: []string{"/work/proj-b"}}}, nil
		},
	}
	svc, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	scan(t, svc)
	if got := svc.Summary(1).Today; got.Requests != 1 || got.Input != 800 || got.CacheRead != 200 {
		t.Fatalf("first scan: %+v", got)
	}

	// A fresh process loads the stored snapshot; an appended duplicate after
	// the previous offset must still be skipped.
	svc2, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	appendFile(t, xf, codexTokensCumulative("2026-11-02T10:01:00+08:00", 1000, 200, 100, 1000, 200, 100))
	scan(t, svc2)
	if got := svc2.Summary(1).Today; got.Requests != 1 || got.Input != 800 || got.CacheRead != 200 {
		t.Fatalf("duplicate after cache reload: %+v", got)
	}

	// A real advance is still counted.
	appendFile(t, xf, codexTokensCumulative("2026-11-02T10:02:00+08:00", 500, 100, 50, 1500, 300, 150))
	scan(t, svc2)
	if got := svc2.Summary(1).Today; got.Requests != 2 || got.Input != 1200 || got.CacheRead != 300 || got.Output != 150 {
		t.Fatalf("advance after cache reload: %+v", got)
	}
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
	// profiles.Catalog starts a background CLI probe; wait for it before the
	// private HOME is removed by TempDir cleanup.
	providers.DetectCLIsNow()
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
