package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"sync/atomic"
	"testing"

	"loom/internal/agent/providers"
	"loom/internal/agent/store"
)

// Launch still identifies S, but an unreadable current binding narrows team
// membership. Its lost source must have a diagnostic beside a valid receipt.
func TestCurrentBindingNativeSourceDiagnostics(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, fault := range []string{"malformed", "io-directory", "missing"} {
		t.Run(fault, func(t *testing.T) {
			c, original, handoff, oldCalls := resumableNativeHistory(t, nativeAccepted)
			sourcePath, _ := sessionQueuePath(c.run)
			sourceBytes, err := os.ReadFile(sourcePath)
			if err != nil {
				t.Fatal(err)
			}
			terminal, _ := c.e.s.agentTerminal(c.run)
			c.e.api(http.MethodDelete, "/api/terminals/"+terminal.ID, nil, nil)
			var restored terminalView
			c.e.api(http.MethodPost, "/api/sessions/"+c.thread+"/resume", map[string]any{"ws": c.ws, "engine": "codex"}, &restored)
			if restored.Agent == nil || restored.Agent.Run == c.run {
				t.Fatal("resume did not create a distinct run")
			}
			run := restored.Agent.Run
			m, err := store.Manifest(run)
			if err != nil {
				t.Fatal(err)
			}
			owner := managedOrigin(m)
			if !owner.Valid() || owner.Run != run || owner.Session != original.Session {
				t.Fatal("launch did not preserve the current target")
			}
			url := "/api/agents/" + run + "/queue"
			checkQueue := func(warning bool, sources int) {
				t.Helper()
				for _, suffix := range []string{"", "?bounded=1"} {
					w := c.e.do(http.MethodGet, url+suffix, nil, bearer)
					var q queuePreviewView
					if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &q) != nil || suffix != "" && q.Identity != owner || managedOrigin(m) != owner || (q.NativeSourcesError != "") != warning || len(q.NativeSources) != sources {
						t.Fatalf("current binding %s: HTTP%d identity=%+v sources=%d warning=%q want_warning=%t", fault, w.Code, q.Identity, len(q.NativeSources), q.NativeSourcesError, warning)
					}
					if sources == 1 && (q.NativeSources[0].SourceRun != c.run || q.NativeSources[0].Target != original || q.NativeSources[0].NativeHistory != 1) {
						t.Fatal("source identity changed")
					}
				}
			}
			checkQueue(false, 1)
			dir, _ := store.Dir(run)
			path := filepath.Join(dir, "binding.json")
			if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
			switch fault {
			case "malformed":
				err = os.WriteFile(path, []byte("{malformed"), 0600)
			case "io-directory":
				err = os.Mkdir(path, 0700)
			}
			if err != nil {
				t.Fatal(err)
			}
			warning, sources := fault != "missing", 0
			wantRuns := map[string]bool{run: true}
			if !warning {
				sources = 1
				wantRuns[c.run] = true
			}
			runs, diagnostic, err := providers.TeamRunsWithDiagnostics(run)
			if err != nil || diagnostic != warning || !reflect.DeepEqual(runs, wantRuns) {
				t.Errorf("current binding %s membership=%v diagnostic=%t want_warning=%t error=%v", fault, runs, diagnostic, warning, err)
			}
			checkQueue(warning, sources)
			var cards []agentCard
			c.e.api(http.MethodGet, "/api/agents?ws="+c.ws, nil, &cards)
			found := false
			for _, card := range cards {
				if card.Run == run {
					found = true
					if (card.NativeSourcesError != "") != warning {
						t.Fatal("card lost current binding diagnostic")
					}
				}
			}
			if !found {
				t.Fatal("current card missing")
			}
			var report reportSearchReply
			c.e.api(http.MethodGet, "/api/agents/"+run+"/report-search?ws="+c.ws+"&q=synthetic", nil, &report)
			if (report.Coverage.ScopeUnreadable > 0) != warning {
				t.Fatalf("report scope diagnostic=%+v", report.Coverage)
			}
			const text = "synthetic current receipt beside unreadable current binding"
			var inputs atomic.Int32
			c.e.s.Native = nativeHandoffFunc(func(_ context.Context, msg NativeMessage) (bool, error) {
				inputs.Add(1)
				if msg.Run != run || msg.Target == nil || *msg.Target != owner || msg.Text != text {
					t.Error("source warning changed the current destination or text")
				}
				return true, nil
			})
			body := map[string]any{"text": text, "submit": true, "source": "ios", "when": "now", "target": owner}
			attempt := func(r *http.Request) { r.Header.Set(attemptHeader, "current-binding-attempt") }
			itemID := ""
			post := func(warning bool) {
				t.Helper()
				w := c.e.do(http.MethodPost, url+"?bounded=1", body, bearer, attempt)
				var result DeliverResult
				if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &result) != nil || result.Item == nil || result.Item.Native == nil || result.Item.Native.State != nativeAccepted || result.Item.Target == nil || *result.Item.Target != owner || result.Item.Text != text || (result.Queue.NativeSourcesError != "") != warning || inputs.Load() != 1 {
					t.Fatalf("current binding fault masked accepted receipt: HTTP%d result=%+v inputs=%d", w.Code, result, inputs.Load())
				}
				if itemID == "" {
					itemID = result.Item.ID
				} else if result.Item.ID != itemID || w.Header().Get("X-Loom-Duplicate") != "1" {
					t.Fatal("binding fault changed duplicate receipt")
				}
			}
			post(warning)
			post(warning)
			if warning {
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			}
			checkQueue(false, 1)
			post(false)
			full := c.e.do(http.MethodGet, "/api/agents/"+c.run+"/queue/"+handoff.Item.ID, nil, bearer)
			after, err := os.ReadFile(sourcePath)
			if full.Code != 200 || err != nil || !bytes.Equal(sourceBytes, after) || oldCalls.Load() != 1 || inputs.Load() != 1 || c.ptyInput() != "" {
				t.Fatal("source read/recovery changed original bytes or replayed input")
			}
			t.Logf("current binding=%s: warning=%t source=1→%d→1 target_unchanged=true accepted_receipt=true source_calls=1 current_calls=1 PTY=0", fault, warning, sources)
		})
	}
}
