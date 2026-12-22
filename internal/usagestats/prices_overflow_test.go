package usagestats

import (
	"encoding/json"
	"fmt"
	"math"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"loom/internal/agent/model"
)

// A finite but enormous unit price is still a legal saved value: the boundary
// is JSON representability, not an invented business cap. The overflow is dealt
// with at cost/aggregation time instead.
func TestValidPricesAcceptsLargeFiniteRejectsNonFinite(t *testing.T) {
	if _, err := validPrices(map[string]json.RawMessage{
		"m": json.RawMessage(`{"input":1e308}`),
	}); err != nil {
		t.Fatalf("a finite 1e308 price must be accepted: %v", err)
	}
	for _, raw := range []string{`{"input":1e999}`, `{"input":-1e999}`, `{"input":NaN}`} {
		if _, err := validPrices(map[string]json.RawMessage{"m": json.RawMessage(raw)}); err == nil {
			t.Errorf("non-finite price %s must be rejected", raw)
		}
	}
}

// The budget guard never receives an Inf/NaN amount: an overflowing live cost
// is reported as unpriced so its caller keeps working with tokens only.
func TestCostNeverReturnsNonFinite(t *testing.T) {
	path := writePriceConfig(t, `{"usage":{"pricing":{"m":{"input":1e308}}}}`)
	s, err := New(Options{StateFile: filepath.Join(t.TempDir(), "s.json"), ConfigFile: path, Homes: []Home{}})
	if err != nil {
		t.Fatal(err)
	}
	amount, _, ok := s.Cost("m", 2_000_000, 0, 0, 0)
	if ok || math.IsInf(amount, 0) || math.IsNaN(amount) {
		t.Fatalf("overflow must be unpriced and finite, got amount=%v ok=%v", amount, ok)
	}
}

// The shared accum entry keeps every Bucket JSON-encodable when the second
// finite input makes the running sum exceed MaxFloat64. It retains the first
// finite amount as a lower bound and marks both the overflow and partial cost.
func TestAccumDropsOverflowingCostAndStaysEncodable(t *testing.T) {
	a := &accum{}
	a.add(aggregate{Input: 1, Requests: 1}, charge{new(big.Rat).SetFloat64(math.MaxFloat64 / 2).Num(), big.NewInt(1)})
	a.add(aggregate{Input: 1, Requests: 1}, charge{new(big.Rat).SetFloat64(math.MaxFloat64).Num(), big.NewInt(1)})
	if !a.overflow {
		t.Fatal("the finite second input must be observed as an overflowing sum")
	}
	b := a.result()
	if b.Cost == nil || *b.Cost != math.MaxFloat64/2 || !isFinite(*b.Cost) {
		t.Fatalf("bucket must retain the first finite amount: %+v", b)
	}
	if !b.CostPartial {
		t.Fatalf("overflowing sum must be marked partial: %+v", b)
	}
	if _, err := json.Marshal(b); err != nil {
		t.Fatalf("bucket must stay encodable: %v", err)
	}
	if b.Total != 2 {
		t.Fatalf("token counters must be retained when cost overflows: %+v", b)
	}
}

