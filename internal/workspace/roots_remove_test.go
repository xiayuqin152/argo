package workspace

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	pathutil "loom/internal/paths"
)

func TestProjectRootRemovalPlanAndRemove(t *testing.T) {
	base := t.TempDir()
	main, next := filepath.Join(base, "main"), filepath.Join(base, "next")
	linked := filepath.Join(main, "nested", "feat")
	for _, dir := range []string{main, next, linked} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	marker := filepath.Join(main, "keep.txt")
	if err := os.WriteFile(marker, []byte("physical data stays\n"), 0600); err != nil {
		t.Fatal(err)
	}
	storePath := filepath.Join(base, "state", "workspaces.json")
	s := OpenAt(storePath)
	p, first, err := s.CreateProject("项目", main)
	if err != nil {
		t.Fatal(err)
	}
	second, err := s.Create("另一个工作区", p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.AddProjectRoot(p.ID, next); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Update(first.ID, nil, &[]string{main, next}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Update(second.ID, nil, &[]string{next}); err != nil {
		t.Fatal(err)
	}
	other, _, err := s.CreateProject("同路径的另一个项目", main)
	if err != nil {
		t.Fatal(err)
	}
	s.SetLinked(func(project Project) []Root {
		roots := append([]Root{}, project.Roots...)
		if project.ID == p.ID {
			for _, root := range project.Roots {
				if pathutil.SameDir(root.Path, main) {
					roots = append(roots, Root{Path: linked, Name: "main · feat", Repo: "main", Kind: "worktree", Worktree: "feat", Linked: root.Path})
				}
			}
		}
		return roots
	})
	alias := filepath.Join(base, "main-alias")
	if err := os.Symlink(main, alias); err != nil {
		t.Fatal(err)
	}
	beforePlan, err := os.ReadFile(storePath)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := s.ProjectRootRemovalPlan(p.ID, alias)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Path != main || plan.Context != "root:"+main || plan.DefaultPath != main || plan.NextDefaultPath != next || plan.Revision == "" {
		t.Fatalf("plan identity/default: %+v", plan)
	}
	if len(plan.Workspaces) != 1 || plan.Workspaces[0].ID != first.ID || !reflect.DeepEqual(plan.Workspaces[0].Focus, []string{next}) {
		t.Fatalf("focus plan: %+v", plan.Workspaces)
	}
	if len(plan.Tasks) != 1 || plan.Tasks[0].Name != "feat" || plan.Tasks[0].Path != linked || plan.Tasks[0].Context != "task:feat" || len(plan.Tasks[0].Workspaces) != 2 {
		t.Fatalf("task plan: %+v", plan.Tasks)
	}
	afterPlan, _ := os.ReadFile(storePath)
	if !bytes.Equal(beforePlan, afterPlan) {
		t.Fatal("reading the impact plan changed workspaces.json")
	}

	removed, err := s.RemoveProjectRoot(p.ID, alias, plan.Revision)
	if err != nil {
		t.Fatal(err)
	}
	if removed.Path != next || len(removed.Roots) != 1 || removed.Roots[0].Path != next {
		t.Fatalf("removed Project: %+v", removed)
	}
	for _, tc := range []struct {
		id    string
		focus []string
	}{{first.ID, []string{next}}, {second.ID, []string{next}}} {
		got, err := s.Get(tc.id)
		if err != nil || !reflect.DeepEqual(got.Focus, tc.focus) || got.Path != next || len(got.Tasks()) != 0 {
			t.Fatalf("Workspace %s after removal: %+v, %v", tc.id, got, err)
		}
	}
	untouched, err := s.GetProject(other.ID)
	if err != nil || len(untouched.Roots) != 1 || untouched.Roots[0].Path != main || untouched.Path != main {
		t.Fatalf("same-path Project changed: %+v, %v", untouched, err)
	}
	if data, err := os.ReadFile(marker); err != nil || string(data) != "physical data stays\n" {
		t.Fatalf("physical directory was touched: %q, %v", data, err)
	}

	// Removing the final member leaves a usable empty Project, not a stale Path.
	lastPlan, err := s.ProjectRootRemovalPlan(p.ID, next)
	if err != nil {
		t.Fatal(err)
	}
	empty, err := s.RemoveProjectRoot(p.ID, next, lastPlan.Revision)
	if err != nil || empty.Path != "" || empty.Roots == nil || len(empty.Roots) != 0 {
		t.Fatalf("empty Project: %+v, %v", empty, err)
	}
	newWorkspace, err := s.Create("空项目仍可新建", p.ID)
	if err != nil || newWorkspace.Path != "" || len(newWorkspace.Roots) != 0 {
		t.Fatalf("empty Project Workspace: %+v, %v", newWorkspace, err)
	}
	var saved struct{ Version int }
	data, err := os.ReadFile(storePath)
	if err != nil || json.Unmarshal(data, &saved) != nil || saved.Version != 5 {
		t.Fatalf("workspaces schema changed: %s, %v", data, err)
	}
}

func TestProjectRootRemovalPrefersRegisteredPathAfterSymlinkChange(t *testing.T) {
	base := t.TempDir()
	a, b, c := filepath.Join(base, "a"), filepath.Join(base, "b"), filepath.Join(base, "c")
	for _, dir := range []string{a, b, c} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	storePath := filepath.Join(base, "workspaces.json")
	s := OpenAt(storePath)
	p, w, err := s.CreateProject("项目", c)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.AddProjectRoots(p.ID, []string{a, b}); err != nil {
		t.Fatal(err)
	}
	// Put a third root first so an erroneous default switch is observable.
	if _, err := s.UpdateProject(p.ID, nil, &a); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Update(w.ID, nil, &[]string{a, b}); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(a); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(b, a); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(base, "alias")
	if err := os.Symlink(b, alias); err != nil {
		t.Fatal(err)
	}

	plan, err := s.ProjectRootRemovalPlan(p.ID, b)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Path != b || plan.Context != "root:"+b {
		t.Fatalf("plan selected the wrong registration: got %q (%q), want %q", plan.Path, plan.Context, b)
	}
	if plan.DefaultPath != a || plan.NextDefaultPath != a {
		t.Fatalf("plan changed the default: %q -> %q, want %q", plan.DefaultPath, plan.NextDefaultPath, a)
	}
	if len(plan.Workspaces) != 1 || plan.Workspaces[0].ID != w.ID || !reflect.DeepEqual(plan.Workspaces[0].Focus, []string{a}) {
		t.Fatalf("focus plan: %+v", plan.Workspaces)
	}

	before, err := os.ReadFile(storePath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.ProjectRootRemovalPlan(p.ID, alias); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "多个登记目录") {
		t.Fatalf("ambiguous alias plan error: %v", err)
	}
	if _, err := s.RemoveProjectRoot(p.ID, alias, plan.Revision); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "多个登记目录") {
		t.Fatalf("ambiguous alias removal error: %v", err)
	}
	if after, err := os.ReadFile(storePath); err != nil || !bytes.Equal(before, after) {
		t.Fatalf("ambiguous alias changed the Store: %v", err)
	}

	removed, err := s.RemoveProjectRoot(p.ID, b+string(filepath.Separator), plan.Revision)
	if err != nil || removed.Path != a || len(removed.Roots) != 2 || removed.Roots[0].Path != c || removed.Roots[1].Path != a {
		t.Fatalf("Project after removing B: %+v, %v", removed, err)
	}
	got, err := s.Get(w.ID)
	if err != nil || got.Path != a || !reflect.DeepEqual(got.Focus, []string{a}) {
		t.Fatalf("Workspace after removing B: %+v, %v", got, err)
	}
}

func TestProjectRootRemovalPlanRetainsSeparatelyRegisteredNestedTask(t *testing.T) {
	base := t.TempDir()
	main, other, nested := filepath.Join(base, "main"), filepath.Join(base, "other"), filepath.Join(base, "main", "worktrees", "nested")
	for _, dir := range []string{main, other, nested} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	s := OpenAt(filepath.Join(base, "workspaces.json"))
	p, w, err := s.CreateProject("项目", main)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.AddProjectRoot(p.ID, other); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.AddProjectRoot(p.ID, nested); err != nil {
		t.Fatal(err)
	}
	f, unlock, err := s.beginUpdate()
	if err != nil {
		t.Fatal(err)
	}
	f.Projects[0].Roots[2].Kind = "worktree"
	f.Projects[0].Roots[2].Worktree = "nested"
	err = s.write(f)
	unlock()
	if err != nil {
		t.Fatal(err)
	}
	plan, err := s.ProjectRootRemovalPlan(p.ID, main)
	if err != nil || len(plan.Tasks) != 1 || !plan.Tasks[0].Retained || plan.Tasks[0].Path != nested {
		t.Fatalf("nested task plan: %+v, %v", plan.Tasks, err)
	}
	removed, err := s.RemoveProjectRoot(p.ID, main, plan.Revision)
	if err != nil || removed.Path != other || len(removed.Roots) != 2 || removed.Roots[0].Path != other || removed.Roots[1].Path != nested {
		t.Fatalf("nested registration was removed: %+v, %v", removed, err)
	}
	got, err := s.Get(w.ID)
	if err != nil || len(got.Tasks()) != 1 || got.Tasks()[0].Roots[0] != nested {
		t.Fatalf("retained task disappeared: %+v, %v", got.Tasks(), err)
	}
	if info, err := os.Stat(main); err != nil || !info.IsDir() {
		t.Fatalf("physical parent removed: %v, %v", info, err)
	}
}

func TestProjectRootRemovalRefusesChangedPlan(t *testing.T) {
	for _, change := range []string{"root", "focus"} {
		t.Run(change, func(t *testing.T) {
			base := t.TempDir()
			a, b, c := filepath.Join(base, "a"), filepath.Join(base, "b"), filepath.Join(base, "c")
			for _, dir := range []string{a, b, c} {
				if err := os.Mkdir(dir, 0700); err != nil {
					t.Fatal(err)
				}
			}
			path := filepath.Join(base, "workspaces.json")
			s := OpenAt(path)
			p, w, err := s.CreateProject("项目", a)
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err := s.AddProjectRoot(p.ID, b); err != nil {
				t.Fatal(err)
			}
			plan, err := s.ProjectRootRemovalPlan(p.ID, a)
			if err != nil {
				t.Fatal(err)
			}
			if change == "root" {
				_, _, err = s.AddProjectRoot(p.ID, c)
			} else {
				_, err = s.Update(w.ID, nil, &[]string{a, b})
			}
			if err != nil {
				t.Fatal(err)
			}
			before, _ := os.ReadFile(path)
			if _, err := s.RemoveProjectRoot(p.ID, a, plan.Revision); !errors.Is(err, ErrConflict) || !strings.Contains(err.Error(), "重新读取影响计划") {
				t.Fatalf("stale plan error: %v", err)
			}
			after, _ := os.ReadFile(path)
			if !bytes.Equal(before, after) {
				t.Fatal("stale plan changed the Store")
			}
			current, err := s.GetProject(p.ID)
			wantRoots := 2
			if change == "root" {
				wantRoots = 3
			}
			if err != nil || len(current.Roots) != wantRoots || current.Path != a {
				t.Fatalf("stale plan changed Project: %+v, %v", current, err)
			}
		})
	}
}

func TestProjectRootRemovalRefusesActiveWriters(t *testing.T) {
	base := t.TempDir()
	a, b := filepath.Join(base, "a"), filepath.Join(base, "b")
	linked := filepath.Join(base, "linked-worktree")
	for _, dir := range []string{a, b, linked} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	path := filepath.Join(base, "workspaces.json")
	s := OpenAt(path)
	p, w, err := s.CreateProject("项目", a)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.AddProjectRoot(p.ID, b); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Update(w.ID, nil, &[]string{a}); err != nil {
		t.Fatal(err)
	}
	s.SetLinked(func(project Project) []Root {
		roots := append([]Root{}, project.Roots...)
		for _, root := range project.Roots {
			if pathutil.SameDir(root.Path, a) {
				roots = append(roots, Root{Path: linked, Name: "a · feat", Kind: "worktree", Worktree: "feat", Linked: root.Path})
			}
		}
		return roots
	})
	plan, err := s.ProjectRootRemovalPlan(p.ID, a)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Tasks) != 1 || plan.Tasks[0].Path != linked {
		t.Fatalf("linked worktree missing from plan: %+v", plan.Tasks)
	}
	oldWriters := WritersIn
	t.Cleanup(func() { WritersIn = oldWriters })
	WritersIn = func(path string) ([]string, error) {
		if pathutil.SameDir(path, linked) {
			return []string{"任务 worktree 写入者"}, nil
		}
		return nil, nil
	}
	before, _ := os.ReadFile(path)
	_, err = s.RemoveProjectRoot(p.ID, a, plan.Revision)
	var busy *ProjectRootWritersError
	if !errors.As(err, &busy) || !errors.Is(err, ErrConflict) || !strings.Contains(err.Error(), "任务 worktree 写入者") {
		t.Fatalf("active writer error: %v", err)
	}
	if after, _ := os.ReadFile(path); !bytes.Equal(before, after) {
		t.Fatal("active writer refusal changed the Store")
	}
	WritersIn = func(string) ([]string, error) { return nil, errors.New("task metadata unreadable") }
	if _, err := s.RemoveProjectRoot(p.ID, a, plan.Revision); err == nil || !strings.Contains(err.Error(), "task metadata unreadable") {
		t.Fatalf("writer read failure was not fail-closed: %v", err)
	}
	if after, _ := os.ReadFile(path); !bytes.Equal(before, after) {
		t.Fatal("writer read failure changed the Store")
	}
}
