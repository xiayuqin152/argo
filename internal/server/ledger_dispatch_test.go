package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"loom/internal/agent/ledger"
	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/auth"
	"loom/internal/workspace"
)

// Entirely in-process HTTP, real auth/workspace/ledger, fake task engine.
// No TCP listener, PTY, browser, model process or developer state is used.
type ledgerDispatchFixture struct {
	s             *Server
	h             http.Handler
	ws            workspace.Workspace
	path, session string
	calls         atomic.Int32
}

func newLedgerDispatchFixture(t *testing.T) *ledgerDispatchFixture {
	t.Helper()
	base := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "config"))
	root := filepath.Join(base, "repo")
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	wsStore := workspace.OpenAt(filepath.Join(base, "workspaces.json"))
	_, ws, err := wsStore.CreateProject("dispatch fixture", root)
	if err != nil {
		t.Fatal(err)
	}
	m := model.Manifest{Version: 1, ID: "fixture-lead", Created: time.Now(), Leader: true, WorkspaceID: ws.ID, CWD: root,
		Profile: model.Profile{Name: "fixture", Command: "fixture-cli", Engine: "codex"}}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	_, err = ledger.Sync(m.ID, []model.Entry{{NativeID: "u1", Text: "原话一：修复导出", Time: time.Now()}, {NativeID: "u2", Text: "原话二：验证中文文件名", Time: time.Now()}})
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{WS: wsStore, Exe: "/bin/false", BrowserSessions: auth.MemorySessions(testToken), attempts: newAttemptCache()}
	f := &ledgerDispatchFixture{s: s, ws: ws, path: "/api/workspaces/" + ws.ID + "/agents/" + m.ID + "/dispatch"}
	s.startLedgerTask = func(spec providers.TaskSpec, _ string) (providers.TaskMeta, error) {
		f.calls.Add(1)
		if spec.Run != m.ID || spec.Workdir != root || spec.Role != "custom-coder" || spec.Tier != "configured-tier" || spec.Autonomy != "" || spec.ForceShared || spec.Worktree == "" || spec.Base != "HEAD" {
			t.Errorf("dispatch did not preserve native scope/configuration/admission: %+v", spec)
		}
		if !strings.HasPrefix(spec.Prompt, "只修复导出并验证中文文件名") || !strings.Contains(spec.Prompt, "[1] 原话一：修复导出") || !strings.Contains(spec.Prompt, "[2] 原话二：验证中文文件名") {
			t.Errorf("explicit instruction / selected original context missing: %q", spec.Prompt)
		}
		task := providers.TaskMeta{ID: "fixture-exec", TaskID: "fixture-family", Run: spec.Run, Workdir: spec.Workdir,
			Role: spec.Role, CLI: "configured-cli", Model: "configured-model", Status: providers.TaskQueued, Created: time.Now(), ProtocolVersion: providers.TaskProtocolVersion}
		writeLedgerFixtureTask(t, task)
		return task, nil
	}
	mux := http.NewServeMux()
	s.registerLedgerDispatch(mux)
	f.h = auth.New(testToken, s.BrowserSessions).Wrap(mux)
	f.session, err = s.BrowserSessions.Issue()
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func writeLedgerFixtureTask(t *testing.T, task providers.TaskMeta) {
	t.Helper()
	path, err := providers.TaskFile(task.ID, "meta.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(struct {
		Version int `json:"version"`
		providers.TaskMeta
	}{2, task})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0600); err != nil {
		t.Fatal(err)
	}
}

func ledgerDispatchBody() map[string]any {
	return map[string]any{"items": []string{"1", "2"}, "prompt": "只修复导出并验证中文文件名", "role": "custom-coder", "tier": "configured-tier", "confirmed": true, "worktree": true}
}

func (f *ledgerDispatchFixture) request(path string, body any, attempt string, page bool) *httptest.ResponseRecorder {
	b, _ := json.Marshal(body)
	r := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:23600"+path, bytes.NewReader(b))
	r.Header.Set(attemptHeader, attempt)
	if page {
		r.AddCookie(&http.Cookie{Name: auth.CookieName(r.Host), Value: f.session})
		r.Header.Set("Sec-Fetch-Site", "same-origin")
		r.Header.Set("Origin", "http://"+r.Host)
		r.Header.Set(auth.PageKeyHeader, f.s.BrowserSessions.PageKey(f.session))
	} else {
		r.Header.Set("Authorization", "Bearer "+testToken)
	}
	w := httptest.NewRecorder()
	f.h.ServeHTTP(w, r)
	return w
}

