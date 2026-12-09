package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"loom/internal/agent/providers"
	"loom/internal/agent/store"
)

// Exercise source failures through real close/resume and HTTP handlers.
// Faults affect only private fixture files; successful current receipts survive.
func TestNativeSourceFailureIsolation(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, tc := range []struct {
		name, fault, outcome string
		afterSuccess         bool
		status, oldFull      int
		sourceVisible        bool
	}{
		{"healthy", "none", nativeAccepted, false, 200, 200, true},
		{"explicit-hide", "hide", nativeAccepted, false, 200, 404, false},
		{"missing-session-file", "queue-missing", nativeAccepted, false, 200, 404, false},
		{"missing-source-manifest", "manifest-missing", nativeAccepted, false, 200, 404, false},
		{"unreadable-source-manifest", "manifest-io", nativeAccepted, false, 200, 404, false},
		{"malformed-root-binding-before-send", "binding-malformed", nativeAccepted, false, 200, 200, false},
		{"unreadable-root-binding-after-200-unknown-source", "binding-io", nativeUnknown, true, 200, 200, false},
		{"future-session-before-send", "queue-future", nativeAccepted, false, 200, 409, false},
		{"unreadable-session-before-send", "queue-io", nativeAccepted, false, 200, 500, false},
		{"future-session-after-200", "queue-future", nativeAccepted, true, 200, 409, false},
		{"unreadable-session-after-200-unknown-source", "queue-io", nativeUnknown, true, 200, 500, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sourceError := tc.fault == "manifest-io" || tc.fault == "queue-future" || tc.fault == "queue-io" || strings.HasPrefix(tc.fault, "binding-")
			c, original, handoff, oldCalls := resumableNativeHistory(t, tc.outcome)
			oldURL := "/api/agents/" + c.run + "/queue"
			oldPath, _ := sessionQueuePath(c.run)
			originalBytes, err := os.ReadFile(oldPath)
			if err != nil {
				t.Fatal(err)
			}
			terminal, _ := c.e.s.agentTerminal(c.run)
			c.e.api(http.MethodDelete, "/api/terminals/"+terminal.ID, nil, nil)
			var restored terminalView
			c.e.api(http.MethodPost, "/api/sessions/"+c.thread+"/resume", map[string]any{"ws": c.ws, "engine": "codex"}, &restored)
			if restored.Agent == nil || restored.Agent.Run == c.run {
				t.Fatal("not a distinct HTTP resumed run")
			}
			run := restored.Agent.Run
			url := "/api/agents/" + run + "/queue"
			m, err := store.Manifest(run)
			if err != nil {
				t.Fatal(err)
			}
			currentOrigin := managedOrigin(m)
			const text = "synthetic current accepted message"
			var currentCalls atomic.Int32
			native := nativeHandoffFunc(func(_ context.Context, msg NativeMessage) (bool, error) {
				currentCalls.Add(1)
				if msg.Run != run || msg.Text != text || msg.Target == nil || *msg.Target != currentOrigin {
					t.Error("unexpected native identity/body")
				}
				return true, nil
			})
			c.e.s.Native = native
			body := map[string]any{"text": text, "submit": true, "source": "ios", "when": "now", "target": currentOrigin}
			attempt := func(r *http.Request) { r.Header.Set(attemptHeader, "source-failure-current-attempt") }
			if w := c.e.do(http.MethodGet, url, nil, bearer); w.Code != 200 {
				t.Fatalf("healthy restored queue HTTP %d", w.Code)
			}
			firstHTTP := 0
			if tc.afterSuccess {
				w := c.e.do(http.MethodPost, url+"?bounded=1", body, bearer, attempt)
				firstHTTP = w.Code
				if w.Code != 200 {
					t.Fatalf("pre-fault successful POST HTTP %d", w.Code)
				}
			}
			reloadSource := func() {
				c.e.s.queue.mu.Lock()
				q := c.e.s.queue.runs[c.run]
				c.e.s.queue.mu.Unlock()
				if q != nil {
					q.mu.Lock()
					q.loaded = false
					q.mu.Unlock()
				}
			}
			repair := func() {}
			sourceCheckPath := oldPath
			switch tc.fault {
			case "hide":
				if w := c.e.do(http.MethodDelete, oldURL+"/"+handoff.Item.ID+"/native", nil, bearer); w.Code != 200 {
					t.Fatalf("explicit native hide HTTP %d", w.Code)
				}
			case "queue-missing", "queue-future", "queue-io", "manifest-missing", "manifest-io", "binding-malformed", "binding-io":
				path := oldPath
				if tc.fault == "manifest-missing" || tc.fault == "manifest-io" {
					dir, _ := store.Dir(c.run)
					path = filepath.Join(dir, "manifest.json")
				}
				if strings.HasPrefix(tc.fault, "binding-") {
					dir, _ := store.Dir(c.run)
					path = filepath.Join(dir, "binding.json")
				}
				backup := path + ".review-backup"
				if err := os.Rename(path, backup); err != nil {
					t.Fatal(err)
				}
				if path == oldPath {
					sourceCheckPath = backup
				}
				if tc.fault == "queue-io" || tc.fault == "manifest-io" || tc.fault == "binding-io" {
					if err := os.Mkdir(path, 0700); err != nil {
						t.Fatal(err)
					}
				}
				if tc.fault == "queue-future" {
					var doc sessionQueueDoc
					if json.Unmarshal(originalBytes, &doc) != nil {
						t.Fatal("invalid original fixture")
					}
					doc.Version = sessionQueueState.Current + 1
					raw, _ := json.Marshal(doc)
					if err := os.WriteFile(path, raw, 0600); err != nil {
						t.Fatal(err)
					}
				}
				if tc.fault == "binding-malformed" {
					if err := os.WriteFile(path, []byte("{malformed"), 0600); err != nil {
						t.Fatal(err)
					}
				}
				repair = func() {
					if tc.fault == "queue-io" || tc.fault == "manifest-io" || strings.HasPrefix(tc.fault, "binding-") {
						if err := os.Remove(path); err != nil {
							t.Fatal(err)
						}
					}
					if err := os.Rename(backup, path); err != nil {
						t.Fatal(err)
					}
				}
			}
			reloadSource() // Equivalent to a cold source queue after daemon reconstruction.
			var sourceBefore []byte
			if tc.fault != "hide" {
				sourceBefore, err = os.ReadFile(sourceCheckPath)
				if err != nil || !bytes.Equal(sourceBefore, originalBytes) {
					t.Fatal("fault fixture discarded original source bytes")
				}
			}
			visibleSources, historyBefore := -1, -1
			for _, suffix := range []string{"", "?bounded=1"} {
				w := c.e.do(http.MethodGet, url+suffix, nil, bearer)
				if w.Code != tc.status {
					t.Fatalf("current GET HTTP %d, want %d", w.Code, tc.status)
				}
				if tc.status == 200 {
					var view queueView
					if json.Unmarshal(w.Body.Bytes(), &view) != nil || len(view.NativeSources) != sourceBoolInt(tc.sourceVisible) || view.NativeHistory != sourceBoolInt(tc.sourceVisible)+int(currentCalls.Load()) || view.Pending != 0 || (view.NativeSourcesError != "") != sourceError {
						t.Fatal("source presence/error collapsed unexpectedly")
					}
					visibleSources, historyBefore = len(view.NativeSources), view.NativeHistory
				}
			}
			w := c.e.do(http.MethodPost, url+"?bounded=1", body, bearer, attempt)
			if firstHTTP == 0 {
				firstHTTP = w.Code
			}
			if w.Code != tc.status || currentCalls.Load() != 1 {
				t.Fatalf("POST HTTP %d expected %d; current input count %d expected 1", w.Code, tc.status, currentCalls.Load())
			}
			if tc.status != 200 && bytes.Contains(w.Body.Bytes(), []byte(`"item"`)) {
				t.Fatal("unexpected item in error response")
			}
			var receipt DeliverResult
			if json.Unmarshal(w.Body.Bytes(), &receipt) != nil || receipt.Item == nil || receipt.Item.Native == nil || receipt.Item.Native.State != nativeAccepted || (receipt.Queue.NativeSourcesError != "") != sourceError {
				t.Fatal("source failure replaced the actual accepted receipt")
			}
			path, _ := sessionQueuePath(run)
			currentBytes, err := os.ReadFile(path)
			var current sessionQueueDoc
			if err != nil || json.Unmarshal(currentBytes, &current) != nil || len(current.Items) != 1 {
				t.Fatal("successful input did not persist one current row")
			}
			row := current.Items[0]
			if row.Item.Text != text || row.Item.Native == nil || row.Item.Native.State != nativeAccepted || row.Item.Target == nil || *row.Item.Target != currentOrigin || row.Attempt == nil {
				t.Fatal("current original body/target/attempt/outcome lost")
			}
			full := c.e.do(http.MethodGet, url+"/"+row.Item.ID, nil, bearer)
			var item queueItemView
			if full.Code != 200 || json.Unmarshal(full.Body.Bytes(), &item) != nil || item.Item.Text != text || item.Item.ID != row.Item.ID {
				t.Fatalf("current full item HTTP %d", full.Code)
			}
			replay := c.e.do(http.MethodPost, url, body, bearer, attempt)
			if replay.Code != tc.status || replay.Header().Get("X-Loom-Duplicate") != "1" || currentCalls.Load() != 1 {
				t.Fatal("same attempt replay changed input count or status")
			}
			changed := map[string]any{"text": "synthetic changed current body", "submit": true, "source": "ios", "when": "now", "target": currentOrigin}
			if conflict := c.e.do(http.MethodPost, url, changed, bearer, attempt); conflict.Code != 409 || currentCalls.Load() != 1 {
				t.Fatal("changed same attempt was not protected")
			}
			oldFull := c.e.do(http.MethodGet, oldURL+"/"+handoff.Item.ID, nil, bearer)
			if oldFull.Code != tc.oldFull {
				t.Fatalf("source full HTTP %d, want %d", oldFull.Code, tc.oldFull)
			}
			hideHTTP := 0
			if tc.fault == "queue-future" || tc.fault == "queue-io" {
				hide := c.e.do(http.MethodDelete, oldURL+"/"+handoff.Item.ID+"/native", nil, bearer)
				hideHTTP = hide.Code
				if hide.Code != tc.oldFull {
					t.Fatal("source hide unexpectedly bypassed unreadable queue")
				}
			}
			cards := c.e.do(http.MethodGet, "/api/agents?ws="+c.ws, nil, bearer)
			if cards.Code != tc.status {
				t.Fatalf("card list HTTP %d, want %d", cards.Code, tc.status)
			}
			var listed []agentCard
			if json.Unmarshal(cards.Body.Bytes(), &listed) != nil {
				t.Fatal("bad cards")
			}
			for _, card := range listed {
				if card.Run == run && (card.NativeSourcesError != "") != sourceError {
					t.Fatal("card lost source warning")
				}
			}
			restartQueueHTTPFixture(t, c.e) // Private object only; own fake PTY stays alive.
			c.e.s.Native = native
			reconstructed := c.e.do(http.MethodPost, url+"?bounded=1", body, bearer, attempt)
			if reconstructed.Code != tc.status || currentCalls.Load() != 1 {
				t.Fatal("daemon reconstruction bypassed error or repeated input")
			}
			after, err := os.ReadFile(path)
			if err != nil || !bytes.Equal(after, currentBytes) {
				t.Fatal("failed receipt/replay changed current durable bytes")
			}
			if tc.fault != "hide" {
				after, err = os.ReadFile(sourceCheckPath)
				if err != nil || !bytes.Equal(after, sourceBefore) {
					t.Fatal("source read/failure changed original protected bytes")
				}
			}
			repair()
			reloadSource()
			recovered := c.e.do(http.MethodPost, url, body, bearer, attempt)
			var result DeliverResult
			if recovered.Code != 200 || json.Unmarshal(recovered.Body.Bytes(), &result) != nil || result.Item == nil || result.Item.ID != row.Item.ID || result.Item.Text != text || result.Item.Target == nil || *result.Item.Target != currentOrigin || result.Queue.NativeSourcesError != "" || result.Queue.Pending != 0 || len(result.Queue.Items) != 1 || len(result.Queue.NativeSources) != sourceBoolInt(tc.fault != "hide") || result.Queue.NativeHistory != 1+sourceBoolInt(tc.fault != "hide") {
				t.Fatalf("repair did not recover same accepted receipt HTTP %d", recovered.Code)
			}
			originalReplay := c.e.do(http.MethodPost, oldURL, map[string]any{"text": handoff.Item.Text, "submit": true, "source": "ios", "target": original}, bearer,
				func(r *http.Request) { r.Header.Set(attemptHeader, "restore-history-"+tc.outcome) })
			var originalResult DeliverResult
			if originalReplay.Code != 200 || json.Unmarshal(originalReplay.Body.Bytes(), &originalResult) != nil || originalResult.Item == nil || originalResult.Item.ID != handoff.Item.ID || originalResult.Item.Text != handoff.Item.Text || originalResult.Item.Target == nil || *originalResult.Item.Target != original || originalResult.Item.Native.State != tc.outcome || oldCalls.Load() != 1 || currentCalls.Load() != 1 || c.ptyInput() != "" {
				t.Fatal("source/current protected body or exactly-once input did not survive recovery")
			}
			t.Logf("SOURCE_FAILURE_EVIDENCE case=%s source_outcome=%s first_post=%d current_get=%d visible_sources=%d history_before=%d retry=%d reconstructed_retry=%d cards=%d current_full=%d source_full=%d source_hide=%d repaired_retry=%d source_calls=%d current_calls=%d pty_bytes=0 current_bytes_unchanged=true original_attempt_restored=true", tc.name, tc.outcome, firstHTTP, tc.status, visibleSources, historyBefore, replay.Code, reconstructed.Code, cards.Code, full.Code, oldFull.Code, hideHTTP, recovered.Code, oldCalls.Load(), currentCalls.Load())
		})
	}
}

func sourceBoolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func coldSourceQueue(s *Server, run string) {
	s.queue.mu.Lock()
	q := s.queue.runs[run]
	s.queue.mu.Unlock()
	if q != nil {
		q.mu.Lock()
		q.loaded = false
		q.mu.Unlock()
	}
}

func TestNativeSourcesPartialFailureAndRecovery(t *testing.T) {
	if isolate(t) {
		return
	}
	c, restored, _, calls := sourceRestoredAgent(t)
	s, run := c.e.s, restored.Agent.Run
	previous, err := store.Manifest(c.run)
	if err != nil {
		t.Fatal(err)
	}
	good := previous
	good.ID, good.Created, good.Resume, good.TeamID = "readable-predecessor", previous.Created.Add(1), true, previous.ID
	good.RootSessionID, good.Transcript = c.thread, c.transcript
	if err := store.Create(good); err != nil {
		t.Fatal(err)
	}
	q, err := s.queue.get(good.ID)
	if err != nil {
		t.Fatal(err)
	}
	target := terminalAgentIdentity{Run: good.ID, Engine: "codex", Session: c.thread}
	q.mu.Lock()
	q.doc.Items = []queueItem{{ID: "synthetic-readable-history", Text: "synthetic other original body", Target: &target, Native: &nativeHandoff{State: nativeAccepted, home: providers.NativeHome(good)}}}
	err = q.save(good.ID)
	q.mu.Unlock()
	s.queue.release(good.ID, q)
	if err != nil {
		t.Fatal(err)
	}
	current, err := s.queue.get(run)
	if err != nil {
		t.Fatal(err)
	}
	current.mu.Lock()
	const notice = "synthetic current queue notice"
	current.doc.Notice = notice
	err = current.save(run)
	current.mu.Unlock()
	s.queue.release(run, current)
	if err != nil {
		t.Fatal(err)
	}
	read := func(history int, warning bool) {
		t.Helper()
		var view queueView
		c.e.api(http.MethodGet, "/api/agents/"+run+"/queue?bounded=1", nil, &view)
		if view.NativeHistory != history || len(view.NativeSources) != history || (view.NativeSourcesError != "") != warning || view.Notice != notice || view.Pending != 0 || len(view.Items) != 0 {
			t.Fatalf("partial history/notice mismatch: count=%d sources=%d warning=%q notice=%q", view.NativeHistory, len(view.NativeSources), view.NativeSourcesError, view.Notice)
		}
		if warning && view.NativeSourcesError != errNativeSourcesUnreadable.Error() {
			t.Fatal("warning leaked an internal path or error")
		}
	}
	read(2, false)
	path, _ := sessionQueuePath(c.run)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var doc sessionQueueDoc
	if json.Unmarshal(before, &doc) != nil {
		t.Fatal("bad private source")
	}
	doc.Version++
	raw, _ := json.Marshal(doc)
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	coldSourceQueue(s, c.run)
	read(1, true) // a failed source never erases another readable source
	if err := os.WriteFile(path, before, 0600); err != nil {
		t.Fatal(err)
	}
	coldSourceQueue(s, c.run)
	read(2, false)
	// An unrelated broken manifest must not become this run's warning.
	unrelated := good
	unrelated.ID, unrelated.Resume, unrelated.TeamID, unrelated.WorkspaceID = "unrelated-broken", false, "", "other-workspace"
	if err := store.Create(unrelated); err != nil {
		t.Fatal(err)
	}
	dir, _ := store.Dir(unrelated.ID)
	if err := os.WriteFile(filepath.Join(dir, "manifest.json"), []byte("{broken"), 0600); err != nil {
		t.Fatal(err)
	}
	read(2, false)
	// An explicitly trusted root's unreadable manifest is a diagnostic,
	// never a grant to read that root or otherwise unprovable predecessors.
	dir, _ = store.Dir(c.run)
	manifest := filepath.Join(dir, "manifest.json")
	manifestBytes, err := os.ReadFile(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(manifest, []byte("{broken"), 0600); err != nil {
		t.Fatal(err)
	}
	read(0, true)
	if err := os.WriteFile(manifest, manifestBytes, 0600); err != nil {
		t.Fatal(err)
	}
	read(2, false)
	if calls.Load() != 1 || c.ptyInput() != "" {
		t.Fatal("history read/recovery produced input")
	}
	t.Log("PARTIAL_SOURCES readable_history_retained=true current_notice_retained=true unrelated_broken_ignored=true trusted_broken_warned=true recovery_cleared_warning=true")
}

func TestNativeSourcesDoNotMaskCurrentQueueErrors(t *testing.T) {
	if isolate(t) {
		return
	}
	c, restored, origin, _ := sourceRestoredAgent(t)
	run := restored.Agent.Run
	var inputs atomic.Int32
	c.e.s.Native = nativeHandoffFunc(func(context.Context, NativeMessage) (bool, error) { inputs.Add(1); return true, nil })
	path, _ := sessionQueuePath(run)
	for _, tc := range []struct {
		name   string
		status int
	}{{"future", 409}, {"read-error", 500}} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "future" {
				future := fmt.Sprintf(`{"version":%d,"items":[]}`, sessionQueueState.Current+1)
				if err := os.WriteFile(path, []byte(future), 0600); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(path, 0700); err != nil {
					t.Fatal(err)
				}
			}
			coldSourceQueue(c.e.s, run)
			url := "/api/agents/" + run + "/queue?bounded=1"
			for _, method := range []string{http.MethodGet, http.MethodPost} {
				var body any
				if method == http.MethodPost {
					body = map[string]any{"text": "synthetic must not send", "submit": true, "source": "ios", "when": "now", "target": origin}
				}
				w := c.e.do(method, url, body, bearer)
				if w.Code != tc.status || inputs.Load() != 0 {
					t.Fatalf("current %s corruption: HTTP %d input=%d", method, w.Code, inputs.Load())
				}
			}
			if w := c.e.do(http.MethodGet, "/api/agents?ws="+c.ws, nil, bearer); w.Code != tc.status {
				t.Fatalf("current queue corruption became a successful agent card: HTTP %d", w.Code)
			}
		})
	}
}

func TestNativeSourcesErrorUsesBoundedTextBudget(t *testing.T) {
	v := queueView{Run: "source-error-preview", Items: []queueItem{}, Notice: "current notice", NativeSourcesError: "token=synthetic-source-error-secret\n" + strings.Repeat("中<&>", 20000)}
	body, err := boundedQueueBody(context.Background(), v, queueReadBinding{})
	if err != nil || len(body) >= queuePreviewBytes {
		t.Fatalf("source error preview budget: %v bytes=%d", err, len(body))
	}
	var preview queuePreviewView
	if json.Unmarshal(body, &preview) != nil || preview.Notice != v.Notice || !slices.Contains(preview.TruncatedFields, "nativeSourcesError") || strings.Contains(preview.NativeSourcesError, "synthetic-source-error-secret") {
		t.Fatal("source error bypassed shared text redaction/preview or replaced notice")
	}
}
