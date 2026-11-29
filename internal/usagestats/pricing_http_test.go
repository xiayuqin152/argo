package usagestats

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"loom/internal/configfile"
)

func compactJSON(t *testing.T, raw json.RawMessage) string {
	t.Helper()
	var out bytes.Buffer
	if err := json.Compact(&out, raw); err != nil {
		t.Fatalf("compact %s: %v", raw, err)
	}
	return out.String()
}

func pricingTestService(t *testing.T) (*Service, *http.ServeMux, string) {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	path, err := configfile.Path()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	svc, err := New(Options{
		StateFile: filepath.Join(t.TempDir(), "usage-stats.json"),
		Location:  fixedNow().Location(), Now: fixedNow, Homes: []Home{},
	})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	svc.Register(mux)
	return svc, mux, path
}

func pricingRequest(t *testing.T, mux *http.ServeMux, method, body string) (*httptest.ResponseRecorder, PricingView) {
	t.Helper()
	var req *http.Request
	if body == "" {
		req = httptest.NewRequest(method, "/api/usage/pricing", nil)
	} else {
		req = httptest.NewRequest(method, "/api/usage/pricing", strings.NewReader(body))
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	var view PricingView
	if rec.Code == http.StatusOK {
		if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil {
			t.Fatalf("decode %s: %v", rec.Body.String(), err)
		}
	}
	return rec, view
}

func TestPricingGetDefaultsAndPutMinimalEdit(t *testing.T) {
	svc, mux, path := pricingTestService(t)

	rec, view := pricingRequest(t, mux, "GET", "")
	if rec.Code != http.StatusOK || view.Currency != "USD" || len(view.Pricing) != 0 {
		t.Fatalf("empty table: %d %+v %s", rec.Code, view, rec.Body.String())
	}

	initial := `{
  "gateway": {"listen": "127.0.0.1:0", "proxy": "keep"},
  "usage": {
    "currency": "EUR",
    "pricing": {"old": {"input": 1}},
    "other": {"keep": true}
  }
}`
	if err := os.WriteFile(path, []byte(initial), 0600); err != nil {
		t.Fatal(err)
	}
	rec, view = pricingRequest(t, mux, "GET", "")
	if rec.Code != http.StatusOK || view.Currency != "EUR" || view.Pricing["old"].Input != 1 {
		t.Fatalf("configured table: %d %+v", rec.Code, view)
	}

	rec, view = pricingRequest(t, mux, "PUT", `{"currency":"CNY","pricing":{"m":{"input":2,"output":3,"cache_read":0.5,"cache_write":1}}}`)
	if rec.Code != http.StatusOK || view.Currency != "CNY" || view.Pricing["m"].Output != 3 {
		t.Fatalf("save: %d %+v %s", rec.Code, view, rec.Body.String())
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var saved map[string]json.RawMessage
	if err := json.Unmarshal(raw, &saved); err != nil {
		t.Fatal(err)
	}
	if _, ok := saved["version"]; !ok {
		t.Errorf("config.json did not get its version: %s", raw)
	}
	if compactJSON(t, saved["gateway"]) != `{"listen":"127.0.0.1:0","proxy":"keep"}` {
		t.Errorf("gateway key was dropped or changed: %s", raw)
	}
	var usage map[string]json.RawMessage
	if err := json.Unmarshal(saved["usage"], &usage); err != nil {
		t.Fatal(err)
	}
	if compactJSON(t, usage["other"]) != `{"keep":true}` {
		t.Errorf("another usage key was dropped: %s", usage["other"])
	}
	var pricing map[string]Price
	if err := json.Unmarshal(usage["pricing"], &pricing); err != nil {
		t.Fatal(err)
	}
	if _, old := pricing["old"]; old || pricing["m"].CacheRead != 0.5 {
		t.Errorf("pricing not replaced: %+v", pricing)
	}

	// The live read path sees the new table without a restart.
	amount, currency, ok := svc.Cost("m", 1_000_000, 0, 0, 0)
	if !ok || currency != "CNY" || amount != 2 {
		t.Fatalf("Cost = %v %q %v", amount, currency, ok)
	}
}

func TestPricingPutValidatesAndCanClear(t *testing.T) {
	_, mux, path := pricingTestService(t)
	for name, body := range map[string]string{
		"negative":    `{"pricing":{"m":{"input":-1}}}`,
		"empty name":  `{"pricing":{"  ":{"input":1}}}`,
		"unknown":     `{"pricing":{},"wat":true}`,
		"two objects": `{"pricing":{}}{"pricing":{}}`,
		"null body":   `null`,
		"no table":    `{"currency":"USD"}`,
		"null table":  `{"pricing":null}`,
		"null number": `{"pricing":{"m":{"input":null}}}`,
		"misspelled":  `{"pricing":{"m":{"cacheRead":2}}}`,
	} {
		rec, _ := pricingRequest(t, mux, "PUT", body)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: status %d %s", name, rec.Code, rec.Body.String())
		}
	}
	// A broken usage value is reported instead of being silently replaced.
	if err := os.WriteFile(path, []byte(`{"gateway":{"listen":"x"},"usage":[]}`), 0600); err != nil {
		t.Fatal(err)
	}
	if rec, _ := pricingRequest(t, mux, "PUT", `{"pricing":{"m":{"input":1}}}`); rec.Code != http.StatusInternalServerError {
		t.Errorf("usage array: status %d %s", rec.Code, rec.Body.String())
	}

	// Clearing both fields removes them; reading reports the USD default and
	// the gateway key stays.
	if err := os.WriteFile(path, []byte(`{"gateway":{"listen":"x"},"usage":{"currency":"EUR","pricing":{"m":{"input":1}}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	if rec, _ := pricingRequest(t, mux, "PUT", `{"currency":"","pricing":{}}`); rec.Code != http.StatusOK {
		t.Fatalf("clear: %d %s", rec.Code, rec.Body.String())
	}
	_, view := pricingRequest(t, mux, "GET", "")
	if view.Currency != "USD" || len(view.Pricing) != 0 {
		t.Fatalf("after clear: %+v", view)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var saved map[string]json.RawMessage
	if err := json.Unmarshal(raw, &saved); err != nil {
		t.Fatal(err)
	}
	if _, ok := saved["usage"]; ok {
		t.Errorf("an emptied usage key was kept: %s", raw)
	}
	if compactJSON(t, saved["gateway"]) != `{"listen":"x"}` {
		t.Errorf("gateway key was changed: %s", raw)
	}
}
