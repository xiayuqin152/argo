package browser

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"loom/internal/control"
	"loom/internal/statefile"
)

const auditHostA = "11111111-1111-4111-8111-111111111111"
const auditHostB = "22222222-2222-4222-8222-222222222222"

func auditBrowser(t *testing.T) (*brokerEnv, *fakeHost) {
	t.Helper()
	e := newBrokerEnv(t)
	f := e.dial(t)
	t.Cleanup(func() { _ = f.conn.CloseNow() })
	f.send(map[string]any{"type": "ready", "protocol": 1, "revision": f.rev, "hostID": auditHostA})
	e.waitReady(t, f)
	f.grant(AllWorkspaces)
	return e, f
}

func readAudit(t *testing.T, h *Hub) []AuditEvent {
	t.Helper()
	items, err := h.AuditEvents(time.Time{}, time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	return items
}

// A heartbeat round trip is a wire barrier: all preceding host messages were
// processed, so negative assertions do not rely on a sleep.
func auditBarrier(f *fakeHost) {
	f.send(map[string]any{"type": "heartbeat", "token": "g_test", "workspace": AllWorkspaces})
	f.readType("heartbeatAck")
}

func TestHardReloadForwardsFlagAndAuditsConfirmedAction(t *testing.T) {
	e, f := auditBrowser(t)
	c := Caller{WS: "w1", Run: "run-a", Terminal: "term-a"}
	page, _ := sessionOpenPage(t, e, f, c, "https://platform.example/private?secret=value", false)
	for _, tc := range []struct {
		args, action string
		ok           bool
	}{
		{`{"hard":true}`, "hard_reload", true},
		{`{"hard":false}`, "navigate", true},
		{`{}`, "navigate", true},
		{`{"hard":true}`, "", false},
	} {
		before := len(readAudit(t, e.h))
		ch := e.doAsync(c, Params{Op: "reload", Tab: page.ID, Args: json.RawMessage(tc.args)})
		cmd := f.nextCommand()
		var want map[string]any
		if err := json.Unmarshal([]byte(tc.args), &want); err != nil {
			t.Fatal(err)
		}
		if cmd.Op != "reload" || !reflect.DeepEqual(cmd.Args, want) {
			t.Fatalf("reload flag changed en route to host: %+v", cmd)
		}
		if tc.ok {
			f.reply(f.commandID(cmd), map[string]any{"page": map[string]any{"url": page.URL}, "audit": map[string]any{"action": "forged"}})
		} else {
			f.send(map[string]any{"type": "reply", "id": f.commandID(cmd), "ok": false, "code": "failed", "error": "failed"})
		}
		r := <-ch
		if (r.err == nil) != tc.ok {
			t.Fatalf("reload result: %v", r.err)
		}
		items := readAudit(t, e.h)
		if !tc.ok {
			if len(items) != before {
				t.Fatal("failed reload wrote a success audit")
			}
			continue
		}
		if len(items) != before+1 {
			t.Fatalf("audit count: %d -> %d", before, len(items))
		}
		last := items[len(items)-1]
		if last.Action != tc.action || last.Run != c.Run || last.Terminal != c.Terminal || last.Tab != page.ID || last.Origin != "https://platform.example" {
			t.Fatalf("reload audit lost action, identity or redaction: %+v", last)
		}
	}
}

func catalogApplied(e *brokerEnv, f *fakeHost, hostID string) {
	e.h.mu.Lock()
	rev := e.h.state.Revision
	e.h.mu.Unlock()
	f.send(map[string]any{"type": "catalogApplied", "revision": rev, "hostID": hostID})
	auditBarrier(f)
}

func TestBrowserAuditPersistsActionsWithoutPageContent(t *testing.T) {
	e, f := auditBrowser(t)
	c := Caller{WS: "w1", Run: "run-a", Terminal: "term-a"}
	secretURL := "https://person:password@platform.example:8443/private/path?token=query-secret#fragment-secret"
	first, _ := sessionOpenPage(t, e, f, c, secretURL, false)
	secondURL := "https://platform.example/other?form=form-secret"
	page, _ := sessionOpenPage(t, e, f, c, secondURL, false)
	if page.ID != first.ID {
		t.Fatal("default open stopped using the current page")
	}
	for _, raw := range []string{"https://b.example/a", "https://c.example/a", "https://d.example/a"} {
		sessionOpenPage(t, e, f, c, raw, true)
	}
	// Ordinary navigation is correlated with the server's pending caller,
	// never with an Agent-controlled audit payload in the result.
	ch := e.doAsync(c, Params{Op: "goto", Tab: first.ID, Args: json.RawMessage(`{"url":"https://next.example/secret?key=request-secret"}`)})
	m := f.nextCommand()
	f.reply(f.commandID(m), map[string]any{
		"page":  map[string]any{"url": "https://next.example/private?q=query-secret", "title": "title-secret", "dom": "dom-secret", "cookie": "cookie-secret", "form": "form-secret", "body": "body-secret"},
		"audit": map[string]any{"run": "forged-run", "action": "forged-action", "text": "body-secret"},
	})
	if r := <-ch; r.err != nil {
		t.Fatal(r.err)
	}
	// A click can navigate too; its host-confirmed page change belongs in the
	// same audit source as goto/back/forward/reload.
	clicked := e.doAsync(c, Params{Op: "click", Tab: first.ID, Args: json.RawMessage(`{"ref":"e1"}`)})
	click := f.nextCommand()
	f.reply(f.commandID(click), map[string]any{"page": map[string]any{"url": "https://clicked.example/private?token=query-secret", "navigated": true}})
	if r := <-clicked; r.err != nil {
		t.Fatal(r.err)
	}
	// User grant/revoke require the current Mac's catalog receipt to persist.
	userPage, _ := sessionOpenPage(t, e, f, Caller{WS: "w1", User: true}, "https://user.example/private?token=query-secret", false)
	before := len(readAudit(t, e.h))
	if status, out := userPageRequest(t, e, "POST", "/api/browser/grant?ws=w1", map[string]any{"tab": userPage.ID, "run": c.Run}); status != http.StatusOK {
		t.Fatalf("page grant: %d %v", status, out)
	}
	if got := len(readAudit(t, e.h)); got != before {
		t.Fatal("page grant was persisted before the Mac applied it")
	}
	catalogApplied(e, f, auditHostA)
	confirmed := len(readAudit(t, e.h))
	catalogApplied(e, f, auditHostA)
	if len(readAudit(t, e.h)) != confirmed {
		t.Fatal("duplicate Mac receipt repeated an audit event")
	}
	f.send(map[string]any{"type": "ui", "requestId": "shared-take", "ws": "w1", "tab": userPage.ID, "action": "takeover", "active": true})
	if !f.readType("uiResult").OK {
		t.Fatal("shared-page takeover failed")
	}
	if status, out := userPageRequest(t, e, "DELETE", "/api/browser/grant?ws=w1&tab="+userPage.ID+"&run="+c.Run, nil); status != http.StatusOK {
		t.Fatalf("page revoke: %d %v", status, out)
	}
	catalogApplied(e, f, auditHostA)
	// A same-URL open does not issue a navigation command, but its catalog
	// application still confirms the page reuse.
	if _, err := e.h.Do(context.Background(), c, Params{Op: "open", Args: json.RawMessage(`{"url":"https://b.example/a"}`)}); err != nil {
		t.Fatal(err)
	}
	catalogApplied(e, f, auditHostA)
	f.send(map[string]any{"type": "ui", "requestId": "take", "ws": "w1", "tab": first.ID, "action": "takeover", "active": true})
	if !f.readType("uiResult").OK {
		t.Fatal("takeover failed")
	}
	f.send(map[string]any{"type": "state", "tab": first.ID, "seq": 1000, "fields": map[string]any{"takeover": false}})
	for i, state := range []string{"inProgress", "inProgress", "completed", "failed", "canceled"} {
		id := "d1"
		if i > 2 {
			id = "d" + string(rune('0'+i))
		}
		f.send(map[string]any{"type": "download", "tab": first.ID, "id": id, "name": "download-secret.txt", "state": state, "error": "body-secret"})
	}
	auditBarrier(f)
	f.send(map[string]any{"type": "download", "tab": first.ID, "id": "d1", "state": "inProgress"})
	auditBarrier(f)
	f.send(map[string]any{"type": "revoke", "token": "g_test", "reason": "denied"})
	f.readType("grantState")
	items := readAudit(t, e.h)
	counts := map[string]int{}
	sharedTakeover := false
	for _, item := range items {
		counts[item.Action]++
		if item.Action == "takeover" && item.Tab == userPage.ID && item.Run == c.Run {
			sharedTakeover = true
		}
		if item.HostID != auditHostA || item.Epoch != f.epoch || !strings.HasPrefix(item.ID, item.HostID+"/"+item.Epoch+"/") || item.At.IsZero() {
			t.Fatalf("audit identity missing: %+v", item)
		}
		if item.Action == "navigate" && (item.Run != c.Run || item.Tab != first.ID || item.Origin != "https://next.example" && item.Origin != "https://clicked.example") {
			t.Errorf("navigation lost its verified caller or origin: %+v", item)
		}
	}
	for _, action := range []string{"grant", "revoke", "open", "navigate", "current_page", "tab_limit", "same_url", "takeover", "release", "download_start", "download_complete", "download_failed", "download_cancel"} {
		if counts[action] == 0 {
			t.Errorf("missing %s: %v", action, counts)
		}
	}
	if counts["grant"] != 2 || counts["revoke"] != 2 || counts["download_start"] != 1 {
		t.Fatalf("duplicated grants/download progress or lost revokes: %v", counts)
	}
	if !sharedTakeover {
		t.Fatal("takeover was not associated with the run holding the shared page grant")
	}
	path := filepath.Join(e.dir, "audit.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"person", "password", "/private", "query-secret", "fragment-secret", "request-secret", "dom-secret", "cookie-secret", "form-secret", "body-secret", "title-secret", "download-secret", "forged-run", "forged-action"} {
		if bytes.Contains(raw, []byte(forbidden)) {
			t.Errorf("private page data persisted: %s", forbidden)
		}
	}
	if !bytes.Contains(raw, []byte(`https://platform.example:8443`)) {
		t.Fatal("origin with an explicit port was lost")
	}
	h2, err := New(Options{Layout: Layout{State: e.dir}})
	if err != nil {
		t.Fatal(err)
	}
	defer h2.Close()
	if got := readAudit(t, h2); !reflect.DeepEqual(got, items) {
		t.Fatalf("audit changed on reload: got %+v want %+v", got, items)
	}
	items[0].Action = "caller-mutation"
	if readAudit(t, e.h)[0].Action == "caller-mutation" {
		t.Fatal("read returned mutable audit storage")
	}
}

func TestBrowserAuditRejectsOldEpochForeignOwnershipAndForgedWrites(t *testing.T) {
	e, f := auditBrowser(t)
	page, _ := sessionOpenPage(t, e, f, Caller{WS: "w1", Run: "run-a"}, "https://page.example/", false)
	initial := len(readAudit(t, e.h))
	// No Agent-callable writer is added, including a made-up browser op.
	if _, err := e.h.Do(context.Background(), Caller{WS: "w1", Run: "run-b"}, Params{Op: "goto", Tab: page.ID, Args: json.RawMessage(`{"url":"https://bad.example/"}`)}); faultCode(err) != "forbidden" {
		t.Fatalf("foreign page allowed: %v", err)
	}
	if _, err := e.h.Do(context.Background(), Caller{WS: "w1", Run: "run-a"}, Params{Op: "audit"}); err == nil {
		t.Fatal("Agent gained an audit operation")
	}
	for _, path := range []string{"/api/browser/audit", "/api/activity"} {
		req, err := http.NewRequest("POST", e.srv.URL+path+"?ws=w1", strings.NewReader(`{"action":"grant"}`))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+brokerToken)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode < 400 {
			t.Fatalf("Agent audit writer exists: %s (%d)", path, res.StatusCode)
		}
	}
	f.send(hostMessage{Type: "ui", Epoch: "old-epoch", RequestID: "old", WS: "w1", Tab: page.ID, Action: "takeover", Active: true})
	f.send(hostMessage{Type: "download", Epoch: "old-epoch", Tab: page.ID, ID: json.RawMessage(`"d1"`), State: "completed"})
	f.send(map[string]any{"type": "download", "tab": "t99999", "id": "d1", "state": "completed"})
	f.send(map[string]any{"type": "audit", "tab": page.ID, "action": "grant", "run": "forged"})
	auditBarrier(f)
	if len(readAudit(t, e.h)) != initial {
		t.Fatal("old epoch, missing tab or forged event was persisted")
	}
	f.send(map[string]any{"type": "download", "tab": page.ID, "id": "d1", "state": "completed"})
	auditBarrier(f)
	initial++
	// A wrong-host receipt must leave the trusted page-grant event pending.
	if status, out := userPageRequest(t, e, "POST", "/api/browser/grant?ws=w1", map[string]any{"tab": page.ID, "run": "run-b"}); status != http.StatusOK {
		t.Fatalf("page grant: %d %v", status, out)
	}
	catalogApplied(e, f, auditHostB)
	if len(readAudit(t, e.h)) != initial {
		t.Fatal("another host acknowledged this host's grant")
	}
	e.h.mu.Lock()
	old := e.h.host
	e.h.mu.Unlock()
	// Replacement owns a new connection, even when run and tab IDs match.
	f2 := e.dial(t)
	t.Cleanup(func() { _ = f2.conn.CloseNow() })
	f2.send(map[string]any{"type": "ready", "revision": f2.rev, "hostID": auditHostB})
	e.waitReady(t, f2)
	f2.grant(AllWorkspaces)
	n := len(readAudit(t, e.h))
	e.h.handleHost(old, hostMessage{Type: "catalogApplied", Epoch: old.epoch, HostID: auditHostA, Revision: f2.rev})
	e.h.handleHost(old, hostMessage{Type: "download", Epoch: old.epoch, Tab: page.ID, ID: json.RawMessage(`"d1"`), State: "completed"})
	if len(readAudit(t, e.h)) != n {
		t.Fatal("a replaced Mac wrote late audit events")
	}
	for _, fhost := range []*fakeHost{f2} {
		fhost.send(map[string]any{"type": "download", "tab": page.ID, "id": "d1", "state": "completed"})
		auditBarrier(fhost)
	}
	items := readAudit(t, e.h)
	last := items[len(items)-1]
	if last.HostID != auditHostB || last.Run != "run-a" || last.Tab != page.ID {
		t.Fatalf("multi-host association leaked: %+v", last)
	}
	ids := map[string]bool{}
	for _, item := range items {
		if ids[item.ID] {
			t.Fatalf("host/epoch audit key collision: %s", item.ID)
		}
		ids[item.ID] = true
	}
}

