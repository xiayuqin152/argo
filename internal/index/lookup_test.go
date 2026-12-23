package index

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// FT161-01: Lookup is an exact-name definition query over the given roots,
// in root order, definitions before declarations, capped at MaxDefinitions.
func TestLookup(t *testing.T) {
	base := t.TempDir()
	a, b := filepath.Join(base, "a"), filepath.Join(base, "b")
	writeFiles(t, a, map[string]string{
		"ledger/ledger.go": "package ledger\n\nfunc Split() {}\nfunc SplitAll() {}\n\ntype Manager struct{}\n\nfunc (m *Manager) Lookup() {}\n",
		"other/other.go":   "package other\n\nfunc Split() {}\n",
		"a.h":              "namespace ns {\nclass Foo {};\nvoid Bar();\n}\n",
		"b.cc":             "namespace ns {\nvoid Bar() {}\nint Foo(int x) { return x; }\n}\n",
		// Wildcards and a multi-byte directory and identifier.
		"目录/w*[?].go": "package 目录\n\nfunc 函数() {}\n",
	})
	var many strings.Builder
	many.WriteString("package many\n")
	for i := range MaxDefinitions + 10 {
		fmt.Fprintf(&many, "type T%d struct{ Many int }\n", i)
	}
	writeFiles(t, b, map[string]string{"split.go": "package b\n\nfunc Split() {}\nfunc Bar() {}\n", "many.go": many.String()})
	// A root reached through a symlink (macOS /tmp is one) keeps its path.
	link := filepath.Join(base, "link")
	if err := os.Symlink(b, link); err != nil {
		t.Fatal(err)
	}
	m := newTestManager(t, "")
	build(t, m, a, link)

	loc := func(ms []Match) []string {
		var out []string
		for _, x := range ms {
			rel, _ := filepath.Rel(base, x.Path)
			out = append(out, fmt.Sprintf("%s:%d %s %s", rel, x.Line, x.Kind, x.Container))
		}
		return out
	}
	for _, c := range []struct {
		name  string
		kinds []Kind
		want  []string
	}{
		{"Split", nil, []string{"a/ledger/ledger.go:3 function ", "a/other/other.go:3 function ", "link/split.go:3 function "}},
		{"ledger.Split", nil, []string{"a/ledger/ledger.go:3 function "}},
		{"link.Split", nil, []string{"link/split.go:3 function "}},
		{"b.Split", nil, nil},
		{"a.Split", nil, nil},
		{"nope.Split", nil, nil},
		{"Manager.Lookup", nil, []string{"a/ledger/ledger.go:8 method Manager"}},
		{"ns::Foo", []Kind{KindClass}, []string{"a/a.h:2 class ns"}},
		{"a.Foo", nil, nil},
		{"Foo", []Kind{KindFunction}, []string{"a/b.cc:3 function ns"}},
		{"Bar", nil, []string{"a/b.cc:2 function ns", "a/a.h:3 declaration ns", "link/split.go:4 function "}},
		{"函数", nil, []string{"a/目录/w*[?].go:3 function "}},
		{"Spli", nil, nil}, // exact, not fuzzy
	} {
		got, total, err := m.Lookup(context.Background(), c.name, c.kinds, []string{a, link})
		if err != nil {
			t.Fatal(err)
		}
		if g := loc(got); !slices.Equal(g, c.want) || total != len(c.want) {
			t.Errorf("Lookup(%q, %v) = %d %q, want %q", c.name, c.kinds, total, g, c.want)
		}
		if len(c.kinds) == 0 && !strings.ContainsAny(c.name, ".:") {
			for limit := 1; limit <= len(c.want); limit++ {
				batch, err := m.LookupBatch(t.Context(), []string{c.name}, []string{a, link}, limit)
				if g := loc(batch[c.name]); err != nil || !slices.Equal(g, c.want[:limit]) {
					t.Errorf("LookupBatch(%q, %d) = %v, %v, want %v", c.name, limit, g, err, c.want[:limit])
				}
			}
		}
	}
	got, total, err := m.Lookup(context.Background(), "Many", nil, []string{link})
	if err != nil || len(got) != MaxDefinitions || total != MaxDefinitions+10 {
		t.Errorf("cap: %d of %d, %v", len(got), total, err)
	}
	if err := m.Release(link); err != nil {
		t.Fatal(err)
	}
	build(t, m, link)
	got, total, err = m.Lookup(context.Background(), "link::Split", nil, []string{link})
	if err != nil || total != 1 || strings.Join(loc(got), "\n") != "link/split.go:3 function " {
		t.Errorf("Lookup after reloading cache = %d %q, %v", total, loc(got), err)
	}
}

