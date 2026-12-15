package workspace

import (
	"bytes"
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
