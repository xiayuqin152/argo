package usagestats

import (
	"math"
	"os"
	"path/filepath"
	"testing"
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
	e := Event{Model: "m", Input: 1_000_000, Output: 1_000_000, CacheRead: 1_000_000, CacheWrite: 1_000_000}
	cost, ok := table.cost(e)
	if !ok || math.Abs(cost-22.05) > 1e-9 {
		t.Fatalf("cost: %v %v", cost, ok)
	}
}

// Cost is what the budget guard calls with a run's live counters: a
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
