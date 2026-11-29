package server

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"loom/internal/workspace"
	"loom/internal/workspace/workspacetest"
)

// Construct real attribution while a fixture symlink is atomically replaced.
// roots and aliases must describe the same resolution. A mismatched index
// must not become permanently reusable once the filesystem stabilizes.
func TestReviewVaultAliasConstructionSnapshot(t *testing.T) {
	if isolate(t) {
		return
	}
	s, home := newVaultBodyCacheServer(t)
	a := sessionRoot(t, &env{home: home}, "construction-a")
	b := sessionRoot(t, &env{home: home}, "construction-b")
	alias := filepath.Join(home, "construction-alias")
	repoint := func(target string) error {
		next := alias + "-next"
		if err := os.Symlink(target, next); err != nil {
			return err
		}
		return os.Rename(next, alias)
	}
	if err := repoint(a); err != nil {
		t.Fatal(err)
	}
	ws, err := workspacetest.Create(s.WS, "alias", []workspace.Root{{Path: alias}})
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"construction-a-0", "construction-a-1"} {
		writeClaudeSession(t, home, a, id, "BODYNEEDLE "+id, "receipt")
	}
	writeClaudeSession(t, home, b, "construction-b-0", "BODYNEEDLE construction-b-0", "receipt")
	if err := s.sessions.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	rev := s.WS.Revision()
	rg, counts := countRG(t)
	s.RG = func() string { return rg }
	stop := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		for {
			for _, target := range []string{a, b} {
				select {
				case <-stop:
					done <- nil
					return
				default:
				}
				if err := repoint(target); err != nil {
					done <- err
					return
				}
			}
		}
	}()
	stopAndJoin := sync.OnceFunc(func() {
		close(stop)
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	t.Cleanup(stopAndJoin)
	var snapshot *vaultIndex
	attempt := 0
	for ; attempt < 512; attempt++ {
		idx, err := s.vaultDecorator().index()
		if err != nil {
			t.Fatal(err)
		}
		snapshot = idx
		resolved, ok := idx.aliases[alias]
		if !ok {
			t.Fatal("fixture symlink is missing from attribution aliases")
		}
		owner, _ := idx.owner(resolved)
		if owner.ID != ws.ID {
			break
		}
	}
	stopAndJoin()
	if attempt == 512 {
		t.Log("512 attribution observations kept roots and aliases consistent")
	}
	// Exercise the handler and cache even when construction stayed consistent.
	// Reuse the last observed index after fixing the alias at its recorded target.
	resolved := snapshot.aliases[alias]
	if err := repoint(resolved); err != nil {
		t.Fatal(err)
	}
	stable, err := s.vaultDecorator().index()
	if err != nil {
		t.Fatal(err)
	}
	if stable != snapshot {
		t.Fatal("fixture did not retain the constructed index after stabilization")
	}
	if s.WS.Revision() != rev {
		t.Fatal("symlink fixture changed Store revision")
	}
	query := "/api/sessions/vault?body=1&q=BODYNEEDLE&ws=" + ws.ID
	first := decodeVaultBody(t, vaultBodyRequest(s, query))
	second := decodeVaultBody(t, vaultBodyRequest(s, query))
	want := 1
	if resolved == a {
		want = 2
	}
	valid := func(view vaultBodyResponse) bool {
		if view.Total != want || len(view.Sessions) != want || view.Scan.Scanning || view.Scan.Error != "" {
			return false
		}
		for _, row := range view.Sessions {
			if row.Engine != "claude" || row.ID == "" || row.CWD != resolved || row.WS != ws.ID || row.Source == "" || len(row.Matches) != 1 || row.Matches[0].Snippet != "BODYNEEDLE "+row.ID {
				return false
			}
		}
		return true
	}
	if !valid(first) || !valid(second) {
		var ids []string
		for _, row := range second.Sessions {
			ids = append(ids, row.ID)
		}
		t.Fatalf("mixed alias snapshot persisted: attempt=%d stableTarget=%s wantTotal=%d firstTotal=%d cachedTotal=%d cachedIDs=%v rgCalls=%d StoreRevision=%d", attempt, filepath.Base(resolved), want, first.Total, second.Total, ids, rgCalls(t, counts), rev)
	}
	if got := rgCalls(t, counts); got != 1 {
		t.Fatalf("stable alias body cache was not reused: rgCalls=%d", got)
	}
}

// A project's multiple workspaces share the same saved roots. Construction
// must preserve the first workspace's ownership and one alias snapshot across
// all occurrences of a saved root, even during an atomic symlink repoint.
func TestReviewVaultAliasConstructionSharedRoot(t *testing.T) {
	if isolate(t) {
		return
	}
	s, home := newVaultBodyCacheServer(t)
	a := sessionRoot(t, &env{home: home}, "shared-a")
	b := sessionRoot(t, &env{home: home}, "shared-b")
	alias := filepath.Join(home, "shared-alias")
	repoint := func(target string) error {
		next := alias + "-next"
		if err := os.Symlink(target, next); err != nil {
			return err
		}
		return os.Rename(next, alias)
	}
	if err := repoint(a); err != nil {
		t.Fatal(err)
	}
	first, err := workspacetest.Create(s.WS, "first", []workspace.Root{{Path: alias}})
	if err != nil {
		t.Fatal(err)
	}
	second, err := s.WS.Create("second", first.ProjectID)
	if err != nil {
		t.Fatal(err)
	}
	list, err := s.WS.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 || list[0].ID != first.ID || list[1].ID != second.ID || len(second.Roots) != 1 || second.Roots[0].Path != alias {
		t.Fatalf("fixture did not create two ordered workspaces sharing one root: %+v", list)
	}
	for _, id := range []string{"shared-a-0", "shared-a-1"} {
		writeClaudeSession(t, home, a, id, "BODYNEEDLE "+id, "receipt")
	}
	writeClaudeSession(t, home, b, "shared-b-0", "BODYNEEDLE shared-b-0", "receipt")
	if err := s.sessions.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	_, initial := s.sessions.Snapshot()
	rev := s.WS.Revision()
	rg, counts := countRG(t)
	s.RG = func() string { return rg }
	stop := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		for {
			for _, target := range []string{a, b} {
				select {
				case <-stop:
					done <- nil
					return
				default:
				}
				if err := repoint(target); err != nil {
					done <- err
					return
				}
			}
		}
	}()
	stopAndJoin := sync.OnceFunc(func() {
		close(stop)
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	t.Cleanup(stopAndJoin)
	var snapshot *vaultIndex
	attempt := 0
	for ; attempt < 512; attempt++ {
		idx, err := s.vaultDecorator().index()
		if err != nil {
			t.Fatal(err)
		}
		snapshot = idx
		resolved, ok := idx.aliases[alias]
		if !ok || (resolved != a && resolved != b) {
			t.Fatalf("unexpected alias observation: %q", resolved)
		}
		other := a
		if resolved == a {
			other = b
		}
		owner, _ := idx.owner(resolved)
		outsideOwner, _ := idx.owner(other)
		if owner.ID != first.ID || outsideOwner.ID != "" {
			break
		}
	}
	stopAndJoin()
	resolved := snapshot.aliases[alias]
	if err := repoint(resolved); err != nil {
		t.Fatal(err)
	}
	stable, err := s.vaultDecorator().index()
	if err != nil {
		t.Fatal(err)
	}
	if stable != snapshot || s.WS.Revision() != rev || stable.aliasesChanged() {
		t.Fatal("fixture did not retain the observed index after stabilization without a Store revision change")
	}
	other := a
	wantFirst := 1
	if resolved == a {
		other = b
		wantFirst = 2
	}
	// The old scan is the ownership oracle after the symlink has stabilized.
	scopes := vaultScopes(list)
	owner, _ := vaultOwner(resolved, scopes)
	outsideOwner, _ := vaultOwner(other, scopes)
	if owner.ID != first.ID || outsideOwner.ID != "" {
		t.Fatalf("stable ownership oracle: owner=%s outsideOwner=%s", owner.ID, outsideOwner.ID)
	}
	firstView := decodeVaultBody(t, vaultBodyRequest(s, "/api/sessions/vault?body=1&q=BODYNEEDLE&ws="+first.ID))
	if firstView.Total != wantFirst || len(firstView.Sessions) != wantFirst {
		t.Fatalf("first workspace lost priority: total=%d rows=%+v", firstView.Total, firstView.Sessions)
	}
	for _, row := range firstView.Sessions {
		if row.Engine != "claude" || row.ID == "" || row.WS != first.ID || row.CWD != resolved || row.Context != "root:"+alias || row.Source == "" || len(row.Matches) != 1 || row.Matches[0].Snippet != "BODYNEEDLE "+row.ID {
			t.Fatalf("first workspace identity/body/context escaped its shared root: %+v", row)
		}
	}
	query := "/api/sessions/vault?body=1&q=BODYNEEDLE&ws=" + second.ID
	fresh := decodeVaultBody(t, vaultBodyRequest(s, query))
	d := s.vaultDecorator()
	d.mu.Lock()
	emptyCache := d.body
	d.mu.Unlock()
	cached := decodeVaultBody(t, vaultBodyRequest(s, query))
	for _, view := range []vaultBodyResponse{firstView, fresh, cached} {
		if view.Scan.Scanning || view.Scan.Error != "" || view.Scan.Generation != initial.Generation {
			t.Fatalf("shared-root handler did not retain a stable scan: %+v", view.Scan)
		}
	}
	if fresh.Total != 0 || cached.Total != 0 || len(fresh.Sessions) != 0 || len(cached.Sessions) != 0 {
		var ids, cwds, bodies []string
		for _, row := range cached.Sessions {
			ids = append(ids, row.Engine+":"+row.ID)
			cwds = append(cwds, row.CWD)
			for _, match := range row.Matches {
				bodies = append(bodies, match.Snippet)
			}
		}
		t.Fatalf("shared-root alias snapshot persisted: attempt=%d stableTarget=%s firstTotal=%d wantSecondTotal=0 freshSecondTotal=%d cachedSecondTotal=%d cachedIDs=%v cachedCWDs=%v bodies=%v rgCalls=%d StoreRevision=%d scan=%+v", attempt, filepath.Base(resolved), firstView.Total, fresh.Total, cached.Total, ids, cwds, bodies, rgCalls(t, counts), rev, cached.Scan)
	}
	// The second workspace has no candidates, so Search returns before rg.
	// Check the cache object as well: repeated empty searches also skip rg.
	if got := rgCalls(t, counts); got != 1 {
		t.Fatalf("only the non-empty first workspace should run rg: rgCalls=%d", got)
	}
	d.mu.Lock()
	reused := emptyCache != nil && d.body == emptyCache
	d.mu.Unlock()
	if !reused {
		t.Fatal("the second workspace did not reuse its cached empty result")
	}
	t.Logf("shared-root construction consistent for %d observations; first total=%d, second total=0; stable cache reused", attempt, firstView.Total)
}
