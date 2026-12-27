package workspace

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

type resolveCancelContext struct {
	context.Context
	cancel context.CancelFunc
	left   int
}

func (c *resolveCancelContext) Err() error {
	c.left--
	if c.left == 0 {
		c.cancel()
	}
	return c.Context.Err()
}

func TestResolveLongSymlinkSpellingKeepsRootBoundary(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	name := strings.Repeat("a", 240)
	if err := os.Symlink(".", filepath.Join(root, name)); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "escape")); err != nil {
		t.Fatal(err)
	}
	alias := root + "/" + strings.TrimSuffix(strings.Repeat(name+"/", 20), "/")
	// The configured root may use the same long alias too.
	w := Workspace{Roots: []Root{{Path: alias}}}
	want := Resolved{Path: alias, Real: root, Root: root}
	if got, err := w.Resolve(alias); err != nil || got != want {
		t.Fatalf("long alias: %+v %v; want %+v", got, err, want)
	}
	for path, wantErr := range map[string]error{
		alias + "/missing/child":  os.ErrNotExist,
		alias + "/escape":         ErrForbidden,
		alias + "/escape/missing": ErrForbidden,
	} {
		if _, err := w.ResolveContext(context.Background(), path); !errors.Is(err, wantErr) {
			t.Fatalf("long alias authorization %q: %v; want %v", path, err, wantErr)
		}
	}
}

func TestResolveContextPreservesWorkspaceAuthorization(t *testing.T) {
	base := t.TempDir()
	root, alias, outside := filepath.Join(base, "root"), filepath.Join(base, "alias"), filepath.Join(base, "outside")
	for _, dir := range []string{root, outside} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(root, alias); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "escape")); err != nil {
		t.Fatal(err)
	}
	w := Workspace{Roots: []Root{{Path: alias}}}
	for _, path := range []string{root, alias, root + "/missing/child", outside, outside + "/missing", root + "/escape", root + "/escape/missing", "", "relative"} {
		want, oldErr := w.Resolve(path)
		got, err := w.ResolveContext(context.Background(), path)
		if got != want || !errors.Is(err, oldErr) {
			t.Fatalf("authorization %q: %+v %v want %+v %v", path, got, err, want, oldErr)
		}
	}
	// One invalid configured root must not hide another valid root.
	w.Roots = append(w.Roots, Root{Path: "/" + strings.Repeat("x", 300)})
	if _, err := w.Resolve(root); err != nil {
		t.Fatal(err)
	}
	missing := root + "/" + strings.Repeat("x/", 100)
	counted := &countingErrContext{Context: context.Background()}
	if _, err := w.ResolveContext(counted, missing); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing ancestor: %v", err)
	}
	for checkpoint, checks := 1, int(counted.checks.Load()); checkpoint <= checks; checkpoint++ {
		ctx, cancel := context.WithCancel(context.Background())
		c := &resolveCancelContext{Context: ctx, cancel: cancel, left: checkpoint}
		_, err := w.ResolveContext(c, missing)
		cancel()
		if !errors.Is(err, context.Canceled) || (c.left > 0 || c.left < -3) {
			t.Fatalf("missing ancestor ignored cancellation at %d: checkpoints=%d err=%v", checkpoint, c.left, err)
		}
	}
	for _, path := range []string{root + "/" + strings.Repeat("x", 300), root + "/nul\x00path"} {
		if _, err := w.ResolveContext(context.Background(), path); !errors.Is(err, syscall.ENAMETOOLONG) && !errors.Is(err, syscall.EINVAL) {
			t.Fatalf("invalid spelling not identified: %v", err)
		}
		if _, err := w.Resolve(path); !errors.Is(err, ErrForbidden) {
			t.Fatalf("ordinary API error changed: %v", err)
		}
	}
}
