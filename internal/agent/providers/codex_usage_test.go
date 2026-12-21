package providers

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"loom/internal/agent/model"
)

func TestCodexTokenCountBudgetReplay(t *testing.T) {
	path := filepath.Join(t.TempDir(), "root.jsonl")
	withoutCache := codexTokenEvent(1, 30, 0, 10, 30, 0, 10)
	delete(obj(nested(withoutCache, "payload", "info", "total_token_usage")), "cached_input_tokens")
	writeLines(t, path, codexMeta("root", "", ""), native("turn_context", object{"model": "A"}, 0), withoutCache,
		native("turn_context", object{"model": "B"}, 2),
		codexTokenEvent(3, 30, 0, 10, 30, 0, 10), withoutCache)
	c := newCodexCollector(model.Agent{ID: "root"})
	if err := c.parse(path, "root"); err != nil {
		t.Fatal(err)
	}
	u := c.agents["root"].Usage
	if u.Telemetry == nil || u.Telemetry.Requests != 1 || u.Cache == nil || u.Cache.Requests != 1 ||
		!slices.Equal(u.ByModel, model.UsageByModel{{Model: "A", Input: 30, Output: 10}}) {
		t.Fatalf("optional cache field changed the bill: telemetry=%+v cache=%+v parts=%+v", u.Telemetry, u.Cache, u.ByModel)
	}
}

func codexUsageReader(t *testing.T, mode string) (*model.Agent, func(object)) {
	t.Helper()
	c := newCodexCollector(model.Agent{ID: "root"})
	f := &codexFile{}
	return c.agents["root"], func(record object) {
		t.Helper()
		line := []byte(encoded(t, record))
		if mode == "wire" {
			if err := c.codexApplyWire(f, "root", line); err != nil {
				t.Fatal(err)
			}
			return
		}
		var o object
		if err := json.Unmarshal(line, &o); err != nil {
			t.Fatal(err)
		}
		c.apply(f, "root", o)
	}
}

func codexCount(last, total object) object {
	return native("event_msg", object{"type": "token_count", "info": object{
		"last_token_usage": last, "total_token_usage": total,
	}}, 2)
}

func TestCodexTokenCountBudgetCorrection(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"wire", "generic"} {
		t.Run(mode, func(t *testing.T) {
			a, apply := codexUsageReader(t, mode)
			apply(native("turn_context", object{"model": "A"}, 1))
			apply(codexTokenEvent(2, 100, 0, 0, 100, 0, 0))
			previous := a.Clone()
			// A correction on just A can still be priced in full.
			apply(codexTokenEvent(3, 80, 0, 0, 80, 0, 0))
			if previous.Usage.ByModel[0].Input != 100 || !slices.Equal(a.Usage.ByModel, model.UsageByModel{{Model: "A", Input: 80}}) {
				t.Fatalf("correction: previous=%+v current=%+v", previous.Usage.ByModel, a.Usage.ByModel)
			}
			// Empty last-usage objects do not imply an unmeasured call.
			apply(native("event_msg", object{"type": "token_count", "info": object{"last_token_usage": object{}}}, 4))
			apply(native("turn_context", object{"model": "B"}, 5))
			apply(codexTokenEvent(6, 10, 0, 0, 90, 0, 0))
			if got := a.Usage.ByModel; !slices.Equal(got, model.UsageByModel{{Model: "A", Input: 80}, {Model: "B", Input: 10}}) {
				t.Fatalf("after empty snapshot: %+v", got)
			}
		})
	}
}

