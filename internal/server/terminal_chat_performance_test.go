package server

import (
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"loom/internal/ptyd"
	"loom/internal/tpsmeter"
	"loom/internal/usagestats"
)

func TestTerminalChatPerformance(t *testing.T) {
	s, _, id, m, _ := savedLaunchFixture(t, "codex")
	s.agents = newAgentHub(s)
	t.Cleanup(s.agents.close)
	meta, err := json.Marshal(agentMeta{Run: m.ID, Launch: m.LaunchID, Engine: "codex"})
	if err != nil {
		t.Fatal(err)
	}
	s.PTY = fakePTYForSubmitTest(t, func(req ptyd.Request) ptyd.Response {
		return ptyd.Response{OK: true, Terminal: &ptyd.Info{ID: req.ID, Alive: true, Agent: meta}}
	})
	appendQueueTranscript(t, m.Transcript, `{"type":"event_msg","timestamp":"2026-11-15T10:00:00Z","payload":{"type":"task_started","turn_id":"t"}}
{"type":"token_usage_record","timestamp":"2026-11-15T10:00:10Z","payload":{"turn_id":"t","response_id":"a","usage":{"output_tokens":800}}}
{"type":"event_msg","timestamp":"2026-11-15T10:00:11Z","payload":{"type":"task_complete","turn_id":"t","time_to_first_token_ms":2000}}
`)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/terminals/{id}/chat", s.terminalChat)
	mux.HandleFunc("GET /api/terminals/{id}/chat/navigation", s.terminalChatNavigation)
	get := func(query string, status int, want map[string]float64) map[string]json.RawMessage {
		t.Helper()
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/terminals/test/chat"+query, nil))
		var body map[string]json.RawMessage
		if w.Code != status || json.Unmarshal(w.Body.Bytes(), &body) != nil || strings.Contains(w.Body.String(), m.NativeHome) {
			t.Fatalf("chat%s: %d %s", query, w.Code, w.Body)
		}
		raw, present := body["performance"]
		var got map[string]float64
		if present != (want != nil) || present && (json.Unmarshal(raw, &got) != nil || !maps.Equal(got, want)) {
			t.Fatalf("chat%s performance want %v, got %s", query, want, w.Body)
		}
		return body
	}

	get("", 200, nil)
	scans := 0
	s.TPS = tpsmeter.New(tpsmeter.Options{
		Now: func() time.Time { return time.Date(2026, 11, 15, 10, 0, 15, 0, time.UTC) },
		Homes: func() []usagestats.Home {
			scans++
			return []usagestats.Home{{Path: m.NativeHome, Engine: "codex"}}
		},
	})
	t.Cleanup(s.TPS.Close)
	get("?after=0", 200, nil)
	if scans != 0 || s.TPS.Stats() != (tpsmeter.TailStats{}) {
		t.Fatal("cold chat started collection")
	}
	s.TPS.Sources(time.Minute)
	stats := s.TPS.Stats()
	want := map[string]float64{"outputPerSecond": 100, "ttftMs": 2000}
	body := get("?session="+id, 200, want)
	end := string(body["end"])
	get("?after=0", 200, want)
	poll := get("?after="+end, 200, want)
	if string(poll["items"]) != "[]" || string(poll["start"]) != end || string(poll["end"]) != end {
		t.Fatalf("unexpected idle poll: %s", poll)
	}
	for _, q := range []string{"?before=0", "?before=" + end, "?around=0", "/navigation", "/navigation?after=0", "?identity=1", "?bounded=1", "?bounded=1&after=0:0"} {
		get(q, 200, nil)
	}
	get("?after=1", 409, nil)
	get("?session=other", 409, nil)
	if scans != 1 || s.TPS.Stats() != stats {
		t.Fatalf("chat changed collection: scans=%d, stats %v -> %v", scans, stats, s.TPS.Stats())
	}

	// The path, session ID, size, mtime and cursor survive both replacements.
	data, err := os.ReadFile(m.Transcript)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(m.Transcript)
	if err != nil {
		t.Fatal(err)
	}
	replace := func(from, to string, want map[string]float64) {
		t.Helper()
		tmp := m.Transcript + ".tmp"
		write(t, tmp, strings.Replace(string(data), from, to, 1))
		if err := os.Chtimes(tmp, info.ModTime(), info.ModTime()); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(tmp, m.Transcript); err != nil {
			t.Fatal(err)
		}
		get("", 200, nil)
		get("?after="+end, 200, nil)
		s.TPS.Sources(time.Minute)
		get("?after="+end, 200, want)
	}
	if strconv.FormatInt(info.Size(), 10) != end {
		t.Fatalf("unexpected page end %s", end)
	}
	replace(`"output_tokens":800`, `"output_tokens":0  `, map[string]float64{"ttftMs": 2000})
	replace(`"time_to_first_token_ms":2000`, `"time_to_first_token_ms":0   `, map[string]float64{"outputPerSecond": 80})
	s.TPS.Close()
	get("", 200, nil)
}
