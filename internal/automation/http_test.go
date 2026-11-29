package automation

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"loom/internal/agent/providers"
	"loom/internal/auth"
)

func serveTest(t *testing.T, s *Service) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	s.Register(mux)
	srv := httptest.NewServer(auth.New(strings.Repeat("a", 64), auth.MemorySessions("")).Wrap(mux))
	t.Cleanup(srv.Close)
	return srv
}

func requestTest(t *testing.T, srv *httptest.Server, method, body, origin string, authenticated bool) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(method, srv.URL+"/api/automation/settings", strings.NewReader(body))
	if authenticated {
		req.Header.Set("Authorization", "Bearer "+strings.Repeat("a", 64))
	}
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	res, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	data, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(data)
}

func TestSettingsAuthOriginValidationAndPersistence(t *testing.T) {
	f := newFixture(t)
	srv := serveTest(t, f.s)
	if code, _ := requestTest(t, srv, "GET", "", "", false); code != 401 {
		t.Fatal(code)
	}
	if code, _ := requestTest(t, srv, "PUT", `{"crossReview":true}`, "http://foreign.invalid", true); code != 403 {
		t.Fatal(code)
	}
	for _, body := range []string{`{}`, `null`, `{"crossReview":"true"}`, `{"crossReview":true,"unknown":1}`, `{"crossReview":true} {}`, strings.Repeat("x", 5000)} {
		if code, _ := requestTest(t, srv, "PUT", body, srv.URL, true); code != 400 {
			t.Fatalf("%s: %d", body[:min(80, len(body))], code)
		}
	}
	if code, body := requestTest(t, srv, "PUT", `{"crossReview":true}`, srv.URL, true); code != 200 || !strings.Contains(body, `"crossReview":true`) {
		t.Fatalf("%d %s", code, body)
	}
	if f.s.Status().FailureFeedback {
		t.Fatal("partial update changed other switch")
	}
	f.restart()
	if !f.s.Status().CrossReview {
		t.Fatal("switch was not persistent")
	}
	info, err := os.Stat(f.s.opts.ConfigFile)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("config mode: %v %v", info, err)
	}
	// This feature's separate file never creates/overwrites config.json.
	if _, err := os.Stat(filepath.Join(filepath.Dir(f.s.opts.ConfigFile), "config.json")); !os.IsNotExist(err) {
		t.Fatal(err)
	}
}

func TestMissingAdaptersCannotEnableANonworkingFeature(t *testing.T) {
	isolated(t)
	s, err := New(Options{})
	if err != nil {
		t.Fatal(err)
	}
	s.Start()
	t.Cleanup(s.Close)
	srv := serveTest(t, s)
	code, body := requestTest(t, srv, "GET", "", "", true)
	if code != 200 || !strings.Contains(body, "团队角色表") || !strings.Contains(body, "Agent 消息队列") {
		t.Fatalf("status %d %s", code, body)
	}
	if code, _ := requestTest(t, srv, "PUT", `{"crossReview":true}`, srv.URL, true); code != 409 {
		t.Fatal(code)
	}
	if s.Status().CrossReview {
		t.Fatal("unavailable switch enabled")
	}
}

func TestNotificationHistoryAndLiveDelivery(t *testing.T) {
	f := newFixture(t)
	f.enable(false, true)
	for i := 0; i < 4; i++ {
		if err := f.s.HandleFailure(context.Background(), failureEvent(Command, string(rune('a'+i)))); err != nil {
			t.Fatal(err)
		}
	}
	srv := serveTest(t, f.s)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/api/automation/events", &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + strings.Repeat("a", 64)}, "Origin": {srv.URL}}})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	_, raw, err := conn.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var history struct {
		Type    string
		Notices []Notice
	}
	if err := json.Unmarshal(raw, &history); err != nil || history.Type != "history" || len(history.Notices) != 1 {
		t.Fatalf("history: %s %v", raw, err)
	}
	f.s.reportError(context.Background(), "自动化失败", io.ErrUnexpectedEOF)
	_, raw, err = conn.Read(ctx)
	if err != nil || !strings.Contains(string(raw), `"type":"notice"`) || !strings.Contains(string(raw), "自动化失败") {
		t.Fatalf("live: %s %v", raw, err)
	}
}

// D68: a corrupt record is set aside, startup goes on, and because the
// budgets cannot be checked any more both features are switched off rather
// than silently restarted from zero.
func TestCorruptStateIsReportedInsteadOfResettingBudgets(t *testing.T) {
	f := newFixture(t)
	for _, raw := range []string{`{"reviews":`, `null`, `{}`, `{"reviews":{},"failures":null}`} {
		on := true
		if _, err := f.s.UpdateSettings(SettingsPatch{CrossReview: &on}); err != nil {
			t.Fatal(err)
		}
		writeTest(t, f.s.opts.StateFile, raw)
		before, _ := filepath.Glob(f.s.opts.StateFile + ".invalid-*")
		s, err := New(f.o)
		if err != nil {
			t.Fatalf("corrupt state blocked startup: %s: %v", raw, err)
		}
		if st := s.Status(); st.CrossReview || st.FailureFeedback {
			t.Fatalf("%s: features left on with lost budgets: %+v", raw, st.Settings)
		}
		if q, _ := filepath.Glob(f.s.opts.StateFile + ".invalid-*"); len(q) != len(before)+1 {
			t.Fatalf("%s: not set aside", raw)
		}
		if again, err := New(f.o); err != nil || again.Status().CrossReview {
			t.Fatalf("%s: switch came back after a restart: %v", raw, err)
		}
	}
}

// FT150-03: the limit is validated on PUT (400, saved value kept), stored
// trimmed, cleared by "", and is what a launch reads (providers).
func TestToolMemoryLimitSetting(t *testing.T) {
	f := newFixture(t)
	srv := serveTest(t, f.s)
	for _, tc := range []struct {
		body  string
		code  int
		saved string
	}{
		{`{"toolMemoryLimit":" 8G "}`, 200, "8G"},
		{`{"toolMemoryLimit":"8"}`, 400, "8G"},
		{`{"toolMemoryLimit":8}`, 400, "8G"},
		{`{"crossReview":true}`, 200, "8G"},
		{`{"toolMemoryLimit":""}`, 200, ""},
	} {
		code, body := requestTest(t, srv, "PUT", tc.body, srv.URL, true)
		got, err := providers.ToolMemoryLimit()
		if code != tc.code || f.s.Status().ToolMemoryLimit != tc.saved || got != tc.saved || err != nil {
			t.Fatalf("%s: %d %s; launch reads %q %v", tc.body, code, body, got, err)
		}
	}
	requestTest(t, srv, "PUT", `{"toolMemoryLimit":"512m"}`, srv.URL, true)
	f.restart()
	if f.s.Status().ToolMemoryLimit != "512m" {
		t.Fatal("limit was not persistent")
	}
}
