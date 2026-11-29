package browser

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"testing"

	"loom/internal/statefile"
	"loom/internal/statefile/statefiletest"
)

func TestDiscardedPageGrantsRequireNewUserReference(t *testing.T) {
	e, f := sessionBrowser(t)
	page, _ := sessionOpenPage(t, e, f, Caller{WS: "w1", User: true}, "https://user-page/", false)
	a := mustCaller("w1", "a")
	if status, body := userPageRequest(t, e, "POST", "/api/browser/grant?ws=w1", map[string]any{"tab": page.ID, "run": a.Run}); status != http.StatusOK {
		t.Fatalf("initial grant: %d %+v", status, body)
	}
	e.h.mu.Lock()
	granted := e.h.canOperateLocked(a, e.h.findLocked(page.ID))
	e.h.mu.Unlock()
	if !granted {
		t.Fatal("initial explicit reference did not grant access")
	}
	legacy, err := loadCatalog(e.h.layout.State)
	if err != nil {
		t.Fatal(err)
	}
	for i := range legacy.Tabs {
		legacy.Tabs[i].GrantedRuns = nil // the old typed writer omits this field
	}
	old := *tabsKind
	old.Current = 1
	if err := old.Write(filepath.Join(e.h.layout.State, "tabs.json"), legacy); err != nil {
		t.Fatalf("old browser writer must remain writable: %v", err)
	}
	restored, err := loadCatalog(e.h.layout.State)
	if err != nil {
		t.Fatal(err)
	}
	e.h.mu.Lock()
	e.h.state = restored
	e.h.mu.Unlock()
	if _, err := e.h.Do(context.Background(), a, Params{Op: "use", Tab: page.ID}); faultCode(err) != "forbidden" {
		t.Fatalf("lost grant must revoke access: %v", err)
	}
	expectNoHostCommand(t, e)
	if status, body := userPageRequest(t, e, "POST", "/api/browser/grant?ws=w1", map[string]any{"tab": page.ID, "run": a.Run}); status != http.StatusOK {
		t.Fatalf("renewed reference: %d %+v", status, body)
	}
	if _, err := e.h.Do(context.Background(), a, Params{Op: "use", Tab: page.ID}); err != nil {
		t.Fatalf("new user reference did not restore access: %v", err)
	}
}

func TestA2TabsReadBack(t *testing.T) {
	dir := t.TempDir()
	raw := statefiletest.Install(t, "state/browser/tabs.json", filepath.Join(dir, "tabs.json"))
	h, err := New(Options{Layout: Layout{State: dir}, Workspace: func(string) error { return nil }})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	h.mu.Lock()
	c := h.state
	h.mu.Unlock()
	if len(c.Tabs) != 2 || c.Tabs[0].URL != "https://example.com/" || c.Tabs[1].Owner != "agent:20261104-100000-a1b2c3d4" || c.Active["ws-1"] != "t1" || c.Current["ws-1/c1"] != "t2" || c.Next != 3 {
		t.Fatalf("read back %+v", c)
	}
	if h.StartupWarning() != nil {
		t.Fatalf("warning on a valid A2 file: %+v", h.StartupWarning())
	}
	if !bytes.Equal(statefiletest.Read(t, filepath.Join(dir, "tabs.json")), raw) {
		t.Fatal("current-version file rewritten at startup")
	}
	// The A2 browser switch file (no version field) upgrades to version 1.
	statefiletest.Install(t, "state/browser/settings.json", filepath.Join(dir, "settings.json"))
	if s, err := (Layout{State: dir}).Settings(); err != nil || s.AgentTools {
		t.Fatalf("settings %+v %v", s, err)
	}
	if err := (Layout{State: dir}).SaveSettings(Settings{AgentTools: true}); err != nil {
		t.Fatal(err)
	}
}

func TestNewerTabsFileIsReadOnly(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "tabs.json")
	newer := statefiletest.WithVersion(t, statefiletest.A2(t, "state/browser/tabs.json"), 2)
	statefiletest.Write(t, p, newer)
	h, err := New(Options{Layout: Layout{State: dir}, Workspace: func(string) error { return nil }})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	if w := h.StartupWarning(); w == nil || w.Reason != "newer-version" {
		t.Fatalf("warning %+v", w)
	}
	h.mu.Lock()
	err = h.saveLocked()
	h.mu.Unlock()
	var ro *statefile.ReadOnlyError
	if !errors.As(err, &ro) {
		t.Fatalf("save over newer: %v", err)
	}
	if !bytes.Equal(statefiletest.Read(t, p), newer) {
		t.Fatal("newer file changed")
	}
}
