package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"loom/internal/discover"
	"loom/internal/workspace"
	"loom/internal/worktrees"
)

// External worktree HTTP surface (2026-11-10): scan roots and per-worktree
// visibility choices through the project routes, plus the view-only root they
// add to the workspace view. The whole flow runs on the real handler with a
// private HOME and throwaway repositories.
func TestExternalWorktreeAPIAndWorkspaceView(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	// The daemon installs the view-completion function in StartLinkedWorktrees;
	// HTTP unit tests do not start that background loop, so wire just the
	// function (it reads no git process) to exercise the workspace view.
	e.s.WS.SetLinked(e.s.linked.roots)
	repo, _ := e.repos()
	var ws wsView
	e.createProject("ext", []string{repo}, &ws)
	var projects []struct {
		ID string `json:"id"`
	}
	e.api(http.MethodGet, "/api/projects", nil, &projects)
	pid := projects[0].ID

	// A second repository the Project does not contain, with a hand-made
	// worktree under an explicit scan root.
	extRepo := filepath.Join(e.home, "other-repo")
	if err := os.MkdirAll(extRepo, 0700); err != nil {
		t.Fatal(err)
	}
	git(t, extRepo, "init", "-q")
	git(t, extRepo, "commit", "--allow-empty", "-qm", "base")
	scanRoot := filepath.Join(e.home, "scan")
	extWT := filepath.Join(scanRoot, "hand-made")
	git(t, extRepo, "worktree", "add", "-q", "-b", "hand-made", extWT)

	// Adding a missing scan root is a 400 and changes nothing.
	if w := e.do(http.MethodPost, "/api/projects/"+pid+"/worktrees/scan-roots",
		map[string]any{"path": filepath.Join(e.home, "nope")}, bearer); w.Code != http.StatusBadRequest {
		t.Fatalf("missing scan root: %d %s", w.Code, w.Body)
	}
	e.api(http.MethodPost, "/api/projects/"+pid+"/worktrees/scan-roots", map[string]any{"path": scanRoot}, nil)

	// The list now carries the scan root and the discovered, still-hidden tree.
	var list worktrees.ListResult
	e.api(http.MethodGet, "/api/worktrees?project="+pid, nil, &list)
	if len(list.ScanRoots) != 1 || list.ScanRoots[0] != scanRoot {
		t.Fatalf("scan roots: %+v", list.ScanRoots)
	}
	var found *worktrees.ExternalEntry
	for i := range list.External {
		if list.External[i].Path == extWT {
			found = &list.External[i]
		}
	}
	if found == nil || found.State != "hidden" || found.RepoName != "other-repo" {
		t.Fatalf("discovered external entry: %+v", list.External)
	}

	// Show: it becomes a view-only root in the workspace view.
	e.api(http.MethodPost, "/api/projects/"+pid+"/worktrees/external",
		map[string]any{"path": extWT, "state": "shown"}, nil)
	var shown []workspaceView
	e.api(http.MethodGet, "/api/workspaces", nil, &shown)
	var sawExternal bool
	for _, w := range shown {
		for _, r := range w.Roots {
			if r.Path == extWT {
				sawExternal = r.External
			}
		}
	}
	if !sawExternal {
		t.Fatalf("shown worktree missing or not flagged external in view: %+v", shown)
	}

	// Adopt the external worktree. It belongs to a repository the Project does
	// not contain, so the project delete route cannot even resolve it (403):
	// the managed removal path structurally cannot touch it, and its record
	// stays protected in the external list.
	e.api(http.MethodPost, "/api/projects/"+pid+"/worktrees/external",
		map[string]any{"path": extWT, "state": "adopted"}, nil)
	if w := e.do(http.MethodPost, "/api/projects/"+pid+"/worktrees/remove",
		map[string]any{"path": extWT}, bearer); w.Code != http.StatusForbidden {
		t.Fatalf("external-repo worktree through project delete: %d %s", w.Code, w.Body)
	}
	if _, err := os.Stat(extWT); err != nil {
		t.Fatal("adopted external worktree was deleted")
	}

	// A worktree of the Project's own repository, adopted from the page, is
	// resolved by the route but refused with 409 ErrAdopted — the same guard
	// the service and task cleanup use. A plain (non-force) request is enough:
	// the adoption refusal outranks every other entry state.
	ownWT := filepath.Join(e.home, "repos", "a", "worktrees", "owned")
	git(t, repo, "worktree", "add", "-q", "-b", "owned", ownWT)
	e.api(http.MethodPost, "/api/projects/"+pid+"/worktrees/external",
		map[string]any{"path": ownWT, "state": "adopted"}, nil)
	if w := e.do(http.MethodPost, "/api/projects/"+pid+"/worktrees/remove",
		map[string]any{"path": ownWT}, bearer); w.Code != http.StatusConflict {
		t.Fatalf("adopted own-repo worktree delete: %d %s", w.Code, w.Body)
	}
	if _, err := os.Stat(ownWT); err != nil {
		t.Fatal("adopted project worktree was deleted")
	}

	// An arbitrary path outside the scan roots cannot be shown (403).
	stranger := filepath.Join(e.home, "stranger-wt")
	if err := os.MkdirAll(filepath.Join(e.home, "stranger-repo"), 0700); err != nil {
		t.Fatal(err)
	}
	sr := filepath.Join(e.home, "stranger-repo")
	git(t, sr, "init", "-q")
	git(t, sr, "commit", "--allow-empty", "-qm", "base")
	git(t, sr, "worktree", "add", "-q", "-b", "s", stranger)
	if w := e.do(http.MethodPost, "/api/projects/"+pid+"/worktrees/external",
		map[string]any{"path": stranger, "state": "shown"}, bearer); w.Code != http.StatusForbidden {
		t.Fatalf("unreachable worktree: %d %s", w.Code, w.Body)
	}

	// Hiding removes the view-only root again.
	e.api(http.MethodPost, "/api/projects/"+pid+"/worktrees/external",
		map[string]any{"path": extWT, "state": "hidden"}, nil)
	var after []workspaceView
	e.api(http.MethodGet, "/api/workspaces", nil, &after)
	for _, wv := range after {
		for _, r := range wv.Roots {
			if r.Path == extWT {
				t.Fatal("hidden worktree still appears in the workspace view")
			}
		}
	}

	// Removing the scan root succeeds and the response is the updated project.
	var p json.RawMessage
	e.api(http.MethodPost, "/api/projects/"+pid+"/worktrees/scan-roots/remove",
		map[string]any{"path": scanRoot}, &p)
	var again worktrees.ListResult
	e.api(http.MethodGet, "/api/worktrees?project="+pid, nil, &again)
	if len(again.ScanRoots) != 0 {
		t.Fatalf("scan root not removed: %+v", again.ScanRoots)
	}
}

