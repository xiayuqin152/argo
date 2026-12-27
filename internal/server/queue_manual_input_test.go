package server

import (
	"net/http"
	"testing"

	"loom/internal/ptyd"
)

func TestManualDropRetryIntoExistingDraft(t *testing.T) {
	s, m, _, writes := queueScopeFixture(t)
	stubScreen(t, ptyd.Screen{Lines: []string{"› 草稿", "", "  ? for shortcuts"}, CursorX: 6}, nil)
	s.attempts = newAttemptCache()
	mux := http.NewServeMux()
	s.registerQueue(mux)
	body := map[string]any{"source": "drop", "text": "中文\r\n附\x07件\x1b[201~ ", "submit": false}
	drop := func(attempt string, duplicate bool) {
		t.Helper()
		w := boundaryRequest(mux, "POST", "/api/agents/"+m.ID+"/queue", body, attempt)
		if w.Code != http.StatusOK || (w.Header().Get("X-Loom-Duplicate") == "1") != duplicate {
			t.Fatalf("drop %q: %d %s", attempt, w.Code, w.Body)
		}
		if !duplicate && (len(writes) != 1 || <-writes != "\x1b[200~中文\n附件 \x1b[201~") {
			t.Fatal("expected a single cleaned paste into the draft")
		}
		if len(writes) != 0 {
			t.Fatal("unexpected Enter or repeated paste")
		}
	}
	drop("first-drop", false)
	reloadQueueHub(t, s)
	s.attempts = newAttemptCache()
	drop("first-drop", true)
	drop("second-drop", false)
}
