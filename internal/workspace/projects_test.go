package workspace

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"

	"loom/internal/discover"
)

func TestProjectRootNamesFollowCurrentCheckoutOnRead(t *testing.T) {
	base := t.TempDir()
	main := filepath.Join(base, "orders", "main")
	if err := os.MkdirAll(main, 0700); err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", main}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	git("init", "-q", "-b", "main")
	git("-c", "user.name=test", "-c", "user.email=test@invalid", "commit", "--allow-empty", "-qm", "base")
	file := filepath.Join(base, "store", "workspaces.json")
	s := OpenAt(file)
	p, w, err := s.CreateProject("项目", main)
	if err != nil || p.Roots[0].Name != "main" {
		t.Fatalf("registration: %+v %v", p, err)
	}
	// An old saved display value is deliberately wrong. Reading derives it
	// from current Git metadata without a migration or a write to the store.
	f, unlock, err := s.beginUpdate()
	if err != nil {
		t.Fatal(err)
	}
	f.Projects[0].Roots[0].Name = "/old/display/path"
	err = s.write(f)
	unlock()
	if err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(file)
	git("worktree", "add", "-qb", "revamp", filepath.Join(base, "orders", "worktrees", "revamp"))
	p, err = s.GetProject(p.ID)
	if err != nil || p.Roots[0].Name != "orders" || p.Roots[0].Path != main {
		t.Fatalf("project read: %+v %v", p, err)
	}
	projects, err := s.Projects()
	if err != nil || projects[0].Roots[0].Name != "orders" {
		t.Fatalf("project list: %+v %v", projects, err)
	}
	got, err := s.Get(w.ID)
	if err != nil || got.Roots[0].Name != "orders" {
		t.Fatalf("workspace read: %+v %v", got, err)
	}
	list, err := s.List()
	if err != nil || list[0].Roots[0].Name != "orders" || len(list[0].Roots) != 1 {
		t.Fatalf("workspace list: %+v %v", list, err)
	}
	after, _ := os.ReadFile(file)
	if !bytes.Equal(before, after) {
		t.Fatal("read rewrote old records")
	}
}

