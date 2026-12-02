package quickcommands

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"loom/internal/statefile"
)

func testShellItem(name, cmd string) Item {
	return Item{
		Name:        name,
		Kind:        KindShell,
		Command:     cmd,
		AppendEnter: true,
		CWD:         CWD{Kind: CWDProject},
		Target:      TargetCurrent,
	}
}

func TestStoreCacheAbsentAndRegularHits(t *testing.T) {
	path := filepath.Join(t.TempDir(), FileName)
	s := OpenAt(path)

	// Absent file populates cache with !exists and returns non-nil empty slices.
	g, p, err := s.List("proj-a")
	if err != nil {
		t.Fatal(err)
	}
	if g == nil || len(g) != 0 || p == nil || len(p) != 0 {
		t.Fatalf("absent List = %#v / %#v", g, p)
	}
	if !s.cache.valid || s.cache.stamp.exists {
		t.Fatalf("expected valid absent cache, got %+v", s.cache)
	}
	absentStamp := s.cache.stamp
	absentGen := s.cache.textGen

	// Subsequent reads hit the absent cache preserving stamp and generation.
	if _, _, err := s.All(); err != nil {
		t.Fatal(err)
	}
	if !s.cache.valid || s.cache.stamp != absentStamp || s.cache.textGen != absentGen {
		t.Fatalf("absent cache did not stay intact: %+v", s.cache)
	}

	// Create invalidates cache; next read populates regular v3 file cache.
	createdG, err := s.Create("", testShellItem("g1", "echo g1"))
	if err != nil {
		t.Fatal(err)
	}
	if s.cache.valid {
		t.Fatal("Create must invalidate cache")
	}
	createdP, err := s.Create("proj-a", testShellItem("p1", "echo p1"))
	if err != nil {
		t.Fatal(err)
	}
	if s.cache.valid {
		t.Fatal("project Create must invalidate cache")
	}

	g, p, err = s.List("proj-a")
	if err != nil || len(g) != 1 || len(p) != 1 {
		t.Fatalf("List after Create = %+v / %+v / %v", g, p, err)
	}
	if !s.cache.valid || !s.cache.stamp.exists || !s.cache.stamp.mode.IsRegular() {
		t.Fatalf("expected regular cached entry, got %+v", s.cache)
	}
	stamp1 := s.cache.stamp
	cachedGlobalPtr := &s.cache.file.Global[0]

	// List, Get, and All hit the cache without re-parsing (same backing slice).
	g2, p2, err := s.List("proj-a")
	if err != nil || len(g2) != 1 || len(p2) != 1 {
		t.Fatalf("cached List = %+v / %+v / %v", g2, p2, err)
	}
	gotItem, gotProj, err := s.Get(createdP.ID)
	if err != nil || gotProj != "proj-a" || gotItem.Name != "p1" {
		t.Fatalf("cached Get = %+v %q %v", gotItem, gotProj, err)
	}
	allG, allP, err := s.All()
	if err != nil || len(allG) != 1 || len(allP["proj-a"]) != 1 || allG[0].ID != createdG.ID {
		t.Fatalf("cached All = %+v %+v %v", allG, allP, err)
	}
	if s.cache.stamp != stamp1 || &s.cache.file.Global[0] != cachedGlobalPtr {
		t.Fatal("expected List/Get/All to hit cache without reparsing")
	}

	// Mutating slices returned by List/All must not corrupt cached data.
	g2[0].Name = "tampered-global"
	p2[0].Name = "tampered-project"
	allG[0].Name = "tampered-all-global"
	allP["proj-a"][0].Name = "tampered-all-project"
	g3, p3, err := s.List("proj-a")
	if err != nil || g3[0].Name != "g1" || p3[0].Name != "p1" {
		t.Fatalf("caller slice mutation leaked into cache: %+v / %+v", g3, p3)
	}
}

