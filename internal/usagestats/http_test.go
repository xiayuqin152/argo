package usagestats

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
)

func TestSummaryHTTP(t *testing.T) {
	svc, err := New(Options{
		StateFile: filepath.Join(t.TempDir(), "usage-stats.json"),
		Location:  fixedNow().Location(), Now: fixedNow,
		Homes: []Home{},
	})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	svc.Register(mux)

	for _, days := range []string{"0", "32", "abc"} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest("GET", "/api/usage/summary?days="+days, nil))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("days=%s: status %d", days, rec.Code)
		}
		var body map[string]string
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body["error"] == "" {
			t.Fatalf("days=%s body: %s", days, rec.Body.String())
		}
	}

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/api/usage/summary?days=7&refresh=1", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
	var got Summary
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Days != 7 || len(got.Daily) != 7 || got.TodayDate != "2026-11-02" || got.Today.Total != 0 {
		t.Fatalf("summary: %+v", got)
	}
}

// TestSummaryHTTPReportsThePageZone covers US-07: the page's tz reaches the
// daemon's zone store before the summary is read.
func TestSummaryHTTPReportsThePageZone(t *testing.T) {
	var seen []string
	svc, err := New(Options{
		StateFile: filepath.Join(t.TempDir(), "usage-stats.json"),
		Location:  fixedNow().Location(), Now: fixedNow, Homes: []Home{},
		ObserveTZ: func(tz string) { seen = append(seen, tz) },
	})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	svc.Register(mux)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/api/usage/summary?days=1&tz=Asia%2FShanghai", nil))
	if rec.Code != http.StatusOK || len(seen) != 1 || seen[0] != "Asia/Shanghai" {
		t.Fatalf("status %d, observed %v", rec.Code, seen)
	}
}