func TestProjectCanonicalDirectoriesAndIndependentWorkspaces(t *testing.T) {
	base := t.TempDir()
	first, next := filepath.Join(base, "first"), filepath.Join(base, "next")
	os.Mkdir(first, 0700)
	os.Mkdir(next, 0700)
	file := filepath.Join(base, "data", "workspaces.json")
	s := OpenAt(file)
	p, a, err := s.CreateProject("项目", first)
	if err != nil {
		t.Fatal(err)
	}
	b, err := s.Create("需求 B", p.ID)
	if err != nil || a.ID == b.ID || !reflect.DeepEqual(a.Roots, b.Roots) {
		t.Fatalf("independent: %+v %v", b, err)
	}
	if _, err := s.UpdateProject(p.ID, nil, &next); err == nil {
		t.Fatal("default implicitly authorized an unregistered directory")
	}
	if _, _, err := s.AddProjectRoot(p.ID, next); err != nil {
		t.Fatal(err)
	}
	name := "项目更名"
	if _, err := s.UpdateProject(p.ID, &name, &next); err != nil {
		t.Fatal(err)
	}
	for _, old := range []Workspace{a, b} {
		got, err := s.Get(old.ID)
		if err != nil || got.Path != next || len(got.Roots) != 2 || got.Roots[0].Path != first || got.Name != old.Name || got.Updated != old.Updated {
			t.Fatalf("shared view: %+v %v", got, err)
		}
	}
	c, err := s.Create("新需求", p.ID)
	if err != nil || c.Path != next || len(c.Roots) != 2 {
		t.Fatalf("new session: %+v %v", c, err)
	}
	if _, err := s.Update(a.ID, ptr("仅工作区改名"), nil); err != nil {
		t.Fatal(err)
	}
	p, _ = s.GetProject(p.ID)
	if p.Name != name {
		t.Fatal("workspace rename changed project")
	}
	data, _ := os.ReadFile(file)
	var saved struct {
		Version    int
		Projects   []Project
		Workspaces []map[string]json.RawMessage
	}
	if err := json.Unmarshal(data, &saved); err != nil {
		t.Fatal(err)
	}
	if saved.Version != 5 || len(saved.Projects[0].Roots) != 2 {
		t.Fatalf("schema: %s", data)
	}
	for _, w := range saved.Workspaces {
		for _, key := range []string{"roots", "container", "path", "hiddenTasks"} {
			if _, ok := w[key]; ok {
				t.Fatalf("workspace persisted a project field: %s", key)
			}
		}
	}
	reopened := OpenAt(file)
	list, err := reopened.List()
	if err != nil || len(list) != 3 || list[1].ID != b.ID || list[1].Path != next {
		t.Fatalf("restart: %+v %v", list, err)
	}
	after, _ := os.ReadFile(file)
	if !bytes.Equal(data, after) {
		t.Fatal("reading rewrote the store")
	}
	if err := s.DeleteProject(p.ID); err == nil {
		t.Fatal("deleted nonempty project")
	}
	for _, w := range list {
		if err := s.Delete(w.ID); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.Create("空项目再添加", p.ID); err != nil {
		t.Fatal(err)
	}
}

func TestProjectRegistersRenamedDirectoryWithExactPath(t *testing.T) {
	base := t.TempDir()
	oldPath := filepath.Join(base, "original")
	newPath := filepath.Join(base, " checkout ")
	if err := os.Mkdir(oldPath, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(base, "workspaces.json")
	s := OpenAt(path)
	p, w, err := s.CreateProject("project", oldPath)
	if err != nil || w.Name != "default" {
		t.Fatalf("first workspace = %+v, %v", w, err)
	}
	if err := os.Rename(oldPath, newPath); err != nil {
		t.Fatal(err)
	}
	if got, err := s.Get(w.ID); err != nil || got.Path != oldPath || len(got.Roots) != 1 || got.Roots[0].Path != oldPath {
		t.Fatalf("saved identity after directory rename = %+v, %v", got, err)
	}
	if _, err := s.UpdateProject(p.ID, nil, &newPath); !errors.Is(err, ErrInvalid) {
		t.Fatalf("default directory before registration: %v", err)
	}
	if _, selected, err := s.AddProjectRoot(p.ID, newPath); err != nil || selected != newPath {
		t.Fatalf("registered path = %q, %v", selected, err)
	}
	if _, err := s.UpdateProject(p.ID, nil, &newPath); err != nil {
		t.Fatal(err)
	}
	plan, err := s.ProjectRootRemovalPlan(p.ID, oldPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.RemoveProjectRoot(p.ID, oldPath, plan.Revision); err != nil {
		t.Fatal(err)
	}
	got, err := OpenAt(path).Get(w.ID)
	if err != nil || got.ID != w.ID || got.Name != "default" || got.Path != newPath || len(got.Roots) != 1 || got.Roots[0].Path != newPath {
		t.Fatalf("workspace after re-registering the directory = %+v, %v", got, err)
	}
	for _, name := range []string{"checkout ", " checkout", "checkout"} {
		sibling := filepath.Join(base, name)
		if err := os.Mkdir(sibling, 0700); err != nil {
			t.Fatal(err)
		}
		if _, err := got.Resolve(sibling); !errors.Is(err, ErrForbidden) {
			t.Errorf("Resolve(%q) = %v, want ErrForbidden", sibling, err)
		}
		if _, err := discover.ParseRoots([]string{sibling}, got.Paths()); !errors.Is(err, discover.ErrNotAllowed) {
			t.Errorf("roots %q = %v, want ErrNotAllowed", sibling, err)
		}
	}
	if selected, err := discover.ParseRoots([]string{newPath}, got.Paths()); err != nil || len(selected) != 1 || selected[0] != newPath {
		t.Fatalf("exact roots selection = %q, %v", selected, err)
	}
}

// D68: another schema is opened read-only (older: nothing to show; newer:
// best effort), never refused at startup, and never rewritten.
func TestProjectOtherSchemasAreReadOnlyWithoutChangingBytes(t *testing.T) {
	for _, version := range []int{0, 1, 2, 6} {
		t.Run(fmt.Sprint(version), func(t *testing.T) {
			base := t.TempDir()
			file := filepath.Join(base, "workspaces.json")
			original := []byte(fmt.Sprintf(`{"version":%d,"projects":[{"id":"old-p","path":"/offline"}],"workspaces":[{"id":"old-w","roots":[{"path":"/offline","kind":"container"}],"container":"/offline"}]}`, version))
			os.WriteFile(file, original, 0600)
			s := OpenAt(file)
			if _, err := s.List(); err != nil {
				t.Fatalf("read refused: %v", err)
			}
			if _, err := s.Projects(); err != nil {
				t.Fatalf("projects refused: %v", err)
			}
			if _, _, err := s.CreateProject("new", base); err == nil {
				t.Fatal("create accepted unsupported schema")
			}
			after, _ := os.ReadFile(file)
			if !bytes.Equal(original, after) {
				t.Fatal("legacy file changed")
			}
		})
	}
}

func TestProjectFailedWritesAreAtomic(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("requires actual permission denial")
	}
	for _, existing := range []bool{false, true} {
		t.Run(fmt.Sprint(existing), func(t *testing.T) {
			base := t.TempDir()
			dir := filepath.Join(base, "store")
			os.Mkdir(dir, 0700)
			file := filepath.Join(dir, "workspaces.json")
			s := OpenAt(file)
			var p Project
			if existing {
				var err error
				p, _, err = s.CreateProject("原项目", base)
				if err != nil {
					t.Fatal(err)
				}
			}
			before, _ := os.ReadFile(file)
			extra := filepath.Join(base, "extra")
			os.Mkdir(extra, 0700)
			os.Chmod(dir, 0500)
			defer os.Chmod(dir, 0700)
			if p, w, err := s.CreateProject("失败项目", base); err == nil || p.ID != "" || w.ID != "" {
				t.Fatal("failed creation exposed an identity")
			}
			if existing {
				name := "失败编辑"
				if _, err := s.UpdateProject(p.ID, &name, nil); err == nil {
					t.Fatal("rename succeeded")
				}
				if _, err := s.Create("失败需求", p.ID); err == nil {
					t.Fatal("workspace create succeeded")
				}
				if _, _, err := s.AddProjectRoot(p.ID, extra); err == nil {
					t.Fatal("append succeeded")
				}
				unchanged, _ := s.GetProject(p.ID)
				if len(unchanged.Roots) != 1 || unchanged.Name != "原项目" {
					t.Fatal("failed save changed view")
				}
			}
			after, _ := os.ReadFile(file)
			if !bytes.Equal(before, after) {
				t.Fatal("failed save changed original")
			}
			os.Chmod(dir, 0700)
			entries, _ := os.ReadDir(dir)
			for _, entry := range entries {
				if entry.Name() != "workspaces.json" && entry.Name() != "workspaces.json.lock" {
					t.Fatalf("temporary file leaked: %s", entry.Name())
				}
			}
		})
	}
}

func ptr[T any](v T) *T { return &v }
