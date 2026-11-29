package server

import (
	"context"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"loom/internal/workspace"
	"loom/internal/workspace/workspacetest"
)

// Review-only fixture: the old page finishes after a successful publish and
// after a stable new page has populated the cache. It must cause a miss on
// the next ordinary request, never make the old snippet reusable.
func TestReviewVaultBodyCacheLateWriteAfterPublish(t *testing.T) {
	if isolate(t) {
		return
	}
	s, home := newVaultBodyCacheServer(t)
	root := sessionRoot(t, &env{home: home}, "review-late-publish")
	writeBody := func(i int, version string) {
		t.Helper()
		path := writeClaudeSession(t, home, root, fmt.Sprintf("body-%03d", i), fmt.Sprintf("BODYNEEDLE %s-%03d", version, i), "receipt")
		stamp := time.Unix(0, 0)
		if err := os.Chtimes(path, stamp, stamp); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 102 {
		writeBody(i, "old")
	}
	if err := s.sessions.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	_, initial := s.sessions.Snapshot()
	rg, counts := countRG(t)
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
	releaseOld := sync.OnceFunc(func() {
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
	var lookups atomic.Int32
	s.RG = func() string {
		if lookups.Add(1) == 2 {
			return heldRG
		}
		return rg
	}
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
			t.Fatalf("page %d wanted %s: %+v", offset, version, row)
		}
	}
	oldDone := make(chan *httptest.ResponseRecorder, 1)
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
			t.Error("old handler did not exit")
		}
	})
	for deadline := time.Now().Add(2 * time.Second); ; time.Sleep(time.Millisecond) {
		if _, err := os.Stat(ready); err == nil {
			break
		} else if !os.IsNotExist(err) {
			t.Fatal(err)
		}
		if time.Now().After(deadline) {
			t.Fatal("old rg did not capture its output")
		}
	}
	writeBody(0, "new")
	writeBody(100, "new")
	check(get(page0+"&refresh=1"), 0, "new")
	published := waitVaultBodyScan(t, s)
	if published.Error != "" || published.Generation <= initial.Generation {
		t.Fatalf("force did not publish successfully: %+v", published)
	}
	check(get(page100), 100, "new")
	before := rgCalls(t, counts)
	check(get(page100), 100, "new")
	if rgCalls(t, counts) != before {
		t.Fatal("stable new result was not cached before the old request completed")
	}
	releaseOld()
	select {
	case w := <-oldDone:
		check(decodeVaultBody(t, w), 100, "old")
	case <-time.After(2 * time.Second):
		t.Fatal("old request did not finish")
	}
	d := s.vaultDecorator()
	d.mu.Lock()
	entry := d.body
	d.mu.Unlock()
	if entry == nil || entry.gen != initial.Generation || entry.hits[0].matches[0].Snippet != "BODYNEEDLE old-100" {
		t.Fatalf("old search did not replace the cache as scheduled: %+v", entry)
	}
	fresh := get(page100)
	check(fresh, 100, "new")
	if fresh.Scan.Scanning || fresh.Scan.Error != "" || fresh.Scan.Generation != published.Generation || rgCalls(t, counts) != before+1 {
		t.Fatalf("stable request reused the late old-generation write: %+v", fresh.Scan)
	}
	check(get(page100), 100, "new")
	if rgCalls(t, counts) != before+1 {
		t.Fatal("repaired stable cache did not become reusable")
	}
}