func TestNoOpUpdatePreservesSnapshotPointer(t *testing.T) {
	root := t.TempDir()
	writeFiles(t, root, map[string]string{
		"a.go":       "package a\nfunc Alpha() {}\n",
		"README.txt": "docs\n",
	})
	m := newTestManager(t, "")
	build(t, m, root)

	r := m.roots[root]
	snapBefore := r.idx.snap.Load()
	// Warm lazy name index so we also prove no-op update preserves it.
	if _, _, err := m.Lookup(context.Background(), "Alpha", nil, []string{root}); err != nil {
		t.Fatal(err)
	}

	// Update a non-code file: must not republish snapshot.
	if err := os.WriteFile(filepath.Join(root, "README.txt"), []byte("docs v2\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := r.idx.sync(context.Background(), []string{filepath.Join(root, "README.txt")}); err != nil {
		t.Fatal(err)
	}
	if got := r.idx.snap.Load(); got != snapBefore {
		t.Fatal("touching non-code file republished snapshot")
	}

	// Update an unchanged code file: must not republish snapshot.
	if err := r.idx.sync(context.Background(), []string{filepath.Join(root, "a.go")}); err != nil {
		t.Fatal(err)
	}
	if got := r.idx.snap.Load(); got != snapBefore {
		t.Fatal("syncing unchanged code file republished snapshot")
	}
}

func TestIncrementalPublishDeltaMatchesFullPublish(t *testing.T) {
	root := t.TempDir()
	writeFiles(t, root, map[string]string{
		"go.mod":    "module example.com/v1\n",
		"a/a.go":    "package a\nfunc One() {}\n",
		"b/b.go":    "package b\nfunc Two() {}\n",
		"c/c.go":    "package c\nfunc Three() {}\n",
		"sub/go.mod": "module example.com/sub\n",
	})
	m := newTestManager(t, "")
	build(t, m, root)
	idx := m.roots[root].idx

	assertMatchesFull := func(step string) {
		t.Helper()
		idx.opMu.Lock()
		inc := idx.snap.Load()
		idx.publish()
		full := idx.snap.Load()
		idx.opMu.Unlock()
		if len(inc.files) != len(full.files) || len(inc.goMods) != len(full.goMods) ||
			inc.symbols != full.symbols || inc.estBytes != full.estBytes {
			t.Fatalf("%s: delta=(files=%d goMods=%d syms=%d est=%d) != full=(files=%d goMods=%d syms=%d est=%d)",
				step, len(inc.files), len(inc.goMods), inc.symbols, inc.estBytes,
				len(full.files), len(full.goMods), full.symbols, full.estBytes)
		}
		for i := range full.files {
			if inc.files[i] != full.files[i] {
				t.Fatalf("%s: files[%d] mismatch: %q vs %q", step, i, inc.files[i].path, full.files[i].path)
			}
		}
		for i := range full.goMods {
			if inc.goMods[i] != full.goMods[i] {
				t.Fatalf("%s: goMods[%d] mismatch: %q vs %q", step, i, inc.goMods[i].path, full.goMods[i].path)
			}
		}
	}

	// Add a file and a go.mod.
	writeFiles(t, root, map[string]string{
		"d/d.go":    "package d\nfunc Four() {}\nfunc Five() {}\n",
		"d/go.mod":  "module example.com/d\n",
	})
	if err := idx.sync(context.Background(), []string{filepath.Join(root, "d/d.go"), filepath.Join(root, "d/go.mod")}); err != nil {
		t.Fatal(err)
	}
	assertMatchesFull("add")

	// Modify an existing file and go.mod.
	writeFiles(t, root, map[string]string{
		"a/a.go": "package a\nfunc OneRenamed() {}\nfunc Extra() {}\n",
		"go.mod": "module example.com/v2\n",
	})
	if err := idx.sync(context.Background(), []string{filepath.Join(root, "a/a.go"), filepath.Join(root, "go.mod")}); err != nil {
		t.Fatal(err)
	}
	assertMatchesFull("edit")

	// Delete a file and a go.mod.
	if err := os.Remove(filepath.Join(root, "b/b.go")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(root, "sub/go.mod")); err != nil {
		t.Fatal(err)
	}
	if err := idx.sync(context.Background(), []string{filepath.Join(root, "b/b.go"), filepath.Join(root, "sub/go.mod")}); err != nil {
		t.Fatal(err)
	}
	assertMatchesFull("delete")
}

func TestBinarySearchPrefixInvalidatesDeletedDirAndDirReplacedByFile(t *testing.T) {
	root := t.TempDir()
	writeFiles(t, root, map[string]string{
		"keep/k.go":     "package keep\nfunc KeepFn() {}\n",
		"old/x.go":      "package old\nfunc OldX() {}\n",
		"old/sub/y.go":  "package sub\nfunc OldY() {}\n",
		"swap.go/a.go":  "package swap\nfunc SwapDirFn() {}\n",
	})
	m := newTestManager(t, "")
	build(t, m, root)
	idx := m.roots[root].idx

	// Delete directory `old/`.
	if err := os.RemoveAll(filepath.Join(root, "old")); err != nil {
		t.Fatal(err)
	}
	if err := idx.sync(context.Background(), []string{filepath.Join(root, "old")}); err != nil {
		t.Fatal(err)
	}
	for _, gone := range []string{"OldX", "OldY"} {
		if ms, total, err := m.Lookup(context.Background(), gone, nil, []string{root}); err != nil || total != 0 || len(ms) != 0 {
			t.Fatalf("deleted dir symbol %s still present: %+v err=%v", gone, ms, err)
		}
	}

	// Replace directory `swap.go/` with regular file `swap.go`.
	if err := os.RemoveAll(filepath.Join(root, "swap.go")); err != nil {
		t.Fatal(err)
	}
	writeFiles(t, root, map[string]string{
		"swap.go": "package root\nfunc SwapFileFn() {}\n",
	})
	if err := idx.sync(context.Background(), []string{filepath.Join(root, "swap.go")}); err != nil {
		t.Fatal(err)
	}
	if ms, total, err := m.Lookup(context.Background(), "SwapDirFn", nil, []string{root}); err != nil || total != 0 || len(ms) != 0 {
		t.Fatalf("replaced dir symbol still present: %+v err=%v", ms, err)
	}
	if ms, total, err := m.Lookup(context.Background(), "SwapFileFn", nil, []string{root}); err != nil || total != 1 || len(ms) != 1 {
		t.Fatalf("replacement file symbol missing: %+v total=%d err=%v", ms, total, err)
	}
}

func TestNameIndexHashCollisionFallback(t *testing.T) {
	f0 := &fileData{
		path: "a.go", lang: LangGo,
		syms: []entry{
			newEntry("Target", "", KindFunction, 1, 1),
			newEntry("Collider", "", KindFunction, 5, 1),
		},
	}
	f1 := &fileData{
		path: "b.go", lang: LangGo,
		syms: []entry{
			newEntry("Collider", "", KindFunction, 2, 1),
			newEntry("Target", "", KindFunction, 8, 1),
		},
	}
	snap := &snapshot{files: []*fileData{f0, f1}, symbols: 4}
	// Force both "Target" and "Collider" into the exact same hash bucket to verify
	// exact string verification and canonical (fileIdx, symIdx) ordering.
	h := hashSymbolName("Target")
	snap.nameOnce.Do(func() {
		snap.nameRefs = []nameRef{
			{hash: h, fileIdx: 0, symIdx: 0},
			{hash: h, fileIdx: 0, symIdx: 1},
			{hash: h, fileIdx: 1, symIdx: 0},
			{hash: h, fileIdx: 1, symIdx: 1},
		}
	})
	var visited []string
	snap.forEachExactName("Target", func(f *fileData, e *entry) bool {
		visited = append(visited, fmt.Sprintf("%s:%d:%s", f.path, e.line, e.name))
		return true
	})
	want := "a.go:1:Target,b.go:8:Target"
	if got := strings.Join(visited, ","); got != want {
		t.Fatalf("forEachExactName with hash collision = %q, want %q", got, want)
	}
}

func BenchmarkLookupLargeSnapshot(b *testing.B) {
	const nFiles = 10000
	files := make([]*fileData, 0, nFiles)
	for i := 0; i < nFiles; i++ {
		syms := make([]entry, 10)
		for j := 0; j < 10; j++ {
			syms[j] = newEntry(fmt.Sprintf("Sym_%d_%d", i, j), "Holder", KindMethod, j+1, 1)
		}
		if i == nFiles/2 {
			syms[0] = newEntry("TargetLookup", "", KindFunction, 12, 1)
		}
		files = append(files, &fileData{
			path: fmt.Sprintf("pkg%03d/file%05d.go", i/50, i),
			lang: LangGo,
			syms: syms,
		})
	}
	snap := &snapshot{files: files, symbols: nFiles * 10}
	// Warm the lazy name index once before timing steady-state lookups.
	snap.ensureNameIndex()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		hits := 0
		snap.forEachExactName("TargetLookup", func(_ *fileData, _ *entry) bool {
			hits++
			return true
		})
		if hits != 1 {
			b.Fatalf("hits = %d, want 1", hits)
		}
	}
}

