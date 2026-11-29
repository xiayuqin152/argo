package ide

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestManualCodeContextUsesAuthorizedSource(t *testing.T) {
	_, root := testEnv(t)
	m := newTestManager(t, &fakeBridge{}, nil)
	s := startTestSession(t, m, root)
	c := dialInitialized(t, s, s.Token)
	defer c.CloseNow()
	sourceRoot := t.TempDir()
	file := filepath.Join(sourceRoot, "from-another-tab.go")
	if err := os.WriteFile(file, []byte("source"), 0600); err != nil {
		t.Fatal(err)
	}
	calls := 0
	m.opts.AuthorizeContext = func(ws, context, window string, folders []string, path string) error {
		calls++
		if ws != s.WS || context != "source-b" || window != "native-b" || len(folders) != 1 || folders[0] != sourceRoot || path != file {
			return errors.New("source is not current")
		}
		return nil
	}
	mux := http.NewServeMux()
	m.Register(mux)
	post := func(source map[string]any, ws, context string) *httptest.ResponseRecorder {
		body, _ := json.Marshal(map[string]any{"ws": ws, "context": context, "path": file, "source": source})
		r := httptest.NewRequest("POST", "/api/agents/run1/ide/manual-context", strings.NewReader(string(body)))
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		return w
	}
	source := map[string]any{"ws": s.WS, "context": "source-b", "window": "native-b", "folders": []string{sourceRoot}}
	if got := post(nil, s.WS, s.Context); got.Code != 403 {
		t.Fatalf("source-less path expanded session roots: %d", got.Code)
	}
	foreign := map[string]any{"ws": "other-workspace", "context": "source-b", "window": "native-b", "folders": []string{sourceRoot}}
	if got := post(foreign, s.WS, s.Context); got.Code != 403 || calls != 0 {
		t.Fatalf("foreign source accepted: %d, calls %d", got.Code, calls)
	}
	stale := map[string]any{"ws": s.WS, "context": "source-b", "window": "old-b", "folders": []string{sourceRoot}}
	if got := post(stale, s.WS, s.Context); got.Code != 403 {
		t.Fatalf("stale source accepted: %d", got.Code)
	}
	if got := post(source, s.WS, "other-agent-context"); got.Code != 404 {
		t.Fatalf("target identity changed: %d", got.Code)
	}
	if got := post(source, s.WS, s.Context); got.Code != 200 {
		t.Fatalf("cross-context source failed: %d %s", got.Code, got.Body)
	}
	if got := read(t, c)["params"].(map[string]any); got["filePath"] != file || got["text"] != "" {
		t.Fatalf("native clear uses a guessed target path: %v", got)
	}
	if s.contains(file) {
		t.Fatal("manual adoption expanded Agent IDE tool roots")
	}
	send(t, c, map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"})
	if got := read(t, c)["params"].(map[string]any); got["filePath"] != file || got["text"] != "" {
		t.Fatalf("reconnect did not clear the authorized source: %v", got)
	}
}

func TestManualCodeContextIsSessionScopedAndRestored(t *testing.T) {
	_, root := testEnv(t)
	m := newTestManager(t, &fakeBridge{}, nil)
	a := startTestSession(t, m, root)
	if _, err := m.StartSession("run2", SessionInfo{WorkspaceID: "w1", Context: a.Context, CWD: root, Roots: []Root{{Path: root}}}); err != nil {
		t.Fatal(err)
	}
	b := m.sessions["run2"]
	ca, cb := dialInitialized(t, a, a.Token), dialInitialized(t, b, b.Token)
	defer ca.CloseNow()
	defer cb.CloseNow()
	file := filepath.Join(root, "中文 file.go")
	sel := Selection{Workspaces: []string{"w1"}, Path: file, StartLine: 2, EndLine: 4, StartChar: 3, EndChar: 0, Text: "actual selection"}
	m.Selection(sel)
	read(t, ca)
	read(t, cb)
	mux := http.NewServeMux()
	m.Register(mux)
	adopt := func(ws, ctx string) *httptest.ResponseRecorder {
		body, _ := json.Marshal(map[string]string{"ws": ws, "context": ctx, "path": file})
		r := httptest.NewRequest("POST", "/api/agents/run1/ide/manual-context", strings.NewReader(string(body)))
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		return w
	}
	if w := adopt("foreign", a.Context); w.Code != 404 {
		t.Fatalf("foreign workspace accepted: %d", w.Code)
	}
	if w := adopt("w1", "other-context"); w.Code != 404 {
		t.Fatalf("foreign context accepted: %d", w.Code)
	}
	if w := adopt("w1", a.Context); w.Code != 200 {
		t.Fatalf("adopt: %d %s", w.Code, w.Body)
	}
	clear := read(t, ca)
	params := clear["params"].(map[string]any)
	if clear["method"] != "selection_changed" || params["filePath"] != file || params["text"] != "" || !params["selection"].(map[string]any)["isEmpty"].(bool) {
		t.Fatalf("native context not cleared: %v", clear)
	}
	sel.Text = "next selection"
	m.Selection(sel)
	if got := read(t, cb); got["params"].(map[string]any)["text"] != sel.Text {
		t.Fatalf("unadopted Agent lost selection: %v", got)
	}
	// A normal request remains usable; no hidden current-selection tool is
	// advertised and no automatic selection precedes the response.
	send(t, ca, map[string]any{"jsonrpc": "2.0", "id": 91, "method": "tools/list"})
	response := read(t, ca)
	if response["id"] != float64(91) {
		t.Fatalf("adopted Agent still received a selection: %v", response)
	}
	tools := response["result"].(map[string]any)["tools"].([]any)
	if len(tools) != 4 {
		t.Fatalf("unexpected IDE tool surface: %v", tools)
	}
	for _, tool := range tools {
		if strings.Contains(tool.(map[string]any)["name"].(string), "selection") {
			t.Fatal("hidden selection tool remains")
		}
	}
	braw, err := os.ReadFile(a.saved)
	if err != nil {
		t.Fatal(err)
	}
	var record saved
	if err := json.Unmarshal(braw, &record); err != nil || !record.ManualContext {
		t.Fatalf("adoption was not saved: %s %v", braw, err)
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	m2 := newTestManager(t, &fakeBridge{}, nil)
	m2.Restore(map[string]bool{"run1": true, "run2": true})
	if m2.sessions["run1"] == nil || !m2.sessions["run1"].manualContext || m2.sessions["run2"].manualContext {
		t.Fatal("session-level selection policy was not restored")
	}
	restored := m2.sessions["run1"]
	cc := dial(t, restored, restored.Token)
	defer cc.CloseNow()
	send(t, cc, map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"})
	if got := read(t, cc)["params"].(map[string]any); got["filePath"] != file || got["text"] != "" {
		t.Fatalf("reconnected native context not cleared: %v", got)
	}
}

func TestFirstManualAdoptionAfterDaemonRestoreClearsRememberedNativeSelection(t *testing.T) {
	_, root := testEnv(t)
	m := newTestManager(t, &fakeBridge{}, nil)
	s := startTestSession(t, m, root)
	c := dialInitialized(t, s, s.Token)
	file := filepath.Join(root, "before-restart.go")
	m.Selection(Selection{Workspaces: []string{"w1"}, Path: file, StartLine: 2, EndLine: 3, Text: "native remembered selection"})
	if got := read(t, c)["params"].(map[string]any)["text"]; got != "native remembered selection" {
		t.Fatal(got)
	}
	m.Close()
	c.CloseNow()
	restored := newTestManager(t, &fakeBridge{}, nil)
	restored.Restore(map[string]bool{"run1": true})
	s = restored.sessions["run1"]
	c = dialInitialized(t, s, s.Token)
	defer c.CloseNow()
	// There has been no post-restart editor selection. Adoption must still
	// clear the native client's pre-restart context using a current valid path.
	newPath := filepath.Join(root, "current-file.go")
	if err := s.useManualContext(newPath); err != nil {
		t.Fatal(err)
	}
	got := read(t, c)["params"].(map[string]any)
	if got["filePath"] != newPath || got["text"] != "" || !got["selection"].(map[string]any)["isEmpty"].(bool) {
		t.Fatalf("restored native context retained: %v", got)
	}
}

func TestSlowNativeClientDoesNotBlockSelectionProducer(t *testing.T) {
	_, root := testEnv(t)
	m := newTestManager(t, &fakeBridge{}, nil)
	s := startTestSession(t, m, root)
	c := dialInitialized(t, s, s.Token)
	defer c.CloseNow()
	// The initialize round-trip proves serve() registered this native
	// connection, so holding its write mutex needs no timing wait.
	var peer *client
	s.mu.Lock()
	for p := range s.conns {
		peer = p
	}
	s.mu.Unlock()
	if peer == nil {
		t.Fatal("native fixture did not connect")
	}
	peer.wmu.Lock()
	locked := true
	defer func() {
		if locked {
			peer.wmu.Unlock()
		}
	}()
	sel := Selection{Workspaces: []string{"w1"}, Path: filepath.Join(root, "file.go"), StartLine: 1, EndLine: 1, Text: "first"}
	m.Selection(sel)
	produced := make(chan struct{})
	go func() { sel.Text = "latest"; m.Selection(sel); close(produced) }()
	select {
	case <-produced:
	case <-time.After(200 * time.Millisecond):
		t.Fatal("slow native writer blocked the bridge producer")
	}
	adopted := make(chan error, 1)
	go func() { adopted <- s.useManualContext(sel.Path) }()
	peer.wmu.Unlock()
	locked = false
	for {
		got := read(t, c)
		if got["params"].(map[string]any)["text"] == "" {
			break
		}
	}
	if err := <-adopted; err != nil {
		t.Fatal(err)
	}
}
