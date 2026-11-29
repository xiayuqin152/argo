package server

import (
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/ledger"
	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
)

func ledgerRun(t *testing.T, id string) {
	t.Helper()
	m := model.Manifest{
		Version: 1, ID: id, Created: time.Now().UTC(), CWD: t.TempDir(), Leader: true,
		Profile: model.Profile{Name: "faux", Engine: "claude", Command: "claude"},
	}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
}

func TestAgentLedgerAPIEnforcesEvidenceAndRunScope(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	ledgerRun(t, "run-ledger")
	if _, err := ledger.Sync("run-ledger", []model.Entry{
		{NativeID: "u1", Text: "先实现导出", Time: time.Now()},
		{NativeID: "u2", Text: "再补测试", Time: time.Now()},
	}); err != nil {
		t.Fatal(err)
	}
	var view struct {
		Run   string `json:"run"`
		Open  int    `json:"open"`
		Items []struct {
			ID      string `json:"id"`
			Summary string `json:"summary"`
			Status  string `json:"status"`
		} `json:"items"`
	}
	e.api(http.MethodGet, "/api/agents/run-ledger/ledger", nil, &view)
	if view.Run != "run-ledger" || view.Open != 2 || len(view.Items) != 2 || view.Items[0].Summary != "先实现导出" {
		t.Fatalf("ledger: %+v", view)
	}
	// done without evidence is a request error, not a silent success.
	if w := e.do(http.MethodPatch, "/api/agents/run-ledger/ledger/1", map[string]any{"status": "done"}, bearer); w.Code != http.StatusBadRequest {
		t.Fatalf("done without evidence: %d %s", w.Code, w.Body)
	}
	e.api(http.MethodPatch, "/api/agents/run-ledger/ledger/1", map[string]any{"status": "done", "evidence": "go test ./..."}, &view)
	if view.Open != 1 || view.Items[0].Status != "done" {
		t.Fatalf("done: %+v", view)
	}
	if w := e.do(http.MethodPatch, "/api/agents/run-ledger/ledger/9", map[string]any{"status": "declined", "reason": "x"}, bearer); w.Code != http.StatusNotFound {
		t.Fatalf("missing item: %d", w.Code)
	}
	if w := e.do(http.MethodGet, "/api/agents/no-such-run/ledger", nil, bearer); w.Code != http.StatusNotFound {
		t.Fatalf("missing run: %d", w.Code)
	}
}

func TestAgentLedgerAPIRejectsIgnoredFields(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	ledgerRun(t, "run-reject")
	if _, err := ledger.Sync("run-reject", []model.Entry{{NativeID: "u1", Text: "requirement", Time: time.Now()}}); err != nil {
		t.Fatal(err)
	}
	var before ledgerView
	e.api(http.MethodPatch, "/api/agents/run-reject/ledger/1", map[string]any{"status": "done", "evidence": "retained proof", "task": "t-proof"}, &before)
	if before.Items[0].Evidence != "retained proof" || before.Items[0].Task != "t-proof" {
		t.Fatalf("completion fields missing from API: %+v", before)
	}
	for _, status := range []string{"open", "doing"} {
		for _, field := range []string{"evidence", "task", "reason", "supersededBy"} {
			t.Run(status+"/"+field, func(t *testing.T) {
				w := e.do(http.MethodPatch, "/api/agents/run-reject/ledger/1", map[string]any{"status": status, field: "2"}, bearer)
				if w.Code != http.StatusBadRequest {
					t.Errorf("unsupported field returned %d, want 400: %s", w.Code, w.Body)
				}
				var after ledgerView
				e.api(http.MethodGet, "/api/agents/run-reject/ledger", nil, &after)
				if !reflect.DeepEqual(before, after) {
					t.Errorf("rejected change altered API readback: %+v", after)
				}
			})
		}
	}
}