func BenchmarkLookupCommonName(b *testing.B) {
	const count = 10000
	var src strings.Builder
	src.WriteString("package p\n")
	for i := range count {
		fmt.Fprintf(&src, "type Row%d struct { Value int }\n", i)
	}
	root := b.TempDir()
	writeFiles(b, root, map[string]string{"rows.go": src.String()})
	m := newTestManagerWithOptions(b, Options{CacheDir: b.TempDir(), HeadCheckInterval: time.Hour})
	defer m.Close()
	build(b, m, root)
	roots := []string{root}
	m.roots[root].idx.snap.Load().ensureNameIndex()
	b.Run("Exact", func(b *testing.B) {
		for b.Loop() {
			got, total, err := m.Lookup(b.Context(), "Value", nil, roots)
			if err != nil || len(got) != MaxDefinitions || total != count {
				b.Fatalf("got %d of %d, error %v", len(got), total, err)
			}
		}
	})
	b.Run("Batch", func(b *testing.B) {
		for b.Loop() {
			got, err := m.LookupBatch(b.Context(), []string{"Value"}, roots, 5)
			if err != nil || len(got["Value"]) != 5 {
				b.Fatalf("got %d, error %v", len(got["Value"]), err)
			}
		}
	})
	b.Run("Qualified", func(b *testing.B) {
		for b.Loop() {
			got, err := m.Symbols(b.Context(), "Row9999.Value", roots, 5)
			if err != nil || len(got) != 1 {
				b.Fatalf("got %d, error %v", len(got), err)
			}
		}
	})
}

