package server

import (
	"encoding/json"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/state"
	"loom/internal/agent/store"
	agentusage "loom/internal/agent/usage"
	"loom/internal/usagestats"
)

// budgetTestRun writes a run manifest with the given budget.
func budgetTestRun(t *testing.T, ws string, b *model.Budget) model.Manifest {
	t.Helper()
	m := model.Manifest{Version: 1, ID: "budget-" + store.NewID(), WorkspaceID: ws,
		Profile: model.Profile{Name: "Fake", Engine: "claude"}, Budget: b}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	return m
}

// The budget evaluator needs the real manifest store and hub, with no
// terminal or notification transport.
func budgetTestServer(t *testing.T) *Server {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	s := &Server{}
	s.agents, s.continues, s.trust = newAgentHub(s), newContinueEngine(s), newTrustNotices()
	return s
}

func budgetRecordWriter(t *testing.T, path string) func(string) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return func(record string) {
		t.Helper()
		if _, err := f.WriteString(record + "\n"); err != nil {
			t.Fatal(err)
		}
	}
}

// Exercise the native file, Hub polls and manifest notices with the same
// two-model bill used by the history and session views.
func TestBudgetProgressCodexSparseTotals(t *testing.T) {
	if isolate(t) {
		return
	}
	s := budgetTestServer(t)
	home := t.TempDir()
	dir := filepath.Join(home, "sessions", "2026", "11", "02")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "rollout-root.jsonl")
	m := model.Manifest{ID: store.NewID(), RootSessionID: "root", CWD: home, NativeHome: home,
		Transcript: path, Profile: model.Profile{Engine: "codex"}, Budget: &model.Budget{Cost: 29997, Tokens: 19985}}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(home, "config.json")
	write(t, config, `{"usage":{"pricing":{
		"A":{"input":1000000,"output":2000000,"cache_read":250000,"cache_write":1500000},
		"B":{"input":2000000,"output":4000000,"cache_read":500000,"cache_write":3000000}
	}}}`)
	now := time.Date(2026, 11, 2, 12, 0, 0, 0, time.UTC)
	stats, err := usagestats.New(usagestats.Options{ConfigFile: config, StateFile: filepath.Join(home, "stats.json"),
		Homes: []usagestats.Home{{Engine: "codex", Path: home}}, Location: time.UTC, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	defer stats.Close()
	s.BudgetCost = stats.CostByModel
	notices := 0
	s.OnAgentBudget = func(string, string, string) { notices++ }
	appendRecord := budgetRecordWriter(t, path)
	count := func(last, total string) {
		t.Helper()
		appendRecord(`{"timestamp":"2026-11-02T10:00:00Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":` + last + `,"total_token_usage":` + total + `}}}`)
	}
	check := func(requests, fresh, gross int64, cost float64, wantNotices int) {
		t.Helper()
		v, err := s.agents.team(m.ID, "")
		if err != nil {
			t.Fatal(err)
		}
		s.agents.evaluateBudget(m.ID, v, now)
		b := v.Budget
		if b == nil || !b.CostKnown || valueOf(b.CostUsed) != cost || !b.TokensKnown ||
			b.TokensUsed != fresh || b.TokensTotal != gross || notices != wantNotices {
			t.Fatalf("budget=%+v notices=%d, want %d/%d cost=%v notices=%d", b, notices, fresh, gross, cost, wantNotices)
		}
		if err := stats.Scan(t.Context()); err != nil {
			t.Fatal(err)
		}
		session, err := stats.SessionUsage("codex", home, "", "root")
		if err != nil {
			t.Fatal(err)
		}
		summary := stats.Summary(1)
		for _, got := range []usagestats.Bucket{session.Bucket, summary.Today} {
			if got.Requests != requests || got.Total != gross || got.Total-got.CacheRead != fresh || valueOf(got.Cost) != cost || got.CostPartial {
				t.Fatalf("wrong session or history bill: %+v", got)
			}
		}
	}
	const a = `{"input_tokens":10000,"cached_input_tokens":12,"cache_write_input_tokens":4,"output_tokens":2,"total_tokens":10002}`
	const b = `{"input_tokens":10000,"cached_input_tokens":8,"cache_write_input_tokens":4,"output_tokens":2,"total_tokens":10002}`
	const sparse = `{"input_tokens":10000,"output_tokens":2}`
	appendRecord(`{"type":"session_meta","payload":{"id":"root","model":"A"}}`)
	count(`{"cached_input_tokens":12,"cache_write_input_tokens":4}`, `{"total_tokens":10002}`)
	if v, err := s.agents.team(m.ID, ""); err != nil || v.Budget == nil || v.Budget.TokensKnown || v.Budget.CostKnown {
		t.Fatalf("cache split before measured input: budget=%+v err=%v", v.Budget, err)
	}
	count(sparse, `{"total_tokens":10002}`)
	check(1, 9990, 10002, 9997, 0)
	count(a, a)
	check(1, 9990, 10002, 9997, 0)
	appendRecord(`{"type":"turn_context","payload":{"model":"B"}}`)
	count(sparse, sparse)
	check(1, 9990, 10002, 9997, 0)
	// A costs 9984 + 4 + 3 + 6. B costs 19976 + 8 + 4 + 12.
	// Its last usage exactly accounts for the cumulative increase.
	count(b, `{"input_tokens":20000,"output_tokens":4,"total_tokens":20004}`)
	check(2, 19984, 20004, 29997, 1)
	count(sparse, `{"total_tokens":20004}`)
	s.agents.forget(nil)
	check(2, 19984, 20004, 29997, 1)
	parts := stats.Summary(1).ByModel
	if len(parts) != 2 || parts[0].Name != "A" || valueOf(parts[0].Cost) != 9997 ||
		parts[1].Name != "B" || valueOf(parts[1].Cost) != 20000 {
		t.Fatalf("model charges = %+v", parts)
	}
	saved, err := store.Manifest(m.ID)
	if err != nil || saved.Budget == nil || saved.Budget.Notice == nil || saved.Budget.Notice.Kind != model.BudgetCost || saved.Budget.Notice.Value != 29997 {
		t.Fatalf("persisted budget=%+v, err=%v", saved.Budget, err)
	}
	// Only B is corrected. Removing its cache write reduces the cost by
	// four. Clearing its read moves eight tokens across the fresh limit.
	count(`{"cache_write_input_tokens":0}`, `{"total_tokens":20004}`)
	check(2, 19984, 20004, 29993, 1)
	count(`{"cached_input_tokens":0}`, `{"total_tokens":20004}`)
	check(2, 19992, 20004, 30005, 2)
	s.agents.forget(nil)
	check(2, 19992, 20004, 30005, 2)
	saved, err = store.Manifest(m.ID)
	if err != nil || saved.Budget == nil || saved.Budget.Notice == nil || saved.Budget.Notice.Kind != model.BudgetTokens || saved.Budget.Notice.Value != 19992 {
		t.Fatalf("corrected budget=%+v, err=%v", saved.Budget, err)
	}
}

// Compare the incremental and rebuilt budget against the same native
// file's day bucket and session. A correction must not move a request.
func codexBudgetLedger(t *testing.T, bRead string) (func(string), func(int64, int64, int64, int64, float64)) {
	t.Helper()
	s := budgetTestServer(t)
	home := t.TempDir()
	path := filepath.Join(home, "sessions", "rollout-root.jsonl")
	m := model.Manifest{ID: store.NewID(), RootSessionID: "root", CWD: home, NativeHome: home, Transcript: path, Profile: model.Profile{Engine: "codex"}, Budget: &model.Budget{Cost: 200}}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(home, "config.json")
	write(t, cfg, `{"usage":{"pricing":{
		"A":{"input":1000000,"output":2000000,"cache_read":3000000,"cache_write":5000000},
		"B":{"input":11000000,"output":13000000,"cache_read":`+bRead+`,"cache_write":19000000}
	}}}`)
	stats, err := usagestats.New(usagestats.Options{ConfigFile: cfg, StateFile: filepath.Join(home, "usage.json"), Homes: []usagestats.Home{{Engine: "codex", Path: home}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stats.Close)
	s.BudgetCost = stats.CostByModel
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	appendRecord := budgetRecordWriter(t, path)
	appendRecord(`{"type":"session_meta","payload":{"id":"root","model":"A"}}`)
	check := func(requests, total, read, write int64, cost float64) {
		t.Helper()
		for pass := 0; pass < 2; pass++ {
			if pass == 1 {
				s.agents.forget(nil)
			}
			v, err := s.agents.team(m.ID, "")
			if err != nil || v.Budget == nil || !v.Budget.CostKnown || valueOf(v.Budget.CostUsed) != cost || v.Budget.TokensTotal != total || v.Budget.TokensUsed != total-read {
				t.Fatalf("pass %d: budget=%+v want %g err=%v", pass, v.Budget, cost, err)
			}
		}
		if err := stats.Scan(t.Context()); err != nil {
			t.Fatal(err)
		}
		session, err := stats.UsageOfFiles("codex", []string{path})
		for _, b := range []usagestats.Bucket{stats.Summary(1).Totals, session.Bucket} {
			if err != nil || b.Requests != requests || b.Total != total || b.CacheRead != read || b.CacheWrite != write || valueOf(b.Cost) != cost || b.CostPartial {
				t.Fatalf("bill=%+v want %g err=%v", b, cost, err)
			}
		}
	}
	return appendRecord, check
}

// Moving a previously reported hit from A to B changes the price even
// though the native cumulative token counts do not change.
func TestBudgetCodexEarlierCacheCorrection(t *testing.T) {
	if isolate(t) {
		return
	}
	appendRecord, check := codexBudgetLedger(t, "23000000")
	const a = `{"type":"event_msg","ordinal":5,"payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":10,"output_tokens":7,"cached_input_tokens":5,"cache_write_input_tokens":2},"total_token_usage":{"total_tokens":17}}}}`
	const b = `{"type":"event_msg","ordinal":7,"payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":10,"output_tokens":0},"total_token_usage":{"total_tokens":27,"cached_input_tokens":5,"cache_write_input_tokens":2}}}}`
	appendRecord(a)
	appendRecord(`{"type":"turn_context","payload":{"model":"B"}}`)
	appendRecord(b)
	check(2, 27, 5, 2, 152) // A 42, B 110
	const fix = `{"type":"event_msg","ordinal":5,"payload":{"type":"token_count","info":{"last_token_usage":{"cached_input_tokens":0},"total_token_usage":{"total_tokens":17}}}}`
	appendRecord(fix)
	check(2, 27, 5, 2, 202) // A 32, B 170
	appendRecord(a)
	appendRecord(b)
	check(2, 27, 5, 2, 202)
	// A cumulative reading below the current prefix becomes usable
	// when the downward correction to that prefix arrives.
	appendRecord(strings.Replace(fix, `"cached_input_tokens":0`, `"cached_input_tokens":5`, 1))
	appendRecord(strings.Replace(b, `"cached_input_tokens":5`, `"cached_input_tokens":3`, 1))
	appendRecord(fix)
	check(2, 27, 3, 2, 178) // A 32, B 146
}

func TestBudgetCodexLateResponse(t *testing.T) {
	if isolate(t) {
		return
	}
	appendRecord, check := codexBudgetLedger(t, "17000000")
	const a = `{"type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":10,"output_tokens":2},"total_token_usage":{"total_tokens":12}}}}`
	const b = `{"type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":7,"output_tokens":1,"cached_input_tokens":3,"cache_write_input_tokens":1},"total_token_usage":{"total_tokens":20}}}}`
	const late = `{"type":"token_usage_record","payload":{"response_id":"first","usage":{"input_tokens":10,"output_tokens":2,"cached_input_tokens":4,"cache_write_input_tokens":2},"thread_token_usage":{"total_tokens":12}}}`
	appendRecord(a)
	appendRecord(`{"type":"turn_context","payload":{"model":"B"}}`)
	appendRecord(b)
	appendRecord(strings.Replace(b, "20", "28", 1))
	check(3, 28, 6, 2, 246)
	appendRecord(late)
	check(3, 28, 10, 4, 262)
	appendRecord(late)
	appendRecord(a)
	appendRecord(b)
	check(3, 28, 10, 4, 262)
}

func TestBudgetCodexBackfillAndSubagentSplitDays(t *testing.T) {
	if isolate(t) {
		return
	}
	const yesterday = "2026-11-01T23:59:50Z"
	const today = "2026-11-02T00:00:10Z"
	now := time.Date(2026, 11, 2, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name          string
		first, second string
	}{
		{"input then output", `{"input_tokens":10}`, `{"output_tokens":2}`},
		{"output then input", `{"output_tokens":2}`, `{"input_tokens":10}`},
	} {
		t.Run("backfill "+tc.name, func(t *testing.T) {
			appendRecord, check := codexBudgetLedger(t, "17000000")
			appendRecord(`{"type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"total_tokens":12},"total_token_usage":{"total_tokens":12}}}}`)
			appendRecord(`{"type":"turn_context","payload":{"model":"B"}}`)
			appendRecord(`{"type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":7,"output_tokens":1,"cached_input_tokens":3,"cache_write_input_tokens":1},"total_token_usage":{"total_tokens":20}}}}`)
			appendRecord(`{"type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":` + tc.first + `,"total_token_usage":{"total_tokens":12}}}}`)
			appendRecord(`{"type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":` + tc.second + `,"total_token_usage":{"total_tokens":12}}}}`)
			// A: 10*1 + 2*2 = 14. B: 3*11 + 1*13 + 3*17 + 1*19 = 116. Total: 130.
			check(2, 20, 3, 1, 130)
		})
	}

	t.Run("derived subagent and split-day budget", func(t *testing.T) {
		s := budgetTestServer(t)
		home := t.TempDir()
		dir := filepath.Join(home, "sessions", "2026", "11", "02")
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		rootPath := filepath.Join(dir, "rollout-root.jsonl")
		childPath := filepath.Join(dir, "rollout-child.jsonl")
		m := model.Manifest{ID: store.NewID(), RootSessionID: "root", CWD: home, NativeHome: home,
			Transcript: rootPath, Profile: model.Profile{Engine: "codex"}, Budget: &model.Budget{Cost: 150}}
		if err := store.Create(m); err != nil {
			t.Fatal(err)
		}
		cfg := filepath.Join(home, "config.json")
		write(t, cfg, `{"usage":{"pricing":{
			"A":{"input":1000000,"output":2000000,"cache_read":3000000,"cache_write":5000000},
			"B":{"input":11000000,"output":13000000,"cache_read":17000000,"cache_write":19000000}
		}}}`)
		stats, err := usagestats.New(usagestats.Options{
			ConfigFile: cfg, StateFile: filepath.Join(home, "usage.json"),
			Homes: []usagestats.Home{{Engine: "codex", Path: home}}, Location: time.UTC, Now: func() time.Time { return now },
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(stats.Close)
		s.BudgetCost = stats.CostByModel

		// Root: call 1 on yesterday (A: 4*1 + 2*2 + 4*3 + 2*5 = 30), call 2 on today (B: 3*11 + 1*13 + 3*17 + 1*19 = 116) -> 146.
		parentCall := `{"type":"event_msg","ordinal":2,"timestamp":"` + yesterday + `","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":10,"output_tokens":2,"cached_input_tokens":4,"cache_write_input_tokens":2},"total_token_usage":{"total_tokens":12}}}}`
		rootToday := `{"type":"event_msg","ordinal":12,"timestamp":"` + today + `","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":7,"output_tokens":1,"cached_input_tokens":3,"cache_write_input_tokens":1},"total_token_usage":{"total_tokens":20}}}}`
		write(t, rootPath, strings.Join([]string{
			`{"type":"session_meta","timestamp":"` + yesterday + `","payload":{"id":"root","model":"A"}}`,
			parentCall,
			`{"type":"turn_context","timestamp":"` + today + `","payload":{"model":"B"}}`,
			rootToday, "",
		}, "\n"))

		// Child subagent inherits parentCall (ordinal 2 < 10, must be excluded) and runs two local B calls across days,
		// with a late cache-write/read correction arriving today for yesterday's child call (ordinal 10).
		childYesterday := `{"type":"event_msg","ordinal":10,"timestamp":"` + yesterday + `","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":7,"output_tokens":1},"total_token_usage":{"total_tokens":8}}}}`
		childToday := `{"type":"event_msg","ordinal":11,"timestamp":"` + today + `","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":7,"output_tokens":1,"cached_input_tokens":3,"cache_write_input_tokens":1},"total_token_usage":{"total_tokens":16}}}}`
		childLateFix := `{"type":"event_msg","ordinal":10,"timestamp":"` + today + `","payload":{"type":"token_count","info":{"last_token_usage":{"cached_input_tokens":3,"cache_write_input_tokens":1},"total_token_usage":{"total_tokens":8}}}}`
		write(t, childPath, strings.Join([]string{
			`{"type":"session_meta","timestamp":"` + yesterday + `","payload":{"id":"child","parent_thread_id":"root","model":"B","subagent_history_start_ordinal":10}}`,
			parentCall, childYesterday, childToday, childLateFix, "",
		}, "\n"))

		for pass := 0; pass < 2; pass++ {
			if pass == 1 {
				s.agents.forget(nil)
			}
			v, err := s.agents.team(m.ID, "")
			if err != nil || v.Budget == nil || !v.Budget.CostKnown || valueOf(v.Budget.CostUsed) != 146 || v.Budget.TokensTotal != 20 || len(v.Budget.Exceeded) != 0 {
				t.Fatalf("pass %d: root budget=%+v err=%v", pass, v.Budget, err)
			}
		}
		if err := stats.Scan(t.Context()); err != nil {
			t.Fatal(err)
		}
		sum := stats.Summary(2)
		// Yesterday: root A (30) + child B corrected (116) = 146 (2 requests, 20 tokens).
		// Today: root B (116) + child B (116) = 232 (2 requests, 16 tokens).
		if got := sum.Daily[0]; got.Requests != 2 || got.Total != 20 || got.CacheWrite != 3 || valueOf(got.Cost) != 146 {
			t.Fatalf("yesterday bucket=%+v, want req=2 total=20 write=3 cost=146", got)
		}
		if got := sum.Daily[1]; got.Requests != 2 || got.Total != 16 || got.CacheWrite != 2 || valueOf(got.Cost) != 232 {
			t.Fatalf("today bucket=%+v, want req=2 total=16 write=2 cost=232", got)
		}
		childUsage, err := stats.SessionUsage("codex", home, "", "child")
		if err != nil || childUsage.Requests != 2 || childUsage.Total != 16 || childUsage.CacheRead != 6 || childUsage.CacheWrite != 2 || valueOf(childUsage.Cost) != 232 {
			t.Fatalf("child session usage=%+v err=%v", childUsage, err)
		}
	})
}

// Picking a new model changes the current model immediately. Only tokens
// consumed after the switch should be billed at the new rate.
func TestBudgetProgressModelSwitch(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, engine := range []string{"claude", "codex"} {
		t.Run(engine, func(t *testing.T) {
			s := budgetTestServer(t)
			home := t.TempDir()
			m := model.Manifest{ID: store.NewID(), RootSessionID: "root", CWD: home, NativeHome: home,
				Transcript: filepath.Join(home, "root.jsonl"), Profile: model.Profile{Engine: engine},
				Budget: &model.Budget{Cost: 200}}
			if err := store.Create(m); err != nil {
				t.Fatal(err)
			}
			// Prices are per million. These rates make each category's
			// contribution an integer and a B call ten times as expensive.
			const priceA = `"A":{"input":1000000,"output":2000000,"cache_read":3000000,"cache_write":4000000}`
			const priceB = `"B":{"input":10000000,"output":20000000,"cache_read":30000000,"cache_write":40000000}`
			config := filepath.Join(home, "config.json")
			setPrices := func(prices ...string) {
				t.Helper()
				write(t, config, `{"usage":{"pricing":{`+strings.Join(prices, ",")+`}}}`)
			}
			setPrices(priceA, priceB)
			stats, err := usagestats.New(usagestats.Options{ConfigFile: config, StateFile: filepath.Join(home, "stats.json"), Homes: []usagestats.Home{}})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(stats.Close)
			s.BudgetCost = stats.CostByModel
			notices := 0
			s.OnAgentBudget = func(string, string, string) { notices++ }
			path := m.Transcript
			if engine == "claude" {
				dir, err := store.Dir(m.ID)
				if err != nil {
					t.Fatal(err)
				}
				path = filepath.Join(dir, "otel.jsonl")
			}
			appendRecord := budgetRecordWriter(t, path)
			poll := func() *budgetView {
				t.Helper()
				v, err := s.agents.team(m.ID, "")
				if err != nil {
					t.Fatal(err)
				}
				if v.Budget == nil {
					t.Fatal("missing budget")
				}
				s.agents.evaluateBudget(m.ID, v, time.Now())
				return v.Budget
			}
			check := func(name string, fresh, total int64, cost float64, exceeded string) {
				t.Helper()
				b := poll()
				if b.Model != name || !b.TokensKnown || b.TokensUsed != fresh || b.TokensTotal != total {
					t.Fatalf("model %s, tokens %d/%d: %+v", name, fresh, total, b)
				}
				if !b.CostKnown || b.Currency != "USD" || valueOf(b.CostUsed) != cost || strings.Join(b.Exceeded, ",") != exceeded {
					t.Errorf("model %s: cost %g, exceeded %v, want %g %q", name, valueOf(b.CostUsed), b.Exceeded, cost, exceeded)
				}
			}
			selectModel := func(name string) {
				t.Helper()
				if engine == "codex" {
					appendRecord(`{"type":"event_msg","payload":{"type":"thread_settings_applied","thread_settings":{"model":"` + name + `"}}}`)
				} else if err := store.Write(m.ID, agentusage.StatusFile, agentusage.Status{Model: name}); err != nil {
					t.Fatal(err)
				}
			}
			first := `{"requestId":"1","model":"A","inputTokens":10,"outputTokens":2,"cacheReadTokens":4,"cacheCreationTokens":1}`
			if engine == "codex" {
				appendRecord(`{"type":"session_meta","payload":{"id":"root"}}`)
				appendRecord(`{"type":"turn_context","payload":{"model":"A"}}`)
				first = `{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":15,"output_tokens":2,"cached_input_tokens":4,"cache_write_input_tokens":1}}}}`
			} else {
				selectModel("A")
			}
			appendRecord(first)
			check("A", 13, 17, 30, "")
			selectModel("B")
			appendRecord(first) // replay on a later poll is still the first call
			check("B", 13, 17, 30, "")
			if engine == "codex" {
				appendRecord(`{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":21,"output_tokens":3,"cached_input_tokens":6,"cache_write_input_tokens":2}}}}`)
			} else {
				appendRecord(`{"requestId":"2","model":"B","inputTokens":3,"outputTokens":1,"cacheReadTokens":2,"cacheCreationTokens":1}`)
			}
			check("B", 18, 24, 180, "")
			if notices != 0 {
				t.Fatal("announced a cost crossing before the limit")
			}
			selectModel("A")
			if engine == "codex" {
				appendRecord(`{"type":"turn_context","payload":{"model":"A"}}`)
				appendRecord(`{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":41,"output_tokens":3,"cached_input_tokens":6,"cache_write_input_tokens":2}}}}`)
			} else {
				appendRecord(`{"requestId":"3","model":"A","inputTokens":20}`)
			}
			check("A", 38, 44, 200, model.BudgetCost)
			s.agents.forget(nil) // a cold load reconstructs the same bill
			check("A", 38, 44, 200, model.BudgetCost)
			if b := poll(); notices != 1 || b.Notice == nil || b.Notice.Kind != model.BudgetCost || b.Notice.Value != 200 {
				t.Fatalf("notices = %d, recorded = %+v", notices, b.Notice)
			}

			// The priced part alone exceeds this new limit. An incomplete
			// bill must leave only the token threshold active.
			if _, err := s.agents.setAgentBudget(m.ID, model.Budget{Tokens: 1, Cost: 1}); err != nil {
				t.Fatal(err)
			}
			checkUnknown := func(reason string) {
				t.Helper()
				b := poll()
				if b.CostKnown || b.CostUsed != nil || b.CostUnknown != reason || strings.Join(b.Exceeded, ",") != model.BudgetTokens {
					t.Fatalf("want %s with only tokens exceeded, got %+v", reason, b)
				}
			}
			setPrices(priceA)
			checkUnknown("noPrice")
			setPrices()
			checkUnknown("noPriceTable")
			setPrices(priceA, priceB)
			if engine == "codex" {
				// A corrected total removes one input without naming its model.
				appendRecord(`{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":40,"output_tokens":3,"cached_input_tokens":6,"cache_write_input_tokens":2}}}}`)
			} else {
				appendRecord(`{"requestId":"4","inputTokens":1}`)
			}
			checkUnknown("noModel")
			if b := poll(); notices != 2 || b.Notice == nil || b.Notice.Kind != model.BudgetTokens {
				t.Fatalf("partial price sent a cost notice: count=%d budget=%+v", notices, b)
			}
		})
	}
}

func TestBudgetProgressInvalidModelSum(t *testing.T) {
	dir := t.TempDir()
	config := filepath.Join(dir, "config.json")
	write(t, config, `{"usage":{"pricing":{"A":{"input":1e308},"B":{"input":1e308}}}}`)
	stats, err := usagestats.New(usagestats.Options{StateFile: filepath.Join(dir, "usage.json"), ConfigFile: config, Homes: []usagestats.Home{}})
	if err != nil {
		t.Fatal(err)
	}
	defer stats.Close()
	s := &Server{BudgetCost: stats.CostByModel}
	u := usageView{Model: "B", Telemetry: &model.TelemetryUsage{InputTokens: 2_000_000},
		byModel: model.UsageByModel{{Model: "A", Input: 1_000_000}, {Model: "B", Input: 1_000_000}}}
	b := s.budgetProgress(&model.Budget{Cost: 1, Tokens: 2}, u, time.Now())
	if b.CostUsed != nil || b.CostKnown || b.CostUnknown != "noPrice" || strings.Join(b.Exceeded, ",") != model.BudgetTokens {
		t.Fatalf("budget with overflowing sum: %+v", b)
	}
	if _, err := json.Marshal(b); err != nil {
		t.Fatal(err)
	}
}

func TestEvaluateBudgetAcrossModelCostBoundary(t *testing.T) {
	const limit = 0.01
	dir := t.TempDir()
	config := filepath.Join(dir, "config.json")
	write(t, config, `{"usage":{"pricing":{"A":{"input":1},"B":{"input":1,"output":8999.999999999998,"cache_read":9000.000000000002}}}}`)
	stats, err := usagestats.New(usagestats.Options{StateFile: filepath.Join(dir, "usage.json"), ConfigFile: config, Homes: []usagestats.Home{}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stats.Close)
	for _, tc := range []struct {
		name  string
		part  model.ModelTokens
		cost  float64
		cross bool
	}{
		{"below", model.ModelTokens{Model: "B", Output: 1}, math.Nextafter(limit, 0), false},
		{"equal", model.ModelTokens{Model: "B", Input: 9_000}, limit, true},
		{"above", model.ModelTokens{Model: "B", CacheRead: 1}, math.Nextafter(limit, 1), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := budgetTestServer(t)
			s.BudgetCost = stats.CostByModel
			notices := 0
			s.OnAgentBudget = func(string, string, string) { notices++ }
			m := budgetTestRun(t, "ws", &model.Budget{Cost: limit})
			u := usageView{Model: "B", Telemetry: &model.TelemetryUsage{
				InputTokens: 1_000 + tc.part.Input, OutputTokens: tc.part.Output, CacheReadTokens: tc.part.CacheRead,
			}, byModel: model.UsageByModel{{Model: "A", Input: 1_000}, tc.part}}
			now := time.Now()
			v := s.budgetProgress(m.Budget, u, now)
			if v.CostUsed == nil || *v.CostUsed != tc.cost || (len(v.Exceeded) > 0) != tc.cross {
				t.Errorf("cost %.17g, exceeded %v; want %.17g, crossed %t", valueOf(v.CostUsed), v.Exceeded, tc.cost, tc.cross)
			}
			for range 2 {
				s.agents.evaluateBudget(m.ID, teamView{Budget: v}, now)
			}
			got, err := store.Manifest(m.ID)
			if err != nil {
				t.Fatal(err)
			}
			n := got.Budget.Notice
			if tc.cross {
				if notices != 1 || n == nil || n.Kind != model.BudgetCost || n.Limit != limit || n.Value != tc.cost {
					t.Fatalf("want one persisted cost notice, got %d, %+v", notices, n)
				}
			} else if notices != 0 || n != nil {
				t.Fatalf("cost below the limit: got %d notices, %+v", notices, n)
			}
		})
	}
}

func TestBudgetProgressMeasuresFreshTokensAndPricedCost(t *testing.T) {
	now := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)
	s := &Server{BudgetCost: func(parts model.UsageByModel) (float64, string, bool) {
		if len(parts) != 1 || parts[0].Model != "priced" {
			return 0, "USD", false
		}
		p := parts[0]
		return float64(p.Input+p.Output+p.CacheRead+p.CacheWrite) / 1e6 * 3, "USD", true
	}}
	usage := usageView{Model: "priced", Telemetry: &model.TelemetryUsage{
		Requests: 2, InputTokens: 100, OutputTokens: 50, CacheReadTokens: 1000, CacheCreationTokens: 25,
	}}
	b := &model.Budget{Minutes: 30, Tokens: 1000, Cost: 1, Since: now.Add(-31 * time.Minute)}
	v := s.budgetProgress(b, usage, now)
	if v == nil {
		t.Fatal("no budget view")
	}
	if v.ElapsedSeconds != 31*60 || !v.TokensKnown || v.TokensUsed != 175 || v.TokensTotal != 1175 {
		t.Fatalf("view = %+v", v)
	}
	if !v.CostKnown || v.CostUsed == nil || *v.CostUsed <= 0 {
		t.Fatalf("cost = %+v known=%v", v.CostUsed, v.CostKnown)
	}
	if strings.Join(v.Exceeded, ",") != model.BudgetMinutes {
		t.Fatalf("exceeded = %v (175 tokens and a priced cost are below their limits)", v.Exceeded)
	}

	// An unpriced model (or a CLI without live telemetry) has no amount at
	// all; the cost threshold is never compared with a fabricated zero, and
	// the view names why so the panel can say what will not fire.
	unpriced := s.budgetProgress(&model.Budget{Cost: 1}, usageView{Model: "other",
		Telemetry: &model.TelemetryUsage{Requests: 1, InputTokens: 10}}, now)
	if unpriced.CostKnown || unpriced.CostUsed != nil || unpriced.CostUnknown != "noPrice" {
		t.Fatalf("unpriced cost = %+v known=%v", unpriced.CostUsed, unpriced.CostKnown)
	}
	if len(unpriced.Exceeded) != 0 {
		t.Fatalf("unpriced cost crossed: %v", unpriced.Exceeded)
	}
	noTelemetry := s.budgetProgress(&model.Budget{Cost: 1, Tokens: 1}, usageView{Model: "priced"}, now)
	if noTelemetry.TokensKnown || noTelemetry.CostKnown || len(noTelemetry.Exceeded) != 0 {
		t.Fatalf("unknown usage = %+v", noTelemetry)
	}
	if noTelemetry.CostUnknown != "noTokens" {
		t.Fatalf("cost unknown without live tokens = %q", noTelemetry.CostUnknown)
	}
	noModel := s.budgetProgress(&model.Budget{Cost: 1}, usageView{Telemetry: &model.TelemetryUsage{Requests: 1, InputTokens: 10}}, now)
	if noModel.CostUnknown != "noModel" {
		t.Fatalf("cost unknown without a model = %q", noModel.CostUnknown)
	}
	noTable := (&Server{}).budgetProgress(&model.Budget{Cost: 1}, usageView{Model: "priced",
		Telemetry: &model.TelemetryUsage{Requests: 1, InputTokens: 10}}, now)
	if noTable.CostUnknown != "noPriceTable" {
		t.Fatalf("cost unknown without a price table = %q", noTable.CostUnknown)
	}
}

// evaluateBudget is the poll's announcement step. It writes the crossing
// before publishing, so repeated ticks (and a loomd restart) cannot repeat a
// threshold; raising it allows the new one.
func TestEvaluateBudgetAnnouncesOncePerThresholdAndAfterRaising(t *testing.T) {
	if isolate(t) {
		return
	}
	s := budgetTestServer(t)
	now := time.Now()
	m := budgetTestRun(t, "ws1", &model.Budget{Minutes: 30, Since: now.Add(-31 * time.Minute)})
	var calls atomic.Int64
	var lastText atomic.Value
	s.OnAgentBudget = func(ws, run, text string) { calls.Add(1); lastText.Store(text) }
	v := teamView{Run: m.ID, WS: "ws1"}
	v.State = state.Working
	v.Budget = &budgetView{Minutes: 30, TokensUsed: 0, ElapsedSeconds: 31 * 60, Since: m.Budget.Since,
		Exceeded: []string{model.BudgetMinutes}}
	s.agents.evaluateBudget(m.ID, v, now)
	got, err := store.Manifest(m.ID)
	if err != nil || got.Budget == nil || got.Budget.Notice == nil {
		t.Fatalf("manifest after crossing = %+v %v", got.Budget, err)
	}
	firstAt := got.Budget.Notice.At
	if got.Budget.Notified[model.BudgetMinutes] != 30*60 {
		t.Fatalf("notified = %+v", got.Budget.Notified)
	}
	if calls.Load() != 1 {
		t.Fatalf("announcements = %d, want 1", calls.Load())
	}
	if text, _ := lastText.Load().(string); !strings.Contains(text, "30 分钟") {
		t.Fatalf("notice text = %q", text)
	}
	// A second tick with the same threshold announces nothing more.
	s.agents.evaluateBudget(m.ID, v, now.Add(time.Second))
	if calls.Load() != 1 {
		t.Fatalf("same threshold announced %d times", calls.Load())
	}
	if again, _ := store.Manifest(m.ID); again.Budget.Notice.At != firstAt {
		t.Fatalf("notice identity moved: %v → %v", firstAt, again.Budget.Notice.At)
	}

	// Raise the threshold above the measured time: no crossing, and the old
	// notice is dropped (it named the old limit).
	if _, err := s.agents.setAgentBudget(m.ID, model.Budget{Minutes: 60}); err != nil {
		t.Fatal(err)
	}
	if raised, _ := store.Manifest(m.ID); raised.Budget.Notice != nil {
		t.Fatalf("old notice survived a threshold change: %+v", raised.Budget.Notice)
	}
	v.Budget.Minutes, v.Budget.ElapsedSeconds = 60, 61*60
	s.agents.evaluateBudget(m.ID, v, now.Add(2*time.Minute))
	if calls.Load() != 1 {
		t.Fatalf("raised threshold announced at the old time: %d", calls.Load())
	}
	s.agents.evaluateBudget(m.ID, v, now.Add(31*time.Minute))
	if calls.Load() != 2 {
		t.Fatalf("new threshold announcements = %d, want 2", calls.Load())
	}
}

// A cost threshold with no price for the model never fires and never shows
// an amount; the token threshold still works.
func TestEvaluateBudgetIgnoresUnpricedCost(t *testing.T) {
	if isolate(t) {
		return
	}
	s := budgetTestServer(t)
	now := time.Now()
	m := budgetTestRun(t, "ws1", &model.Budget{Cost: 1, Tokens: 1000, Since: now})
	var calls atomic.Int64
	s.OnAgentBudget = func(string, string, string) { calls.Add(1) }
	v := teamView{Run: m.ID, WS: "ws1"}
	v.State = state.Working
	v.Budget = &budgetView{Cost: 1, CostKnown: false, TokensUsed: 2000, TokensKnown: true,
		Exceeded: []string{model.BudgetTokens}}
	s.agents.evaluateBudget(m.ID, v, now)
	got, _ := store.Manifest(m.ID)
	if got.Budget.Notice == nil || got.Budget.Notice.Kind != model.BudgetTokens {
		t.Fatalf("notice = %+v, want the token crossing only", got.Budget.Notice)
	}
	if _, ok := got.Budget.Notified[model.BudgetCost]; ok {
		t.Fatalf("unpriced cost was announced: %+v", got.Budget.Notified)
	}
}

// A crossing is recorded even after the run stopped. The poll is the only
// writer; dropping it for a non-working run loses it for good, because the
// page and the Mac only read what the manifest kept.
func TestEvaluateBudgetRecordsACrossingAfterTheRunStopped(t *testing.T) {
	if isolate(t) {
		return
	}
	s := budgetTestServer(t)
	now := time.Now()
	m := budgetTestRun(t, "ws1", &model.Budget{Minutes: 30, Since: now.Add(-31 * time.Minute)})
	var calls atomic.Int64
	s.OnAgentBudget = func(string, string, string) { calls.Add(1) }
	v := teamView{Run: m.ID, WS: "ws1"}
	v.State = state.Done
	v.Budget = &budgetView{Minutes: 30, ElapsedSeconds: 31 * 60, Since: m.Budget.Since,
		Exceeded: []string{model.BudgetMinutes}}
	s.agents.evaluateBudget(m.ID, v, now)
	got, err := store.Manifest(m.ID)
	if err != nil || got.Budget == nil || got.Budget.Notice == nil || got.Budget.Notified[model.BudgetMinutes] != 30*60 {
		t.Fatalf("crossing after the run stopped = %+v %v", got.Budget, err)
	}
	if calls.Load() != 1 {
		t.Fatalf("announcements = %d, want 1", calls.Load())
	}
	firstAt := got.Budget.Notice.At
	// A later tick with the same threshold announces nothing more.
	s.agents.evaluateBudget(m.ID, v, now.Add(time.Second))
	if calls.Load() != 1 {
		t.Fatalf("the same threshold announced %d times", calls.Load())
	}
	if again, _ := store.Manifest(m.ID); again.Budget.Notice.At != firstAt {
		t.Fatalf("notice identity moved: %v → %v", firstAt, again.Budget.Notice.At)
	}
}

// The first poll after a subscription is the catch-up for a crossing that
// happened while nobody listened. A run that ended in the meantime still gets
// its one notice recorded, so the card and the page show it.
func TestBudgetCrossingIsRecordedByTheNextSubscription(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnv(t)
	a, _ := e.repos()
	ws := e.workspace(a)
	_, m := notificationAgent(t, e, ws, a) // the fake CLI stays idle: done
	e.api(http.MethodPut, "/api/agents/"+m.ID+"/budget", map[string]any{"minutes": 1}, nil)
	if err := e.s.WithManifest(m.ID, func() error {
		cur, err := store.Manifest(m.ID)
		if err != nil {
			return err
		}
		cur.Budget.Since = time.Now().Add(-2 * time.Minute)
		return store.Write(m.ID, "manifest.json", cur)
	}); err != nil {
		t.Fatal(err)
	}
	// No subscriber, no poll: the crossing is not invented either.
	time.Sleep(100 * time.Millisecond)
	if got, _ := store.Manifest(m.ID); got.Budget.Notice != nil {
		t.Fatalf("a notice was written with no poll running: %+v", got.Budget.Notice)
	}
	_, unsubscribe := e.s.agents.subscribe()
	defer unsubscribe()
	var notice model.BudgetNotice
	deadline := time.Now().Add(10 * time.Second)
	for {
		got, err := store.Manifest(m.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.Budget != nil && got.Budget.Notice != nil {
			notice = *got.Budget.Notice
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the next subscription never recorded the crossing")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if notice.Kind != model.BudgetMinutes || notice.Limit != 60 {
		t.Fatalf("notice = %+v", notice)
	}
	// The page reads the recorded notice from the card.
	if card := cardOf(t, e, ws, m.ID); card.Budget == nil || card.Budget.Notice == nil {
		t.Fatalf("card budget = %+v", card.Budget)
	}
	// Another subscription keeps the one notice per threshold.
	_, unsubscribe2 := e.s.agents.subscribe()
	unsubscribe2()
	if again, _ := store.Manifest(m.ID); again.Budget.Notice.At != notice.At {
		t.Fatalf("the notice was repeated: %v → %v", notice.At, again.Budget.Notice.At)
	}
}

// Budgets live in the run manifest, so loomd losing its hub (the in-memory
// state a restart loses) still lists the thresholds and keeps what was
// already announced.
func TestBudgetSurvivesHubRestart(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnv(t)
	a, _ := e.repos()
	ws := e.workspace(a)
	_, m := notificationAgent(t, e, ws, a)
	e.api(http.MethodPut, "/api/agents/"+m.ID+"/budget", map[string]any{"minutes": 30, "tokens": 5000000, "cost": 2.5}, nil)
	// Announce once, so the durable notified state is under test too.
	if err := e.s.WithManifest(m.ID, func() error {
		cur, err := store.Manifest(m.ID)
		if err != nil {
			return err
		}
		cur.Budget.Notice = &model.BudgetNotice{Kind: model.BudgetMinutes, At: time.Now().UTC(), Value: 31 * 60, Limit: 30 * 60}
		cur.Budget.Notified = map[string]float64{model.BudgetMinutes: 30 * 60}
		return store.Write(m.ID, "manifest.json", cur)
	}); err != nil {
		t.Fatal(err)
	}
	e.s.agents.forget(map[string]bool{}) // the hub forgot every run
	card := waitCard(t, e, ws, m.ID, func(c agentCard) bool { return c.Budget != nil })
	if card.Budget.Minutes != 30 || card.Budget.Tokens != 5000000 || card.Budget.Cost != 2.5 {
		t.Fatalf("card budget after hub restart = %+v", card.Budget)
	}
	if card.Budget.Notice == nil || card.Budget.Notice.Kind != model.BudgetMinutes {
		t.Fatalf("notice after hub restart = %+v", card.Budget.Notice)
	}
	got, err := store.Manifest(m.ID)
	if err != nil || got.Budget == nil || got.Budget.Notified[model.BudgetMinutes] != 30*60 || got.Budget.Since.IsZero() {
		t.Fatalf("manifest after restart = %+v %v", got.Budget, err)
	}
}

func TestSetAgentBudgetValidatesAndClears(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnv(t)
	a, _ := e.repos()
	ws := e.workspace(a)
	_, m := notificationAgent(t, e, ws, a)
	type budgetResp struct {
		Run    string        `json:"run"`
		Budget *model.Budget `json:"budget"`
	}
	// A fresh value per read: the response omits zero thresholds, and
	// unmarshalling into a reused pointer would keep the previous numbers.
	read := func(body map[string]any) budgetResp {
		var v budgetResp
		e.api(http.MethodPut, "/api/agents/"+m.ID+"/budget", body, &v)
		return v
	}
	saved := read(map[string]any{"minutes": 30, "tokens": 5000000, "cost": 2.5})
	if saved.Budget == nil || saved.Budget.Minutes != 30 || saved.Budget.Tokens != 5000000 || saved.Budget.Cost != 2.5 || saved.Budget.Since.IsZero() {
		t.Fatalf("saved = %+v", saved.Budget)
	}
	// Saving again keeps the clock and clears the budget with all zeros.
	since := saved.Budget.Since
	saved = read(map[string]any{"minutes": 30, "tokens": 0, "cost": 0})
	if saved.Budget == nil || !saved.Budget.Since.Equal(since) || saved.Budget.Tokens != 0 || saved.Budget.Cost != 0 {
		t.Fatalf("edited = %+v", saved.Budget)
	}
	saved = read(map[string]any{"minutes": 0})
	if saved.Budget != nil {
		t.Fatalf("cleared budget = %+v", saved.Budget)
	}
	if got, _ := store.Manifest(m.ID); got.Budget != nil {
		t.Fatalf("manifest still has a budget: %+v", got.Budget)
	}
	for _, body := range []map[string]any{{"minutes": -1}, {"tokens": -5}, {"minutes": 525601}} {
		if w := e.do(http.MethodPut, "/api/agents/"+m.ID+"/budget", body, bearer); w.Code != http.StatusBadRequest {
			t.Fatalf("%v: %d %s", body, w.Code, w.Body)
		}
	}
	if w := e.do(http.MethodPut, "/api/agents/nope/budget", map[string]any{"minutes": 1}, bearer); w.Code != http.StatusNotFound {
		t.Fatalf("unknown run: %d %s", w.Code, w.Body)
	}
}

// The launch request carries a budget; it lands on the new run's manifest
// with its clock already started.
func TestLaunchBudgetStartsOnTheRun(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnv(t)
	a, _ := e.repos()
	ws := e.workspace(a)
	var term terminalView
	e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws, "cwd": a, "profile": "Fake CC",
		"budget": map[string]any{"minutes": 15}}, &term)
	m, err := store.Manifest(term.Agent.Run)
	if err != nil || m.Budget == nil || m.Budget.Minutes != 15 || m.Budget.Since.IsZero() {
		t.Fatalf("launch budget = %+v %v", m.Budget, err)
	}
	if w := e.do(http.MethodPost, "/api/agents", map[string]any{"ws": ws, "cwd": a, "profile": "Fake CC",
		"budget": map[string]any{"minutes": -3}}, bearer); w.Code != http.StatusBadRequest {
		t.Fatalf("negative launch budget: %d %s", w.Code, w.Body)
	}
}

// A real crossing reaches /api/attention with an identity the Mac can post
// once; it is present only while the run works.
func TestAttentionCarriesBudgetNoticeWhileWorking(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnv(t)
	// The Agent poll (where budget crossings are announced) runs while
	// someone listens, like the page's feed socket.
	_, unsub := e.s.agents.subscribe()
	defer unsub()
	a, _ := e.repos()
	ws := e.workspace(a)
	_, m := notificationAgent(t, e, ws, a)
	notificationHook(t, m, "UserPromptSubmit", nil)
	waitCard(t, e, ws, m.ID, func(c agentCard) bool { return c.State == state.Working })
	e.api(http.MethodPut, "/api/agents/"+m.ID+"/budget", map[string]any{"minutes": 1}, nil)
	if err := e.s.WithManifest(m.ID, func() error {
		cur, err := store.Manifest(m.ID)
		if err != nil {
			return err
		}
		cur.Budget.Since = time.Now().Add(-2 * time.Minute)
		return store.Write(m.ID, "manifest.json", cur)
	}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		var snap struct {
			Agents []attentionAgent `json:"agents"`
		}
		e.api(http.MethodGet, "/api/attention", nil, &snap)
		for _, ag := range snap.Agents {
			if ag.Run != m.ID {
				continue
			}
			if ag.BudgetAt != "" {
				if ag.BudgetKind != model.BudgetMinutes || !strings.Contains(ag.BudgetText, "预算") {
					t.Fatalf("attention budget = %+v", ag)
				}
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("/api/attention never carried the budget notice")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// The web's budget card comes from /api/agents; the run's budget view is
// omitted entirely without one.
func TestAgentCardCarriesBudget(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnv(t)
	a, _ := e.repos()
	ws := e.workspace(a)
	_, m := notificationAgent(t, e, ws, a)
	card := cardOf(t, e, ws, m.ID)
	if card.Budget != nil {
		t.Fatalf("budget without setting = %+v", card.Budget)
	}
	e.api(http.MethodPut, "/api/agents/"+m.ID+"/budget", map[string]any{"minutes": 30}, nil)
	card = waitCard(t, e, ws, m.ID, func(c agentCard) bool { return c.Budget != nil })
	if card.Budget.Minutes != 30 || card.Budget.Since.IsZero() || card.Budget.ElapsedSeconds < 0 {
		t.Fatalf("card budget = %+v", card.Budget)
	}
}