func TestCodexBudgetSparseReplay(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"wire", "generic"} {
		t.Run(mode, func(t *testing.T) {
			a, apply := codexUsageReader(t, mode)
			apply(native("turn_context", object{"model": "A"}, 1))
			call := func(last, total object) { apply(codexCount(last, total)) }
			full := object{"input_tokens": 30000, "cached_input_tokens": 24000, "cache_write_input_tokens": 1000, "output_tokens": 10, "total_tokens": 30010}
			sparse := object{"input_tokens": 30000, "output_tokens": 10, "total_tokens": 30010}
			empty := object{"input_tokens": 0, "cached_input_tokens": 0, "output_tokens": 0, "total_tokens": 0}
			call(empty, empty)
			call(full, full)
			first := a.Clone()
			apply(native("event_msg", object{"type": "thread_settings_applied", "thread_settings": object{"model": "B"}}, 3))
			for _, total := range []object{sparse, {"input_tokens": 30000, "total_tokens": 30010}, full, {"input_tokens": 30000, "cached_input_tokens": 24000, "output_tokens": 10},
				{"total_tokens": 30010, "cached_input_tokens": 24000, "cache_write_input_tokens": 1000}, full} {
				call(full, total)
				u := a.Usage
				if u.Model != "B" || u.Telemetry == nil || *u.Telemetry != *first.Usage.Telemetry ||
					u.Cache == nil || u.Cache.Requests != 1 || u.Cache.Misses != 0 || !slices.Equal(u.ByModel, first.Usage.ByModel) {
					t.Fatalf("replay: telemetry=%+v cache=%+v charges=%+v", u.Telemetry, u.Cache, u.ByModel)
				}
			}
			// An explicit zero is a measured correction, including the miss.
			call(object{"cached_input_tokens": 0}, object{"total_tokens": 30010})
			if u := a.Usage; u.Cache.Misses != 1 || u.Cache.Requests != 1 ||
				!slices.Equal(u.ByModel, model.UsageByModel{{Model: "A", Input: 29000, CacheWrite: 1000, Output: 10}}) {
				t.Fatalf("read-only correction: cache=%+v charges=%+v", u.Cache, u.ByModel)
			}
			zero := object{"input_tokens": 30000, "cached_input_tokens": 0, "cache_write_input_tokens": 0, "output_tokens": 10}
			call(zero, zero)
			call(object{"cached_input_tokens": 0, "total_tokens": 30010}, object{"total_tokens": 30010})
			if u := a.Usage; u.Cache.Misses != 1 || u.Cache.Requests != 1 ||
				!slices.Equal(u.ByModel, model.UsageByModel{{Model: "A", Input: 30000, Output: 10}}) {
				t.Fatalf("zero correction: cache=%+v charges=%+v", u.Cache, u.ByModel)
			}
			call(full, full)
			if u := a.Usage; u.Cache.Misses != 0 || !slices.Equal(u.ByModel, first.Usage.ByModel) {
				t.Fatalf("restored split: cache=%+v charges=%+v", u.Cache, u.ByModel)
			}
			// A later real call can itself be refined after another picker change.
			b := object{"input_tokens": 10, "output_tokens": 7, "total_tokens": 17}
			sum := object{"input_tokens": 30010, "cached_input_tokens": 24000, "cache_write_input_tokens": 1000, "output_tokens": 17, "total_tokens": 30027}
			call(b, sum)
			previous := a.Clone()
			apply(native("turn_context", object{"model": "C"}, 4))
			b["cached_input_tokens"], b["cache_write_input_tokens"] = 5, 2
			sum["cached_input_tokens"], sum["cache_write_input_tokens"] = 24005, 1002
			call(b, sum)
			want := model.UsageByModel{{Model: "A", Input: 5000, Output: 10, CacheRead: 24000, CacheWrite: 1000},
				{Model: "B", Input: 3, Output: 7, CacheRead: 5, CacheWrite: 2}}
			if u := a.Usage; u.Model != "C" || !slices.Equal(u.ByModel, want) || u.Telemetry.Requests != 2 ||
				previous.Usage.ByModel[1].Input != 10 || previous.Usage.Telemetry.InputTokens != 5010 {
				t.Fatalf("late breakdown: usage=%+v previous=%+v", u, previous.Usage)
			}
			call(object{"input_tokens": 10, "output_tokens": 7}, object{"input_tokens": 30010, "output_tokens": 17})
			if u := a.Usage; !slices.Equal(u.ByModel, want) || u.Telemetry.Requests != 2 || u.Telemetry.CacheReadTokens != 24005 {
				t.Fatalf("both cache splits omitted: %+v", u.ByModel)
			}
			// On growth, only this call's cache split is added to the old balance.
			call(b, object{"input_tokens": 30020, "output_tokens": 24})
			want = append(want, model.ModelTokens{Model: "C", Input: 3, Output: 7, CacheRead: 5, CacheWrite: 2})
			if u := a.Usage; !slices.Equal(u.ByModel, want) || u.Telemetry.Requests != 3 {
				t.Fatalf("growth with a sparse total: %+v", u.ByModel)
			}
			// The previous calls had known reads. They don't establish a miss
			// for a new prompt whose read field is still absent.
			level := object{"total_tokens": 60054}
			call(sparse, level)
			call(object{"cache_write_input_tokens": 10}, level)
			if u := a.Usage; u.Cache.Misses != 0 || u.Cache.Requests != 4 {
				t.Fatalf("unreported read became a miss: %+v", u.Cache)
			}
			call(object{"cached_input_tokens": 0}, level)
			if u := a.Usage; u.Cache.Misses != 1 || u.Cache.Requests != 4 {
				t.Fatalf("explicit zero read on a later call: %+v", u.Cache)
			}
		})
	}
}

func TestManualUsageCodexSparseReplay(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	full := object{"input_tokens": 10, "cached_input_tokens": 5, "cache_write_input_tokens": 2, "output_tokens": 7, "total_tokens": 17}
	first := encoded(t, codexCount(full, full))
	mustWrite(t, path, first)
	if _, ok := manualUsage("codex", path); !ok {
		t.Fatal("missing initial usage")
	}
	replay := encoded(t, codexCount(object{"total_tokens": 17}, object{"input_tokens": 10, "total_tokens": 17}))
	appendRaw(t, path, replay)
	warm, _ := manualUsage("codex", path)
	cold, _ := usageFromRecords("codex", []byte(first+replay))
	want := model.TelemetryUsage{Requests: -1, InputTokens: 3, OutputTokens: 7, CacheReadTokens: 5, CacheCreationTokens: 2, CacheHitRate: 0.5}
	for _, u := range []model.Usage{warm, cold} {
		if u.Cache == nil || u.Cache.Requests != -1 || u.Telemetry == nil || *u.Telemetry != want {
			t.Fatalf("lost split on replay: telemetry=%+v cache=%+v", u.Telemetry, u.Cache)
		}
	}
	// Returning to an earlier balance after growth in the same append clears the old split.
	next := object{"input_tokens": 20, "output_tokens": 14, "total_tokens": 34}
	sparse := object{"input_tokens": 10, "output_tokens": 7, "total_tokens": 17}
	appendRaw(t, path, encoded(t, codexCount(full, next), codexCount(sparse, sparse)))
	if u, _ := manualUsage("codex", path); u.Cache != nil || u.Telemetry == nil || u.Telemetry.InputTokens != 10 {
		t.Fatalf("stale cache after balance correction: %+v", u)
	}
}

