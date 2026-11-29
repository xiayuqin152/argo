package schedule

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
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
