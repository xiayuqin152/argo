package index

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Opt-in resource measurement; all caches live in t.TempDir. Source roots
// are only listed, stat'ed and read. No git checkout or index is modified.
func TestRealIndexResources(t *testing.T) {
	env := os.Getenv("LOOM_INDEX_MEASURE")
	if env == "" {
		t.Skip("LOOM_INDEX_MEASURE not set")
	}
	var roots []string
	for _, path := range filepath.SplitList(env) {
		if !isGitRoot(path) {
			t.Fatalf("LOOM_INDEX_MEASURE entry is not a git root: %s", path)
		}
		roots = append(roots, path)
	}
	m, err := NewManager(Options{CacheDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	start := time.Now()
	for _, root := range roots {
		if err := m.Ensure(root); err != nil {
			t.Fatal(err)
		}
	}
	if err := m.Wait(ctx, roots...); err != nil {
		t.Fatal(err)
	}
	files, symbols := 0, 0
	fileCounts := map[string]int{}
	for _, st := range m.Status(roots) {
		if st.State != StateReady || st.Truncated {
			t.Fatalf("incomplete index: %+v", st)
		}
		files += st.Files
		symbols += st.Symbols
		fileCounts[st.Root] = st.Files
	}
	t.Logf("roots=%d files=%d symbols=%d coldBuildAndSave=%s", len(roots), files, symbols, time.Since(start).Round(time.Millisecond))
	start = time.Now()
	caches := 0
	for _, root := range roots {
		if err := m.Refresh(root); err != nil {
			t.Fatal(err)
		}
	}
	if err := m.Wait(ctx, roots...); err != nil {
		t.Fatal(err)
	}
	t.Logf("contextStatComparison=%s", time.Since(start).Round(time.Millisecond))
	start = time.Now()
	for _, root := range roots {
		if err := m.Release(root); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(cachePath(m.cfg.cacheDir, root)); err == nil {
			caches++
		} else if fileCounts[root] > 0 || !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
	}
	t.Logf("releasedRoots=%d release=%s diskCachesKept=%d (empty roots need no cache)", len(roots), time.Since(start).Round(time.Millisecond), caches)
	for _, st := range m.Status(roots) {
		if st.State != StateIdle || st.Symbols != 0 {
			t.Fatalf("index stayed resident: %+v", st)
		}
	}
}

func TestRealWorktreeReuse(t *testing.T) {
	main, wt := os.Getenv("LOOM_INDEX_MAIN"), os.Getenv("LOOM_INDEX_WORKTREE")
	if main == "" || wt == "" {
		t.Skip("LOOM_INDEX_MAIN / LOOM_INDEX_WORKTREE not set")
	}
	baseline := newTestManager(t, "")
	baseline.cfg.reuse = nil
	start := time.Now()
	build(t, baseline, wt)
	plain := time.Since(start)
	baselineStatus := baseline.Status([]string{wt})[0]
	if err := baseline.Close(); err != nil {
		t.Fatal(err)
	}
	m := newTestManager(t, "")
	build(t, m, main)
	start = time.Now()
	build(t, m, wt)
	duration := time.Since(start)
	r, _ := m.runner(wt, false)
	base := m.mainSnapshot(wt)
	if base == nil {
		t.Fatal("worktree is not linked to the specified main")
	}
	byBlob := map[string]*fileData{}
	for _, f := range base.files {
		if f.blob != "" {
			byBlob[f.blob+string(f.lang)] = f
		}
	}
	sharedFiles, sharedSymbols := 0, 0
	for _, f := range r.idx.snap.Load().files {
		a := byBlob[f.blob+string(f.lang)]
		if a != nil && len(f.syms) > 0 && &a.syms[0] == &f.syms[0] {
			sharedFiles++
			sharedSymbols += len(f.syms)
		}
	}
	st := m.Status([]string{wt})[0]
	if st.Files != baselineStatus.Files || st.Symbols != baselineStatus.Symbols || sharedFiles == 0 {
		t.Fatalf("reuse changed results or shared nothing: baseline=%+v reused=%+v shared=%d", baselineStatus, st, sharedFiles)
	}
	t.Logf("worktree=%s files=%d symbols=%d withoutReuse=%s withReuse=%s sharedFiles=%d sharedSymbols=%d",
		wt, st.Files, st.Symbols, plain.Round(time.Millisecond), duration.Round(time.Millisecond), sharedFiles, sharedSymbols)
}
