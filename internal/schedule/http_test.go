package schedule

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestTestTickRouteOnlyExistsWithTestHookEnv(t *testing.T) {
	svc, err := New(Options{StateFile: filepath.Join(t.TempDir(), "scheduled_tasks.json")})
	if err != nil {
		t.Fatal(err)
	}
	call := func(body string) int {
		mux := http.NewServeMux()
		svc.Register(mux)
		req := httptest.NewRequest(http.MethodPost, "/api/scheduled/_test/tick", strings.NewReader(body))
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec.Code
	}

	t.Setenv("LOOM_SCHEDULE_TEST_HOOK", "")
	if code := call(`{"at":"2026-11-02T10:00:00Z"}`); code != http.StatusNotFound {
		t.Fatalf("without the test env the tick route must be 404, got %d", code)
	}

	t.Setenv("LOOM_SCHEDULE_TEST_HOOK", "1")
	if code := call(`{}`); code != http.StatusBadRequest {
		t.Fatalf("with the test env the tick route must exist and reject a missing time, got %d", code)
	}
}

// BG151-01 through the page's entry: an empty level is a 400, not "always".
func TestUpdateRouteRejectsEmptyNotify(t *testing.T) {
	f := newFixture(t)
	item := f.create(agentItem("巡检"))
	mux := http.NewServeMux()
	f.svc.Register(mux)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/scheduled/tasks/"+item.ID, strings.NewReader(`{"notify":""}`)))
	if got, _ := f.svc.Item(item.ID); rec.Code != http.StatusBadRequest || got.Notify != NotifyFailure {
		t.Fatalf("PUT notify \"\" = %d, stored %q", rec.Code, got.Notify)
	}
}

func TestTestTickUsesSameTimezoneAsPreview(t *testing.T) {
	t.Setenv("LOOM_SCHEDULE_TEST_HOOK", "1")
	for _, tc := range []struct {
		name   string
		expr   string
		cursor time.Time
		plan   time.Time
	}{
		{"spring gap", "30 2 * * *", time.Date(2026, 3, 8, 6, 59, 0, 0, time.UTC), time.Date(2026, 3, 9, 6, 30, 0, 0, time.UTC)},
		{"fall first fold", "30 1 * * *", time.Date(2026, 11, 1, 5, 29, 0, 0, time.UTC), time.Date(2026, 11, 1, 5, 30, 0, 0, time.UTC)},
		{"fall second fold", "30 1 * * *", time.Date(2026, 11, 1, 5, 30, 0, 0, time.UTC), time.Date(2026, 11, 1, 6, 30, 0, 0, time.UTC)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			ny := mustLoadLocation(t, "America/New_York")
			f.clk.Set(tc.cursor.In(ny))
			item := f.createWith("时区", func(it *Item) { it.Cron = tc.expr })
			preview, err := f.svc.Preview(item.Cron, tc.cursor.In(time.FixedZone("client", 8*3600)))
			if err != nil || len(preview) != 5 || !preview[0].Equal(tc.plan) {
				t.Fatalf("preview = %v, %v; want first slot %v", preview, err, tc.plan)
			}

			mux := http.NewServeMux()
			f.svc.Register(mux)
			for _, at := range []time.Time{tc.plan.Add(-time.Second), tc.plan, tc.plan} {
				rec := httptest.NewRecorder()
				body := strings.NewReader(`{"at":"` + at.Format(time.RFC3339) + `"}`)
				mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/scheduled/_test/tick", body))
				if rec.Code != http.StatusOK {
					t.Fatalf("tick at %v: HTTP %d: %s", at, rec.Code, rec.Body)
				}
			}
			runs, err := f.svc.Runs(item.ID, 10)
			if err != nil || len(runs) != 1 || f.agent.count() != 1 || !runs[0].Plan.Equal(tc.plan) {
				t.Fatalf("tick at %v: runs=%+v, starts=%d, err=%v; want one start at preview slot", tc.plan, runs, f.agent.count(), err)
			}
		})
	}
}