// Review-only fixture: pause an old page after attribution, move a nested
// session to a new workspace, fill the new page, then let the old request
// finish. A stable request must preserve the new workspace scope.
func TestReviewVaultBodyCacheConcurrentScopeChange(t *testing.T) {
	if isolate(t) {
		return
	}
	s, home := newVaultBodyCacheServer(t)
	root := sessionRoot(t, &env{home: home}, "review-scope")
	nested := sessionRoot(t, &env{home: home}, "review-scope/nested")
	parent, err := workspacetest.Create(s.WS, "parent", []workspace.Root{{Path: root}})
	if err != nil {
		t.Fatal(err)
	}
	for i, cwd := range []string{root, nested} {
		path := writeClaudeSession(t, home, cwd, fmt.Sprintf("body-%03d", i), fmt.Sprintf("BODYNEEDLE scope-%03d", i), "receipt")
		stamp := time.Unix(0, 0)
		if err := os.Chtimes(path, stamp, stamp); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.sessions.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	_, initial := s.sessions.Snapshot()
	rg, counts := countRG(t)
	entered, release := make(chan struct{}), make(chan struct{})
	resume := sync.OnceFunc(func() { close(release) })
	var lookups atomic.Int32
	s.RG = func() string {
		if lookups.Add(1) == 1 {
			close(entered)
			<-release
		}
		return rg
	}
	page0 := "/api/sessions/vault?body=1&q=BODYNEEDLE&limit=1&ws=" + parent.ID
	page1 := page0 + "&offset=1"
	get := func(target string) vaultBodyResponse {
		t.Helper()
		return decodeVaultBody(t, vaultBodyRequest(s, target))
	}
	done := make(chan *httptest.ResponseRecorder, 1)
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		done <- vaultBodyRequest(s, page1)
	}()
	t.Cleanup(func() {
		resume()
		select {
		case <-finished:
		case <-time.After(3 * time.Second):
			t.Error("old scoped handler did not exit")
		}
	})
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("old request did not reach the post-attribution boundary")
	}
	child, err := workspacetest.Create(s.WS, "child", []workspace.Root{{Path: nested}})
	if err != nil {
		t.Fatal(err)
	}
	fresh0 := get(page0)
	if fresh0.Total != 1 || len(fresh0.Sessions) != 1 || fresh0.Sessions[0].ID != "body-000" {
		t.Fatalf("new parent scope was not applied: %+v", fresh0)
	}
	resume()
	select {
	case w := <-done:
		old := decodeVaultBody(t, w)
		if old.Total != 2 || len(old.Sessions) != 1 || old.Sessions[0].ID != "body-001" {
			t.Fatalf("old request did not retain its old attribution: %+v", old)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("old request did not finish")
	}
	before := rgCalls(t, counts)
	got := get(page1)
	if got.Scan.Scanning || got.Scan.Error != "" || got.Scan.Generation != initial.Generation {
		t.Fatalf("scope experiment was not stable: %+v", got.Scan)
	}
	if got.Total != 1 || len(got.Sessions) != 0 || got.NextOffset != 0 {
		t.Fatalf("stable parent page reused old attribution: total=%d offset=%d sessions=%+v rgCallsBefore=%d rgCallsAfter=%d", got.Total, got.Offset, got.Sessions, before, rgCalls(t, counts))
	}
	if rgCalls(t, counts) != before+1 {
		t.Fatal("scope change did not rerun the body search")
	}
	if cached := get(page1); cached.Total != 1 || len(cached.Sessions) != 0 || rgCalls(t, counts) != before+1 {
		t.Fatalf("stable empty page did not reuse the new scope: %+v", cached)
	}
	for _, scope := range []struct {
		ws, id, snippet string
	}{
		{parent.ID, "body-000", "BODYNEEDLE scope-000"},
		{child.ID, "body-001", "BODYNEEDLE scope-001"},
	} {
		view := get("/api/sessions/vault?body=1&q=BODYNEEDLE&limit=1&ws=" + scope.ws)
		if view.Total != 1 || len(view.Sessions) != 1 {
			t.Fatalf("workspace %s page: %+v", scope.ws, view)
		}
		row := view.Sessions[0]
		if row.Engine != "claude" || row.ID != scope.id || row.WS != scope.ws || row.Source == "" || len(row.Matches) != 1 || row.Matches[0].Snippet != scope.snippet {
			t.Fatalf("identity/body escaped workspace %s: %+v", scope.ws, row)
		}
	}
}