func TestBrowserAuditBoundedPersistenceAndNewerVersion(t *testing.T) {
	e, _ := auditBrowser(t)
	e.h.mu.Lock()
	hs := e.h.host
	var many []AuditEvent
	for i := 0; i < MaxAuditEvents+10; i++ {
		many = append(many, e.h.newAuditLocked(hs, Caller{WS: "w1", Run: "run-a"}, "t1", "navigate", "https://page.example/private?token=secret"))
	}
	e.h.appendAuditLocked(hs, many...)
	for i := 0; i < MaxAuditEvents+10; i++ {
		e.h.queueCatalogAuditLocked(Caller{WS: "w1", Run: "run-a"}, &Tab{ID: "t1", URL: "https://page.example/"}, "grant")
	}
	pending := len(hs.catalogAudit)
	e.h.mu.Unlock()
	items := readAudit(t, e.h)
	if len(items) != MaxAuditEvents || items[0].ID != many[10].ID || pending != MaxAuditEvents {
		t.Fatalf("retention: stored=%d pending=%d first=%s", len(items), pending, items[0].ID)
	}
	// A future build's file remains byte-for-byte intact, and a failed audit
	// write is surfaced to the timeline reader instead of reporting success.
	path := filepath.Join(e.dir, "audit.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var stored auditFile
	if err := json.Unmarshal(raw, &stored); err != nil || len(stored.Items) != MaxAuditEvents || stored.Items[0].ID != many[10].ID {
		t.Fatalf("persisted retention did not keep the newest bounded events: %v", err)
	}
	newer := bytes.Replace(raw, []byte(`"version": 1`), []byte(`"version": 2`), 1)
	if err := os.WriteFile(path, newer, 0600); err != nil {
		t.Fatal(err)
	}
	e.h.mu.Lock()
	e.h.auditLocked(hs, Caller{WS: "w1"}, "t1", "navigate", "https://page.example/")
	e.h.mu.Unlock()
	if _, err := e.h.AuditEvents(time.Time{}, time.Now().Add(time.Hour)); err == nil {
		t.Fatal("audit persistence error was swallowed")
	}
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(after, newer) {
		t.Fatalf("newer version overwritten: %v", err)
	}
	h2, err := New(Options{Layout: Layout{State: e.dir}})
	if err != nil {
		t.Fatal(err)
	}
	defer h2.Close()
	if w := h2.AuditWarning(); w == nil || w.Reason != "newer-version" {
		t.Fatalf("newer audit warning missing: %+v", w)
	}
	// The registered kind also refuses writes independently of the Hub.
	if err := auditKind.Write(path, auditFile{Version: 1}); err == nil {
		t.Fatal("statefile allowed a downgrade overwrite")
	} else if _, ok := err.(*statefile.ReadOnlyError); !ok {
		t.Fatalf("wrong write error: %v", err)
	}
}

func TestBrowserAuditUIURLAndLeaseEnd(t *testing.T) {
	e, f := auditBrowser(t)
	c := Caller{WS: "w1", Run: "run-a", Terminal: "term-a"}
	for _, raw := range []string{"https://a.example/", "https://b.example/", "https://c.example/"} {
		sessionOpenPage(t, e, f, c, raw, true)
	}
	if _, ok := e.h.ReuseURL(c, "https://b.example/"); !ok {
		t.Fatal("ui URL did not reuse the existing page")
	}
	catalogApplied(e, f, auditHostA)
	for _, fresh := range []bool{false, true} {
		req := control.Request{Run: c.Run, Terminal: c.Terminal}
		tab, reason := e.h.NavTarget(req, c.WS, fresh)
		if tab == "" || reason == "" {
			t.Fatal("ui URL has no navigation target")
		}
		done := make(chan error, 1)
		go func() {
			_, err := e.h.NavigateURL(context.Background(), req, c.WS, tab, "https://moved.example/private?key=secret", "claim-id", reason)
			done <- err
		}()
		m := f.nextCommand()
		replySessionPage(f, m)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		items := readAudit(t, e.h)
		last := items[len(items)-1]
		if last.Action != reason || last.Run != c.Run || last.Tab != tab {
			t.Fatalf("ui URL lost its reuse reason/caller: %+v, want %s", last, reason)
		}
	}
	e.h.mu.Lock()
	hs := e.h.host
	e.h.mu.Unlock()
	e.h.detachHost(hs, "disconnect")
	items := readAudit(t, e.h)
	if items[len(items)-1].Action != "revoke" {
		t.Fatal("ending the current Mac connection did not audit lease revocation")
	}
}

func TestBrowserAuditOrigin(t *testing.T) {
	for raw, want := range map[string]string{
		"https://user:pass@EXAMPLE.com:8443/private?q=secret#private": "https://example.com:8443",
		"http://[::1]:8080/private?q=secret":                          "http://[::1]:8080",
		"about:blank":                                                 "", "data:text/html,secret": "", "https:///private": "", "not-a-url": "",
	} {
		if got := auditOrigin(raw); got != want {
			t.Errorf("origin(%q)=%q want %q", raw, got, want)
		}
	}
}

func TestBrowserAuditLoadRejectsCorruptV1Schema(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "audit.json")
	corrupt := []byte(`{"version":1,"items":"corrupt"}`)
	if err := os.WriteFile(path, corrupt, 0600); err != nil {
		t.Fatal(err)
	}

	h, err := New(Options{Layout: Layout{State: dir}})
	if err != nil {
		t.Fatalf("New crashed on schema-corrupt v1 audit.json: %v", err)
	}
	defer h.Close()

	w := h.AuditWarning()
	if w == nil || w.Backup == "" {
		t.Fatalf("missing quarantine warning for corrupt v1 audit.json: %+v", w)
	}
	if !strings.HasPrefix(filepath.Base(w.Backup), "audit.json.invalid-") {
		t.Fatalf("unexpected quarantine path: %s", w.Backup)
	}
	backed, err := os.ReadFile(w.Backup)
	if err != nil || !bytes.Equal(backed, corrupt) {
		t.Fatalf("quarantined bytes mismatch: err=%v got=%q", err, backed)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("corrupt audit.json was not moved aside: %v", err)
	}
	items := readAudit(t, h)
	if len(items) != 0 {
		t.Fatalf("expected empty audit after quarantine, got %+v", items)
	}
	// Clean writes must work once the corrupt file has been quarantined.
	if err := auditKind.Write(path, auditFile{Version: 1}); err != nil {
		t.Fatalf("write after quarantine failed: %v", err)
	}
}

