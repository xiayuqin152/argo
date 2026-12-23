package workspace

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"loom/internal/discover"
)

func gitIn(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.email=t@x", "-c", "user.name=t"}, args...)...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v %s", args, err, out)
	}
}

// W-03: every Store read relabels every saved root. An unchanged checkout
// must not be inspected again, and a changed one must be.
func TestLabelsReuseInspectionUntilTheCheckoutChanges(t *testing.T) {
	calls := 0
	inspect = func(p string) (discover.Checkout, error) { calls++; return discover.Inspect(p) }
	t.Cleanup(func() { inspect = discover.Inspect })
	base, _ := filepath.EvalSymlinks(t.TempDir())
	var roots []Root
	for _, n := range []string{"a", "b", "c"} {
		m := filepath.Join(base, n, "main")
		os.MkdirAll(m, 0o700)
		gitIn(t, m, "init", "-q")
		gitIn(t, m, "commit", "-q", "--allow-empty", "-m", "x")
		roots = append(roots, Root{Path: m})
	}
	first := LabelManualRoots(roots)
	if calls != 3 {
		t.Fatalf("first labeling inspected %d", calls)
	}
	calls = 0
	LabelManualRoots(roots)
	if calls != 0 {
		t.Fatalf("unchanged checkouts inspected again: %d", calls)
	}
	// The first worktree turns a repo into a main checkout (its label changes).
	gitIn(t, roots[0].Path, "worktree", "add", "-q", "-b", "w", filepath.Join(base, "a", "worktrees", "w"))
	// A re-created repository is a different checkout.
	os.RemoveAll(filepath.Join(roots[1].Path, ".git"))
	again := LabelManualRoots(roots)
	if calls != 1 && calls != 2 {
		t.Fatalf("changed checkouts re-inspected %d times", calls)
	}
	if first[0].Kind != "repo" || again[0].Kind != "main" || again[1].Kind == first[1].Kind && again[1].Repo == first[1].Repo {
		t.Fatalf("labels did not follow the change: %+v → %+v", first[:2], again[:2])
	}
}

func TestStoreDiscoversGitInitializedInSavedFolder(t *testing.T) {
	for _, mode := range []string{"warm", "reopened"} {
		t.Run(mode, func(t *testing.T) {
			real, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			base := t.TempDir()
			root := filepath.Join(base, "saved-root")
			if err := os.Symlink(real, root); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(base, "workspaces.json")
			s := OpenAt(path)
			p, w, err := s.CreateProject("project", root)
			if err != nil || len(p.Roots) != 1 || p.Roots[0].Kind != KindFolder {
				t.Fatalf("saved folder roots = %+v, err = %v", p.Roots, err)
			}
			if _, err := s.Get(w.ID); err != nil {
				t.Fatal(err)
			}
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}

			gitIn(t, real, "init", "-q", "-b", "main")
			if mode == "reopened" {
				// Model a restart with the saved record and a cold inspection cache.
				inspectMu.Lock()
				delete(inspectCache, real)
				inspectMu.Unlock()
				s = OpenAt(path)
			}
			calls := 0
			inspect = func(p string) (discover.Checkout, error) {
				calls++
				return discover.Inspect(p)
			}
			t.Cleanup(func() { inspect = discover.Inspect })

			want := Root{Path: root, Name: filepath.Base(real), Repo: real, Kind: discover.KindRepo}
			projects, err := s.Projects()
			if err != nil || len(projects) != 1 || len(projects[0].Roots) != 1 || projects[0].Roots[0] != want {
				t.Fatalf("Projects after git init = %+v, err = %v, want root %+v", projects, err, want)
			}
			project, err := s.GetProject(p.ID)
			if err != nil || project.Path != root || len(project.Roots) != 1 || project.Roots[0] != want {
				t.Fatalf("GetProject after git init = %+v, err = %v, want root %+v", project, err, want)
			}
			got, err := s.Get(w.ID)
			if err != nil || got.Path != root || got.Name != w.Name || len(got.Roots) != 1 || got.Roots[0] != want {
				t.Fatalf("Get after git init = %+v, err = %v, want root %+v", got, err, want)
			}
			list, err := s.List()
			if err != nil || len(list) != 1 || len(list[0].Roots) != 1 || list[0].Roots[0] != want {
				t.Fatalf("List after git init = %+v, err = %v, want root %+v", list, err, want)
			}
			if calls != 1 {
				t.Fatalf("checkout inspected %d times after git init, want 1", calls)
			}
			after, err := os.ReadFile(path)
			if err != nil || !bytes.Equal(before, after) {
				t.Fatalf("reading the checkout rewrote the saved project, err = %v", err)
			}
		})
	}
}

