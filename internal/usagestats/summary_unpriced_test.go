package usagestats

import (
	"bytes"
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestSummaryUnpricedRawIdentity(t *testing.T) {
	const special = "model:vendor/a+b &=?%#\"' /中文"
	for _, tc := range []struct {
		name, config string
		missing      []string
		cost         float64
	}{
		{"no table", `{}`, []string{"", special, "priced", "unknown", "未知"}, 0},
		{"other model priced", `{"usage":{"pricing":{"priced":{"input":1,"output":1,"cache_read":1,"cache_write":1}}}}`, []string{"", special, "unknown", "未知"}, 0.000016},
		{"literal unknown priced", `{"usage":{"pricing":{"priced":{"input":1,"output":1,"cache_read":1,"cache_write":1},"未知":{"input":2,"output":2,"cache_read":2,"cache_write":2}}}}`, []string{"", special, "unknown"}, 0.000060},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			home, cwd := filepath.Join(root, "native"), filepath.Join(root, "cwd")
			if err := os.MkdirAll(cwd, 0700); err != nil {
				t.Fatal(err)
			}
			for _, row := range []struct {
				id, model                  string
				input, output, read, write int64
			}{
				{"empty", "", 7, 1, 3, 0}, {"literal", "未知", 13, 3, 6, 0},
				{"unknown", "unknown", 11, 2, 5, 0}, {"priced", "priced", 2, 4, 9, 1},
				{"special", special, 19, 3, 37, 5},
			} {
				writeFile(t, filepath.Join(home, "projects", "fixture", row.id+".jsonl"),
					claudeRecord(row.id, "2026-11-02T10:00:00+08:00", cwd, row.model, row.input, row.output, row.read, row.write))
			}
			config, state := filepath.Join(root, "config.json"), filepath.Join(root, "usage.json")
			writeFile(t, config, tc.config)
			svc, err := New(Options{StateFile: state, ConfigFile: config, UserHome: root,
				Location: fixedNow().Location(), Now: fixedNow,
				Homes: []Home{{Path: home, Engine: "claude", Label: "fixture"}}})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(svc.Close)
			scan(t, svc)
			if err := svc.Flush(); err != nil {
				t.Fatal(err)
			}
			cacheBefore, err := os.ReadFile(state)
			if err != nil {
				t.Fatal(err)
			}
			lastScan := svc.lastScan
			svc.scanObserve = func(context.Context, scanPhase, *scanGeneration) { t.Error("summary unexpectedly started a scan") }
			mux := http.NewServeMux()
			svc.Register(mux)
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, httptest.NewRequest("GET", "/api/usage/summary?days=7", nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("summary HTTP %d: %s", rec.Code, rec.Body.String())
			}
			var got Summary
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got.Pricing.UnpricedModels, tc.missing) {
				t.Errorf("raw unpriced identities: got %q, want %q", got.Pricing.UnpricedModels, tc.missing)
			}
			if b := got.Totals; b.Input != 52 || b.Output != 13 || b.CacheRead != 60 || b.CacheWrite != 6 || b.Total != 131 || b.Requests != 5 {
				t.Fatalf("token partition changed: %+v", b)
			}
			if tc.cost == 0 {
				if got.Pricing.Configured || got.Totals.Cost != nil {
					t.Fatalf("unconfigured amounts: %+v", got)
				}
			} else if got.Totals.Cost == nil || math.Abs(*got.Totals.Cost-tc.cost) > 1e-15 || !got.Totals.CostPartial {
				t.Fatalf("existing raw-model pricing changed: %+v, want %.6f partial", got.Totals, tc.cost)
			}
			var daily int64
			for _, day := range got.Daily {
				daily += day.Total
			}
			if daily != got.Totals.Total || got.Today.Total != 131 {
				t.Fatalf("daily/today partition changed: %+v", got)
			}
			for name, rows := range map[string][]Rank{"CLI": got.ByCLI, "model": got.ByModel, "workspace": got.ByWorkspace} {
				var sum int64
				for _, row := range rows {
					sum += row.Total
				}
				if sum != got.Totals.Total {
					t.Fatalf("%s partition: %d != %d", name, sum, got.Totals.Total)
				}
			}
			cacheAfter, err := os.ReadFile(state)
			if err != nil {
				t.Fatal(err)
			}
			configAfter, err := os.ReadFile(config)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(cacheBefore, cacheAfter) || !svc.lastScan.Equal(lastScan) || string(configAfter) != tc.config {
				t.Fatal("summary modified published cache, scan time or pricing config")
			}
		})
	}
}
