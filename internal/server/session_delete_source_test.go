package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"loom/internal/sessions"
)

// Focused handler/scan-gate acceptance on real private JSONL. This does not
// start a listener or exercise browser, HTTP auth or daemon lifecycle.
func TestSessionDeleteBindsConfirmedSource(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	for key, sub := range map[string]string{"XDG_CONFIG_HOME": "config", "XDG_STATE_HOME": "state", "XDG_CACHE_HOME": "cache", "XDG_DATA_HOME": "data", "XDG_RUNTIME_DIR": "run"} {
		t.Setenv(key, filepath.Join(home, sub))
	}
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("CODEX_HOME", "")
	favoriteFixture(t, &env{home: home})
	s := &Server{ctx: context.Background(), sessions: sessions.New(sessions.Options{CacheDir: filepath.Join(home, "cache"), TrashDir: filepath.Join(home, "trash")})}
	id := "confirmed-native-source"
	pathA := writeClaudeSession(t, home, "/private/source-a", id, "source A", "Source A")
	scan := func() {
		t.Helper()
		if err := s.sessions.Scan(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	lookup := func() sessions.Session {
		t.Helper()
		rows, _ := s.sessions.Snapshot()
		if len(rows) != 1 {
			t.Fatalf("private fixture sessions: %+v", rows)
		}
		return rows[0]
	}
	remove := func(source string) *httptest.ResponseRecorder {
		t.Helper()
		b, _ := json.Marshal(map[string]any{"engine": "claude", "source": source, "confirm": true})
		r := httptest.NewRequest(http.MethodDelete, "/api/sessions/"+id, strings.NewReader(string(b)))
		r.SetPathValue("id", id)
		w := httptest.NewRecorder()
		s.deleteSession(w, r)
		return w
	}
	scan()
	original := lookup()
	if got := remove(""); got.Code != http.StatusBadRequest {
		t.Fatalf("missing source: %d %s", got.Code, got.Body)
	}
	// Capture the guard before the scan, as a request awaiting the scan gate
	// would. The same engine/id then has only native source B in the index.
	guardA := s.sessionDeleteGuard(original)
	if err := os.Remove(pathA); err != nil {
		t.Fatal(err)
	}
	pathB := writeClaudeSession(t, home, "/private/source-b", id, "source B", "Source B")
	scan()
	replacement := lookup()
	if sessions.SessionSource(replacement) == sessions.SessionSource(original) {
		t.Fatal("fixture did not change native source")
	}
	if _, err := s.sessions.Delete(context.Background(), original.Engine, original.ID, sessions.SessionSource(original), guardA); !errors.Is(err, sessions.ErrDeleteSourceChanged) {
		t.Fatalf("source changed while waiting for scan gate: %v", err)
	}
	for _, source := range []string{sessions.SessionSource(original), pathB, "forged-source"} {
		if got := remove(source); got.Code != http.StatusConflict {
			t.Fatalf("stale/forged source %q: %d %s", source, got.Code, got.Body)
		}
	}
	if b, err := os.ReadFile(pathB); err != nil || !strings.Contains(string(b), "source B") {
		t.Fatalf("stale confirmation changed B: %q, %v", b, err)
	}
	if page, err := s.sessions.ListTrash(0, 100); err != nil || page.Total != 0 {
		t.Fatalf("rejected deletes created receipts: %+v, %v", page, err)
	}
	// The existing unique-record refusal still applies with a valid token.
	writeClaudeSession(t, home, "/private/source-a", id, "source A", "Source A")
	scan()
	if got := remove(sessions.SessionSource(replacement)); got.Code == http.StatusOK {
		t.Fatal("duplicate native sources became deletable")
	}
	if _, err := os.Stat(pathA); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(pathB); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(pathA); err != nil {
		t.Fatal(err)
	}
	scan()
	// A source token never bypasses the ordinary changed-record protection.
	f, err := os.OpenFile(pathB, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	_, writeErr := f.WriteString("\n")
	closeErr := f.Close()
	if err := errors.Join(writeErr, closeErr); err != nil {
		t.Fatal(err)
	}
	if got := remove(sessions.SessionSource(replacement)); got.Code == http.StatusOK {
		t.Fatal("valid source bypassed changed-record protection")
	}
	scan()
	got := remove(sessions.SessionSource(replacement))
	if got.Code != http.StatusOK {
		t.Fatalf("fresh B confirmation: %d %s", got.Code, got.Body)
	}
	if _, err := os.Stat(pathB); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("confirmed B was not moved: %v", err)
	}
	var deleted struct{ Trash string }
	if err := json.Unmarshal(got.Body.Bytes(), &deleted); err != nil || deleted.Trash == "" {
		t.Fatalf("receipt: %+v, %v", deleted, err)
	}
	if _, err := s.sessions.Restore(context.Background(), deleted.Trash); err != nil {
		t.Fatal(err)
	}
	t.Log("stale/missing/forged source refused; scan-gate source recheck refused A→B; uniqueness and changed-file protections retained; fresh B confirmation and restore passed")
}

type cancelAfterPartialScan struct {
	context.Context
	cancel context.CancelFunc
	ix     *sessions.Index
}

func (c *cancelAfterPartialScan) Err() error {
	_, status := c.ix.Snapshot()
	if status.Scanned >= 32 {
		c.cancel()
	}
	return c.Context.Err()
}

func TestSessionDeleteAfterCanceledColdScan(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	for key, sub := range map[string]string{"XDG_CONFIG_HOME": "config", "XDG_STATE_HOME": "state", "XDG_CACHE_HOME": "cache", "XDG_DATA_HOME": "data", "XDG_RUNTIME_DIR": "run"} {
		t.Setenv(key, filepath.Join(home, sub))
	}
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("CODEX_HOME", "")
	favoriteFixture(t, &env{home: home})
	native := filepath.Join(home, ".claude")
	opts := sessions.Options{ClaudeHomes: []string{native}, CodexHomes: []string{filepath.Join(home, ".codex")}, CacheDir: filepath.Join(home, "cache"), TrashDir: filepath.Join(home, "trash")}
	writeRecord := func(dir, id, prompt, stamp string) string {
		t.Helper()
		file := filepath.Join(native, "projects", dir, id+".jsonl")
		if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
			t.Fatal(err)
		}
		body := fmt.Sprintf("{\"type\":\"user\",\"sessionId\":%q,\"cwd\":\"/private/review\",\"timestamp\":%q,\"message\":{\"role\":\"user\",\"content\":%q}}\n", id, stamp, prompt)
		if err := os.WriteFile(file, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		return file
	}
	const id = "partial-source-review"
	pathA := writeRecord("-z-original", id, "source A", "2026-01-01T00:00:00Z")
	original := sessions.New(opts)
	if err := original.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	pathB := writeRecord("-a-replacement", id, "source B", "2027-01-01T00:00:00Z")
	for i := 0; i < 31; i++ {
		writeRecord("-m-fillers", fmt.Sprintf("filler-%02d", i), "filler", "2026-01-01T00:00:00Z")
	}
	fresh := sessions.New(opts)
	base, cancel := context.WithCancel(context.Background())
	defer cancel()
	err := fresh.Scan(&cancelAfterPartialScan{Context: base, cancel: cancel, ix: fresh})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected scan cancellation after partial publication: %v", err)
	}
	list, status := fresh.Snapshot()
	var visible sessions.Session
	for _, row := range list {
		if row.ID == id && row.Transcript == pathB {
			visible = row
		}
	}
	if visible.Transcript != pathB || status.Scanned != 32 || status.Scanning {
		t.Fatalf("fixture failed: visible=%+v, scan=%+v", visible, status)
	}
	before := map[string]string{}
	for _, path := range []string{pathA, pathB} {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		before[path] = string(data)
	}
	s := &Server{ctx: context.Background(), sessions: fresh}
	body, _ := json.Marshal(map[string]any{"engine": "claude", "source": sessions.SessionSource(visible), "confirm": true})
	req := httptest.NewRequest(http.MethodDelete, "/api/sessions/"+id, strings.NewReader(string(body)))
	req.SetPathValue("id", id)
	response := httptest.NewRecorder()
	s.deleteSession(response, req)
	_, aErr := os.Stat(pathA)
	_, bErr := os.Stat(pathB)
	trash, trashErr := fresh.ListTrash(0, 100)
	t.Logf("published source=%s path=%s; DELETE=%d %s; A exists=%t B exists=%t; trash=%+v err=%v", sessions.SessionSource(visible), visible.Transcript, response.Code, response.Body.String(), aErr == nil, bErr == nil, trash, trashErr)
	if response.Code != http.StatusConflict {
		t.Fatalf("source-B confirmation after canceled scan: %d %s", response.Code, response.Body.String())
	}
	if aErr != nil || bErr != nil {
		t.Fatalf("refused deletion changed records: A=%v B=%v", aErr, bErr)
	}
	for path, want := range before {
		if got, err := os.ReadFile(path); err != nil || string(got) != want {
			t.Fatalf("refused deletion changed record bytes: %q, %v", got, err)
		}
	}
	if trashErr != nil || trash.Total != 0 {
		t.Fatalf("refused deletion created receipts: %+v %v", trash, trashErr)
	}
}