func TestManualUsageCodexRegrowth(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	// Truncate and grow past the old EOF with the same header and
	// final 64 bytes. The scanner must also invalidate the manual tail.
	header := native("session_meta", object{"id": "root", "data": strings.Repeat("x", 4600)}, 0)
	tail := native("response_item", object{"type": "message", "data": strings.Repeat("z", 100)}, 3)
	writeLines(t, path, header, codexTokenEvent(2, 10, 0, 1, 10, 0, 1), tail)
	if u, ok := manualUsage("codex", path); !ok || u.Context != 11 || u.Compactions != 0 {
		t.Fatal(u)
	}
	c := newCodexCollector(model.Agent{ID: "root"})
	if err := c.parse(path, "root"); err != nil {
		t.Fatal(err)
	}
	writeLines(t, path, header, codexTokenEvent(2, 20, 0, 1, 20, 0, 1), tail, codexCompactionRecord("after"))
	if err := c.parse(path, "root"); !errors.Is(err, errTruncated) {
		t.Fatalf("codexFile regrowth err=%v, want errTruncated", err)
	}
	if u, ok := manualUsage("codex", path); !ok || u.Context != 21 || u.Compactions != 1 || u.Telemetry == nil || u.Telemetry.InputTokens != 20 {
		t.Fatalf("stale first poll: usage=%+v telemetry=%+v", u, u.Telemetry)
	}
	// Same-inode, same-size, same-mtime rewrite must still invalidate via CTime.
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	writeLines(t, path, header, codexTokenEvent(2, 30, 0, 1, 30, 0, 1), tail, codexCompactionRecord("after"))
	if err := os.Chtimes(path, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	if u, ok := manualUsage("codex", path); !ok || u.Context != 31 || u.Compactions != 1 || u.Telemetry == nil || u.Telemetry.InputTokens != 30 {
		t.Fatalf("stale cache after same-size same-mtime rewrite: usage=%+v telemetry=%+v", u, u.Telemetry)
	}
}

func TestManualUsageCodexSparseGrowth(t *testing.T) {
	first := object{"input_tokens": 10, "output_tokens": 7, "cached_input_tokens": 5, "cache_write_input_tokens": 2, "total_tokens": 17}
	second := object{"input_tokens": 10, "output_tokens": 2, "cached_input_tokens": 4, "cache_write_input_tokens": 1, "total_tokens": 12}
	sum := object{"input_tokens": 20, "output_tokens": 9, "total_tokens": 29}
	records := encoded(t, codexCount(first, first))
	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	mustWrite(t, path, records)
	manualUsage("codex", path)
	check := func(delta string, want model.TelemetryUsage) {
		t.Helper()
		appendRaw(t, path, delta)
		records += delta
		warm, _ := manualUsage("codex", path)
		cold, _ := usageFromRecords("codex", []byte(records))
		for source, u := range map[string]model.Usage{"metadata": warm, "cold tail": cold} {
			if u.Telemetry == nil || *u.Telemetry != want || u.Cache == nil || u.Cache.HitRatio != want.CacheHitRate {
				t.Errorf("%s: telemetry=%+v cache=%+v, want %+v", source, u.Telemetry, u.Cache, want)
			}
		}
	}
	// Only the second call covers the increase. A replay cannot add it twice.
	check(encoded(t, codexCount(second, sum), codexCount(second, sum)),
		model.TelemetryUsage{Requests: -1, InputTokens: 8, OutputTokens: 9, CacheReadTokens: 9, CacheCreationTokens: 3, CacheHitRate: 0.45})
	// Zero corrects just this call's read. Its omitted write stays put.
	check(encoded(t, codexCount(object{"total_tokens": 12, "cached_input_tokens": 0}, sum)),
		model.TelemetryUsage{Requests: -1, InputTokens: 12, OutputTokens: 9, CacheReadTokens: 5, CacheCreationTokens: 3, CacheHitRate: 0.25})
	// Exact growth without a new split keeps the observed cache ratio.
	check(encoded(t, codexCount(object{"input_tokens": 1}, object{"input_tokens": 21, "output_tokens": 9})),
		model.TelemetryUsage{Requests: -1, InputTokens: 13, OutputTokens: 9, CacheReadTokens: 5, CacheCreationTokens: 3, CacheHitRate: 5.0 / 21})
	// Late cache fields are bounded by the new call's ten input tokens.
	level := object{"total_tokens": 47}
	check(encoded(t, codexCount(object{"cached_input_tokens": 20, "cache_write_input_tokens": 9}, level),
		codexCount(object{"input_tokens": 10, "output_tokens": 7}, level)),
		model.TelemetryUsage{Requests: -1, InputTokens: 13, OutputTokens: 16, CacheReadTokens: 15, CacheCreationTokens: 3, CacheHitRate: 15.0 / 31})
}

func TestCodexReplayKeepsPendingBalance(t *testing.T) {
	first := object{"input_tokens": 16, "output_tokens": 7, "cached_input_tokens": 4, "cache_write_input_tokens": 3, "total_tokens": 23}
	a := codexCount(first, first)
	pending := codexCount(object{"cached_input_tokens": 6, "cache_write_input_tokens": 2},
		object{"total_tokens": 40, "cached_input_tokens": 10, "cache_write_input_tokens": 5})
	b := codexCount(object{"input_tokens": 13, "output_tokens": 4, "total_tokens": 17}, object{"input_tokens": 29, "output_tokens": 11})
	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	wire, applyWire := codexUsageReader(t, "wire")
	generic, applyGeneric := codexUsageReader(t, "generic")
	mustWrite(t, path, "")
	var warm model.Usage
	var records []byte
	for _, event := range []object{native("turn_context", object{"model": "A"}, 0), a,
		native("turn_context", object{"model": "B"}, 1), pending, a, native("turn_context", object{"model": "C"}, 3), b, b} {
		applyWire(event)
		applyGeneric(event)
		delta := encoded(t, event)
		records = append(records, delta...)
		appendRaw(t, path, delta)
		warm, _ = manualUsage("codex", path)
	}
	cold, _ := usageFromRecords("codex", records)
	want := model.TelemetryUsage{Requests: -1, InputTokens: 14, OutputTokens: 11, CacheReadTokens: 10, CacheCreationTokens: 5, CacheHitRate: 10.0 / 29}
	for _, u := range []model.Usage{warm, cold} {
		if u.Telemetry == nil || *u.Telemetry != want {
			t.Errorf("manual replay lost the pending split: %+v", u.Telemetry)
		}
	}
	want.Requests = 2
	parts := model.UsageByModel{{Model: "A", Input: 9, Output: 7, CacheRead: 4, CacheWrite: 3}, {Model: "B", Input: 5, Output: 4, CacheRead: 6, CacheWrite: 2}}
	for _, u := range []model.Usage{wire.Usage, generic.Usage} {
		if u.Telemetry == nil || *u.Telemetry != want || !slices.Equal(u.ByModel, parts) {
			t.Errorf("managed replay changed the bill: %+v %+v", u.Telemetry, u.ByModel)
		}
	}
}

func TestCodexBudgetLateSplitAndGap(t *testing.T) {
	a := object{"input_tokens": 10, "output_tokens": 2, "cached_input_tokens": 4, "cache_write_input_tokens": 2}
	b := object{"input_tokens": 7, "output_tokens": 1, "total_tokens": 8}
	both := object{"input_tokens": 17, "output_tokens": 3, "cached_input_tokens": 7, "cache_write_input_tokens": 3}
	estimate := object{"total_tokens": 12}
	start := native("turn_context", object{"model": "A"}, 0)
	pick := native("turn_context", object{"model": "B"}, 1)
	arrival := func(id string, last, thread object) object {
		return native("token_usage_record", object{"response_id": id, "usage": last, "thread_token_usage": thread}, 9)
	}
	loose := codexCount(object{"input_tokens": 10, "output_tokens": 2}, nil)
	second := codexCount(object{"input_tokens": 7, "output_tokens": 1, "total_tokens": 8, "cached_input_tokens": 3, "cache_write_input_tokens": 1}, both)
	late := codexCount(a, a)
	loose["ordinal"], second["ordinal"], late["ordinal"] = 5, 7, 5
	pair := model.UsageByModel{{Model: "A", Input: 4, Output: 2, CacheRead: 4, CacheWrite: 2}, {Model: "B", Input: 3, Output: 1, CacheRead: 3, CacheWrite: 1}}
	for _, tc := range []struct {
		name   string
		events []object
		want   model.UsageByModel
	}{
		{"earlier estimate", []object{start, codexCount(estimate, estimate), pick, codexCount(b, both), arrival("a", a, a)}, pair},
		{"late ordinal after advance", []object{start, loose, pick, second, late, second}, pair},
		// Only the eight-token call is visible. A late split identifies
		// three of the seven reads already in the native thread balance.
		{"missing prefix", []object{start, codexCount(b, both), pick, arrival("b", object{"input_tokens": 7, "output_tokens": 1, "cached_input_tokens": 3, "cache_write_input_tokens": 1}, both)},
			model.UsageByModel{{Model: "A", Input: 7, Output: 3, CacheRead: 7, CacheWrite: 3}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "rollout.jsonl")
			mustWrite(t, path, "")
			wire, applyWire := codexUsageReader(t, "wire")
			generic, applyGeneric := codexUsageReader(t, "generic")
			var manual model.Usage
			for _, r := range tc.events {
				applyWire(r)
				applyGeneric(r)
				appendRaw(t, path, encoded(t, r))
				manual, _ = manualUsage("codex", path)
			}
			for _, ag := range []*model.Agent{wire, generic} {
				if u := ag.Usage; !slices.Equal(u.ByModel, tc.want) || u.Telemetry == nil || u.Telemetry.Requests != int64(len(tc.want)) || !ag.Seen.Equal(u.At) {
					t.Fatalf("charges=%+v telemetry=%+v seen=%v at=%v", u.ByModel, u.Telemetry, ag.Seen, u.At)
				}
			}
			for _, u := range []model.Usage{wire.Usage, generic.Usage, manual} {
				if v := u.Telemetry; u.Context != 8 || u.Model != "B" || v == nil || v.InputTokens != 7 || v.OutputTokens != 3 || v.CacheReadTokens != 7 || v.CacheCreationTokens != 3 {
					t.Fatalf("usage=%+v telemetry=%+v", u, v)
				}
			}
		})
	}
}