func TestBrowserAuditLoadRejectsIncompatibleNewerVersion(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "audit.json")
	newer := []byte(`{"version":2,"items":{"byHost":{}}}`)
	if err := os.WriteFile(path, newer, 0600); err != nil {
		t.Fatal(err)
	}

	h, err := New(Options{Layout: Layout{State: dir}})
	if err != nil {
		t.Fatalf("New crashed on incompatible v2 audit.json: %v", err)
	}
	defer h.Close()

	w := h.AuditWarning()
	if w == nil || w.Reason != "newer-version" || w.Backup != "" {
		t.Fatalf("expected read-only newer-version warning without quarantine: %+v", w)
	}
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(after, newer) {
		t.Fatalf("newer-version audit.json was altered: err=%v got=%q", err, after)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.Contains(entry.Name(), ".invalid-") {
			t.Fatalf("newer-version audit.json was quarantined: %s", entry.Name())
		}
	}
	items := readAudit(t, h)
	if len(items) != 0 {
		t.Fatalf("expected empty audit for incompatible v2 schema, got %+v", items)
	}
	if err := auditKind.Write(path, auditFile{Version: 1}); err == nil {
		t.Fatal("statefile allowed downgrade overwrite of v2 audit.json")
	} else if _, ok := err.(*statefile.ReadOnlyError); !ok {
		t.Fatalf("wrong write error: %v", err)
	}
}
