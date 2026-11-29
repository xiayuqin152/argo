package browser

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"loom/internal/statefile"
)

// downloadKind is the current build's persisted download-record kind; a
// previous release has no such kind and only the phases below use it.
func downloadKind() *statefile.Kind {
	for _, k := range statefile.Kinds() {
		if k.Name == "browser-downloads" {
			return k
		}
	}
	return nil
}

func TestCurrentReleaseWriteback(t *testing.T) {
	root := os.Getenv("ARGO_DOWNGRADE_ROOT")
	release := os.Getenv("ARGO_DOWNGRADE_PREVIOUS_RELEASE")
	// A release whose tab struct carries GrantedRuns writes the grant back;
	// an older one drops the unknown field on save.
	grantsKept := os.Getenv("ARGO_DOWNGRADE_PREV_BROWSER_GRANTS") == "1"
	if root == "" || release == "" {
		t.Fatal("run scripts/test-statefile-downgrade.sh")
	}
	dir := filepath.Join(root, "browser")
	h, err := New(Options{Layout: Layout{State: dir}, Workspace: func(string) error { return nil }})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	path := filepath.Join(dir, "tabs.json")
	auditPath := filepath.Join(dir, "audit.json")
	caller := Caller{WS: "ws-1", Run: "run-a"}
	if os.Getenv("ARGO_DOWNGRADE_PHASE") == "write" {
		// Audit is a new independent kind; an older binary may still write
		// tabs.json, but must leave this history byte-for-byte intact.
		if err := auditKind.Write(auditPath, auditFile{Version: 1, Items: []AuditEvent{{
			ID: "host/epoch/1", HostID: "host", Epoch: "epoch", WS: "ws-1", Run: caller.Run,
			Tab: "t1", Action: "grant", Origin: "https://example.com", At: time.Now().UTC(),
		}}}); err != nil {
			t.Fatal(err)
		}
		auditBefore, err := os.ReadFile(auditPath)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(auditPath+".before", auditBefore, 0600); err != nil {
			t.Fatal(err)
		}
		c := newCatalog()
		c.Next = 2
		c.Tabs = []Tab{{ID: "t1", WS: "ws-1", URL: "https://example.com/", Title: "页面", Name: "保留名称", Owner: "user", Group: "b-user", GrantedRuns: []string{caller.Run}, Created: "2026-11-10T12:00:00Z"}}
		c.Groups = []Group{{ID: "b-user", WS: "ws-1", Name: "用户浏览器", Current: "t1"}}
		c.Current[caller.key()] = "t1" // a persisted selection must not bypass a lost grant
		c.Active["ws-1"] = "t1"
		h.state = c
		if !h.canOperateLocked(caller, &h.state.Tabs[0]) {
			t.Fatal("explicit grant did not allow access before downgrade")
		}
		if err := h.saveLocked(); err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path+".before", b, 0600); err != nil {
			t.Fatal(err)
		}
		writeDownloadFixture(t, dir, caller)
		return
	}
	auditBefore, err := os.ReadFile(auditPath + ".before")
	if err != nil {
		t.Fatal(err)
	}
	auditAfter, err := os.ReadFile(auditPath)
	if err != nil || string(auditAfter) != string(auditBefore) || len(h.audit) != 1 || h.audit[0].Action != "grant" {
		t.Fatalf("previous release changed browser audit: %v %+v", err, h.audit)
	}
	before, err := os.ReadFile(path + ".before")
	if err != nil {
		t.Fatal(err)
	}
	var expected catalog
	if err := json.Unmarshal(before, &expected); err != nil {
		t.Fatal(err)
	}
	expected.Tabs[0].Title = "旧版标题"
	if !grantsKept {
		expected.Tabs[0].GrantedRuns = nil
	}
	expected.Revision++
	if !reflect.DeepEqual(h.state, expected) {
		t.Fatalf("browser state after old save: %+v; want %+v", h.state, expected)
	}
	if grantsKept {
		if !h.canOperateLocked(caller, &h.state.Tabs[0]) {
			t.Fatal("previous release lost the explicit Agent grant")
		}
	} else if h.canOperateLocked(caller, &h.state.Tabs[0]) {
		t.Fatal("a discarded grant allowed cross-session access through a persisted current selection")
	}
	if err := h.saveLocked(); err != nil {
		t.Fatal("current browser writer cannot save again:", err)
	}
	if grantsKept {
		t.Logf("%s saved v1 tabs and kept the explicit grant; the new reader still allows the granted run", release)
	} else {
		t.Logf("%s saved v1 tabs; only the grant was dropped, and the new reader denies foreign-page access", release)
	}

	// downloads.json is a kind the previous release does not know: its tab
	// write must leave every byte alone, and this build must still read the
	// completed record and be able to write the kind again.
	downloadsPath := filepath.Join(dir, "downloads.json")
	wantDownloads, err := os.ReadFile(downloadsPath + ".before")
	if err != nil {
		t.Fatal(err)
	}
	gotDownloads, err := os.ReadFile(downloadsPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(wantDownloads, gotDownloads) {
		t.Fatalf("previous release changed downloads.json: %s", gotDownloads)
	}
	v, err := h.Do(context.Background(), caller, Params{Op: "downloads", Args: json.RawMessage(`{}`)})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(v)
	var list struct {
		Downloads []Download `json:"downloads"`
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Downloads) != 1 || list.Downloads[0].State != "failed" || list.Downloads[0].Name != "报表.csv" || list.Downloads[0].Run != caller.Run {
		t.Fatalf("download record after downgrade: %+v", list.Downloads)
	}
	if err := downloadKind().Write(downloadsPath, map[string]any{"version": 1}); err != nil {
		t.Fatal("current download writer cannot save again:", err)
	}
	t.Logf("%s left the new downloads.json byte-for-byte intact; the current reader still lists its record", release)
}

// writeDownloadFixture stores one finished record the way the current build
// does, so the previous release meets a kind it does not know. A failed
// record names no file: each release binary runs with its own private state
// root, so a completed record would legitimately lose its file here.
func writeDownloadFixture(t *testing.T, dir string, caller Caller) {
	t.Helper()
	kind := downloadKind()
	if kind == nil {
		t.Fatal("browser-downloads kind is not registered")
	}
	doc := map[string]any{"version": 1, "workspaces": map[string]any{
		caller.WS: map[string]any{"seq": 1, "records": []any{map[string]any{
			"seq": 1, "tab": "t1", "run": caller.Run, "name": "报表.csv", "state": "failed",
			"error": "下载失败", "at": "2026-11-11T09:00:00Z",
		}}},
	}}
	path := filepath.Join(dir, "downloads.json")
	if err := kind.Write(path, doc); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+".before", b, 0600); err != nil {
		t.Fatal(err)
	}
}