// End to end through the Summary read path (the same path a hand-edited
// config.json uses): 2e6 tokens priced at 1e308 overflows, yet the Summary is
// fully encodable, carries no Inf cost, and raises an explicit warning.
func TestSummaryStaysEncodableWhenCostOverflows(t *testing.T) {
	base := t.TempDir()
	home := filepath.Join(base, "home")
	cwd := filepath.Join(home, "plain")
	if err := os.MkdirAll(cwd, 0o700); err != nil {
		t.Fatal(err)
	}
	claude := filepath.Join(base, "claude")
	writeFile(t, filepath.Join(claude, "projects", "-w", "s.jsonl"),
		claudeRecord("ovf", "2026-11-01T10:00:00+08:00", cwd, "m", 2_000_000, 0, 0, 0))
	configDir := filepath.Join(t.TempDir(), "loom")
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(configDir, "config.json"), `{"usage":{"pricing":{"m":{"input":1e308}}}}`)
	svc, err := New(Options{
		StateFile: filepath.Join(t.TempDir(), "usage-stats.json"), Location: fixedNow().Location(), Now: fixedNow,
		UserHome: home, ConfigFile: filepath.Join(configDir, "config.json"),
		Homes: []Home{{Path: claude, Engine: "claude", Label: "Claude Code"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	scan(t, svc)
	summary := svc.Summary(7)
	if _, err := json.Marshal(summary); err != nil {
		t.Fatalf("Summary must encode despite the overflowing price: %v", err)
	}
	if !strings.Contains(strings.Join(summary.Warnings, "\n"), "m") {
		t.Fatalf("an explicit overflow warning is required, got %+v", summary.Warnings)
	}
	for _, r := range summary.ByModel {
		if r.Cost != nil && !isFinite(*r.Cost) {
			t.Fatalf("model row cost is non-finite: %+v", r)
		}
	}
}

type overflowEvent struct {
	id        string
	model     string
	input     int64
	expectInf bool
}

// Two records in separate transcripts stay independent buckets even when they
// share a day, cwd and model. Each one is finite at 9e307; their sum overflows.
func summaryForOverflowEvents(t *testing.T, events []overflowEvent) Summary {
	t.Helper()
	base := t.TempDir()
	home := filepath.Join(base, "home")
	cwd := filepath.Join(home, "plain")
	if err := os.MkdirAll(cwd, 0o700); err != nil {
		t.Fatal(err)
	}
	claude := filepath.Join(base, "claude")
	for i, event := range events {
		id := event.id
		if id == "" {
			id = fmt.Sprintf("ovf-%d", i)
		}
		writeFile(t, filepath.Join(claude, "projects", "-w", id+".jsonl"),
			claudeRecord(id, "2026-11-01T10:00:00+08:00", cwd, event.model, event.input, 0, 0, 0))
	}
	configDir := filepath.Join(t.TempDir(), "loom")
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(configDir, "config.json")
	writeFile(t, configPath, `{"usage":{"pricing":{"m":{"input":1e308},"n":{"input":1e308}}}}`)
	table, warnings := loadPrices(configPath)
	if len(warnings) != 0 {
		t.Fatalf("fixture price table must load: %v", warnings)
	}
	for _, event := range events {
		cost := table.cost(model.ModelTokens{Model: event.model, Input: event.input}).amount()
		if event.expectInf {
			if !math.IsInf(cost, 0) {
				t.Fatalf("fixture must produce a direct overflow: model=%s input=%d cost=%v", event.model, event.input, cost)
			}
			continue
		}
		if !isFinite(cost) {
			t.Fatalf("fixture premise must be finite per event: model=%s input=%d cost=%v", event.model, event.input, cost)
		}
	}
	svc, err := New(Options{
		StateFile: filepath.Join(t.TempDir(), "usage-stats.json"), Location: fixedNow().Location(), Now: fixedNow,
		UserHome: home, ConfigFile: configPath,
		Homes: []Home{{Path: claude, Engine: "claude", Label: "Claude Code"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	scan(t, svc)
	return svc.Summary(7)
}

func decodeSummaryResponse(t *testing.T, summary Summary) Summary {
	t.Helper()
	rec := httptest.NewRecorder()
	writeJSON(rec, http.StatusOK, summary)
	if rec.Code != http.StatusOK {
		t.Fatalf("Summary HTTP status = %d, body %s", rec.Code, rec.Body.String())
	}
	var decoded Summary
	if err := json.NewDecoder(rec.Body).Decode(&decoded); err != nil {
		t.Fatalf("Summary HTTP response must be valid JSON: %v", err)
	}
	return decoded
}

func TestSummaryWarnsWhenOneModelCostSumOverflows(t *testing.T) {
	summary := summaryForOverflowEvents(t, []overflowEvent{{id: "one", model: "m", input: 900000}, {id: "two", model: "m", input: 900000}})
	summary = decodeSummaryResponse(t, summary)
	if summary.Totals.Total != 1800000 || !summary.Totals.CostPartial {
		t.Fatalf("tokens and partial lower bound must be retained: totals=%+v pricing=%+v byModel=%+v warnings=%+v", summary.Totals, summary.Pricing, summary.ByModel, summary.Warnings)
	}
	if summary.Totals.Cost == nil || !isFinite(*summary.Totals.Cost) {
		t.Fatalf("total cost must stay finite: %+v", summary.Totals.Cost)
	}
	warnings := strings.Join(summary.Warnings, "\n")
	if !strings.Contains(warnings, "模型 m") || !strings.Contains(warnings, "合计") {
		t.Fatalf("model sum overflow must name the model and the aggregation: %s", warnings)
	}
	if len(summary.Pricing.UnpricedModels) != 1 || summary.Pricing.UnpricedModels[0] != "m" {
		t.Fatalf("the partially priced model must keep the existing unpriced meaning: %+v", summary.Pricing.UnpricedModels)
	}
	for _, row := range summary.ByModel {
		if row.Name == "m" && !row.CostPartial {
			t.Fatalf("model row must also be partial: %+v", row)
		}
	}
}

func TestSummaryWarnsWhenOnlyTotalCostOverflows(t *testing.T) {
	summary := summaryForOverflowEvents(t, []overflowEvent{{id: "one", model: "m", input: 900000}, {id: "two", model: "n", input: 900000}})
	summary = decodeSummaryResponse(t, summary)
	if summary.Totals.Total != 1800000 || !summary.Totals.CostPartial {
		t.Fatalf("global total must retain tokens and partial state: totals=%+v pricing=%+v byModel=%+v warnings=%+v", summary.Totals, summary.Pricing, summary.ByModel, summary.Warnings)
	}
	warnings := strings.Join(summary.Warnings, "\n")
	if !strings.Contains(warnings, "合计") || strings.Contains(warnings, "模型 m") || strings.Contains(warnings, "模型 n") {
		t.Fatalf("global overflow must not blame either finite model: %s", warnings)
	}
	if len(summary.Pricing.UnpricedModels) != 0 {
		t.Fatalf("finite models are not unpriced when only their total overflows: %+v", summary.Pricing.UnpricedModels)
	}
	for _, row := range summary.ByModel {
		if row.CostPartial {
			t.Fatalf("each model subtotal is complete and finite: %+v", row)
		}
	}
}

func TestSummaryKeepsGlobalOverflowWarningWithSingleOverflow(t *testing.T) {
	summary := summaryForOverflowEvents(t, []overflowEvent{{id: "one", model: "m", input: 900000}, {id: "two", model: "n", input: 900000}, {id: "three", model: "m", input: 2000000, expectInf: true}})
	summary = decodeSummaryResponse(t, summary)
	if summary.Totals.Total != 3800000 || !summary.Totals.CostPartial {
		t.Fatalf("mixed overflow must retain all tokens and partial total: %+v", summary.Totals)
	}
	warnings := strings.Join(summary.Warnings, "\n")
	if !strings.Contains(warnings, "各模型的已定价费用分别可表示") {
		t.Fatalf("a direct model overflow must not suppress the global sum warning: %s", warnings)
	}
	if len(summary.Pricing.UnpricedModels) != 1 || summary.Pricing.UnpricedModels[0] != "m" {
		t.Fatalf("only the directly overflowing model belongs in UnpricedModels: %+v", summary.Pricing.UnpricedModels)
	}
}

// Defense in depth at the HTTP boundary: a value that somehow cannot be encoded
// becomes a real 500 JSON response rather than a 200 with an empty body.
func TestWriteJSONReportsEncodeFailure(t *testing.T) {
	inf := math.Inf(1)
	rec := httptest.NewRecorder()
	writeJSON(rec, http.StatusOK, map[string]any{"cost": inf})
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("500 body must itself be valid JSON: %v %s", err, rec.Body.String())
	}
}