func TestStoreCacheWriteInvalidationAndMutationFailureIsolation(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, FileName)
	s := OpenAt(path)

	g1, err := s.Create("", testShellItem("g1", "echo 1"))
	if err != nil {
		t.Fatal(err)
	}
	g2, err := s.Create("", testShellItem("g2", "echo 2"))
	if err != nil {
		t.Fatal(err)
	}
	p1, err := s.Create("proj-1", testShellItem("p1", "echo p1"))
	if err != nil {
		t.Fatal(err)
	}

	primeCache := func() fileStatStamp {
		t.Helper()
		if _, _, err := s.List("proj-1"); err != nil {
			t.Fatal(err)
		}
		if !s.cache.valid {
			t.Fatal("cache should be valid after List")
		}
		return s.cache.stamp
	}

	// Failed validation mutations must not corrupt the cached slices/map.
	_ = primeCache()
	if _, err := s.Update("0000000000000000", "", testShellItem("x", "x")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Update missing err = %v, want ErrNotFound", err)
	}
	if _, err := s.Delete("0000000000000000"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Delete missing err = %v, want ErrNotFound", err)
	}
	if _, err := s.Restore("", 0, g1); !errors.Is(err, ErrConflict) {
		t.Fatalf("Restore duplicate err = %v, want ErrConflict", err)
	}
	if _, err := s.Restore("", 0, Item{ID: "bad-id"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("Restore invalid id err = %v, want ErrInvalid", err)
	}
	if err := s.Reorder("", []string{g1.ID}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("Reorder bad len err = %v, want ErrInvalid", err)
	}
	if err := s.Reorder("", []string{g1.ID, g1.ID}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("Reorder dup err = %v, want ErrInvalid", err)
	}
	g, p, err := s.List("proj-1")
	if err != nil || len(g) != 2 || g[0].ID != g1.ID || g[1].ID != g2.ID || len(p) != 1 || p[0].ID != p1.ID {
		t.Fatalf("failed validation mutated cached state: g=%+v p=%+v err=%v", g, p, err)
	}

	// Failed write (read-only dir, non-root) must invalidate cache and never corrupt state.
	if os.Geteuid() != 0 {
		_ = primeCache()
		if err := os.Chmod(dir, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

		if _, err := s.Create("", testShellItem("fail", "false")); err == nil {
			t.Fatal("Create in read-only dir should fail")
		}
		if s.cache.valid {
			t.Fatal("failed Create write must leave cache invalidated")
		}
		_ = primeCache()
		if _, err := s.Update(g1.ID, "", testShellItem("g1-mut", "false")); err == nil {
			t.Fatal("Update in read-only dir should fail")
		}
		if s.cache.valid {
			t.Fatal("failed Update write must leave cache invalidated")
		}
		_ = primeCache()
		if _, err := s.Delete(g1.ID); err == nil {
			t.Fatal("Delete in read-only dir should fail")
		}
		_ = primeCache()
		if err := s.Reorder("", []string{g2.ID, g1.ID}); err == nil {
			t.Fatal("Reorder in read-only dir should fail")
		}
		_ = primeCache()
		if err := s.Import([]Imported{{ProjectID: "", Item: testShellItem("g1", "replaced")}}); err == nil {
			t.Fatal("Import in read-only dir should fail")
		}
		if err := os.Chmod(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		// Disk and subsequent read must still have untouched original items.
		g, p, err = s.List("proj-1")
		if err != nil || len(g) != 2 || g[0].Name != "g1" || g[1].Name != "g2" || len(p) != 1 || p[0].Name != "p1" {
			t.Fatalf("failed writes corrupted state: g=%+v p=%+v err=%v", g, p, err)
		}
	}

	// Successful mutations each clear s.cache.valid; next read repopulates with new stamp.
	s0 := primeCache()
	if _, err := s.Update(g1.ID, "", testShellItem("g1-updated", "echo 1b")); err != nil {
		t.Fatal(err)
	}
	if s.cache.valid {
		t.Fatal("Update must clear s.cache.valid")
	}
	s1 := primeCache()
	if s1 == s0 {
		t.Fatal("Update should produce a new file stamp")
	}

	if err := s.Reorder("", []string{g2.ID, g1.ID}); err != nil {
		t.Fatal(err)
	}
	if s.cache.valid {
		t.Fatal("Reorder must clear s.cache.valid")
	}
	_ = primeCache()

	deleted, err := s.Delete(p1.ID)
	if err != nil {
		t.Fatal(err)
	}
	if s.cache.valid {
		t.Fatal("Delete must clear s.cache.valid")
	}
	_ = primeCache()

	if _, err := s.Restore("proj-1", 0, deleted); err != nil {
		t.Fatal(err)
	}
	if s.cache.valid {
		t.Fatal("Restore must clear s.cache.valid")
	}
	_ = primeCache()

	if err := s.Import([]Imported{{ProjectID: "proj-2", Item: testShellItem("imp", "echo imp")}}); err != nil {
		t.Fatal(err)
	}
	if s.cache.valid {
		t.Fatal("Import must clear s.cache.valid")
	}
	_, p2, err := s.List("proj-2")
	if err != nil || len(p2) != 1 || p2[0].Name != "imp" {
		t.Fatalf("List after Import = %+v %v", p2, err)
	}
}

func TestStoreCacheTextRewrittenAndTextLockInvalidation(t *testing.T) {
	path := filepath.Join(t.TempDir(), FileName)
	s := OpenAt(path)
	if _, err := s.Create("", testShellItem("a", "echo a")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.List(""); err != nil {
		t.Fatal(err)
	}
	if !s.cache.valid {
		t.Fatal("expected valid cache")
	}
	gen0 := s.cache.textGen
	ptr0 := &s.cache.file.Global[0]

	// statefile.TextRewritten() forces reload even with unchanged file size/mtime.
	statefile.TextRewritten()
	if _, _, err := s.List(""); err != nil {
		t.Fatal(err)
	}
	if !s.cache.valid || s.cache.textGen <= gen0 || &s.cache.file.Global[0] == ptr0 {
		t.Fatalf("TextRewritten did not invalidate cache: gen %d->%d", gen0, s.cache.textGen)
	}

	gen1 := s.cache.textGen
	ptr1 := &s.cache.file.Global[0]
	// stateKind.WithTextLock bumps generation via registered LockText hook.
	if err := stateKind.WithTextLock(path, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.List(""); err != nil {
		t.Fatal(err)
	}
	if !s.cache.valid || s.cache.textGen <= gen1 || &s.cache.file.Global[0] == ptr1 {
		t.Fatalf("WithTextLock did not invalidate cache: gen %d->%d", gen1, s.cache.textGen)
	}
}

func TestStoreCacheChmodInvalidation(t *testing.T) {
	path := filepath.Join(t.TempDir(), FileName)
	s := OpenAt(path)
	if _, err := s.Create("", testShellItem("a", "echo a")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.List(""); err != nil {
		t.Fatal(err)
	}
	stamp0 := s.cache.stamp
	ptr0 := &s.cache.file.Global[0]

	if err := os.Chmod(path, 0o640); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.List(""); err != nil {
		t.Fatal(err)
	}
	if !s.cache.valid || s.cache.stamp == stamp0 || &s.cache.file.Global[0] == ptr0 {
		t.Fatalf("chmod 0640 should refresh cached stamp: %+v vs %+v", s.cache.stamp, stamp0)
	}

	if os.Geteuid() != 0 {
		if err := os.Chmod(path, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(path, 0o600) })
		if _, _, err := s.List(""); err == nil {
			t.Fatal("List on mode 0000 file should fail")
		}
		if s.cache.valid {
			t.Fatal("failed read on mode 0000 file must clear cache")
		}
	}
}

func TestStoreCacheReadOnlyUpgradeQuarantineAndNonRegular(t *testing.T) {
	// 1. Newer v4 file (read-only) must never populate cache and sets ReadOnly().
	v4Path := filepath.Join(t.TempDir(), FileName)
	if err := os.WriteFile(v4Path, []byte(`{"version":4,"global":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	sV4 := OpenAt(v4Path)
	if _, _, err := sV4.List(""); err != nil {
		t.Fatal(err)
	}
	if sV4.ReadOnly() == nil {
		t.Fatal("v4 file should mark store read-only")
	}
	if sV4.cache.valid {
		t.Fatal("v4 read-only file must not populate cache")
	}

	// 2. v1 file in 0500 dir (backup fails -> ReadOnly()) must not populate cache.
	if os.Geteuid() != 0 {
		roDir := t.TempDir()
		v1RO := filepath.Join(roDir, FileName)
		if err := os.WriteFile(v1RO, []byte(`{"version":1,"global":[{"id":"0123456789abcdef","name":"old","kind":"shell","command":"ls","cwd":{"kind":"project"},"target":"current"}]}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(roDir, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(roDir, 0o700) })
		sV1RO := OpenAt(v1RO)
		g, _, err := sV1RO.List("")
		if err != nil || len(g) != 1 {
			t.Fatalf("v1 in 0500 dir List = %+v %v", g, err)
		}
		if sV1RO.ReadOnly() == nil {
			t.Fatal("v1 in 0500 dir should set ReadOnly()")
		}
		if sV1RO.cache.valid {
			t.Fatal("v1 read-only file must not populate cache")
		}
	}

	// 3. v1 file that upgrades to v3 on first read must NOT cache the pre-upgrade stamp.
	v1Path := filepath.Join(t.TempDir(), FileName)
	if err := os.WriteFile(v1Path, []byte(`{"version":1,"global":[{"id":"0123456789abcdef","name":"old","kind":"shell","command":"ls","cwd":{"kind":"project"},"target":"current"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	sV1 := OpenAt(v1Path)
	if _, _, err := sV1.List(""); err != nil {
		t.Fatal(err)
	}
	if sV1.cache.valid {
		t.Fatal("upgraded v1->v3 read (doc.From != Version) must not populate cache")
	}
	// Second read sees upgraded v3 file and caches it cleanly.
	if _, _, err := sV1.List(""); err != nil {
		t.Fatal(err)
	}
	if !sV1.cache.valid {
		t.Fatal("subsequent read of upgraded v3 file should populate cache")
	}

	// 4. Quarantined invalid JSON (both syntax error in Load and unmarshal error in Reject) never populates cache.
	badPath := filepath.Join(t.TempDir(), FileName)
	if err := os.WriteFile(badPath, []byte(`{"version":3,"global":"not-an-array"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	sBad := OpenAt(badPath)
	if g, _, err := sBad.List(""); err != nil || len(g) != 0 {
		t.Fatalf("quarantined invalid schema List = %+v %v", g, err)
	}
	if sBad.cache.valid {
		t.Fatal("quarantined invalid schema JSON must not populate cache")
	}
	if matches, _ := filepath.Glob(badPath + ".invalid-*"); len(matches) != 1 {
		t.Fatalf("expected quarantined invalid file, got %v", matches)
	}

	syntaxPath := filepath.Join(t.TempDir(), FileName)
	if err := os.WriteFile(syntaxPath, []byte(`{"version":3`), 0o600); err != nil {
		t.Fatal(err)
	}
	sSyntax := OpenAt(syntaxPath)
	if g, _, err := sSyntax.List(""); err != nil || len(g) != 0 {
		t.Fatalf("quarantined broken JSON List = %+v %v", g, err)
	}
	if sSyntax.cache.valid {
		t.Fatal("quarantined broken JSON must not populate cache")
	}

	// 5. Non-regular path (directory) never hits or populates cache.
	dirPath := filepath.Join(t.TempDir(), FileName)
	if err := os.Mkdir(dirPath, 0o700); err != nil {
		t.Fatal(err)
	}
	sDir := OpenAt(dirPath)
	if _, _, err := sDir.List(""); err == nil {
		t.Fatal("directory path should fail")
	}
	if sDir.cache.valid {
		t.Fatal("directory path must not populate cache")
	}
}

func TestStoreCacheConcurrentIsolation(t *testing.T) {
	path := filepath.Join(t.TempDir(), FileName)
	s := OpenAt(path)
	seed, err := s.Create("", testShellItem("seed", "echo seed"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Create("proj-1", testShellItem("p-seed", "echo p")); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	errCh := make(chan error, 32)

	// Concurrent readers mutating returned slices/maps to detect any aliasing.
	for r := 0; r < 4; r++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 40; i++ {
				g, p, err := s.List("proj-1")
				if err != nil {
					errCh <- err
					return
				}
				if len(g) == 0 || g[0].ID != seed.ID {
					errCh <- fmt.Errorf("reader %d saw corrupted seed: %+v", id, g)
					return
				}
				g[0].Name = "mutated-by-reader"
				if len(p) > 0 {
					p[0].Name = "mutated-project-by-reader"
				}
				if _, _, err := s.Get(seed.ID); err != nil {
					errCh <- err
					return
				}
				ag, ap, err := s.All()
				if err != nil {
					errCh <- err
					return
				}
				if len(ag) > 0 {
					ag[0].Command = "mutated-all"
				}
				for k, v := range ap {
					if len(v) > 0 {
						v[0].Command = "mutated-map"
					}
					ap[k] = nil
				}
				// Verify empty JSON array marshaling parity.
				b, _ := json.Marshal(g)
				if string(b) == "null" {
					errCh <- errors.New("List returned nil slice")
					return
				}
			}
		}(r)
	}

	// Concurrent writer creating and deleting items.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 15; i++ {
			it, err := s.Create("proj-1", testShellItem(fmt.Sprintf("w-%d", i), "echo w"))
			if err != nil {
				errCh <- err
				return
			}
			if _, err := s.Update(it.ID, "proj-1", testShellItem(fmt.Sprintf("w-%d-u", i), "echo u")); err != nil {
				errCh <- err
				return
			}
			if _, err := s.Delete(it.ID); err != nil {
				errCh <- err
				return
			}
		}
	}()

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
	g, _, err := s.List("proj-1")
	if err != nil || len(g) != 1 || g[0].Name != "seed" {
		t.Fatalf("final state corrupted: %+v %v", g, err)
	}
}
