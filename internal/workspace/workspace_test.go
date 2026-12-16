package workspace

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestRootContextFollowsNestedAliases(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "src", "module")
	alias := filepath.Join(t.TempDir(), "selected")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(dir, alias); err != nil {
		t.Fatal(err)
	}
	w := Workspace{Roots: []Root{{Path: base}, {Path: alias}}}
	for _, cwd := range []string{dir, alias, dir + "/missing", alias + "/../module"} {
		if key, root := w.RootContext(cwd); key != "root:"+alias || root != alias {
			t.Errorf("RootContext(%q) = %q, %q, want nested alias", cwd, key, root)
		}
	}
	w.Roots = append(w.Roots, Root{Path: dir})
	if _, root := w.RootContext(alias); root != alias {
		t.Errorf("historical alias changed to %q", root)
	}
	if !Within(dir, "/") || Within("relative", "/") {
		t.Error("filesystem root must contain only absolute descendants")
	}
}

func TestResolveFollowsSymlinksBeforeTheRootCheck(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "root")
	out := filepath.Join(base, "out")
	os.MkdirAll(filepath.Join(root, "sub"), 0755)
	os.MkdirAll(out, 0755)
	os.WriteFile(filepath.Join(out, "x"), []byte("x"), 0644)
	os.WriteFile(filepath.Join(root, "in"), []byte("in"), 0644)
	os.Symlink(out, filepath.Join(root, "link"))
	os.Symlink(filepath.Join(root, "sub"), filepath.Join(root, "inner-link"))
	if err := os.Symlink(filepath.Join(out, "missing"), filepath.Join(root, "dangling")); err != nil {
		t.Fatal(err)
	}
	// The root itself may be reached through a symlink.
	alias := filepath.Join(base, "alias")
	os.Symlink(root, alias)
	w := Workspace{Roots: []Root{{Path: alias}}}
	ok := []string{alias + "/in", alias + "/sub", alias + "/inner-link", alias, root + "/in"}
	for _, p := range ok {
		if _, err := w.Resolve(p); err != nil {
			t.Errorf("%s: %v", p, err)
		}
	}
	if got, err := w.Resolve(alias + "/sub/../in/"); err != nil || got.Path != alias+"/in" {
		t.Errorf("lost alias: %+v, %v", got, err)
	}
	for _, p := range []string{alias + "/link/x", alias + "/link", alias + "/link/..", alias + "/dangling", alias + "/../out/x", out + "/x", "/", base} {
		if _, err := w.Resolve(p); !errors.Is(err, ErrForbidden) {
			t.Errorf("%s: %v, want forbidden", p, err)
		}
	}
	if _, err := w.Resolve(alias + "/missing/deeper"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("missing inside: %v", err)
	}
	if _, err := w.Resolve(out + "/missing/deeper"); !errors.Is(err, ErrForbidden) {
		t.Errorf("missing outside: %v", err)
	}
}