func TestAgentLedgerCorruptionIsAServerError(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	ledgerRun(t, "run-corrupt")
	path, err := ledger.Path("run-corrupt")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"run":`), 0600); err != nil {
		t.Fatal(err)
	}
	// D68: a broken ledger is set aside (bytes kept); the run then has an
	// empty ledger, so the item is simply not there.
	if w := e.do(http.MethodPatch, "/api/agents/run-corrupt/ledger/1", map[string]any{"status": "open"}, bearer); w.Code == http.StatusOK {
		t.Fatalf("corrupt ledger: %d %s", w.Code, w.Body)
	}
	if q, _ := filepath.Glob(path + ".invalid-*"); len(q) != 1 {
		t.Fatalf("corrupt ledger not set aside: %v", q)
	}
	// Validation happens before the file is read, so an invalid status is
	// still a 400 even when the stored ledger is corrupt.
	if w := e.do(http.MethodPatch, "/api/agents/run-corrupt/ledger/1", map[string]any{"status": "nope"}, bearer); w.Code != http.StatusBadRequest {
		t.Fatalf("bad status: %d", w.Code)
	}
}

// FT159-02 / FT159-01: POST …/ledger/{item}/split is loomd ledger split for
// the page (same checks: two parts at least, a done item refused, unknown
// item 404), and every item carries its native user record id.
func TestAgentLedgerSplitAPI(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	ledgerRun(t, "run-split")
	if _, err := ledger.Sync("run-split", []model.Entry{
		{NativeID: "u1", Text: "监控做到底栏、TPS 要准", Time: time.Now()},
		{NativeID: "u2", Text: "再补测试", Time: time.Now()},
	}); err != nil {
		t.Fatal(err)
	}
	var view struct {
		Items []struct {
			ID, Parent, Status, NativeID string
		} `json:"items"`
	}
	e.api(http.MethodPost, "/api/agents/run-split/ledger/1/split", map[string]any{"texts": []string{"监控做到底栏", " ", "TPS 要准"}}, &view)
	got := ""
	for _, it := range view.Items {
		got += it.ID + "/" + it.Parent + "/" + it.Status + "/" + it.NativeID + " "
	}
	if got != "1//superseded/u1 2//open/u2 1.1/1/open/ 1.2/1/open/ " {
		t.Fatalf("split: %s", got)
	}
	e.api(http.MethodPatch, "/api/agents/run-split/ledger/2", map[string]any{"status": "done", "evidence": "ok"}, nil)
	for _, c := range []struct {
		target string
		texts  []string
		code   int
	}{
		{"/api/agents/run-split/ledger/1.1/split", []string{"只有一条"}, http.StatusBadRequest},
		{"/api/agents/run-split/ledger/2/split", []string{"a", "b"}, http.StatusBadRequest},
		{"/api/agents/run-split/ledger/9/split", []string{"a", "b"}, http.StatusNotFound},
		{"/api/agents/nosuch/ledger/1/split", []string{"a", "b"}, http.StatusNotFound},
	} {
		if w := e.do(http.MethodPost, c.target, map[string]any{"texts": c.texts}, bearer); w.Code != c.code {
			t.Fatalf("%s: %d %s, want %d", c.target, w.Code, w.Body, c.code)
		}
	}
}

// FT150-02: a Leader whose session started with another lead prompt says so
// in its team view (none when it matches or is unknown); GET …/lead-prompt
// gives the current prompt for 「发一份新版说明」, and GET /api/roles the
// table as the prompt lists it.
func TestLeadPromptStaleNotice(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	cur, err := providers.LeadPromptHash()
	if err != nil {
		t.Fatal(err)
	}
	for id, hash := range map[string]string{"run-old": "0123456789abcdef", "run-new": cur, "run-unknown": ""} {
		m := model.Manifest{Version: 1, ID: id, Created: time.Now().UTC(), CWD: t.TempDir(), Leader: true, LeadPromptHash: hash,
			Profile: model.Profile{Name: "faux", Engine: "claude", Command: "claude"}}
		if err := store.Create(m); err != nil {
			t.Fatal(err)
		}
	}
	for id, want := range map[string]bool{"run-old": true, "run-new": false, "run-unknown": false} {
		m, _ := store.Manifest(id)
		if n := leadPromptNotice(m); (n != nil) != want || want && (n.Started != "0123456789abcdef" || n.Current != cur) {
			t.Fatalf("%s: notice %+v", id, n)
		}
	}
	if n := leadPromptNotice(model.Manifest{LeadPromptHash: "0123456789abcdef"}); n != nil {
		t.Fatal("an ordinary agent got a lead prompt notice")
	}
	// The prompt turned off (an empty lead.md): nothing newer to send.
	leadPath, _ := providers.LeadPromptPath()
	os.MkdirAll(filepath.Dir(leadPath), 0700)
	os.WriteFile(leadPath, nil, 0600)
	if m, _ := store.Manifest("run-old"); leadPromptNotice(m) != nil {
		t.Fatal("a notice while the lead prompt is off")
	}
	os.Remove(leadPath)
	var lp struct{ Text, Hash, Roles string }
	e.api(http.MethodGet, "/api/agents/run-old/lead-prompt", nil, &lp)
	if lp.Hash != cur || !strings.Contains(lp.Text, "主 Agent") || strings.Contains(lp.Text, "{{loom}}") || strings.Contains(lp.Text, "{{roles}}") || !strings.Contains(lp.Roles, providers.DefaultRoles()[0].Name+" →") {
		t.Fatalf("lead prompt: %q %q", lp.Hash, clip(lp.Text))
	}
	ledgerPlain := model.Manifest{Version: 1, ID: "run-plain", Created: time.Now().UTC(), CWD: t.TempDir(), Profile: model.Profile{Name: "faux", Engine: "claude", Command: "claude"}}
	if err := store.Create(ledgerPlain); err != nil {
		t.Fatal(err)
	}
	if w := e.do(http.MethodGet, "/api/agents/run-plain/lead-prompt", nil, bearer); w.Code != http.StatusNotFound {
		t.Fatalf("an ordinary agent's lead prompt: %d", w.Code)
	}
}

func clip(s string) string {
	if r := []rune(s); len(r) > 80 {
		return string(r[:80])
	}
	return s
}
