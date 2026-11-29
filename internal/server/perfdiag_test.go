package server

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func perfDiagDir() string { return filepath.Join(os.Getenv("XDG_STATE_HOME"), "loom", "diag") }

func TestPerfDiagStoresTheReportPrivately(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	report := map[string]any{"schema": 1, "mainThread": map[string]any{"timers": map[string]any{"p95": 12.5}}}
	w := e.do("POST", "/api/diag/perf", report, bearer)
	if w.Code != 200 {
		t.Fatalf("status %d: %s", w.Code, w.Body)
	}
	var res struct {
		Path  string `json:"path"`
		Bytes int    `json:"bytes"`
		Text  string `json:"text"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(res.Path) != perfDiagDir() || !strings.HasPrefix(filepath.Base(res.Path), "perf-") || !strings.HasSuffix(res.Path, ".json") {
		t.Fatalf("path %q is not under the private state diag directory %q", res.Path, perfDiagDir())
	}
	if st, err := os.Stat(res.Path); err != nil || st.Mode().Perm() != 0600 || st.Size() != int64(res.Bytes) {
		t.Fatalf("file: %v %v", st, err)
	}
	if st, err := os.Stat(perfDiagDir()); err != nil || st.Mode().Perm() != 0700 {
		t.Fatalf("directory: %v %v", st, err)
	}
	var stored struct {
		SavedAt string         `json:"savedAt"`
		Server  perfDiagServer `json:"server"`
		Client  map[string]any `json:"client"`
	}
	data, _ := os.ReadFile(res.Path)
	if err := json.Unmarshal(data, &stored); err != nil {
		t.Fatal(err)
	}
	// FT155-01: the page copies or saves exactly what was stored (server part included).
	if res.Text != string(data) {
		t.Fatalf("response text is not the stored file:\n%s\n---\n%s", res.Text, data)
	}
	if stored.Server.PID != os.Getpid() || stored.SavedAt == "" || stored.Client["schema"] != float64(1) {
		t.Fatalf("stored: %+v", stored)
	}
	if got := stored.Client["mainThread"].(map[string]any)["timers"].(map[string]any)["p95"]; got != 12.5 {
		t.Fatalf("client body not kept verbatim: %v", stored.Client)
	}
}

func TestPerfDiagRejectsWhatIsNotAReportAndNeedsTheToken(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	if w := e.do("POST", "/api/diag/perf", map[string]any{"schema": 1}); w.Code != 401 {
		t.Fatalf("no token: %d", w.Code)
	}
	for name, body := range map[string]any{"array": []int{1}, "string": "x", "number": 3, "null": nil} {
		if w := e.do("POST", "/api/diag/perf", body, bearer); w.Code != 400 {
			t.Fatalf("%s: %d %s", name, w.Code, w.Body)
		}
	}
	huge := map[string]any{"pad": strings.Repeat("x", perfDiagMaxBody)}
	if w := e.do("POST", "/api/diag/perf", huge, bearer); w.Code != 413 {
		t.Fatalf("too large: %d", w.Code)
	}
	if _, err := os.Stat(perfDiagDir()); err == nil {
		entries, _ := os.ReadDir(perfDiagDir())
		if len(entries) != 0 {
			t.Fatalf("a rejected report left files behind: %v", entries)
		}
	}
}

func TestPerfDiagNeverOverwritesAndKeepsTheNewest(t *testing.T) {
	if isolate(t) {
		return
	}
	newEnv(t) // private HOME/XDG
	now := time.Date(2026, 11, 3, 15, 4, 5, 0, time.Local)
	first, err := savePerfDiag(now, []byte(`{"n":1}`))
	if err != nil {
		t.Fatal(err)
	}
	second, err := savePerfDiag(now, []byte(`{"n":2}`)) // same second
	if err != nil {
		t.Fatal(err)
	}
	if first == second {
		t.Fatalf("second report overwrote the first: %s", first)
	}
	if b, _ := os.ReadFile(first); string(b) != `{"n":1}` {
		t.Fatalf("first report changed: %s", b)
	}
	for i := 1; i <= perfDiagKeep+5; i++ {
		if _, err := savePerfDiag(now.Add(time.Duration(i)*time.Second), []byte(`{}`)); err != nil {
			t.Fatal(err)
		}
	}
	entries, _ := os.ReadDir(perfDiagDir())
	if len(entries) != perfDiagKeep {
		t.Fatalf("kept %d reports, want %d", len(entries), perfDiagKeep)
	}
	if _, err := os.Stat(first); err == nil {
		t.Fatal("the oldest report was not pruned")
	}
	if _, err := os.Stat(filepath.Join(perfDiagDir(), "perf-20261103-150405-0.json")); err == nil {
		t.Fatal("unexpected file name")
	}
}
