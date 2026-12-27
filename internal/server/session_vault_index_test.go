package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"loom/internal/agent/providers"
	"loom/internal/rgdist/rgtest"
	"loom/internal/sessions"
	"loom/internal/workspace"
	"loom/internal/workspace/workspacetest"
)

// countRG installs a wrapper around the real ripgrep that appends one line
// per invocation to a counter file, so a test can prove the body-search cache
// suppressed a rerun.
func countRG(t *testing.T) (rg, countFile string) {
	t.Helper()
	real := rgtest.Require(t)
	dir := t.TempDir()
	countFile = filepath.Join(dir, "rg-calls")
	rg = filepath.Join(dir, "fake-rg")
	script := "#!/bin/sh\necho call >> \"" + countFile + "\"\nexec \"" + real + "\" \"$@\"\n"
	if err := os.WriteFile(rg, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return rg, countFile
}

func rgCalls(t *testing.T, path string) int {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return 0
		}
		t.Fatal(err)
	}
	return strings.Count(string(b), "call")
}

// Exercise the real Vault handler without a listener, ptyd or background
// server loops. All native records and state live under the test HOME.
func newVaultBodyCacheServer(t *testing.T) (*Server, string) {
	t.Helper()
	s := newSearchTestServer(t)
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	for key, sub := range map[string]string{"XDG_STATE_HOME": "state", "XDG_CACHE_HOME": "cache", "XDG_DATA_HOME": "data", "XDG_RUNTIME_DIR": "run"} {
		t.Setenv(key, filepath.Join(home, sub))
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.ctx = ctx
	s.WS = workspace.OpenAt(filepath.Join(home, "workspaces.json"))
	s.sessions = sessions.New(sessions.Options{
		ClaudeHomes: []string{filepath.Join(home, ".claude")},
		CodexHomes:  []string{filepath.Join(home, ".codex")},
	})
	t.Cleanup(func() {
		cancel()
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if _, st := s.sessions.Snapshot(); !st.Scanning {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		providers.WaitDetectedCLIs()
	})
	return s, home
}

type vaultBodyResponse struct {
	Sessions                  []vaultRow
	Total, Offset, NextOffset int
	Scan                      sessions.ScanStatus
	Truncated                 bool
}

func vaultBodyRequest(s *Server, target string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	s.listSessionVault(w, httptest.NewRequest(http.MethodGet, target, nil))
	return w
}

func decodeVaultBody(t *testing.T, w *httptest.ResponseRecorder) vaultBodyResponse {
	t.Helper()
	if w.Code != http.StatusOK {
		t.Fatalf("vault status %d: %s", w.Code, w.Body)
	}
	var result vaultBodyResponse
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if result.Truncated {
		t.Fatal("body search was truncated")
	}
	return result
}

// lockScan evaluates ctx.Done before taking the scan gate. Blocking that
// existing boundary keeps Refresh visibly scanning without any publication.
type vaultBodyScanGate struct {
	context.Context
	entered, release chan struct{}
	once             sync.Once
}

func (c *vaultBodyScanGate) Done() <-chan struct{} {
	c.once.Do(func() {
		close(c.entered)
		<-c.release
	})
	return c.Context.Done()
}

func waitVaultBodyScan(t *testing.T, s *Server) sessions.ScanStatus {
	t.Helper()
	deadline := time.After(3 * time.Second)
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for {
		_, status := s.sessions.Snapshot()
		if !status.Scanning {
			return status
		}
		select {
		case <-deadline:
			t.Fatal("scan did not finish")
		case <-tick.C:
		}
	}
}

// The attribution index is reused while the Store is unchanged and rebuilt
// after every kind of workspace change, with the new attribution visible
// immediately.
func TestVaultAttributionIndexInvalidation(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	parentRoot := sessionRoot(t, e, "parent")
	childRoot := filepath.Join(parentRoot, "nested")
	if err := os.MkdirAll(childRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	parentWS := e.workspace(parentRoot)
	childWS := e.workspace(childRoot)
	parent, err := e.s.WS.GetProject((func() string {
		ws, _ := e.s.WS.Get(parentWS)
		return ws.ProjectID
	})())
	if err != nil {
		t.Fatal(err)
	}
	writeClaudeSession(t, e.home, childRoot, "nested-session", "nested prompt", "nested")
	writeClaudeSession(t, e.home, parentRoot, "parent-session", "parent prompt", "parent")
	if err := e.s.sessions.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	type response struct {
		Sessions []vaultRow
		Total    int
	}
	first := func(ws string) response {
		var r response
		e.api("GET", "/api/sessions/vault?ws="+ws+"&limit=200", nil, &r)
		return r
	}
	if got := first(childWS); got.Total != 1 || got.Sessions[0].ID != "nested-session" || got.Sessions[0].WS != childWS {
		t.Fatalf("child attribution: %+v", got)
	}
	d := e.s.vaultDecorator()
	idx1, err := d.index()
	if err != nil {
		t.Fatal(err)
	}
	idx2, err := d.index()
	if err != nil {
		t.Fatal(err)
	}
	if idx1 != idx2 {
		t.Fatal("unchanged Store rebuilt the attribution index")
	}

	// Root change: a brand-new directory joins the parent project.
	extraRoot := sessionRoot(t, e, "extra")
	writeClaudeSession(t, e.home, extraRoot, "extra-session", "extra prompt", "extra")
	if err := e.s.sessions.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := first(parentWS); got.Total != 1 {
		t.Fatalf("extra root before add leaks into parent: %+v", got)
	}
	if _, _, err := e.s.WS.AddProjectRoots(parent.ID, []string{extraRoot}); err != nil {
		t.Fatal(err)
	}
	idx3, err := d.index()
	if err != nil {
		t.Fatal(err)
	}
	if idx3 == idx1 || idx3.revision == idx1.revision {
		t.Fatal("adding a root did not rebuild the attribution index")
	}
	if got := first(parentWS); got.Total != 2 {
		t.Fatalf("added root not attributed: %+v", got)
	}

	// Default-directory change goes through UpdateProject and bumps the
	// revision as well (the saved root identity the views derive from).
	if _, err := e.s.WS.UpdateProject(parent.ID, nil, &extraRoot); err != nil {
		t.Fatal(err)
	}
	if rev := e.s.WS.Revision(); rev != idx3.revision+1 {
		t.Fatalf("default-directory change revision = %d, want %d", rev, idx3.revision+1)
	}

	// Parent/child workspace metadata changes likewise invalidate.
	child, _ := e.s.WS.Get(childWS)
	if _, err := e.s.WS.SetParent(child.ID, parentWS); err != nil {
		t.Fatal(err)
	}
	idx4, err := d.index()
	if err != nil {
		t.Fatal(err)
	}
	if idx4 == idx3 {
		t.Fatal("parent/child change did not rebuild the attribution index")
	}
	if got := first(childWS); got.Total != 1 || got.Sessions[0].WS != childWS {
		t.Fatalf("nested owner lost after lineage edit: %+v", got)
	}
}

// A symlinked root repointed at runtime cannot be observed through the Store
// revision; the alias check must rebuild the index so no session keeps its
// old owner.
func TestVaultAttributionSymlinkRepoint(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	base := filepath.Join(e.home, "linkcase")
	realA := filepath.Join(base, "real-a")
	realB := filepath.Join(base, "real-b")
	for _, d := range []string{realA, realB} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	link := filepath.Join(base, "alias")
	if err := os.Symlink(realA, link); err != nil {
		t.Fatal(err)
	}
	ws, err := workspacetest.Create(e.s.WS, "linked", []workspace.Root{{Path: link, Name: "alias", Kind: workspace.KindFolder}})
	if err != nil {
		t.Fatal(err)
	}
	writeClaudeSession(t, e.home, realA, "a-session", "in real a", "a")
	writeClaudeSession(t, e.home, realB, "b-session", "in real b", "b")
	if err := e.s.sessions.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	d := e.s.vaultDecorator()
	idx, err := d.index()
	if err != nil {
		t.Fatal(err)
	}
	if owner, _ := idx.owner(realA + "/src"); owner.ID != ws.ID {
		t.Fatalf("symlink root not attributed: %+v", owner)
	}
	var r struct {
		Sessions []vaultRow
		Total    int
	}
	e.api("GET", "/api/sessions/vault?ws="+ws.ID+"&limit=200", nil, &r)
	if r.Total != 1 || r.Sessions[0].ID != "a-session" {
		t.Fatalf("alias view before repoint: %+v", r)
	}

	// Repoint the same saved path at another directory without any Store write.
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realB, link); err != nil {
		t.Fatal(err)
	}
	if !idx.aliasesChanged() {
		t.Fatal("repointed symlink not detected by aliasesChanged")
	}
	idx2, err := d.index()
	if err != nil {
		t.Fatal(err)
	}
	if idx2 == idx {
		t.Fatal("symlink repoint did not rebuild the attribution index")
	}
	if owner, _ := idx2.owner(realA + "/src"); owner.ID != "" {
		t.Fatalf("stale owner survived the repoint: %+v", owner)
	}
	if owner, _ := idx2.owner(realB + "/src"); owner.ID != ws.ID {
		t.Fatalf("new symlink target not attributed: %+v", owner)
	}
	e.api("GET", "/api/sessions/vault?ws="+ws.ID+"&limit=200", nil, &r)
	if r.Total != 1 || r.Sessions[0].ID != "b-session" {
		t.Fatalf("alias view after repoint: %+v", r)
	}
}

// Start with the link missing, then disconnect the target of the warm index.
// Neither reconnection advances the workspace revision or session scan.
func TestVaultAliasReconnect(t *testing.T) {
	if isolate(t) {
		return
	}
	s, home := newVaultBodyCacheServer(t)
	root := sessionRoot(t, &env{home: home}, "checkout")
	alias := filepath.Join(home, "alias")
	if err := os.Symlink(root, alias); err != nil {
		t.Fatal(err)
	}
	ws, err := workspacetest.Create(s.WS, "linked", []workspace.Root{{Path: alias}})
	if err != nil {
		t.Fatal(err)
	}
	writeClaudeSession(t, home, root, "linked-session", "BODYNEEDLE", "linked")
	if err := s.sessions.Scan(t.Context()); err != nil {
		t.Fatal(err)
	}
	rev, gen := s.WS.Revision(), s.sessions.SnapshotGeneration()
	rg, calls := countRG(t)
	s.RG = func() string { return rg }
	list := "/api/sessions/vault?ws=" + ws.ID
	search := list + "&body=1&q=BODYNEEDLE"
	check := func(target string, want int) {
		t.Helper()
		got := decodeVaultBody(t, vaultBodyRequest(s, target))
		if got.Total != want || len(got.Sessions) != want || got.Scan.Generation != gen || s.WS.Revision() != rev {
			t.Fatalf("%s: want %d session(s) without rescan or workspace edit, got %+v", target, want, got)
		}
		if want == 1 {
			row := got.Sessions[0]
			if row.ID != "linked-session" || row.Context != "root:"+alias || row.WS != ws.ID ||
				target == search && (len(row.Matches) != 1 || row.Matches[0].Snippet != "BODYNEEDLE") {
				t.Fatalf("wrong reconnected session: %+v", row)
			}
		}
	}
	for _, path := range []string{alias, root} {
		if err := os.Rename(path, path+".offline"); err != nil {
			t.Fatal(err)
		}
		check(search, 0)
		empty := s.vaultDecorator().body
		check(list, 0)
		check(search, 0)
		if empty == nil || s.vaultDecorator().body != empty {
			t.Fatal("unchanged offline root invalidated the empty search")
		}
		if err := os.Rename(path+".offline", path); err != nil {
			t.Fatal(err)
		}
		check(search, 1)
		check(list, 1)
		check(search, 1)
	}
	if got := rgCalls(t, calls); got != 2 {
		t.Fatalf("got %d searches, want one per reconnect", got)
	}
}

// The body-search cache suppresses ripgrep only for the identical query,
// filters and scan generation; covered pages share that search.
func TestVaultBodySearchCache(t *testing.T) {
	if isolate(t) {
		return
	}
	s, home := newVaultBodyCacheServer(t)
	root := sessionRoot(t, &env{home: home}, "bodycache")
	ws, err := workspacetest.Create(s.WS, "bodycache", []workspace.Root{{Path: root}})
	if err != nil {
		t.Fatal(err)
	}
	nested := sessionRoot(t, &env{home: home}, "bodycache/nested")
	for i := 0; i < 6; i++ {
		cwd := root
		if i >= 3 {
			cwd = nested
		}
		writeClaudeSession(t, home, cwd, fmt.Sprintf("body-%02d", i), "shared BODYNEEDLE prompt", "receipt")
	}
	if err := s.sessions.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	rg, counts := countRG(t)
	s.RG = func() string { return rg }
	url := "/api/sessions/vault?body=1&q=BODYNEEDLE&limit=2"
	get := func(target string) vaultBodyResponse {
		t.Helper()
		return decodeVaultBody(t, vaultBodyRequest(s, target))
	}
	first, second := get(url), get(url)
	if got := rgCalls(t, counts); got != 1 {
		t.Fatalf("identical poll reran ripgrep %d times", got)
	}
	if len(first.Sessions) != 2 || first.Total != second.Total {
		t.Fatalf("cached response diverged: %+v %+v", first, second)
	}

	// A different page inside the window reuses the same search.
	page2 := get(url + "&offset=2")
	if got := rgCalls(t, counts); got != 1 {
		t.Fatalf("offset change reran ripgrep: %d calls", got)
	}
	if page2.NextOffset != 4 || page2.Sessions[0].ID == first.Sessions[0].ID {
		t.Fatalf("body pagination: %+v", page2)
	}

	// A filter change is part of the key too. hideEmpty=0 keeps every
	// transcript in the candidate set, so ripgrep really runs again.
	get(url + "&hideEmpty=0")
	if got := rgCalls(t, counts); got != 2 {
		t.Fatalf("filter change did not rerun ripgrep: %d calls", got)
	}

	// Re-run the base query so its entry is the cached one before the scan;
	// otherwise the single-entry cache would mask the generation check.
	get(url)
	if got := rgCalls(t, counts); got != 3 {
		t.Fatalf("base query re-run: %d calls", got)
	}

	// A new index generation (scan republish) invalidates the cached body.
	if err := s.sessions.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	get(url)
	if got := rgCalls(t, counts); got != 4 {
		t.Fatalf("scan generation change did not rerun ripgrep: %d calls", got)
	}

	// An explicit refresh always reruns the same body search, even while the
	// generations of the served snapshot are unchanged (the forced scan is
	// coalesced or still running).
	get(url)
	if got := rgCalls(t, counts); got != 4 {
		t.Fatalf("poll after scan should reuse the cache: %d calls", got)
	}
	get(url + "&refresh=1")
	if got := rgCalls(t, counts); got != 5 {
		t.Fatalf("explicit refresh did not rerun ripgrep: %d calls", got)
	}
	if status := waitVaultBodyScan(t, s); status.Error != "" {
		t.Fatalf("refresh failed: %+v", status)
	}

	// Scope filters and workspace revision remain independent cache keys.
	for _, target := range []string{url + "&ws=" + ws.ID, url + "&project=" + ws.ProjectID, url + "&engine=claude", url + "&who=mine", url + "&hideEmpty=0", strings.Replace(url, "q=BODYNEEDLE", "q=shared", 1)} {
		get(url)
		before := rgCalls(t, counts)
		got := get(target)
		if got.Total != 6 || rgCalls(t, counts) != before+1 {
			t.Fatalf("scope %q reused a different query: %+v", target, got)
		}
		get(target)
		if rgCalls(t, counts) != before+1 {
			t.Fatalf("stable scope %q missed cache", target)
		}
	}
	scoped := url + "&ws=" + ws.ID
	get(scoped)
	before := rgCalls(t, counts)
	child, err := workspacetest.Create(s.WS, "nested", []workspace.Root{{Path: nested}})
	if err != nil {
		t.Fatal(err)
	}
	if got := get(scoped); got.Total != 3 || rgCalls(t, counts) != before+1 {
		t.Fatalf("workspace revision reused the prior cache: %+v", got)
	}
	if got := get(url + "&ws=" + child.ID); got.Total != 3 || rgCalls(t, counts) != before+2 || got.Sessions[0].WS != child.ID {
		t.Fatalf("body cache leaked across workspaces: %+v", got)
	}
}

func TestVaultBodySearchCacheRefreshPages(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, lateSearch := range []string{"none", "during_scan", "after_publish"} {
		t.Run(lateSearch, func(t *testing.T) {
			s, home := newVaultBodyCacheServer(t)
			root := sessionRoot(t, &env{home: home}, "body-pages")
			writeBody := func(i int, version string) {
				t.Helper()
				title := "完整原生标题 👩‍💻"
				if version == "new" {
					title += " 已更新"
				}
				path := writeClaudeSession(t, home, root, fmt.Sprintf("body-%03d", i), fmt.Sprintf("BODYNEEDLE %s-%03d", version, i), title)
				// Keep page order fixed when the body changes.
				stamp := time.Unix(0, 0)
				if err := os.Chtimes(path, stamp, stamp); err != nil {
					t.Fatal(err)
				}
			}
			for i := 0; i < 102; i++ {
				writeBody(i, "old")
			}
			if err := s.sessions.Scan(context.Background()); err != nil {
				t.Fatal(err)
			}
			_, initial := s.sessions.Snapshot()
			scan := &vaultBodyScanGate{Context: context.Background(), entered: make(chan struct{}), release: make(chan struct{})}
			resumeScan := sync.OnceFunc(func() { close(scan.release) })
			t.Cleanup(func() {
				resumeScan()
				waitVaultBodyScan(t, s)
			})
			s.ctx = scan
			rg, counts := countRG(t)
			s.RG = func() string { return rg }
			const page0 = "/api/sessions/vault?body=1&q=BODYNEEDLE&limit=100"
			const page100 = page0 + "&offset=100"
			get := func(target string) vaultBodyResponse {
				t.Helper()
				return decodeVaultBody(t, vaultBodyRequest(s, target))
			}
			check := func(got vaultBodyResponse, offset int, version string) {
				t.Helper()
				if got.Total != 102 || got.Offset != offset || len(got.Sessions) != min(100, 102-offset) || got.NextOffset != nextOffset(102, offset, 100) {
					t.Fatalf("page %d: total=%d offset=%d size=%d next=%d", offset, got.Total, got.Offset, len(got.Sessions), got.NextOffset)
				}
				row := got.Sessions[0]
				if row.ID != fmt.Sprintf("body-%03d", offset) || len(row.Matches) != 1 || row.Matches[0].Snippet != fmt.Sprintf("BODYNEEDLE %s-%03d", version, offset) {
					t.Fatalf("page %d wanted %s body: %+v", offset, version, row)
				}
			}
			check(get(page0), 0, "old")
			check(get(page100), 100, "old")
			check(get(page100), 100, "old")
			if rgCalls(t, counts) != 1 {
				t.Fatal("initial page 100 was not cached")
			}

			var oldDone chan *httptest.ResponseRecorder
			var releaseOld func()
			if lateSearch != "none" {
				get(strings.Replace(page0, "q=BODYNEEDLE", "q=old", 1))
				dir := t.TempDir()
				fifo := filepath.Join(dir, "release")
				if err := syscall.Mkfifo(fifo, 0600); err != nil {
					t.Fatal(err)
				}
				gate, err := os.OpenFile(fifo, os.O_RDWR, 0600)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { gate.Close() })
				releaseOld = sync.OnceFunc(func() {
					if _, err := gate.WriteString("release\n"); err != nil {
						t.Error(err)
					}
				})
				ready, output := filepath.Join(dir, "ready"), filepath.Join(dir, "output")
				heldRG := filepath.Join(dir, "held-rg")
				script := fmt.Sprintf("#!/bin/sh\n%q \"$@\" > %q || exit $?\n: > %q\nread -r release < %q\ncat %q\n", rg, output, ready, fifo, output)
				if err := os.WriteFile(heldRG, []byte(script), 0700); err != nil {
					t.Fatal(err)
				}
				var rgLookups atomic.Int32
				s.RG = func() string {
					// The first lookup checks availability; the second launches
					// this request's search. All subsequent requests use real rg.
					if rgLookups.Add(1) == 2 {
						return heldRG
					}
					return rg
				}
				oldDone = make(chan *httptest.ResponseRecorder, 1)
				finished := make(chan struct{})
				go func() {
					defer close(finished)
					oldDone <- vaultBodyRequest(s, page100)
				}()
				t.Cleanup(func() {
					releaseOld()
					select {
					case <-finished:
					case <-time.After(3 * time.Second):
						t.Error("old body handler did not exit")
					}
				})
				for deadline := time.Now().Add(2 * time.Second); ; time.Sleep(time.Millisecond) {
					if _, err := os.Stat(ready); err == nil {
						break
					} else if !os.IsNotExist(err) {
						t.Fatal(err)
					}
					if time.Now().After(deadline) {
						t.Fatal("old ripgrep did not capture its output")
					}
				}
			}

			writeBody(0, "new")
			writeBody(100, "new")
			fresh0 := get(page0 + "&refresh=1")
			check(fresh0, 0, "new")
			select {
			case <-scan.entered:
			case <-time.After(2 * time.Second):
				t.Fatal("refresh did not reach the scan gate")
			}
			if !fresh0.Scan.Scanning || fresh0.Scan.Generation != initial.Generation {
				t.Fatalf("forced page published before gate release: %+v", fresh0.Scan)
			}
			if lateSearch == "during_scan" {
				releaseOld()
				select {
				case w := <-oldDone:
					check(decodeVaultBody(t, w), 100, "old")
				case <-time.After(2 * time.Second):
					t.Fatal("old request did not finish")
				}
				entry := s.vaultDecorator().body
				if entry == nil || entry.start != 100 || entry.gen != initial.Generation || len(entry.hits) == 0 || len(entry.hits[0].matches) == 0 || entry.hits[0].matches[0].Snippet != "BODYNEEDLE old-100" {
					t.Fatalf("old page did not overwrite the new page's cache: %+v", entry)
				}
			}
			// Both the first ordinary next-page request and an identical poll
			// must search while publication is blocked, even if the key matches.
			for range 2 {
				before := rgCalls(t, counts)
				fresh100 := get(page100)
				check(fresh100, 100, "new")
				if rgCalls(t, counts) != before+1 || !fresh100.Scan.Scanning || fresh100.Scan.Generation != initial.Generation {
					t.Fatalf("scanning page reused cache or published early: %+v", fresh100.Scan)
				}
			}
			resumeScan()
			published := waitVaultBodyScan(t, s)
			if published.Error != "" || published.Generation <= initial.Generation {
				t.Fatalf("refresh did not publish: %+v", published)
			}
			before := rgCalls(t, counts)
			fresh := get(page100)
			check(fresh, 100, "new")
			if row := fresh.Sessions[0]; row.NativeTitle != "完整原生标题 👩‍💻 已更新" || row.Title != row.NativeTitle {
				t.Fatalf("body refresh lost the newly published native title: %+v", row)
			}
			if rgCalls(t, counts) != before+1 {
				t.Fatal("published generation reused an old-generation cache")
			}
			if lateSearch == "after_publish" {
				// The new title and body are already published and cached. An
				// earlier request now replaces the single slot with its old body.
				releaseOld()
				select {
				case w := <-oldDone:
					check(decodeVaultBody(t, w), 100, "old")
				case <-time.After(2 * time.Second):
					t.Fatal("old request did not finish after publication")
				}
				fresh = get(page100)
				check(fresh, 100, "new")
				if fresh.Sessions[0].Title != "完整原生标题 👩‍💻 已更新" || rgCalls(t, counts) != before+2 {
					t.Fatalf("late old body replaced the published title/body: %+v", fresh)
				}
				before++
			}
			check(get(page100), 100, "new")
			if rgCalls(t, counts) != before+1 {
				t.Fatal("stable page did not reuse the refreshed cache")
			}
		})
	}
}

func TestVaultBodySearchCacheScanFailure(t *testing.T) {
	if isolate(t) {
		return
	}
	s, home := newVaultBodyCacheServer(t)
	root := sessionRoot(t, &env{home: home}, "body-failure")
	writeClaudeSession(t, home, root, "body-failure", "BODYNEEDLE old", "receipt")
	if err := s.sessions.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	rg, counts := countRG(t)
	s.RG = func() string { return rg }
	const target = "/api/sessions/vault?body=1&q=BODYNEEDLE"
	first := decodeVaultBody(t, vaultBodyRequest(s, target))
	if first.Total != 1 || first.Sessions[0].Matches[0].Snippet != "BODYNEEDLE old" {
		t.Fatalf("initial body: %+v", first)
	}
	writeClaudeSession(t, home, root, "body-failure", "BODYNEEDLE new", "receipt")
	// Failure to locate the private cache happens before publishVault.
	// Restore the environment before the next handler call.
	t.Run("fail_before_publish", func(t *testing.T) {
		t.Setenv("HOME", "")
		t.Setenv("XDG_CACHE_HOME", "")
		if err := s.sessions.Scan(context.Background()); err == nil {
			t.Fatal("scan without a cache location unexpectedly succeeded")
		}
	})
	_, failed := s.sessions.Snapshot()
	if failed.Scanning || failed.Error == "" || failed.Generation != first.Scan.Generation {
		t.Fatalf("expected a failed scan without publication: %+v", failed)
	}
	for range 2 {
		before := rgCalls(t, counts)
		got := decodeVaultBody(t, vaultBodyRequest(s, target))
		if got.Total != 1 || got.Sessions[0].Matches[0].Snippet != "BODYNEEDLE new" || rgCalls(t, counts) != before+1 || got.Scan.Error == "" || got.Scan.Scanning || got.Scan.Generation != first.Scan.Generation {
			t.Fatalf("failed scan reused the old body: %+v", got)
		}
	}
	if err := s.sessions.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	before := rgCalls(t, counts)
	decodeVaultBody(t, vaultBodyRequest(s, target))
	decodeVaultBody(t, vaultBodyRequest(s, target))
	if rgCalls(t, counts) != before+1 {
		t.Fatal("successful scan did not restore stable cache reuse")
	}
}

func TestVaultBodySearchCacheTimeFilter(t *testing.T) {
	if isolate(t) {
		return
	}
	s, home := newVaultBodyCacheServer(t)
	root := sessionRoot(t, &env{home: home}, "body-time-filter")
	oldPath := writeClaudeSession(t, home, root, "body-old", "shared BODYNEEDLE prompt", "old")
	writeClaudeSession(t, home, root, "body-new", "shared BODYNEEDLE prompt", "new")
	old := time.Now().Add(-8 * 24 * time.Hour)
	if err := os.Chtimes(oldPath, old, old); err != nil {
		t.Fatal(err)
	}
	if err := s.sessions.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	rg, counts := countRG(t)
	s.RG = func() string { return rg }
	week := decodeVaultBody(t, vaultBodyRequest(s, "/api/sessions/vault?body=1&q=BODYNEEDLE&older=7&limit=10"))
	if week.Total != 1 || len(week.Sessions) != 1 || week.Sessions[0].ID != "body-old" {
		t.Fatalf("week filter: %+v", week)
	}
	month := decodeVaultBody(t, vaultBodyRequest(s, "/api/sessions/vault?body=1&q=BODYNEEDLE&older=0&limit=10"))
	if month.Total != 2 || rgCalls(t, counts) != 2 {
		t.Fatalf("time filter reused the wrong body cache: total=%d calls=%d", month.Total, rgCalls(t, counts))
	}
	cached := decodeVaultBody(t, vaultBodyRequest(s, "/api/sessions/vault?body=1&q=BODYNEEDLE&older=0&limit=10"))
	if cached.Total != 2 || rgCalls(t, counts) != 2 {
		t.Fatalf("identical time filter did not reuse cache: total=%d calls=%d", cached.Total, rgCalls(t, counts))
	}
}

// original all-roots scan over nested roots, prefix siblings and a symlink
// alias, so the faster lookup is proven equivalent, not merely similar.
// TestVaultOwnerIndexMatchesScan compares the prefix-map owner with the
// original all-roots scan over nested roots, prefix siblings and a symlink
// alias, so the faster lookup is proven equivalent, not merely similar.
func TestVaultOwnerIndexMatchesScan(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	root := sessionRoot(t, e, "equiv")
	nested := filepath.Join(root, "worktree")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(filepath.Dir(root), "equiv-link")
	if err := os.Symlink(root, link); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(link) })
	parent, err := workspacetest.Create(e.s.WS, "parent", []workspace.Root{{Path: root, Name: "root", Kind: workspace.KindFolder}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.WS.Create("parent-shared", parent.ProjectID); err != nil {
		t.Fatal(err)
	}
	if _, err := workspacetest.Create(e.s.WS, "child", []workspace.Root{{Path: nested, Name: "nested", Kind: workspace.KindFolder}}); err != nil {
		t.Fatal(err)
	}
	if _, err := workspacetest.Create(e.s.WS, "linked", []workspace.Root{{Path: link, Name: "link", Kind: workspace.KindFolder}}); err != nil {
		t.Fatal(err)
	}
	list, err := e.s.WS.List()
	if err != nil {
		t.Fatal(err)
	}
	idx, err := e.s.newVaultIndex()
	if err != nil {
		t.Fatal(err)
	}
	scopes := vaultScopes(list)
	cwds := []string{
		root, root + "/src/deep/x", nested, nested + "/a/b",
		root + "-neighbor", link + "/src", filepath.Join(root, "worktree-other/x"),
		"", "/elsewhere",
	}
	want := map[string]struct{ id, context string }{}
	for _, cwd := range cwds {
		ws, ctx := vaultOwner(cwd, scopes)
		want[cwd] = struct{ id, context string }{ws.ID, ctx}
	}
	for _, cwd := range cwds {
		got, ctx := idx.owner(cwd)
		w := want[cwd]
		if got.ID != w.id || ctx != w.context {
			t.Fatalf("owner(%q) = (%q, %q), want (%q, %q)", cwd, got.ID, ctx, w.id, w.context)
		}
	}
}

// TestVaultDecorationScale quantifies the old all-roots scan against the
// prefix-map attribution on a large fixture. The 500-workspace / 5000-session
// shape runs only with LOOM_VAULT_PERF=1; the default shape is part of the
// normal suite. It mutates no process environment, so it runs in-process and
// its t.Logf numbers stay visible.
func TestVaultDecorationScale(t *testing.T) {
	large := os.Getenv("LOOM_VAULT_PERF") != ""
	wsCount, sessionsPerRoot := 20, 50
	if large {
		wsCount, sessionsPerRoot = 500, 5
	}
	base := t.TempDir()
	configPath := filepath.Join(base, "config", "workspaces.json")
	if err := os.MkdirAll(filepath.Dir(configPath), 0o700); err != nil {
		t.Fatal(err)
	}
	store := workspace.OpenAt(configPath)
	scopes := []workspace.Workspace{}
	roots := make([]string, 0, wsCount*2)
	projects := make([]map[string]any, 0, wsCount)
	workspaces := make([]map[string]any, 0, wsCount)
	for i := 0; i < wsCount; i++ {
		projectID := fmt.Sprintf("p%04d", i)
		wsID := fmt.Sprintf("w%04d", i)
		wsRoots := []workspace.Root{}
		rootViews := []map[string]any{}
		for j := 0; j < 2; j++ {
			dir := filepath.Join(base, "ws", wsID, fmt.Sprintf("r%d", j))
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			roots = append(roots, dir)
			wsRoots = append(wsRoots, workspace.Root{Path: dir, Name: filepath.Base(dir), Kind: workspace.KindFolder})
			rootViews = append(rootViews, map[string]any{"path": dir, "name": filepath.Base(dir), "kind": workspace.KindFolder})
		}
		projects = append(projects, map[string]any{"id": projectID, "name": wsID, "path": wsRoots[0].Path, "roots": rootViews})
		workspaces = append(workspaces, map[string]any{"id": wsID, "projectId": projectID, "name": "默认", "updated": time.Now().UTC()})
		scopes = append(scopes, workspace.Workspace{ID: wsID, ProjectID: projectID, Name: "默认", Roots: wsRoots})
	}
	doc := map[string]any{"version": 5, "projects": projects, "workspaces": workspaces}
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(configPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	srv := &Server{WS: store}
	totalSessions := wsCount * 2 * sessionsPerRoot
	list := make([]sessions.Session, 0, totalSessions)
	for i := 0; i < totalSessions; i++ {
		root := roots[i%len(roots)]
		list = append(list, sessions.Session{
			Engine: "claude", ID: fmt.Sprintf("sess-%06d", i),
			CWD: filepath.Join(root, fmt.Sprintf("depth/%d", i)), Title: "t",
		})
	}
	spelled := vaultScopes(scopes)
	idx, err := srv.vaultDecorator().index()
	if err != nil {
		t.Fatal(err)
	}
	for _, sess := range list {
		if owner, _ := idx.owner(sess.CWD); owner.ID == "" {
			t.Fatalf("unowned cwd: %s", sess.CWD)
		}
	}
	const rounds = 10
	oldStart := time.Now()
	for n := 0; n < rounds; n++ {
		for _, sess := range list {
			owner, _ := vaultOwner(sess.CWD, spelled)
			if owner.ID == "" {
				t.Fatalf("old scan unowned: %s", sess.CWD)
			}
		}
	}
	oldNS := time.Since(oldStart).Nanoseconds() / int64(rounds)
	newStart := time.Now()
	for n := 0; n < rounds; n++ {
		rows := srv.attributedVaultRows(idx, list, nil)
		if len(rows) != len(list) {
			t.Fatalf("rows = %d", len(rows))
		}
	}
	newNS := time.Since(newStart).Nanoseconds() / int64(rounds)
	rootChecks := wsCount * 2 // folder roots have one spelling each
	t.Logf("VAULT_PERF workspaces=%d roots=%d sessions=%d oldOwnerNS=%d newDecorateNS=%d speedup=%.1fx oldPrefixChecksPerRefresh=%d",
		wsCount, wsCount*2, totalSessions, oldNS, newNS, float64(oldNS)/float64(max(newNS, 1)), totalSessions*rootChecks)
	if newNS >= oldNS {
		t.Fatalf("new attribution %d ns is not faster than old scan %d ns", newNS, oldNS)
	}
}
