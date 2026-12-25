package sessions

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"sync"
	"testing"
	"time"
)

func ageCodexDir(t *testing.T, dirs ...string) {
	t.Helper()
	old := time.Now().Add(-time.Minute)
	for _, dir := range dirs {
		if err := os.Chtimes(dir, old, old); err != nil {
			t.Fatalf("age %s: %v", dir, err)
		}
	}
}

func codexDirReadRecorder(t *testing.T) *[]string {
	t.Helper()
	var reads []string
	orig := codexReadDir
	codexReadDir = func(ctx context.Context, dir string, visit func(os.DirEntry) error) error {
		reads = append(reads, dir)
		return orig(ctx, dir, visit)
	}
	t.Cleanup(func() { codexReadDir = orig })
	return &reads
}

func TestCodexDirCacheReusesOldDateDirectories(t *testing.T) {
	codexDirManifests.reset()
	t.Cleanup(codexDirManifests.reset)

	home := t.TempDir()
	root := filepath.Join(home, "sessions")
	year := filepath.Join(root, "2026")
	month := filepath.Join(year, "01")
	day := filepath.Join(month, "01")
	a := filepath.Join(day, "rollout-a.jsonl")
	b := filepath.Join(day, "rollout-b.jsonl")
	writeFile(t, a, "{}\n")
	writeFile(t, b, "{}\n")
	ageCodexDir(t, root, year, month, day)

	reads := codexDirReadRecorder(t)
	ctx := context.Background()
	got, err := codexFiles(ctx, home)
	if err != nil || !slices.Equal(got, []string{a, b}) {
		t.Fatalf("cold scan: files=%v err=%v", got, err)
	}
	if len(*reads) != 4 {
		t.Fatalf("cold scan read %d directories (%v), want 4", len(*reads), *reads)
	}

	*reads = nil
	got, err = codexFiles(ctx, home)
	if err != nil || !slices.Equal(got, []string{a, b}) {
		t.Fatalf("warm scan: files=%v err=%v", got, err)
	}
	if len(*reads) != 0 {
		t.Fatalf("warm old scan opened %d directories (%v), want 0", len(*reads), *reads)
	}

	// Adding a file to an old date directory changes that directory's own
	// stamp; cached ancestor subdirectory lists stay reusable.
	c := filepath.Join(day, "rollout-c.jsonl")
	writeFile(t, c, "{}\n")
	*reads = nil
	got, err = codexFiles(ctx, home)
	if err != nil || !slices.Equal(got, []string{a, b, c}) {
		t.Fatalf("after add: files=%v err=%v", got, err)
	}
	if !slices.Equal(*reads, []string{day}) {
		t.Fatalf("after add read %v, want only %s", *reads, day)
	}

	// Removing a file is likewise observed from the date directory stamp.
	if err := os.Remove(c); err != nil {
		t.Fatal(err)
	}
	*reads = nil
	got, err = codexFiles(ctx, home)
	if err != nil || !slices.Equal(got, []string{a, b}) {
		t.Fatalf("after remove: files=%v err=%v", got, err)
	}
	if !slices.Equal(*reads, []string{day}) {
		t.Fatalf("after remove read %v, want only %s", *reads, day)
	}
}

func TestCodexDirCacheRechecksChildStampUnderCachedParent(t *testing.T) {
	codexDirManifests.reset()
	t.Cleanup(codexDirManifests.reset)

	home := t.TempDir()
	root := filepath.Join(home, "sessions")
	year := filepath.Join(root, "2026")
	month := filepath.Join(year, "01")
	day1 := filepath.Join(month, "01")
	a := filepath.Join(day1, "rollout-a.jsonl")
	writeFile(t, a, "{}\n")
	ageCodexDir(t, root, year, month, day1)

	reads := codexDirReadRecorder(t)
	ctx := context.Background()
	if _, err := codexFiles(ctx, home); err != nil {
		t.Fatal(err)
	}

	// A new date directory changes only the month directory; the existing old
	// day directory is still served from its cached manifest.
	day2 := filepath.Join(month, "02")
	b := filepath.Join(day2, "rollout-b.jsonl")
	writeFile(t, b, "{}\n")
	*reads = nil
	got, err := codexFiles(ctx, home)
	if err != nil || !slices.Equal(got, []string{a, b}) {
		t.Fatalf("new day: files=%v err=%v", got, err)
	}
	if !slices.Equal(*reads, []string{month, day2}) {
		t.Fatalf("new day read %v, want [%s %s]", *reads, month, day2)
	}
}

