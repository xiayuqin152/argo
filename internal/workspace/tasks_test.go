package workspace

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestCreatedTaskFocusesOnlyItsCreatingWorkspace(t *testing.T) {
	base := t.TempDir()
	s := OpenAt(filepath.Join(base, "store", "workspaces.json"))
	p, first, err := s.CreateProject("项目", base)
	if err != nil {
		t.Fatal(err)
	}
	sibling, err := s.Create("另一个需求", p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Update(first.ID, nil, &[]string{base}); err != nil {
		t.Fatal(err)
	}
	var roots []Root
	for _, repo := range []string{"orders", "billing"} {
		path := filepath.Join(base, repo, "revamp")
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
		roots = append(roots, Root{Path: path, Name: repo + " · revamp", Kind: "worktree", Worktree: "revamp", Repo: repo})
	}
	got, err := s.FinishTask(first.ID, "revamp", roots, true, nil, "create-revamp")
	want := []string{base, roots[0].Path, roots[1].Path}
	if err != nil || !reflect.DeepEqual(got.Focus, want) {
		t.Fatalf("created task focus: %+v %v", got.Focus, err)
	}
	got, err = OpenAt(s.path).Get(first.ID)
	if err != nil || !reflect.DeepEqual(got.Focus, want) {
		t.Fatalf("focus after reopening: %+v %v", got.Focus, err)
	}
	other, err := s.Get(sibling.ID)
	if err != nil || len(other.Focus) != 0 || len(other.TaskRoots("revamp")) != 2 {
		t.Fatalf("sibling project membership/focus: %+v %v", other, err)
	}
	if _, err := s.FinishTask(first.ID, "revamp", roots, true, nil, ""); err == nil {
		t.Fatal("duplicate task unexpectedly succeeded")
	}
	got, _ = s.Get(first.ID)
	if !reflect.DeepEqual(got.Focus, want) {
		t.Fatalf("failed duplicate changed focus: %v", got.Focus)
	}

	// Moving one checkout from the sibling workspace must not let a
	// reload claim both groups with the original creation request.
	if _, err := s.SetTaskOf(sibling.ID, roots[0].Path, "manual"); err != nil {
		t.Fatal(err)
	}
	got, err = OpenAt(s.path).Get(first.ID)
	if err != nil {
		t.Fatal(err)
	}
	if tasks := got.Tasks(); len(tasks) != 2 || tasks[0].Name != "manual" || tasks[0].Nonce != "" || tasks[1].Nonce != "create-revamp" {
		t.Fatalf("creation nonce after regrouping: %+v", tasks)
	}
}

func TestRepoRootsNormalisesIDs(t *testing.T) {
	w := Workspace{Roots: []Root{
		{Path: "/c", Kind: "folder"},
		{Path: "/c/repos/a/main", Repo: "a", Kind: "main"},
		{Path: "/c/repos/a/worktrees/t", Repo: "a", Kind: "worktree", Worktree: "t"},
		{Path: "/x/svc", Repo: "svc", Kind: "repo"},
		{Path: "/y/svc", Repo: "svc", Kind: "repo"},
		{Path: "/notes", Kind: "folder"},
	}}
	got, err := w.RepoRoots([]string{"a", "/c/repos/a/main/", "/x/svc"})
	if err != nil || len(got) != 2 || got[0].Path != "/c/repos/a/main" || got[1].Path != "/x/svc" {
		t.Fatalf("%+v %v", got, err)
	}
	for _, tc := range []struct {
		ids  []string
		want error
	}{
		{[]string{"svc"}, ErrInvalid}, // ambiguous
		{[]string{"nope"}, ErrInvalid},
		{nil, ErrInvalid},
		{[]string{"/notes"}, ErrForbidden},                 // not a repository
		{[]string{"/c/repos/a/worktrees/t"}, ErrForbidden}, // a worktree is not a repo id
		{[]string{"/c/repos/a/main/../../b"}, ErrForbidden},
	} {
		if _, err := w.RepoRoots(tc.ids); !errors.Is(err, tc.want) {
			t.Errorf("%v: %v, want %v", tc.ids, err, tc.want)
		}
	}
}

func TestRetiredNamesAndSuggestion(t *testing.T) {
	r := OpenRetiredAt(filepath.Join(t.TempDir(), "loom", "retired-tasks.json"))
	if has, err := r.Has("t1"); err != nil || has {
		t.Fatal(has, err)
	}
	for _, n := range []string{"t1", "t1-2", "t1"} {
		if err := r.Add(n); err != nil {
			t.Fatal(err)
		}
	}
	if has, _ := r.Has("t1"); !has {
		t.Fatal("t1 not retired")
	}
	taken := func(n string) bool { h, _ := r.Has(n); return h }
	if s := Suggest("t1", taken); s != "t1-3" {
		t.Fatalf("suggest %q", s)
	}
	if s := Suggest("x", func(string) bool { return true }); s != "" {
		t.Fatalf("all taken: %q", s)
	}
}

func TestChangesUsesRepositoryDisplayName(t *testing.T) {
	roots := []Root{
		{Path: t.TempDir(), Repo: "/repos/orders/main", Name: "orders · feature", Worktree: "feature", Kind: "worktree"},
		{Path: t.TempDir(), Repo: "/repos/billing/main", Name: "billing · feature", Worktree: "feature", Kind: "worktree"},
	}
	got := Changes(context.Background(), roots)
	if len(got) != 2 || got[0].Name != "orders" || got[1].Name != "billing" {
		t.Fatalf("repository names: %+v", got)
	}
}

// D65: a task created from the page conflicts with saved directories only.
// Its new worktree may already show as a linked worktree of the repository
// when FinishTask runs, and that must not make it a conflict.
func TestFinishTaskIgnoresLinkedViewRoots(t *testing.T) {
	dir := t.TempDir()
	repo := filepath.Join(dir, "repo")
	if err := os.MkdirAll(repo, 0o700); err != nil {
		t.Fatal(err)
	}
	s := OpenAt(filepath.Join(dir, "workspaces.json"))
	p, w, err := s.CreateProject("p", repo)
	if err != nil {
		t.Fatal(err)
	}
	wt := Root{Path: filepath.Join(dir, "wt"), Name: "repo · t", Repo: repo, Kind: "worktree", Worktree: "t"}
	s.SetLinked(func(p Project) []Root {
		return append(append([]Root{}, p.Roots...), Root{Path: wt.Path, Name: wt.Name, Repo: wt.Repo, Kind: wt.Kind, Worktree: wt.Worktree, Linked: repo})
	})
	if v, _ := s.Get(w.ID); len(v.TaskRoots("t")) != 1 {
		t.Fatalf("the view shows the linked worktree: %+v", v.Roots)
	}
	if _, err := s.FinishTask(w.ID, "t", []Root{wt}, true, nil, ""); err != nil {
		t.Fatalf("creating the task: %v", err)
	}
	saved, _ := s.GetProject(p.ID)
	if len(saved.Roots) != 2 || saved.Roots[1].Path != wt.Path || saved.Roots[1].Linked != "" {
		t.Fatalf("saved roots %+v", saved.Roots)
	}
	if _, err := s.FinishTask(w.ID, "t", []Root{wt}, true, nil, ""); !errors.Is(err, ErrConflict) {
		t.Fatalf("a saved task of that name still conflicts: %v", err)
	}
}