func TestLedgerDispatchSuccessAndDuplicate(t *testing.T) {
	if isolate(t) {
		return
	}
	f := newLedgerDispatchFixture(t)
	native := f.s.startLedgerTask
	entered, release := make(chan struct{}), make(chan struct{})
	f.s.startLedgerTask = func(spec providers.TaskSpec, exe string) (providers.TaskMeta, error) {
		close(entered)
		<-release
		return native(spec, exe)
	}
	responses := make(chan *httptest.ResponseRecorder, 2)
	go func() { responses <- f.request(f.path, ledgerDispatchBody(), "attempt-same", true) }()
	select {
	case <-entered:
	case w := <-responses:
		t.Fatalf("request did not reach engine: %d %s", w.Code, w.Body)
	case <-time.After(3 * time.Second):
		t.Fatal("request did not reach engine")
	}
	go func() { responses <- f.request(f.path, ledgerDispatchBody(), "attempt-same", true) }()
	close(release)
	for range 2 {
		w := <-responses
		var r ledgerDispatchReceipt
		if err := json.Unmarshal(w.Body.Bytes(), &r); err != nil || w.Code != 200 || !r.Associated || r.Execution.ID != "fixture-exec" || r.Execution.Model != "configured-model" {
			t.Fatalf("receipt: %d %s (%v)", w.Code, w.Body, err)
		}
		t.Logf("accepted receipt: %s", w.Body)
	}
	if f.calls.Load() != 1 {
		t.Fatal("double click started more than one worker")
	}
	l, err := ledger.Load("fixture-lead")
	if err != nil {
		t.Fatal(err)
	}
	for i, it := range l.Items {
		if it.Assignment == nil || it.Assignment.Family != "fixture-family" || it.Status != ledger.StatusDoing || it.Task != "" || it.Evidence != "" || !strings.HasPrefix(it.Text, []string{"原话一：", "原话二："}[i]) {
			t.Fatalf("association overwrote words or completion evidence: %+v", it)
		}
	}
	if b, err := json.Marshal(l); err == nil {
		t.Logf("after dispatch (one engine start): %s", b)
	}
	if _, err := ledger.Update(l.Run, "1", ledger.Change{Status: ledger.StatusDone}); err == nil {
		t.Fatal("assignment was accepted as done evidence")
	}
	if _, err := ledger.Update(l.Run, "1", ledger.Change{Status: ledger.StatusDoing}); err != nil {
		t.Fatal(err)
	}
	l, _ = ledger.Load(l.Run)
	if l.Items[0].Assignment == nil {
		t.Fatal("ordinary status edit discarded the assignment")
	}
	if w := f.request(f.path, ledgerDispatchBody(), "attempt-different", true); w.Code != 409 || f.calls.Load() != 1 {
		t.Fatalf("assigned requirements restarted: %d %s", w.Code, w.Body)
	}
}