func TestCodexDirCacheNeverReusesRecentHotDirectory(t *testing.T) {
	codexDirManifests.reset()
	t.Cleanup(codexDirManifests.reset)

	home := t.TempDir()
	root := filepath.Join(home, "sessions")
	year := filepath.Join(root, "2026")
	month := filepath.Join(year, "01")
	day := filepath.Join(month, "01")
	a := filepath.Join(day, "rollout-a.jsonl")
	writeFile(t, a, "{}\n")
	// Only the ancestors are old; today's date directory stays hot.
	ageCodexDir(t, root, year, month)

	reads := codexDirReadRecorder(t)
	ctx := context.Background()
	if _, err := codexFiles(ctx, home); err != nil {
		t.Fatal(err)
	}

	*reads = nil
	if _, err := codexFiles(ctx, home); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(*reads, []string{day}) {
		t.Fatalf("hot directory scan read %v, want only %s", *reads, day)
	}

	b := filepath.Join(day, "rollout-b.jsonl")
	writeFile(t, b, "{}\n")
	*reads = nil
	got, err := codexFiles(ctx, home)
	if err != nil || !slices.Equal(got, []string{a, b}) {
		t.Fatalf("hot add: files=%v err=%v", got, err)
	}
	if !slices.Equal(*reads, []string{day}) {
		t.Fatalf("hot add read %v, want only %s", *reads, day)
	}
}

func TestCodexDirCacheRejectsSymlinks(t *testing.T) {
	codexDirManifests.reset()
	t.Cleanup(codexDirManifests.reset)

	home := t.TempDir()
	root := filepath.Join(home, "sessions")
	month := filepath.Join(root, "2026", "01")
	day := filepath.Join(month, "01")
	a := filepath.Join(day, "rollout-a.jsonl")
	writeFile(t, a, "{}\n")

	external := t.TempDir()
	extFile := filepath.Join(external, "rollout-external.jsonl")
	writeFile(t, extFile, "{}\n")
	extDir := filepath.Join(external, "day")
	extNested := filepath.Join(extDir, "rollout-nested.jsonl")
	writeFile(t, extNested, "{}\n")
	if err := os.Symlink(extDir, filepath.Join(month, "02")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(extFile, filepath.Join(day, "rollout-link.jsonl")); err != nil {
		t.Fatal(err)
	}
	ageCodexDir(t, root, filepath.Join(root, "2026"), month, day)

	ctx := context.Background()
	got, err := codexFiles(ctx, home)
	if err != nil || !slices.Equal(got, []string{a}) {
		t.Fatalf("symlink scan: files=%v err=%v, want only %s", got, err, a)
	}

	// Replacing a cached day directory with a symlink must not follow it or
	// serve the old manifest for that path.
	aside := filepath.Join(home, "day-moved")
	if err := os.Rename(day, aside); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(extDir, day); err != nil {
		t.Fatal(err)
	}
	got, err = codexFiles(ctx, home)
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(got)
	if len(got) != 0 {
		t.Fatalf("replaced-by-symlink scan followed link: files=%v", got)
	}

	// A symlinked sessions root is still rejected outright.
	aliasHome := t.TempDir()
	if err := os.Symlink(root, filepath.Join(aliasHome, "sessions")); err != nil {
		t.Fatal(err)
	}
	if got, err := codexFiles(ctx, aliasHome); err != nil || len(got) != 0 {
		t.Fatalf("symlinked sessions root: files=%v err=%v", got, err)
	}
}

func TestCodexDirCacheConcurrentScans(t *testing.T) {
	codexDirManifests.reset()
	t.Cleanup(codexDirManifests.reset)

	home := t.TempDir()
	root := filepath.Join(home, "sessions")
	year := filepath.Join(root, "2026")
	month := filepath.Join(year, "01")
	day := filepath.Join(month, "01")
	a := filepath.Join(day, "rollout-a.jsonl")
	writeFile(t, a, "{}\n")
	ageCodexDir(t, root, year, month, day)

	ctx := context.Background()
	if _, err := codexFiles(ctx, home); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make(chan string, 16)
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got, err := codexFiles(ctx, home)
			if err != nil || !slices.Equal(got, []string{a}) {
				errs <- "mismatch"
			}
		}()
	}
	wg.Wait()
	close(errs)
	for range errs {
		t.Fatal("concurrent codexFiles scan returned wrong files or error")
	}
}