func TestCodexBudgetCrossModelTotalOnlyGapAndBackfill(t *testing.T) {
	t.Parallel()
	start := native("turn_context", object{"model": "A"}, 0)
	pickB := native("turn_context", object{"model": "B"}, 1)
	for _, mode := range []string{"wire", "generic"} {
		t.Run(mode+"/total-only gap", func(t *testing.T) {
			a, apply := codexUsageReader(t, mode)
			apply(start)
			apply(codexTokenEvent(2, 100, 0, 0, 100, 0, 0))
			apply(codexCount(object{"total_tokens": 40}, object{"total_tokens": 140}))
			apply(pickB)
			apply(codexTokenEvent(4, 10, 0, 0, 160, 0, 0))
			want := model.UsageByModel{{Model: "A", Input: 100}, {Input: 60}}
			if !slices.Equal(a.Usage.ByModel, want) {
				t.Fatalf("total-only cross-model gap: got %+v, want %+v", a.Usage.ByModel, want)
			}
		})
		t.Run(mode+"/replay keeps loose pending", func(t *testing.T) {
			a, apply := codexUsageReader(t, mode)
			apply(start)
			first := codexTokenEvent(2, 100, 0, 0, 100, 0, 0)
			apply(first)
			apply(codexCount(object{"input_tokens": 40, "total_tokens": 40}, nil))
			apply(first) // replaying the prior balance must not clear the pending A call
			apply(pickB)
			apply(codexTokenEvent(4, 10, 0, 0, 160, 0, 0))
			want := model.UsageByModel{{Model: "A", Input: 100}, {Input: 60}}
			if !slices.Equal(a.Usage.ByModel, want) {
				t.Fatalf("replay cleared loose pending: got %+v, want %+v", a.Usage.ByModel, want)
			}
		})
		for _, order := range []struct {
			name          string
			first, second object
		}{
			{"input then output", object{"input_tokens": 10}, object{"output_tokens": 2}},
			{"output then input", object{"output_tokens": 2}, object{"input_tokens": 10}},
		} {
			t.Run(mode+"/backfill "+order.name, func(t *testing.T) {
				a, apply := codexUsageReader(t, mode)
				apply(start)
				apply(codexCount(object{"total_tokens": 12}, object{"total_tokens": 12}))
				apply(pickB)
				apply(codexCount(object{"input_tokens": 7, "output_tokens": 1}, object{"total_tokens": 20}))
				if a.Usage.Telemetry != nil || len(a.Usage.ByModel) != 0 {
					t.Fatalf("unmeasured estimate billed early: %+v", a.Usage)
				}
				apply(codexCount(order.first, object{"total_tokens": 12}))
				apply(codexCount(order.second, object{"total_tokens": 12}))
				want := model.UsageByModel{{Model: "A", Input: 10, Output: 2}, {Model: "B", Input: 7, Output: 1}}
				if !slices.Equal(a.Usage.ByModel, want) || a.Usage.Telemetry == nil || a.Usage.Telemetry.Requests != 2 {
					t.Fatalf("backfilled charges=%+v telemetry=%+v, want %+v", a.Usage.ByModel, a.Usage.Telemetry, want)
				}
			})
		}
	}
}

