package usagestats

import (
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"

	"loom/internal/agent/model"
)

func writePriceConfig(t *testing.T, text string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestPriceLookupMatching(t *testing.T) {
	path := writePriceConfig(t, `{"usage":{"currency":"CNY","pricing":{`+
		`"claude-sonnet-4-5":{"input":3,"output":15,"cache_read":0.3,"cache_write":3.75},`+
		`"gpt-5":{"input":1,"output":2},`+
		`"gpt-5-mini":{"input":0.2,"output":0.4}`+
		`}}}`)
	table, warnings := loadPrices(path)
	if len(warnings) != 0 {
		t.Fatalf("warnings: %v", warnings)
	}
	if !table.configured() || table.currencyOr() != "CNY" {
		t.Fatalf("table: %+v", table)
	}
	if p, ok := table.lookup("claude-sonnet-4-5-20250929"); !ok || p.Input != 3 || p.CacheWrite != 3.75 {
		t.Fatalf("prefix match: %+v %v", p, ok)
	}
	if p, ok := table.lookup("Claude-Sonnet-4-5"); !ok || p.Output != 15 {
		t.Fatalf("case-insensitive exact: %+v %v", p, ok)
	}
	if p, ok := table.lookup("gpt-5-mini-2026"); !ok || p.Input != 0.2 {
		t.Fatalf("longest prefix: %+v %v", p, ok)
	}
	if _, ok := table.lookup("gpt-5-nano"); ok {
		t.Fatal("prefixed name matched without a boundary")
	}
	if _, ok := table.lookup("unknown-model"); ok {
		t.Fatal("unknown model was priced")
	}
}

func TestPriceDefaultsAndFailures(t *testing.T) {
	if table, warnings := loadPrices(filepath.Join(t.TempDir(), "missing.json")); table.configured() || len(warnings) != 0 {
		t.Fatalf("missing config: %+v %v", table, warnings)
	}
	path := writePriceConfig(t, `{"usage":{"pricing":{"m":{"input":1}}}}`)
	table, warnings := loadPrices(path)
	if len(warnings) != 0 || table.currencyOr() != "USD" {
		t.Fatalf("default currency: %+v %v", table, warnings)
	}
	if p, ok := table.lookup("m"); !ok || p.Input != 1 || p.Output != 0 {
		t.Fatalf("partial price: %+v %v", p, ok)
	}

	bad := writePriceConfig(t, `{"usage":{"pricing":{"m":{"input":-1}}}}`)
	if table, warnings := loadPrices(bad); table.configured() || len(warnings) == 0 {
		t.Fatalf("negative price should be rejected: %+v %v", table, warnings)
	}
	invalid := writePriceConfig(t, `{`)
	if table, warnings := loadPrices(invalid); table.configured() || len(warnings) == 0 {
		t.Fatalf("invalid json should be reported: %+v %v", table, warnings)
	}
}

func TestPriceCost(t *testing.T) {
	path := writePriceConfig(t, `{"usage":{"pricing":{"m":{"input":3,"output":15,"cache_read":0.3,"cache_write":3.75}}}}`)
	table, _ := loadPrices(path)
	e := model.ModelTokens{Model: "m", Input: 1_000_000, Output: 1_000_000, CacheRead: 1_000_000, CacheWrite: 1_000_000}
	cost := table.cost(e).amount()
	if cost != 22.05 {
		t.Fatalf("cost: %v", cost)
	}
}

// Cost prices live counters for a single model: a
// configured model is priced in the table's currency, an unlisted one is not
// priced at all (tokens only, never an invented amount), and a changed file
// is picked up without restarting loomd.
func TestCostPricesLiveCountersAndRefusesUnlistedModels(t *testing.T) {
	path := writePriceConfig(t, `{"usage":{"currency":"EUR","pricing":{"claude-sonnet-4-5":{"input":3,"output":15,"cache_read":0.3,"cache_write":3.75}}}}`)
	s, err := New(Options{StateFile: filepath.Join(t.TempDir(), "s.json"), ConfigFile: path, Homes: []Home{}})
	if err != nil {
		t.Fatal(err)
	}
	amount, currency, ok := s.Cost("claude-sonnet-4-5-20250929", 1_000_000, 1_000_000, 1_000_000, 1_000_000)
	if !ok || currency != "EUR" || math.Abs(amount-22.05) > 1e-9 {
		t.Fatalf("priced = %v %q %v", amount, currency, ok)
	}
	if amount, currency, ok := s.Cost("gpt-unlisted", 1_000_000, 0, 0, 0); ok || amount != 0 || currency != "EUR" {
		t.Fatalf("unlisted = %v %q %v", amount, currency, ok)
	}
	if _, _, ok := s.Cost("claude-sonnet-4-5", 1, 0, 0, 0); !ok {
		t.Fatal("listed model reported unpriced")
	}
	if err := os.WriteFile(path, []byte(`{"usage":{"pricing":{}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := s.Cost("claude-sonnet-4-5", 1, 0, 0, 0); ok {
		t.Fatal("an emptied price table was not re-read")
	}
}

func TestCostConsistentAcrossViews(t *testing.T) {
	for _, tc := range []struct {
		name, rates string
		a, b        int64
		want        float64
	}{
		{"budget boundary", `"A":{"input":1},"B":{"output":1}`, 1000, 9000, 0.01},
		{"fractional rates", `"A":{"input":0.1},"B":{"output":0.7}`, 1_000_000, 1_000_000, 0.8},
		{"tiny charges", `"A":{"input":2e-318},"B":{"output":2e-318}`, 1, 1, math.SmallestNonzeroFloat64},
		{"large counts", `"A":{"input":1},"B":{"output":1}`, 1 << 52, (1 << 52) + 1, ((1 << 53) + 1) / 1e6},
		{"large finite charge", `"A":{"input":1e308},"B":{"output":1e308}`, 300_000, 200_000, 5e307},
		{"priced zero", `"A":{"input":0},"B":{}`, 1, 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			path := filepath.Join(home, "projects", "-work", "root.jsonl")
			stamp := fixedNow().Format(time.RFC3339)
			writeFile(t, path, claudeRecord("a", stamp, home, "A", tc.a, 0, 0, 0)+
				claudeRecord("b", stamp, home, "B", 0, tc.b, 0, 0))
			config := writePriceConfig(t, `{"usage":{"pricing":{`+tc.rates+`}}}`)
			svc := newTestService(t, home, t.TempDir(), config)
			defer svc.Close()
			parts := model.UsageByModel{{Model: "A", Input: tc.a}, {Model: "B", Output: tc.b}}
			for range 2 {
				if amount, _, ok := svc.CostByModel(parts); !ok || amount != tc.want {
					t.Fatalf("cost = %.17g, known = %v; want %.17g", amount, ok, tc.want)
				}
				parts[0], parts[1] = parts[1], parts[0]
			}
			scan(t, svc)
			s := svc.Summary(1)
			if len(s.ByCLI) != 1 || len(s.ByAgent) != 1 || len(s.ByWorkspace) != 1 {
				t.Fatalf("unexpected rankings: CLI=%+v agents=%+v workspaces=%+v", s.ByCLI, s.ByAgent, s.ByWorkspace)
			}
			session, err := svc.UsageOfFiles("claude", []string{path})
			if err != nil {
				t.Fatal(err)
			}
			for _, b := range []Bucket{s.Today, s.Totals, s.ByCLI[0].Bucket, s.ByAgent[0].Bucket, s.ByWorkspace[0].Bucket, session.Bucket} {
				if b.Cost == nil || b.CostPartial || b.Requests != 2 {
					t.Fatalf("incomplete bill: %+v", b)
				} else if *b.Cost != tc.want {
					t.Fatalf("rounded before summing: %.17g, want %.17g", *b.Cost, tc.want)
				}
			}
		})
	}
}

func TestCostPicksUpInPlacePriceEdit(t *testing.T) {
	svc, _, path := pricingTestService(t)
	defer svc.Close()
	writeFile(t, path, `{"usage":{"pricing":{"A":{"input":1}}}}`)
	if amount, _, ok := svc.Cost("A", 1_000_000, 0, 0, 0); !ok || amount != 1 {
		t.Fatalf("initial price = %v, %v", amount, ok)
	}
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, path, `{"usage":{"pricing":{"A":{"input":9}}}}`)
	if err := os.Chtimes(path, before.ModTime(), before.ModTime()); err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(before, after) || before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()) {
		t.Fatal("in-place edit changed file identity, size or mtime")
	}
	if amount, _, ok := svc.Cost("A", 1_000_000, 0, 0, 0); !ok || amount != 9 {
		t.Fatalf("stale price after in-place edit = %v, %v", amount, ok)
	}
	// prepareRates allocates a new divisor each time it builds a table.
	if first, next := svc.prices(), svc.prices(); first.divisor != next.divisor {
		t.Fatal("unchanged price table was rebuilt")
	}
}

func TestCostPicksUpReplacedPriceTable(t *testing.T) {
	path := writePriceConfig(t, `{"usage":{"pricing":{"A":{"input":1}}}}`)
	svc := newTestService(t, t.TempDir(), t.TempDir(), path)
	if amount, _, ok := svc.Cost("A", 1_000_000, 0, 0, 0); !ok || amount != 1 {
		t.Fatalf("initial price = %v, %v", amount, ok)
	}
	replaceFileKeepingMTime(t, path, `{"usage":{"pricing":{"A":{"input":9}}}}`)
	if amount, _, ok := svc.Cost("A", 1_000_000, 0, 0, 0); !ok || amount != 9 {
		t.Fatalf("stale price after atomic replacement = %v, %v", amount, ok)
	}
}

func replaceFileKeepingMTime(t *testing.T, path, data string) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	next := path + ".next"
	writeFile(t, next, data)
	if err := os.Chtimes(next, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(next, path); err != nil {
		t.Fatal(err)
	}
}