func TestExternalWorktreeInvalidatesVanishedReplacedAndPruned(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	e.s.WS.SetLinked(e.s.linked.roots)

	var evictMu sync.Mutex
	var evicted []string
	origEvict := e.s.linked.onEvict
	e.s.linked.onEvict = func(roots []string) {
		evictMu.Lock()
		evicted = append(evicted, roots...)
		evictMu.Unlock()
		if origEvict != nil {
			origEvict(roots)
		}
	}
	resetEvicted := func() {
		evictMu.Lock()
		evicted = nil
		evictMu.Unlock()
	}
	wasEvicted := func(target string) bool {
		evictMu.Lock()
		defer evictMu.Unlock()
		return slices.Contains(evicted, target)
	}

	repo, _ := e.repos()
	var ws wsView
	e.createProject("ext-stale", []string{repo}, &ws)
	var projects []struct {
		ID string `json:"id"`
	}
	e.api(http.MethodGet, "/api/projects", nil, &projects)
	pid := projects[0].ID

	extRepo := filepath.Join(e.home, "other-repo")
	if err := os.MkdirAll(extRepo, 0700); err != nil {
		t.Fatal(err)
	}
	git(t, extRepo, "init", "-q")
	git(t, extRepo, "commit", "--allow-empty", "-qm", "base")
	scanRoot := filepath.Join(e.home, "scan")
	if err := os.MkdirAll(scanRoot, 0700); err != nil {
		t.Fatal(err)
	}
	e.api(http.MethodPost, "/api/projects/"+pid+"/worktrees/scan-roots", map[string]any{"path": scanRoot}, nil)

	hasExternalRoot := func(target string) bool {
		var list []workspaceView
		e.api(http.MethodGet, "/api/workspaces", nil, &list)
		for _, wv := range list {
			for _, r := range wv.Roots {
				if r.Path == target && r.External {
					return true
				}
			}
		}
		return false
	}
	assertForbidden := func(target string) {
		t.Helper()
		w, err := e.s.WS.Get(ws.ID)
		if err != nil {
			t.Fatalf("WS.Get: %v", err)
		}
		if _, err := w.Resolve(target); !errors.Is(err, workspace.ErrForbidden) {
			t.Fatalf("Resolve(%q) = %v, want ErrForbidden", target, err)
		}
	}
	addAndWarm := func(name string) string {
		t.Helper()
		wt := filepath.Join(scanRoot, name)
		git(t, extRepo, "worktree", "add", "-q", "-b", name, wt)
		if err := os.WriteFile(filepath.Join(wt, "inside.txt"), []byte("ok"), 0600); err != nil {
			t.Fatal(err)
		}
		e.api(http.MethodPost, "/api/projects/"+pid+"/worktrees/external",
			map[string]any{"path": wt, "state": "shown"}, nil)
		// Warm l.canonical and l.inspect via GET /api/workspaces.
		if !hasExternalRoot(wt) {
			t.Fatalf("external worktree %q missing after show", wt)
		}
		w, err := e.s.WS.Get(ws.ID)
		if err != nil {
			t.Fatalf("WS.Get: %v", err)
		}
		if _, err := w.Resolve(filepath.Join(wt, "inside.txt")); err != nil {
			t.Fatalf("Resolve valid external file: %v", err)
		}
		return wt
	}

	// (a) Vanished external worktree is dropped immediately without Kick/invalidateExternal.
	wtVanish := addAndWarm("wt-vanish")
	revBefore := e.s.linked.Revision()
	resetEvicted()
	if err := os.RemoveAll(wtVanish); err != nil {
		t.Fatal(err)
	}
	if hasExternalRoot(wtVanish) {
		t.Fatalf("vanished external worktree %q still listed in /api/workspaces", wtVanish)
	}
	if e.s.linked.Revision() <= revBefore {
		t.Fatalf("revision did not advance after external worktree vanished: %d", e.s.linked.Revision())
	}
	if !wasEvicted(wtVanish) {
		t.Fatalf("onEvict not called for vanished external worktree %q", wtVanish)
	}
	assertForbidden(filepath.Join(wtVanish, "inside.txt"))

	// (b) External worktree replaced with a plain non-git directory.
	wtPlain := addAndWarm("wt-plain")
	revBefore = e.s.linked.Revision()
	if err := os.RemoveAll(wtPlain); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(wtPlain, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtPlain, "secret.txt"), []byte("nope"), 0600); err != nil {
		t.Fatal(err)
	}
	if hasExternalRoot(wtPlain) {
		t.Fatalf("plain-dir replacement %q still listed in /api/workspaces", wtPlain)
	}
	if e.s.linked.Revision() <= revBefore {
		t.Fatalf("revision did not advance after plain-dir replacement: %d", e.s.linked.Revision())
	}
	assertForbidden(filepath.Join(wtPlain, "secret.txt"))

	// (c) External worktree replaced with a symlink to an outside directory.
	wtSymlink := addAndWarm("wt-symlink")
	outside := filepath.Join(e.home, "outside-secret")
	if err := os.MkdirAll(outside, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("secret"), 0600); err != nil {
		t.Fatal(err)
	}
	revBefore = e.s.linked.Revision()
	resetEvicted()
	if err := os.RemoveAll(wtSymlink); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, wtSymlink); err != nil {
		t.Fatal(err)
	}
	if hasExternalRoot(wtSymlink) || hasExternalRoot(outside) {
		t.Fatalf("symlink-replaced external worktree %q -> %q still listed", wtSymlink, outside)
	}
	if e.s.linked.Revision() <= revBefore {
		t.Fatalf("revision did not advance after symlink replacement: %d", e.s.linked.Revision())
	}
	if !wasEvicted(wtSymlink) {
		t.Fatalf("onEvict not called for symlink-replaced external worktree %q", wtSymlink)
	}
	assertForbidden(filepath.Join(wtSymlink, "secret.txt"))
	assertForbidden(filepath.Join(outside, "secret.txt"))

	// (d) External worktree replaced with a standalone non-linked git repository.
	wtSolo := addAndWarm("wt-solo")
	revBefore = e.s.linked.Revision()
	if err := os.RemoveAll(wtSolo); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(wtSolo, 0700); err != nil {
		t.Fatal(err)
	}
	git(t, wtSolo, "init", "-q")
	git(t, wtSolo, "commit", "--allow-empty", "-qm", "solo")
	if err := os.WriteFile(filepath.Join(wtSolo, "solo.txt"), []byte("solo"), 0600); err != nil {
		t.Fatal(err)
	}
	if hasExternalRoot(wtSolo) {
		t.Fatalf("standalone git init replacement %q still listed in /api/workspaces", wtSolo)
	}
	if e.s.linked.Revision() <= revBefore {
		t.Fatalf("revision did not advance after standalone repo replacement: %d", e.s.linked.Revision())
	}
	assertForbidden(filepath.Join(wtSolo, "solo.txt"))

	// (e) External worktree's admin directory pruned while checkout dir and .git file stay untouched.
	wtPruned := addAndWarm("wt-pruned")
	checkout, err := discover.Inspect(wtPruned)
	if err != nil || !checkout.Linked || checkout.GitDir == "" {
		t.Fatalf("discover.Inspect(%q) = %+v, %v", wtPruned, checkout, err)
	}
	revBefore = e.s.linked.Revision()
	resetEvicted()
	if err := os.RemoveAll(checkout.GitDir); err != nil {
		t.Fatal(err)
	}
	if hasExternalRoot(wtPruned) {
		t.Fatalf("admin-pruned external worktree %q still listed in /api/workspaces", wtPruned)
	}
	if e.s.linked.Revision() <= revBefore {
		t.Fatalf("revision did not advance after admin dir removal: %d", e.s.linked.Revision())
	}
	if !wasEvicted(wtPruned) {
		t.Fatalf("onEvict not called for admin-pruned external worktree %q", wtPruned)
	}
	assertForbidden(filepath.Join(wtPruned, "inside.txt"))
}