func TestCodexCacheFieldsAcrossReplays(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	start := native("session_meta", object{"id": "root", "model": "A"}, 0)
	writeLines(t, path, start)
	wire, applyWire := codexUsageReader(t, "wire")
	generic, applyGeneric := codexUsageReader(t, "generic")
	apply := func(event object) {
		applyWire(event)
		applyGeneric(event)
	}
	apply(start)
	compact := object{"total_tokens": 17}
	sparse := object{"input_tokens": 10, "output_tokens": 7, "total_tokens": 17}
	read := object{"total_tokens": 17, "cached_input_tokens": 5}
	write := object{"total_tokens": 17, "cache_write_input_tokens": 2}
	zero := object{"input_tokens": 10, "output_tokens": 7, "cached_input_tokens": 0, "cache_write_input_tokens": 0}
	padded := object{"total_tokens": 17, "input_tokens": 0, "output_tokens": 0, "cached_input_tokens": 0}
	for i, step := range []struct {
		last, total object
		read, write int64
	}{
		{compact, compact, -1, -1},
		{read, compact, -1, -1},
		{object{"total_tokens": 17, "output_tokens": 7, "cache_write_input_tokens": 2}, write, -1, -1},
		{object{"input_tokens": 10, "total_tokens": 17}, compact, 5, 2},
		{padded, padded, 5, 2},
		{object{"total_tokens": 17, "cached_input_tokens": 0}, compact, 0, 2},
		{sparse, sparse, 0, 2},
		{zero, zero, 0, 0},
		{object{"total_tokens": 17, "cached_input_tokens": 20}, compact, 10, 0},
		{read, read, 5, 0},
		{write, write, 5, 2},
		{compact, compact, 5, 2},
		{object{"cache_write_input_tokens": 0}, compact, 5, 0},
		{object{"cached_input_tokens": 0}, compact, 0, 0},
		{object{"cached_input_tokens": 5, "cache_write_input_tokens": 2}, compact, 5, 2},
		{zero, sparse, 0, 0},
	} {
		if i == 1 {
			picker := native("turn_context", object{"model": "B"}, 1)
			appendRaw(t, path, encoded(t, picker))
			apply(picker)
		}
		event := codexCount(step.last, step.total)
		appendRaw(t, path, encoded(t, event))
		apply(event)
		warm, ok := manualUsage("codex", path)
		data, err := os.ReadFile(path)
		if err != nil || !ok {
			t.Fatalf("step %d: manual usage=%v, read=%v", i, ok, err)
		}
		cold, _ := usageFromRecords("codex", data)
		for source, u := range map[string]model.Usage{"wire": wire.Usage, "generic": generic.Usage, "metadata": warm, "tail": cold} {
			if step.read < 0 {
				if u.Telemetry != nil || u.Cache != nil || len(u.ByModel) != 0 {
					t.Fatalf("%s step %d: unmeasured input billed: %+v", source, i, u)
				}
				continue
			}
			requests := int64(-1)
			input := 10 - step.read - step.write
			if source == "wire" || source == "generic" {
				requests = 1
				want := model.UsageByModel{{Model: "A", Input: input, Output: 7, CacheRead: step.read, CacheWrite: step.write}}
				if !slices.Equal(u.ByModel, want) {
					t.Errorf("%s step %d: charges=%+v, want %+v", source, i, u.ByModel, want)
				}
			}
			v := u.Telemetry
			if u.Model != "B" || v == nil || v.Requests != requests || v.InputTokens != input || v.OutputTokens != 7 ||
				v.CacheReadTokens != step.read || v.CacheCreationTokens != step.write || u.Cache == nil || u.Cache.HitRatio != float64(step.read)/10 {
				t.Errorf("%s step %d: model=%q telemetry=%+v cache=%+v", source, i, u.Model, v, u.Cache)
			}
		}
	}
}

func TestCodexSubagentModelAfterCopiedSettings(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rollout-child.jsonl")
	header := codexMeta("child", "root", "/root/sub")
	obj(header["payload"])["model"] = "B"
	obj(header["payload"])["subagent_history_start_ordinal"] = 20
	turn := native("turn_context", object{"model": "A", "effort": "high"}, 1)
	turn["ordinal"] = 3
	settings := native("event_msg", object{"type": "thread_settings_applied", "thread_settings": object{"model": "A"}}, 2)
	writeLines(t, path, header, turn, settings, codexTokenEvent(3, 100, 0, 0, 100, 0, 0), codexCompactionRecord("copied"))
	wire := newCodexCollector(model.Agent{ID: "child"})
	ref := newCodexCollector(model.Agent{ID: "child"})
	check := func(name string, input int64, parts model.UsageByModel) {
		t.Helper()
		if err := wire.parse(path, "child"); err != nil {
			t.Fatal(err)
		}
		if err := codexParseReference(ref, path, "child"); err != nil {
			t.Fatal(err)
		}
		manual := manualAnalysis("codex", path)
		for source, u := range map[string]model.Usage{"wire": wire.agents["child"].Usage, "generic": ref.agents["child"].Usage, "manual": manual.usage} {
			if u.Model != name || u.Compactions != 0 || (u.Telemetry == nil) != (input == 0) ||
				u.Telemetry != nil && u.Telemetry.InputTokens != input || source != "manual" && !slices.Equal(u.ByModel, parts) {
				t.Errorf("%s: model=%q compactions=%d tokens=%+v charges=%+v, want %q %d %+v", source, u.Model, u.Compactions, u.Telemetry, u.ByModel, name, input, parts)
			}
		}
	}
	check("B", 0, nil)
	local := codexTokenEvent(4, 10, 0, 0, 10, 0, 0)
	local["ordinal"] = 20
	appendRaw(t, path, encoded(t, local))
	check("B", 10, model.UsageByModel{{Model: "B", Input: 10}})
	turn["ordinal"], obj(turn["payload"])["model"] = 21, "C"
	next := codexTokenEvent(5, 7, 0, 0, 17, 0, 0)
	next["ordinal"] = 22
	appendRaw(t, path, encoded(t, turn, settings, next))
	check("C", 17, model.UsageByModel{{Model: "B", Input: 10}, {Model: "C", Input: 7}})
}

