package paths

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

// Cancel at a deterministic traversal checkpoint, without timers or workers.
type pathCancelContext struct {
	context.Context
	cancel context.CancelFunc
	left   int
}

func (c *pathCancelContext) Err() error {
	c.left--
	if c.left == 0 {
		c.cancel()
	}
	return c.Context.Err()
}

func TestCanonicalContextPreservesAliasesAndMissingSuffixes(t *testing.T) {
	base := t.TempDir()
	real, alias := filepath.Join(base, "real"), filepath.Join(base, "alias")
	if err := os.Mkdir(real, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, alias); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"", alias, filepath.Join(alias, "missing", "child"), "relative/missing"} {
		got, err := CanonicalContext(context.Background(), path)
		if err != nil || got != Canonical(path) {
			t.Fatalf("canonical %q: %q %v", path, got, err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := &pathCancelContext{Context: ctx, cancel: cancel, left: 8}
	path := filepath.Join(alias, strings.Repeat("x/", min(100, (unix.PathMax-len(alias)-2)/2)))
	if _, err := CanonicalContext(c, path); !errors.Is(err, context.Canceled) || (c.left > 0 || c.left < -3) {
		t.Fatalf("ancestor traversal ignored cancellation: checkpoints=%d err=%v", c.left, err)
	}
}

func TestContextPathsRejectOSLimitsAndKeepCancellation(t *testing.T) {
	// Every ancestor exists up to the first prefix the OS cannot accept.
	// A long input with an early missing component says nothing about the
	// length of a resolved prefix and must instead obey its caller's budget.
	prefix := t.TempDir()
	component := strings.Repeat("x", 240)
	for len(filepath.Join(prefix, component)) < unix.PathMax {
		prefix = filepath.Join(prefix, component)
		if err := os.Mkdir(prefix, 0700); err != nil {
			t.Fatal(err)
		}
	}
	tooLong := filepath.Join(prefix, component)
	for _, path := range []string{tooLong, "/" + strings.Repeat("x", unix.NAME_MAX+1), "/nul\x00path"} {
		if _, err := CanonicalContext(context.Background(), path); !errors.Is(err, syscall.ENAMETOOLONG) && !errors.Is(err, syscall.EINVAL) {
			t.Fatalf("invalid OS spelling accepted: bytes=%d err=%v", len(path), err)
		}
	}
	if err := ValidatePath("/" + strings.Repeat("x", unix.NAME_MAX)); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := CanonicalContext(ctx, "/missing"); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err := EvalSymlinksContext(ctx, "/missing"); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestContextPathsLongSymlinkSpelling(t *testing.T) {
	root := t.TempDir()
	name := strings.Repeat("a", 240)
	if err := os.Symlink(".", filepath.Join(root, name)); err != nil {
		t.Fatal(err)
	}
	alias := root + "/" + strings.TrimSuffix(strings.Repeat(name+"/", 20), "/")
	if len(alias) < unix.PathMax {
		t.Fatalf("fixture does not exceed syscall length: %d", len(alias))
	}
	want, err := filepath.EvalSymlinks(alias)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := EvalSymlinksContext(context.Background(), alias); err != nil || got != want {
		t.Fatalf("long spelling: %q %v; stdlib %q", got, err, want)
	}
	// The missing suffix retains the canonical existing ancestor even when
	// its spelling reaches that ancestor through many symlinks.
	for _, path := range []string{alias, alias + "/missing/child"} {
		if got, err := CanonicalContext(context.Background(), path); err != nil || got != Canonical(path) {
			t.Fatalf("canonical alias: %q %v; legacy %q", got, err, Canonical(path))
		}
	}
	for checkpoint := 1; checkpoint <= 60; checkpoint++ {
		ctx, cancel := context.WithCancel(context.Background())
		c := &pathCancelContext{Context: ctx, cancel: cancel, left: checkpoint}
		_, err := EvalSymlinksContext(c, alias)
		cancel()
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("long alias missed cancellation at checkpoint %d: %v", checkpoint, err)
		}
	}
}

func TestEvalSymlinksContextStandardSemantics(t *testing.T) {
	base := t.TempDir()
	real := filepath.Join(base, "real")
	if err := os.MkdirAll(filepath.Join(real, "dir"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(real, "file"), []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	for name, target := range map[string]string{"absolute": real, "relative": "real/dir", "up": "relative/../file", "broken": "missing", "cycle": "cycle"} {
		if err := os.Symlink(target, filepath.Join(base, name)); err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range []string{"", ".", "/", real, base + "/absolute/dir", base + "/relative", base + "/up", base + "/broken", base + "/cycle", real + "/file/child", base + "/relative/../file", base + "/absolute/../relative", base + "/missing"} {
		want, oldErr := filepath.EvalSymlinks(path)
		got, err := EvalSymlinksContext(context.Background(), path)
		if got != want || (err == nil) != (oldErr == nil) || err != nil && err.Error() != oldErr.Error() {
			t.Fatalf("symlink semantics %q: %q %v want %q %v", path, got, err, want, oldErr)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := &pathCancelContext{Context: ctx, cancel: cancel, left: 4}
	if _, err := EvalSymlinksContext(c, real); !errors.Is(err, context.Canceled) {
		t.Fatalf("lookup components ignored cancellation: %v", err)
	}
}