// Different host servers can share native IDs, generations and query keys.
// Their workspace attribution and body caches must remain server-owned.
func TestReviewVaultBodyCacheHostIsolation(t *testing.T) {
	if isolate(t) {
		return
	}
	type host struct {
		s                   *Server
		ws, snippet, counts string
	}
	var hosts []host
	for i := range 2 {
		s, home := newVaultBodyCacheServer(t)
		root := sessionRoot(t, &env{home: home}, "host-scope")
		ws, err := workspacetest.Create(s.WS, "host", []workspace.Root{{Path: root}})
		if err != nil {
			t.Fatal(err)
		}
		snippet := fmt.Sprintf("BODYNEEDLE host-%d", i)
		writeClaudeSession(t, home, root, "shared-native-id", snippet, "receipt")
		if err := s.sessions.Scan(context.Background()); err != nil {
			t.Fatal(err)
		}
		rg, counts := countRG(t)
		s.RG = func() string { return rg }
		hosts = append(hosts, host{s: s, ws: ws.ID, snippet: snippet, counts: counts})
	}
	const query = "/api/sessions/vault?body=1&q=BODYNEEDLE&engine=claude"
	for range 2 {
		for _, host := range hosts {
			view := decodeVaultBody(t, vaultBodyRequest(host.s, query))
			if view.Total != 1 || len(view.Sessions) != 1 || view.Scan.Scanning || view.Scan.Error != "" {
				t.Fatalf("host %s page: %+v", host.ws, view)
			}
			row := view.Sessions[0]
			if row.Engine != "claude" || row.ID != "shared-native-id" || row.WS != host.ws || row.Source == "" || len(row.Matches) != 1 || row.Matches[0].Snippet != host.snippet {
				t.Fatalf("host %s reused another host's identity/body: %+v", host.ws, row)
			}
			if rgCalls(t, host.counts) != 1 {
				t.Fatal("stable host cache was not reused")
			}
		}
	}
}

// Alias changes rebuild attribution without changing the Store revision.
// A late body search must retain the exact attribution it searched against.
func TestReviewVaultBodyCacheConcurrentAliasChange(t *testing.T) {
	if isolate(t) {
		return
	}
	s, home := newVaultBodyCacheServer(t)
	rootA := sessionRoot(t, &env{home: home}, "alias-a")
	rootB := sessionRoot(t, &env{home: home}, "alias-b")
	alias := filepath.Join(home, "alias")
	if err := os.Symlink(rootA, alias); err != nil {
		t.Fatal(err)
	}
	ws, err := workspacetest.Create(s.WS, "alias", []workspace.Root{{Path: alias}})
	if err != nil {
		t.Fatal(err)
	}
	for i, root := range []string{rootA, rootB} {
		writeClaudeSession(t, home, root, fmt.Sprintf("alias-%d", i), fmt.Sprintf("BODYNEEDLE alias-%d", i), "receipt")
	}
	if err := s.sessions.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	revision := s.WS.Revision()
	rg, counts := countRG(t)
	entered, release := make(chan struct{}), make(chan struct{})
	resume := sync.OnceFunc(func() { close(release) })
	var lookups atomic.Int32
	s.RG = func() string {
		if lookups.Add(1) == 1 {
			close(entered)
			<-release
		}
		return rg
	}
	query := "/api/sessions/vault?body=1&q=BODYNEEDLE&ws=" + ws.ID
	get := func(target string) vaultBodyResponse {
		t.Helper()
		return decodeVaultBody(t, vaultBodyRequest(s, target))
	}
	check := func(view vaultBodyResponse, id string) {
		t.Helper()
		if view.Total != 1 || len(view.Sessions) != 1 || view.Scan.Scanning || view.Scan.Error != "" {
			t.Fatalf("alias scope page: %+v", view)
		}
		row := view.Sessions[0]
		if row.Engine != "claude" || row.ID != id || row.WS != ws.ID || row.Source == "" || len(row.Matches) != 1 || row.Matches[0].Snippet != "BODYNEEDLE "+id {
			t.Fatalf("alias scope returned the wrong identity/body: %+v", row)
		}
	}
	done := make(chan *httptest.ResponseRecorder, 1)
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		done <- vaultBodyRequest(s, query+"&limit=1")
	}()
	t.Cleanup(func() {
		resume()
		select {
		case <-finished:
		case <-time.After(3 * time.Second):
			t.Error("old alias handler did not exit")
		}
	})
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("old alias request did not reach the post-attribution boundary")
	}
	if err := os.Remove(alias); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(rootB, alias); err != nil {
		t.Fatal(err)
	}
	check(get(query+"&limit=2"), "alias-1")
	resume()
	select {
	case old := <-done:
		check(decodeVaultBody(t, old), "alias-0")
	case <-time.After(2 * time.Second):
		t.Fatal("old alias request did not finish")
	}
	if s.WS.Revision() != revision {
		t.Fatal("alias fixture changed the Store revision")
	}
	before := rgCalls(t, counts)
	check(get(query+"&limit=1"), "alias-1")
	if rgCalls(t, counts) != before+1 {
		t.Fatal("new attribution reused a late search from the old alias")
	}
	check(get(query+"&limit=1"), "alias-1")
	if rgCalls(t, counts) != before+1 {
		t.Fatal("stable alias cache was not reused")
	}
}