func TestManualUsageCodexChildBoundedTail(t *testing.T) {
	header := codexMeta("child", "root", "/root/sub")
	obj(header["payload"])["model"] = "B"
	obj(header["payload"])["subagent_history_start_ordinal"] = 20
	local := codexTokenEvent(3, 10, 0, 0, 10, 0, 0)
	local["ordinal"] = 21
	for _, tc := range []struct {
		size int
		want string
	}{{0, "B"}, {manualWideTailBytes + 1, "B"}, {manualTailBytes + 1, "C"}} {
		path := filepath.Join(t.TempDir(), "rollout-child.jsonl")
		records := encoded(t, header)
		if tc.want == "C" {
			pick := native("turn_context", object{"model": "C"}, 1)
			pick["ordinal"] = 20
			records += encoded(t, pick)
		}
		mustWrite(t, path, records+encoded(t, object{"type": "response_item", "data": strings.Repeat("x", tc.size)},
			native("turn_context", object{"model": "A"}, 1), codexTokenEvent(2, 20, 0, 0, 20, 0, 0), local))
		// Only the header has reached the metadata scanner. The tail may
		// include the header itself or start inside the inherited region.
		manualCache.Lock()
		manualCache.files["codex\x00"+path] = &manualFileEntry{scanner: newCompactionScannerWith("codex", path, 0, 1, compactScanDeadline)}
		manualCache.Unlock()
		e := manualAnalysis("codex", path)
		if e.scanComplete || !e.hasUsage || e.usage.Model != tc.want || e.usage.Telemetry == nil || e.usage.Telemetry.InputTokens != 10 {
			t.Fatalf("padding=%d: tail=%+v, want model %s", tc.size, e.usage, tc.want)
		}
	}
}

func TestUsageScannerCodexCumulativeRequiresMatchingPrefix(t *testing.T) {
	header := encoded(t, codexMeta("root", "", ""))
	last := object{"input_tokens": 10, "output_tokens": 7}
	total := object{"input_tokens": 26, "output_tokens": 14, "cached_input_tokens": 9, "cache_write_input_tokens": 5}
	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	mustWrite(t, path, header+encoded(t, codexCount(last, total), codexCount(object{"cached_input_tokens": 5}, total)))
	// Neither an incomplete file nor a backfill has the earlier 23 tokens.
	// Only the 17-token call and its own late read can be charged.
	for _, offset := range []int64{0, int64(len(header))} {
		scan := NewUsageScanner("codex", path, offset, "", "")
		if _, err := scan.Read(); err != nil {
			t.Fatal(err)
		}
		got, ok := scan.CodexTotal()
		events, err := NewRateScanner("codex", path, offset).Read()
		if !ok || err != nil || len(events) != 2 {
			t.Fatalf("offset=%d: snapshot=%v events=%+v err=%v", offset, ok, events, err)
		}
		var live UsageCounters
		for _, event := range events {
			live = live.MergeCodex(event.UsageCounters)
		}
		want := UsageCounters{Quality: UsageComponents, Input: 5, Output: 7, CacheRead: 5}
		if got.UsageCounters != want || live != want {
			t.Fatalf("offset=%d: history=%+v live=%+v want=%+v", offset, got.UsageCounters, live, want)
		}
	}
}

func TestCodexTokenCountBudgetLateDetail(t *testing.T) {
	t.Parallel()
	compact := object{"total_tokens": 17}
	padded := object{"input_tokens": 0, "cached_input_tokens": 0, "output_tokens": 0, "total_tokens": 17}
	full := object{"input_tokens": 10, "cached_input_tokens": 5, "cache_write_input_tokens": 2, "output_tokens": 7, "total_tokens": 17}
	sparse := object{"input_tokens": 10, "output_tokens": 7, "total_tokens": 17}
	for _, tc := range []struct {
		name         string
		first, total object
	}{{"compact", compact, compact}, {"zero parts", padded, compact}, {"sparse", compact, sparse}, {"full", compact, full}} {
		t.Run(tc.name, func(t *testing.T) {
			for _, mode := range []string{"wire", "generic"} {
				a, apply := codexUsageReader(t, mode)
				apply(native("turn_context", object{"model": "A"}, 1))
				apply(codexCount(tc.first, tc.first))
				if a.Usage.Telemetry != nil {
					t.Fatal("no measured input or cache split yet")
				}
				apply(native("turn_context", object{"model": "B"}, 3))
				apply(codexCount(full, tc.total))
				apply(codexCount(tc.first, tc.first))
				want := model.UsageByModel{{Model: "A", Input: 3, Output: 7, CacheRead: 5, CacheWrite: 2}}
				if u := a.Usage; u.Model != "B" || !slices.Equal(u.ByModel, want) || u.Telemetry == nil || u.Telemetry.Requests != 1 {
					t.Fatalf("%s late charge: %+v", mode, u)
				}
				apply(codexTokenEvent(4, 4, 0, 1, 14, 5, 8))
				want = append(want, model.ModelTokens{Model: "B", Input: 4, Output: 1})
				if u := a.Usage; !slices.Equal(u.ByModel, want) || u.Telemetry.Requests != 2 {
					t.Fatalf("%s next call: %+v", mode, u)
				}
			}
		})
	}
}

// A last-only record updates context but leaves the session counters at
// their previous value. The next total can then span two different models.
func TestCodexTokenCountBudgetGap(t *testing.T) {
	if isolate(t) {
		return
	}
	m, path := codexRefreshRun(t)
	appendRaw(t, path, encoded(t,
		native("turn_context", object{"model": "A"}, 3),
		codexTokenEvent(4, 100, 0, 0, 100, 0, 0),
		native("event_msg", object{"type": "token_count", "info": object{
			"last_token_usage": object{"input_tokens": 40, "total_tokens": 40},
		}}, 5)))
	var loader Loader
	first := loader.Load(m).Agents[0].Usage.ByModel
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	var start int64
	loader.state.codex.readSource = func(_ context.Context, f *os.File) io.Reader {
		start, err = f.Seek(0, io.SeekCurrent)
		return f
	}
	appendRaw(t, path, encoded(t,
		native("turn_context", object{"model": "B"}, 6),
		codexTokenEvent(7, 10, 0, 0, 160, 0, 0)))
	snap, ok := loader.Refresh(m)
	if !ok || err != nil || start != info.Size() {
		t.Fatalf("incremental read at %d, want %d: ok=%v err=%v", start, info.Size(), ok, err)
	}
	if !slices.Equal(first, model.UsageByModel{{Model: "A", Input: 100}}) || snap.Agents[0].Usage.Telemetry.InputTokens != 160 {
		t.Fatalf("before = %+v, after = %+v", first, snap.Agents[0].Usage.Telemetry)
	}
	if got := snap.Agents[0].Usage.ByModel; !slices.Equal(got, model.UsageByModel{{Model: "A", Input: 100}, {Input: 60}}) {
		t.Fatalf("cross-model gap must remain unattributed: %+v", got)
	}
}