func TestInspectCheckoutConcurrentAdminMutationReturnsConfirmedWithoutCaching(t *testing.T) {
	newLinkedWorktree := func(t *testing.T) (mainDir, wtDir string) {
		t.Helper()
		base, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		mainDir = filepath.Join(base, "repo", "main")
		wtDir = filepath.Join(base, "repo", "worktrees", "wt-a")
		if err := os.MkdirAll(mainDir, 0o700); err != nil {
			t.Fatal(err)
		}
		gitIn(t, mainDir, "init", "-q", "-b", "main")
		gitIn(t, mainDir, "commit", "-q", "--allow-empty", "-m", "init")
		gitIn(t, mainDir, "worktree", "add", "-q", "-b", "feat-a", wtDir)
		inspectMu.Lock()
		delete(inspectCache, wtDir)
		inspectMu.Unlock()
		t.Cleanup(func() {
			inspect = discover.Inspect
			inspectMu.Lock()
			delete(inspectCache, wtDir)
			inspectMu.Unlock()
		})
		return mainDir, wtDir
	}

	t.Run("HEAD changed mid-inspection returns confirmed checkout without caching", func(t *testing.T) {
		_, wtDir := newLinkedWorktree(t)
		calls := 0
		inspect = func(p string) (discover.Checkout, error) {
			calls++
			if calls == 2 && p == wtDir {
				gitIn(t, wtDir, "checkout", "-q", "-b", "feat-b")
			}
			return discover.Inspect(p)
		}

		got, err := InspectCheckout(wtDir)
		if err != nil || !got.Linked || got.Path != wtDir {
			t.Fatalf("InspectCheckout after mid-inspection HEAD change = (%+v, %v), want valid linked checkout", got, err)
		}
		if calls != 2 {
			t.Fatalf("inspect calls = %d, want 2", calls)
		}
		inspectMu.RLock()
		_, cached := inspectCache[wtDir]
		inspectMu.RUnlock()
		if cached {
			t.Fatal("mid-inspection HEAD mutation must not insert into inspectCache")
		}

		// A subsequent stable inspection should still succeed and populate the cache.
		calls = 0
		inspect = func(p string) (discover.Checkout, error) {
			calls++
			return discover.Inspect(p)
		}
		if got2, err := InspectCheckout(wtDir); err != nil || !got2.Linked {
			t.Fatalf("stable InspectCheckout = (%+v, %v)", got2, err)
		}
		if calls != 2 {
			t.Fatalf("stable inspect calls = %d, want 2", calls)
		}
		calls = 0
		if got3, err := InspectCheckout(wtDir); err != nil || !got3.Linked || calls != 0 {
			t.Fatalf("cached InspectCheckout = (%+v, %v, calls=%d), want cached hit", got3, err, calls)
		}
	})

	t.Run("confirmed checkout differing from first inspection returns confirmed without caching", func(t *testing.T) {
		_, wtDir := newLinkedWorktree(t)
		calls := 0
		var want discover.Checkout
		inspect = func(p string) (discover.Checkout, error) {
			calls++
			c, err := discover.Inspect(p)
			if calls == 2 && err == nil {
				c.Primary = filepath.Join(filepath.Dir(wtDir), "updated-primary")
				want = c
			}
			return c, err
		}

		got, err := InspectCheckout(wtDir)
		if err != nil || got != want {
			t.Fatalf("InspectCheckout with changed confirmed = (%+v, %v), want (%+v, nil)", got, err, want)
		}
		inspectMu.RLock()
		_, cached := inspectCache[wtDir]
		inspectMu.RUnlock()
		if cached {
			t.Fatal("mismatched confirmed checkout must not be cached")
		}
	})

	t.Run("broken admin metadata still returns checkErr", func(t *testing.T) {
		_, wtDir := newLinkedWorktree(t)
		calls := 0
		var gitDir string
		inspect = func(p string) (discover.Checkout, error) {
			calls++
			if calls == 2 && gitDir != "" {
				if err := os.Remove(filepath.Join(gitDir, "HEAD")); err != nil {
					t.Fatalf("remove HEAD: %v", err)
				}
			}
			c, err := discover.Inspect(p)
			if calls == 1 && err == nil {
				gitDir = c.GitDir
			}
			return c, err
		}

		_, err := InspectCheckout(wtDir)
		if !errors.Is(err, discover.ErrNotCheckout) {
			t.Fatalf("InspectCheckout with broken admin metadata err = %v, want ErrNotCheckout", err)
		}
		inspectMu.RLock()
		_, cached := inspectCache[wtDir]
		inspectMu.RUnlock()
		if cached {
			t.Fatal("failed confirmation must not be cached")
		}
	})
}
