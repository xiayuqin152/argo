package watch

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"loom/internal/discover"
	"loom/internal/gitx"
)

// Opt-in, read-only directory census. It deliberately creates no inotify
// watches: measuring a whole directory must not consume the user's quota.
// LOOM_WATCH_MEASURE=/absolute/dir[:/another/dir] go test -run TestRealWatchDirectoryCounts -v ./internal/watch
func TestRealWatchDirectoryCounts(t *testing.T) {
	env := os.Getenv("LOOM_WATCH_MEASURE")
	if env == "" {
		t.Skip("LOOM_WATCH_MEASURE not set")
	}
	for _, container := range filepath.SplitList(env) {
		start := time.Now()
		roots := []discover.Root{{Path: container, Kind: discover.KindRepo}}
		count, skipped := 0, 0
		byKind := map[string]int{}
		largest, largestPath := 0, ""
		for _, root := range roots {
			real, err := filepath.EvalSymlinks(root.Path)
			if err != nil {
				t.Fatal(err)
			}
			ignored := map[string]bool{}
			if isCheckout(real) {
				for _, path := range gitx.IgnoredDirs(context.Background(), real) {
					ignored[path] = true
				}
			}
			n := 0
			err = filepath.WalkDir(real, func(path string, d fs.DirEntry, err error) error {
				if err != nil {
					skipped++
					return filepath.SkipDir
				}
				if !d.IsDir() {
					return nil
				}
				if path != real && (skipName(d.Name()) || ignored[path] || isCheckout(path)) {
					return filepath.SkipDir
				}
				n++
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			count += n
			byKind[root.Kind] += n
			if n > largest {
				largest, largestPath = n, root.Path
			}
		}
		t.Logf("container=%s roots=%d recursiveDirs=%d byKind=%v elapsed=%s unreadable=%d largestContext=%s(%d dirs); inotify watches created=0",
			container, len(roots), count, byKind, time.Since(start).Round(time.Millisecond), skipped, largestPath, largest)
	}
}