// testdata/codex-usage.jsonl holds five consecutive token_count records from
// a real Codex 0.163 rollout (only the session_meta is replaced): the second
// repeats the first call, the last is a 264k-token call with no cache read.
func readCodexUsageSample(t *testing.T) []string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "codex-usage.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.SplitAfter(string(b), "\n")
	return lines[:len(lines)-1] // the empty string after the last newline
}

func TestCodexTokenCountFillsConsumptionAndCache(t *testing.T) {
	t.Parallel()
	lines := readCodexUsageSample(t)
	path := filepath.Join(t.TempDir(), "root.jsonl")
	// The first read stops inside the repeated record, as if Codex were
	// still writing it; the rest arrives on the next poll.
	half := len(lines[2]) / 2
	mustWrite(t, path, lines[0]+lines[1]+lines[2][:half])
	c := newCodexCollector(model.Agent{ID: "root", Status: model.Unknown})
	if err := c.parse(path, "root"); err != nil {
		t.Fatal(err)
	}
	a := c.agents["root"]
	first := a.Usage.Telemetry
	if first == nil || first.Requests != 1 {
		t.Fatalf("first read: %+v", first)
	}
	appendRaw(t, path, lines[2][half:]+strings.Join(lines[3:], ""))
	if err := c.parse(path, "root"); err != nil {
		t.Fatal(err)
	}
	want := model.TelemetryUsage{Requests: 4, InputTokens: 16336686 - 15893120, OutputTokens: 80748, CacheReadTokens: 15893120, CacheHitRate: 15893120.0 / 16336686}
	if got := a.Usage.Telemetry; got == nil || *got != want {
		t.Fatalf("telemetry = %+v, want %+v", got, want)
	}
	cache := a.Usage.Cache
	if cache == nil || !cache.Observed || cache.Warm || !cache.ExpiresAt.IsZero() || cache.Requests != 4 || cache.Misses != 1 || cache.HitRatio != want.CacheHitRate {
		t.Fatalf("cache = %+v", cache)
	}
	if a.Usage.Source != "codex" || a.Usage.Context != 265278 {
		t.Fatalf("usage = %+v", a.Usage)
	}
	if first.Requests != 1 {
		t.Fatalf("an earlier snapshot's telemetry changed: %+v", first)
	}
}

// Every token_count shape seen in real rollouts, and the ones a CLI version
// may lack: the page shows 「—」 for what the record does not hold.
func TestCodexTokenCountShapes(t *testing.T) {
	t.Parallel()
	tokens := func(input, cached, write, output float64) object {
		u := object{"input_tokens": input, "cache_write_input_tokens": write, "output_tokens": output, "total_tokens": input + output}
		if cached >= 0 {
			u["cached_input_tokens"] = cached
		}
		return u
	}
	for _, tc := range []struct {
		name      string
		info      any
		telemetry *model.TelemetryUsage
		hit       float64 // -2: no cache
	}{
		// Codex 0.153 against a cache-writing upstream: input includes the write.
		{"cache write", object{"total_token_usage": tokens(4921, 0, 4918, 5), "last_token_usage": tokens(4921, 0, 4918, 5)},
			&model.TelemetryUsage{Requests: 1, InputTokens: 3, OutputTokens: 5, CacheCreationTokens: 4918}, 0},
		{"no cached field", object{"total_token_usage": tokens(30000, -1, 0, 10), "last_token_usage": tokens(30000, -1, 0, 10)},
			&model.TelemetryUsage{Requests: 1, InputTokens: 30000, OutputTokens: 10}, -2},
		{"no total", object{"last_token_usage": tokens(1000, 500, 0, 10)}, nil, -2},
		{"info null", nil, nil, -2},
	} {
		path := filepath.Join(t.TempDir(), "root.jsonl")
		writeLines(t, path, codexMeta("root", "", ""), native("event_msg", object{"type": "token_count", "info": tc.info}, 1))
		c := newCodexCollector(model.Agent{ID: "root", Status: model.Unknown})
		if err := c.parse(path, "root"); err != nil {
			t.Fatal(err)
		}
		u := c.agents["root"].Usage
		if (u.Telemetry == nil) != (tc.telemetry == nil) || u.Telemetry != nil && *u.Telemetry != *tc.telemetry {
			t.Errorf("%s: telemetry = %+v, want %+v", tc.name, u.Telemetry, tc.telemetry)
		}
		if tc.hit == -2 && u.Cache != nil || tc.hit != -2 && (u.Cache == nil || u.Cache.HitRatio != tc.hit) {
			t.Errorf("%s: cache = %+v", tc.name, u.Cache)
		}
	}
}

// A hand-started Codex's tail still holds the cumulative total; how many
// calls made it is unknown there, not zero.
func TestManualCodexTailReadsTheSessionTotal(t *testing.T) {
	t.Parallel()
	u, ok := usageFromRecords("codex", []byte(strings.Join(readCodexUsageSample(t), "")))
	if !ok || u.Source != "codex" || u.Telemetry == nil || u.Telemetry.Requests != -1 || u.Telemetry.CacheReadTokens != 15893120 || u.Telemetry.OutputTokens != 80748 {
		t.Fatalf("usage = %+v telemetry %+v", u, u.Telemetry)
	}
	if u.Cache == nil || u.Cache.Requests != -1 || u.Cache.Misses != -1 || u.Cache.HitRatio != 15893120.0/16336686 {
		t.Fatalf("cache = %+v", u.Cache)
	}
}

func TestCodexTokenCountCacheBounds(t *testing.T) {
	for _, tc := range []struct{ read, write, wantRead, wantWrite int64 }{
		{600, 30, 500, 0},
		{400, 200, 400, 100},
		{-5, -10, 0, 0},
	} {
		counts := object{"input_tokens": 500, "cached_input_tokens": tc.read, "cache_write_input_tokens": tc.write, "output_tokens": 30, "total_tokens": 530}
		turn, rec := native("turn_context", object{"model": "A"}, 1), codexCount(counts, counts)
		raw := encoded(t, codexMeta("root", "", ""), turn, rec)
		path := filepath.Join(t.TempDir(), "rollout.jsonl")
		mustWrite(t, path, raw)
		c := newCodexCollector(model.Agent{ID: "root"})
		if err := c.parse(path, "root"); err != nil {
			t.Fatal(err)
		}
		generic, apply := codexUsageReader(t, "generic")
		apply(turn)
		apply(rec)
		want := model.ModelTokens{Model: "A", Input: 500 - tc.wantRead - tc.wantWrite, Output: 30, CacheRead: tc.wantRead, CacheWrite: tc.wantWrite}
		for mode, a := range map[string]*model.Agent{"wire": c.agents["root"], "generic": generic} {
			if got := a.Usage.ByModel; !slices.Equal(got, model.UsageByModel{want}) {
				t.Errorf("%s cache outside input: %+v want %+v", mode, got, want)
			}
		}
		if got, ok := usageFromRecords("codex", []byte(raw)); !ok || got.Context != 530 || got.Telemetry == nil ||
			got.Telemetry.InputTokens != want.Input || got.Telemetry.CacheReadTokens != want.CacheRead || got.Telemetry.CacheCreationTokens != want.CacheWrite {
			t.Errorf("manual cache outside input: %+v want %+v", got.Telemetry, want)
		}
	}
}