func TestRootKindsAndWorktreeDest(t *testing.T) {
	base := t.TempDir()
	checkout := func(p string) string {
		if err := os.MkdirAll(filepath.Join(p, ".git"), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(p, ".git", "HEAD"), []byte("ref: refs/heads/master\n"), 0644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	cases := []struct {
		path string
		want Root
	}{
		{checkout(base + "/repos/loom/main"), Root{Name: "main", Repo: base + "/repos/loom/main", Kind: "repo"}},
		{checkout(base + "/repos/loom/worktrees/daemon"), Root{Name: "daemon", Repo: base + "/repos/loom/worktrees/daemon", Kind: "repo"}},
		{checkout(base + "/proj-worktrees/feat-x"), Root{Name: "feat-x", Repo: base + "/proj-worktrees/feat-x", Kind: "repo"}},
		{checkout(base + "/proj"), Root{Name: "proj", Repo: base + "/proj", Kind: "repo"}},
		{base + "/proj/sub", Root{Name: "sub", Kind: "folder"}},
		{base + "/notes/main", Root{Name: "main", Kind: "folder"}},
	}
	for _, c := range cases {
		os.MkdirAll(c.path, 0755)
		got, err := MakeRoot(c.path)
		c.want.Path = c.path
		if err != nil || got != c.want {
			t.Errorf("MakeRoot(%s) = %+v %v, want %+v", c.path, got, err, c.want)
		}
	}
	w := Workspace{Roots: []Root{{Path: "/b/x", Kind: "worktree", Worktree: "x"}, {Path: "/a/main", Kind: "main"}, {Path: "/a/x", Kind: "worktree", Worktree: "x"}, {Path: "/a/a", Kind: "worktree", Worktree: "a"}}}
	tasks := w.Tasks()
	if len(tasks) != 2 || tasks[0].Name != "a" || tasks[1].Name != "x" || len(tasks[1].Roots) != 2 || tasks[1].Roots[0] != "/b/x" {
		t.Fatalf("tasks: %+v", tasks)
	}
	if got := (Workspace{}).Tasks(); got == nil || len(got) != 0 {
		t.Fatalf("no tasks: %#v", got)
	}
	if d := WorktreeDest("/r/repos/loom/main", "feat/a/b"); d != "/r/repos/loom/worktrees/feat-a-b" {
		t.Fatal(d)
	}
	if d := WorktreeDest("/r/proj", "feat/x"); d != "/r/proj-worktrees/feat-x" {
		t.Fatal(d)
	}
}

func TestStoreWritesAtomically(t *testing.T) {
	dir := t.TempDir()
	s := OpenAt(filepath.Join(dir, "loom", "workspaces.json"))
	_, w, err := s.CreateProject("a", dir)
	if err != nil || len(w.Roots) != 1 {
		t.Fatalf("%+v %v", w, err)
	}
	entries, err := os.ReadDir(filepath.Join(dir, "loom"))
	if err != nil || len(entries) != 2 || entries[0].Name() != "workspaces.json" || entries[1].Name() != "workspaces.json.lock" {
		t.Fatalf("store directory = %v, %v", entries, err)
	}
	if got, err := s.Get(w.ID); err != nil || got.Name != "default" {
		t.Fatalf("get: %+v %v", got, err)
	}
	if _, err := s.Get("nope"); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
}

func TestManualRootsPreservesPathBindings(t *testing.T) {
	base := t.TempDir()
	real, alias := filepath.Join(base, "folder"), filepath.Join(base, "alias")
	os.MkdirAll(real, 0755)
	os.Symlink(real, alias)
	previous := []Root{{Path: alias, Name: "old display", Kind: KindFolder}}
	merged, err := ManualRoots([]string{real, alias}, previous)
	if err != nil || len(merged) != 1 || merged[0].Path != alias {
		t.Fatalf("context root binding changed: %+v %v", merged, err)
	}
}

func TestManualRootsKeepsHistoricalAliasContexts(t *testing.T) {
	base := t.TempDir()
	real, alias, extra := filepath.Join(base, "folder"), filepath.Join(base, "alias"), filepath.Join(base, "extra")
	os.MkdirAll(real, 0755)
	os.MkdirAll(extra, 0755)
	os.Symlink(real, alias)
	previous := []Root{{Path: real, Name: "original", Kind: KindFolder}, {Path: alias, Name: "alias", Kind: KindFolder}}
	roots, err := ManualRoots([]string{real, alias, extra}, previous)
	if err != nil || len(roots) != 3 || roots[0].Path != real || roots[1].Path != alias {
		t.Fatalf("historical paths removed %+v %v", roots, err)
	}
	store := OpenAt(filepath.Join(base, "workspaces.json"))
	if err := stateKind.Write(store.path, file{Version: stateKind.Current, Projects: []Project{{ID: "p", Name: "p", Path: real, Roots: previous}}, Workspaces: []Workspace{{ID: "w", ProjectID: "p", Name: "old"}}}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.AddProjectRoot("p", extra); err != nil {
		t.Fatal(err)
	}
	updated, err := store.Get("w")
	if err != nil || len(updated.Roots) != 3 || updated.Roots[1].Path != alias {
		t.Fatalf("historical identities not preserved: %+v %v", updated, err)
	}

	newRoots, err := ManualRoots([]string{real, alias}, nil)
	if err != nil || len(newRoots) != 1 {
		t.Fatalf("new aliases not deduplicated %+v %v", newRoots, err)
	}
}