func TestLedgerDispatchRejectsScopeAndMissingInstruction(t *testing.T) {
	if isolate(t) {
		return
	}
	f := newLedgerDispatchFixture(t)
	for _, key := range []string{"prompt", "role", "tier", "confirmed"} {
		b := ledgerDispatchBody()
		delete(b, key)
		if w := f.request(f.path, b, "attempt-missing", true); w.Code != 400 {
			t.Fatalf("missing %s: %d %s", key, w.Code, w.Body)
		}
	}
	for _, key := range []string{"cwd", "run", "autonomy", "forceShared"} {
		b := ledgerDispatchBody()
		b[key] = "untrusted"
		if w := f.request(f.path, b, "attempt-forged", true); w.Code != 400 {
			t.Fatalf("forged %s: %d %s", key, w.Code, w.Body)
		}
	}
	if w := f.request(f.path, ledgerDispatchBody(), "attempt-bearer", false); w.Code != 403 {
		t.Fatalf("bearer bypass: %d", w.Code)
	}
	if w := f.request(f.path, ledgerDispatchBody(), "", true); w.Code != 400 {
		t.Fatalf("missing attempt: %d", w.Code)
	}
	other, err := f.s.WS.Create("other", f.ws.ProjectID)
	if err != nil {
		t.Fatal(err)
	}
	if w := f.request(strings.Replace(f.path, f.ws.ID, other.ID, 1), ledgerDispatchBody(), "attempt-other", true); w.Code != 403 {
		t.Fatalf("cross-workspace: %d %s", w.Code, w.Body)
	}
	m, _ := store.Manifest("fixture-lead")
	m.ID, m.CWD = "foreign-dir", t.TempDir()
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	if w := f.request(strings.Replace(f.path, "fixture-lead", m.ID, 1), ledgerDispatchBody(), "attempt-outside", true); w.Code != 403 {
		t.Fatalf("foreign directory: %d %s", w.Code, w.Body)
	}
	writeLedgerFixtureTask(t, providers.TaskMeta{ID: "foreign-task", Run: "other-lead", Workdir: f.ws.Roots[0].Path, Status: providers.TaskQueued})
	if w := f.request(f.path+"/foreign-task/link", map[string]any{"items": []string{"1"}}, "", true); w.Code != 403 {
		t.Fatalf("foreign task link: %d %s", w.Code, w.Body)
	}
	if f.calls.Load() != 0 {
		t.Fatal("rejected request reached the engine")
	}
	t.Log("scope refusals and missing instruction/confirmation: engine starts = 0")
}

func TestLedgerDispatchStartAndAssociationFailures(t *testing.T) {
	if isolate(t) {
		return
	}
	f := newLedgerDispatchFixture(t)
	native := f.s.startLedgerTask
	f.s.startLedgerTask = func(providers.TaskSpec, string) (providers.TaskMeta, error) {
		return providers.TaskMeta{}, errors.New("configured tier unavailable")
	}
	if w := f.request(f.path, ledgerDispatchBody(), "attempt-failure", true); w.Code != 502 || !strings.Contains(w.Body.String(), "configured tier unavailable") {
		t.Fatalf("start failure: %d %s", w.Code, w.Body)
	}
	t.Log("start failure: configured tier unavailable; no assignment or doing transition")
	l, _ := ledger.Load("fixture-lead")
	for _, it := range l.Items {
		if it.Status != ledger.StatusOpen || it.Assignment != nil {
			t.Fatalf("failed start changed todo: %+v", it)
		}
	}
	path, _ := ledger.Path("fixture-lead")
	lock := strings.TrimSuffix(path, ".json") + ".lock"
	f.s.startLedgerTask = func(spec providers.TaskSpec, exe string) (providers.TaskMeta, error) {
		task, err := native(spec, exe)
		if err := os.Remove(lock); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(lock, 0700); err != nil {
			t.Fatal(err)
		}
		return task, err
	}
	w := f.request(f.path, ledgerDispatchBody(), "attempt-linkfail", true)
	var receipt ledgerDispatchReceipt
	json.Unmarshal(w.Body.Bytes(), &receipt)
	if w.Code != 200 || receipt.Associated || receipt.Execution.ID != "fixture-exec" || receipt.AssociationError == "" {
		t.Fatalf("lost started execution: %d %s", w.Code, w.Body)
	}
	t.Logf("started with failed association: %s", w.Body)
	l, _ = ledger.Load("fixture-lead")
	for _, it := range l.Items {
		if it.Status != ledger.StatusOpen || it.Assignment != nil {
			t.Fatalf("failed association changed todo: %+v", it)
		}
	}
	if w := f.request(f.path, ledgerDispatchBody(), "attempt-linkfail", true); w.Code != 200 || f.calls.Load() != 1 {
		t.Fatalf("link failure retry restarted worker: %d %s", w.Code, w.Body)
	}
	if err := os.Remove(lock); err != nil {
		t.Fatal(err)
	}
	w = f.request(f.path+"/fixture-exec/link", map[string]any{"items": []string{"1", "2"}}, "", true)
	json.Unmarshal(w.Body.Bytes(), &receipt)
	if w.Code != 200 || !receipt.Associated || f.calls.Load() != 1 {
		t.Fatalf("association-only repair: %d %s", w.Code, w.Body)
	}
	t.Logf("association-only repair (engine starts still 1): %s", w.Body)
}