func TestCodexModelForFirstCharge(t *testing.T) {
	for _, source := range []string{"session_meta", "turn_context", "info", "picker", "long price key"} {
		t.Run(source, func(t *testing.T) {
			meta := native("session_meta", object{"id": "root"}, 0)
			turn := native("turn_context", object{}, 1)
			pick := native("event_msg", object{"type": "thread_settings_applied", "thread_settings": object{}}, 2)
			call := codexTokenEvent(3, 100, 30, 10, 100, 30, 10)
			name := "M"
			switch source {
			case "long price key":
				name = "gateway/" + strings.Repeat("a", 120) + "/2026"
				obj(turn["payload"])["model"] = name
			case "session_meta":
				obj(meta["payload"])["model"] = "M"
			case "turn_context":
				obj(turn["payload"])["model_name"] = "M"
			case "info":
				obj(nested(call, "payload", "info"))["model"] = "M"
			case "picker":
				obj(turn["payload"])["model"] = "old"
				obj(nested(pick, "payload", "thread_settings"))["model"] = "M"
				obj(nested(call, "payload", "info"))["model"] = "old"
			}
			raw := encoded(t, meta, turn, pick, call)
			path := filepath.Join(t.TempDir(), "root.jsonl")
			mustWrite(t, path, raw)
			want := model.UsageByModel{{Model: name, Input: 70, CacheRead: 30, Output: 10}}
			c := newCodexCollector(model.Agent{ID: "root"})
			if err := c.parse(path, "root"); err != nil {
				t.Fatal(err)
			}
			generic, apply := codexUsageReader(t, "generic")
			for _, record := range []object{meta, turn, pick, call} {
				apply(record)
			}
			for mode, a := range map[string]*model.Agent{"wire": c.agents["root"], "generic": generic} {
				if got := a.Usage.ByModel; !slices.Equal(got, want) {
					t.Errorf("%s charges = %+v, want %+v", mode, got, want)
				}
			}
			checkCodexModelScanners(t, name, NewUsageScanner("codex", path, 0, "", ""), NewRateScanner("codex", path, 0))
			if got, ok := usageFromRecords("codex", []byte(raw)); !ok || got.Model != model.Clip(name, 120) {
				t.Errorf("manual model from %s: %q", source, got.Model)
			}
		})
	}
}

// info is a per-call fallback. It cannot permanently pin subsequent calls
// to the first model or override an explicit picker in a previous read.
func TestCodexModelFromConsecutiveCalls(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	writeLines(t, path, native("session_meta", object{"id": "root"}, 0))
	c := newCodexCollector(model.Agent{ID: "root"})
	generic, apply := codexUsageReader(t, "generic")
	live := NewRateScanner("codex", path, 0)
	history := NewUsageScanner("codex", path, 0, "", "")
	var want model.UsageByModel
	for i, name := range []string{"A", "B", "picker"} {
		if name == "picker" {
			record := native("event_msg", object{"type": "thread_settings_applied", "thread_settings": object{"model": name}}, 3)
			appendRaw(t, path, encoded(t, record))
			apply(record)
			if got, _ := manualUsage("codex", path); got.Model != name {
				t.Fatalf("manual picker: %q", got.Model)
			}
		}
		record := codexTokenEvent(2*i+1, 10, 0, 0, int64(i+1)*10, 0, 0)
		obj(nested(record, "payload", "info"))["model"] = []string{"A", "B", "B"}[i]
		appendRaw(t, path, encoded(t, record))
		if err := c.parse(path, "root"); err != nil {
			t.Fatal(err)
		}
		apply(record)
		want.Add(model.ModelTokens{Model: name, Input: 10})
		for mode, a := range map[string]*model.Agent{"wire": c.agents["root"], "generic": generic} {
			if got := a.Usage; !slices.Equal(got.ByModel, want) || got.Model != name {
				t.Errorf("%s model %q charges %+v, want %q and %+v", mode, got.Model, got.ByModel, name, want)
			}
		}
		checkCodexModelScanners(t, name, history, live)
		history = NewUsageScanner("codex", path, history.Offset(), history.Model(), history.CWD())
		if got, ok := manualUsage("codex", path); !ok || got.Model != name {
			t.Errorf("manual model %s: %q", name, got.Model)
		}
	}
	// Reconstruct the second call after it leaves the active cursor.
	// A's fallback must not override B's price during the replay.
	appendRaw(t, path, encoded(t, codexTokenEvent(6, 10, 0, 0, 40, 0, 0),
		codexCount(object{"cached_input_tokens": 4}, object{"total_tokens": 20})))
	want.Add(model.ModelTokens{Model: "picker", Input: 10})
	want.Add(model.ModelTokens{Model: "B", Input: -4, CacheRead: 4})
	if err := c.parse(path, "root"); err != nil || !slices.Equal(c.agents["root"].Usage.ByModel, want) {
		t.Fatalf("late split: charges=%+v want=%+v err=%v", c.agents["root"].Usage.ByModel, want, err)
	}
}

func checkCodexModelScanners(t *testing.T, name string, history *UsageScanner, live *RateScanner) {
	t.Helper()
	if got, err := history.Read(); err != nil || len(got) != 1 || got[0].Model != name {
		t.Errorf("history model %s: %+v err=%v", name, got, err)
	}
	if got, err := live.Read(); err != nil || len(got) != 1 || got[0].Model != name {
		t.Errorf("rate model %s: %+v err=%v", name, got, err)
	}
}