func TestLookupBatchResolvesExactDefinitionsWithoutHeadings(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "alpha.go"), []byte("package p\nfunc AlphaDef() {}\nfunc BetaDef() {}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "README.md"), []byte("# AlphaDef\n"), 0600); err != nil {
		t.Fatal(err)
	}
	m, err := NewManager(Options{CacheDir: t.TempDir(), Workers: 2})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	if err := m.Ensure(root); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := m.Wait(ctx, root); err != nil {
		t.Fatal(err)
	}
	names := []string{" AlphaDef ", "BetaDef", "MissingSym", "AlphaDef", "", strings.Repeat("界", 86)}
	batch, err := m.LookupBatch(ctx, names, []string{root}, 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(batch["AlphaDef"]) != 1 || batch["AlphaDef"][0].Kind != KindFunction {
		t.Fatalf("AlphaDef batch = %+v, want 1 function (no heading)", batch["AlphaDef"])
	}
	if len(batch) != 3 || len(batch["BetaDef"]) != 1 || batch["MissingSym"] == nil || len(batch["MissingSym"]) != 0 {
		t.Fatalf("unexpected batch result: %+v", batch)
	}
}

func TestIncrementalDeltaOverlayPreservesExactLookupOrderWithoutRebuildingBase(t *testing.T) {
	root := t.TempDir()
	writeFiles(t, root, map[string]string{
		"a.go": "package p\nfunc Shared() {}\n",
		"c.go": "package p\nfunc Shared() {}\nfunc OldOnly() {}\n",
		"e.go": "package p\nfunc Shared() {}\n",
	})
	m, err := NewManager(Options{CacheDir: t.TempDir(), Workers: 2})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	if err := m.Ensure(root); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := m.Wait(ctx, root); err != nil {
		t.Fatal(err)
	}
	// Trigger initial nameRefs build on base snapshot.
	if hits, _, err := m.Lookup(ctx, "Shared", nil, []string{root}); err != nil || len(hits) != 3 {
		t.Fatalf("initial Shared hits = %+v (%v)", hits, err)
	}

	// Incremental delta: insert b.go, modify c.go (drop OldOnly, move Shared to line 3), delete e.go.
	if err := os.WriteFile(filepath.Join(root, "b.go"), []byte("package p\nfunc Shared() {}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "c.go"), []byte("package p\n\nfunc Shared() {}\nfunc NewInC() {}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(root, "e.go")); err != nil {
		t.Fatal(err)
	}
	if err := m.Update(root, []string{filepath.Join(root, "b.go"), filepath.Join(root, "c.go"), filepath.Join(root, "e.go")}); err != nil {
		t.Fatal(err)
	}
	if err := m.Wait(ctx, root); err != nil {
		t.Fatal(err)
	}

	hits, _, err := m.Lookup(ctx, "Shared", nil, []string{root})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, h := range hits {
		rel, _ := filepath.Rel(root, h.Path)
		got = append(got, fmt.Sprintf("%s:%d", filepath.ToSlash(rel), h.Line))
	}
	want := "a.go:2|b.go:2|c.go:3"
	if strings.Join(got, "|") != want {
		t.Fatalf("overlay Shared order = %v, want %s", got, want)
	}
	if oldHits, _, _ := m.Lookup(ctx, "OldOnly", nil, []string{root}); len(oldHits) != 0 {
		t.Fatalf("OldOnly should be excluded by overlay, got %+v", oldHits)
	}
	if newHits, _, _ := m.Lookup(ctx, "NewInC", nil, []string{root}); len(newHits) != 1 {
		t.Fatalf("NewInC should be found in overlay, got %+v", newHits)
	}
}
