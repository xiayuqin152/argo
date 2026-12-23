package workspace

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"loom/internal/discover"
	"loom/internal/statefile/statefiletest"
)

func TestWorkspaceSnapshotDoesNotMixTwoStoreWrites(t *testing.T) {
	path := filepath.Join(t.TempDir(), "workspaces.json")
	wt := t.TempDir()
	statefiletest.Write(t, path, []byte(fmt.Sprintf(`{"version":3,"projects":[{"id":"p","roots":[{"path":%q,"kind":"worktree","worktree":"topic"}]}],"workspaces":[{"id":"w","projectId":"p","name":"before"}]}`, wt)))
	reader, writer := OpenAt(path), OpenAt(path)
	// Pause the read-only decode between reading workspaces and task groups.
	k := *stateKind
	k.Steps = slices.Clone(k.Steps)
	k.Steps[0].Up = func(raw []byte) ([]byte, error) {
		if _, err := writer.Update("w", ptr("after"), nil); err != nil {
			t.Fatal(err)
		}
		if _, err := writer.SetTaskOf("w", wt, "assigned"); err != nil {
			t.Fatal(err)
		}
		return raw, nil
	}
	reader.kind = &k
	got, err := reader.GetReadOnly("w")
	if err != nil || got.Name != "after" || got.TaskOf[wt] != "assigned" {
		t.Fatalf("snapshot: name = %q, assignments = %v, error = %v", got.Name, got.TaskOf, err)
	}
}

func TestWorkspaceViewsShareOneLookupPerProject(t *testing.T) {
	s, first, second, third := lineageFixture(t)
	for _, id := range []string{second.ID, third.ID} {
		if _, err := s.SetParent(id, first.ID); err != nil {
			t.Fatal(err)
		}
	}
	linked := t.TempDir()
	calls := 0
	s.SetLinked(func(p Project) []Root {
		calls++
		if !s.mu.TryLock() {
			t.Error("query held the store lock during linked lookup")
		} else {
			s.mu.Unlock()
		}
		return append(p.Roots, Root{Path: linked, Kind: "worktree", Worktree: "topic", Linked: p.Path})
	})
	for _, list := range []func() ([]Workspace, uint64, error){s.ListWithRevision, s.ListReadOnlyWithRevision} {
		calls = 0
		got, _, err := list()
		if err != nil || len(got) != 3 || len(got[0].Roots) != 2 || len(got[1].Roots) != 2 {
			t.Fatalf("list = %+v, %v", got, err)
		}
		if calls != 1 {
			t.Errorf("listed one project with %d linked lookups", calls)
		}
		got[0].Roots[1].Path = "edited"
		if got[1].Roots[1].Path != linked {
			t.Fatal("sibling workspaces share mutable roots")
		}
	}
	calls = 0
	children, err := s.Children(first.ID)
	if err != nil || len(children) != 2 || children[0].ID != second.ID || children[1].ID != third.ID || calls != 1 {
		t.Errorf("children = %+v, %v, linked lookups = %d", children, err, calls)
	}
	calls = 0
	plan, err := s.ProjectRootRemovalPlan(first.ProjectID, first.Path)
	if err != nil || len(plan.Tasks) != 1 || len(plan.Tasks[0].Workspaces) != 3 {
		t.Fatalf("plan = %+v, %v", plan, err)
	}
	refs := plan.Tasks[0].Workspaces
	if calls != 1 || refs[0].ID != first.ID || refs[1].ID != second.ID || refs[2].ID != third.ID {
		t.Errorf("plan linked lookups = %d, workspaces = %+v", calls, refs)
	}
}

func TestWorkspaceEditLeavesUnrelatedCheckoutAlone(t *testing.T) {
	s := OpenAt(filepath.Join(t.TempDir(), "workspaces.json"))
	_, w, err := s.CreateProject("active", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	other, _, err := s.CreateProject("other", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	real, err := filepath.EvalSymlinks(other.Path)
	if err != nil {
		t.Fatal(err)
	}
	gitIn(t, real, "init", "-q")
	original := inspect
	inspect = func(path string) (discover.Checkout, error) {
		if path == real {
			t.Errorf("editing %s inspected %s", w.ID, path)
		}
		return original(path)
	}
	defer func() { inspect = original }()
	if _, err := s.SetWorkspacePinned(w.ID, true, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Update(w.ID, ptr("renamed"), nil); err != nil {
		t.Fatal(err)
	}
	saved, err := s.GetProjectReadOnly(other.ID)
	if err != nil || saved.Roots[0].Kind != KindFolder {
		t.Fatalf("unrelated saved roots = %+v, %v", saved.Roots, err)
	}
}

func TestWorkspaceLayoutDoesNotRecoverTaskGroups(t *testing.T) {
	s := OpenAt(filepath.Join(t.TempDir(), "workspaces.json"))
	_, w, err := s.CreateProject("project", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	path := s.taskGroupsPath()
	bad := []byte(`{"version":1,"projects":[]}`)
	statefiletest.Write(t, path, bad)
	if _, err := s.SetWorkspacePinned(w.ID, true, ""); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, bad) {
		t.Fatalf("layout edit moved unrelated task groups: %q, %v", got, err)
	}
}

func TestWorkspaceRemovalPlanIsReadOnly(t *testing.T) {
	dir, root := t.TempDir(), t.TempDir()
	path := filepath.Join(dir, "workspaces.json")
	raw := []byte(fmt.Sprintf(`{"version":3,"projects":[{"id":"p","path":%q,"roots":[{"path":%q}]}],"workspaces":[{"id":"w","projectId":"p"}]}`, root, root))
	statefiletest.Write(t, path, raw)
	s := OpenAt(path)
	plan, err := s.ProjectRootRemovalPlan("p", root)
	if err != nil || plan.Path != root || plan.Revision == "" {
		t.Fatalf("preview = %+v, %v", plan, err)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 || !bytes.Equal(statefiletest.Read(t, path), raw) {
		t.Errorf("removal preview changed the legacy store: %v, %v", entries, err)
	}
	// A damaged grouping file cannot give the same reliable task plan.
	groups := s.taskGroupsPath()
	bad := []byte(`{"version":1,"projects":[]}`)
	statefiletest.Write(t, groups, bad)
	if _, err := s.ProjectRootRemovalPlan("p", root); err == nil {
		t.Error("preview accepted damaged task groups")
	}
	if _, err := s.RemoveProjectRoot("p", root, plan.Revision); err == nil {
		t.Error("removal accepted damaged task groups")
	}
	if got, err := os.ReadFile(groups); err != nil || !bytes.Equal(got, bad) {
		t.Fatalf("removal moved damaged task groups: %q, %v", got, err)
	}
	if err := os.Remove(groups); err != nil {
		t.Fatal(err)
	}
	if p, err := s.RemoveProjectRoot("p", root, plan.Revision); err != nil || len(p.Roots) != 0 {
		t.Fatalf("removal after repair = %+v, %v", p, err)
	}
}

func TestWorkspaceLockRejectsReplaceableSymlink(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "workspaces.json")
	raw := []byte(`{"version":5,"projects":[{"id":"p"}],"workspaces":[{"id":"w","projectId":"p","name":"original"}]}`)
	statefiletest.Write(t, path, raw)
	// A lock that follows the document would switch inodes at every rename.
	if err := os.Symlink(path, path+".lock"); err != nil {
		t.Fatal(err)
	}
	s := OpenAt(path)
	if w, err := s.Get("w"); err != nil || w.Name != "original" {
		t.Fatalf("ordinary query required a lock: %+v, %v", w, err)
	}
	if _, err := s.Update("w", ptr("changed"), nil); err == nil {
		t.Error("write followed a symlink lock")
	}
	if got := statefiletest.Read(t, path); !bytes.Equal(got, raw) {
		t.Errorf("write changed the document: %s", got)
	}
	if err := os.Remove(path + ".lock"); err != nil {
		t.Fatal(err)
	}
	if w, err := s.Update("w", ptr("retry"), nil); err != nil || w.Name != "retry" {
		t.Fatalf("retry after repairing lock = %+v, %v", w, err)
	}
}

func TestWorkspaceUpdateRespectsReadOnlyDirectoryMode(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("requires directory write permissions to be enforced")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "workspaces.json")
	s := OpenAt(path)
	_, w, err := s.CreateProject("project", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	before := statefiletest.Read(t, path)
	if err := os.Chmod(dir, 0555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0700) })
	if _, err := s.Update(w.ID, ptr("changed"), nil); !errors.Is(err, os.ErrPermission) {
		t.Errorf("update in 0555 directory = %v, want permission error", err)
	}
	info, err := os.Stat(dir)
	if err != nil || info.Mode().Perm() != 0555 || !bytes.Equal(statefiletest.Read(t, path), before) {
		t.Fatalf("update changed the read-only directory or its workspace: %+v, %v", info, err)
	}
}

func TestWorkspaceIncompatibleQueryDoesNotRequireLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "workspaces.json")
	raw := []byte(`{"version":6,"projects":[{"id":"p"}],"workspaces":[{"id":"w","projectId":"p","name":"future"}]}`)
	statefiletest.Write(t, path, raw)
	if err := os.Mkdir(path+".lock", 0700); err != nil {
		t.Fatal(err)
	}
	s := OpenAt(path)
	if w, err := s.Get("w"); err != nil || w.Name != "future" {
		t.Fatalf("read-only schema query = %q, %v", w.Name, err)
	}
	if _, err := s.Update("w", ptr("changed"), nil); err == nil {
		t.Fatal("update succeeded without locking")
	}
	if !bytes.Equal(statefiletest.Read(t, path), raw) {
		t.Fatal("changed future workspace data")
	}
}

func TestTaskGroupFailurePreservesDataAndAllowsRetry(t *testing.T) {
	dir := t.TempDir()
	s := OpenAt(filepath.Join(dir, "workspaces.json"))
	_, w, err := s.CreateProject("project", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	wt := t.TempDir()
	denyWrite := false
	s.SetLinked(func(p Project) []Root {
		// Revoke access after the transaction has loaded the saved groups.
		if denyWrite {
			if err := os.Chmod(dir, 0555); err != nil {
				t.Fatal(err)
			}
		}
		return append(p.Roots, Root{Path: wt, Kind: discover.KindWorktree, Worktree: "topic"})
	})
	path := s.taskGroupsPath()
	before := s.Revision()
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetReadOnly(w.ID); err == nil {
		t.Fatal("preview accepted an unreadable task group file")
	}
	if _, err := s.SetTaskOf(w.ID, wt, "assigned"); err == nil {
		t.Fatal("assignment succeeded over an unreadable file")
	}
	if _, err := s.RetireTask(w.ID, "topic"); err == nil {
		t.Fatal("retired an automatic group without knowing the saved assignment")
	}
	if s.Revision() != before {
		t.Fatal("failed assignment advanced the revision")
	}
	if _, err := s.Get(w.ID); err != nil {
		t.Fatalf("ordinary view unavailable: %v", err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	raw := []byte(`{"version":1,"projects":[]}`)
	statefiletest.Write(t, path, raw)
	if _, err := s.GetReadOnly(w.ID); err == nil || !bytes.Equal(statefiletest.Read(t, path), raw) {
		t.Fatalf("preview of malformed groups = %v", err)
	}
	if _, err := s.Get(w.ID); err != nil {
		t.Fatal(err)
	}
	backups := statefiletest.Siblings(t, path, ".invalid-")
	if len(backups) != 1 || !bytes.Equal(statefiletest.Read(t, backups[0]), raw) {
		t.Fatalf("quarantined groups = %v", backups)
	}
	if _, err := s.SetTaskOf(w.ID, wt, "assigned"); err != nil {
		t.Fatal(err)
	}
	if got := s.Revision(); got != before+1 {
		t.Errorf("assignment revision = %d, want %d", got, before+1)
	}
	if saved, err := OpenAt(s.path).GetReadOnly(w.ID); err != nil || saved.TaskOf[wt] != "assigned" {
		t.Fatalf("saved assignment = %v, %v", saved.TaskOf, err)
	}
	if os.Geteuid() == 0 {
		return // root can still replace files in a read-only directory
	}
	saved, rev := statefiletest.Read(t, path), s.Revision()
	t.Cleanup(func() { os.Chmod(dir, 0700) })
	denyWrite = true
	_, err = s.SetTaskOf(w.ID, wt, "changed")
	denyWrite = false
	if !errors.Is(err, os.ErrPermission) || !bytes.Equal(statefiletest.Read(t, path), saved) {
		t.Fatalf("failed assignment changed the file or returned %v", err)
	}
	if st, err := os.Stat(dir); err != nil || st.Mode().Perm() != 0555 {
		t.Fatalf("assignment changed the directory mode: %v, %v", st, err)
	}
	if got, err := s.GetReadOnly(w.ID); err != nil || got.TaskOf[wt] != "assigned" || s.Revision() != rev {
		t.Fatalf("view after failed write = %v, revision = %d, error = %v", got.TaskOf, s.Revision(), err)
	}
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if got, err := s.SetTaskOf(w.ID, wt, "changed"); err != nil || got.TaskOf[wt] != "changed" {
		t.Fatalf("assignment after repair = %v, %v", got.TaskOf, err)
	}
}

// A project owns its checkouts. Adding workspaces to it should not multiply
// filesystem probes or linked-worktree lookups.
func BenchmarkWorkspaceTransactions(b *testing.B) {
	dir := b.TempDir()
	s := OpenAt(filepath.Join(dir, "workspaces.json"))
	f := file{Version: stateKind.Current}
	var paths []string
	for i := range 8 {
		p := Project{ID: fmt.Sprintf("p%d", i)}
		for j := range 25 {
			path := filepath.Join(dir, fmt.Sprintf("%s-%d", p.ID, j))
			if err := os.Mkdir(path, 0700); err != nil {
				b.Fatal(err)
			}
			paths = append(paths, path)
			p.Roots = append(p.Roots, Root{Path: path, Name: filepath.Base(path), Kind: KindFolder})
		}
		p.Path = p.Roots[0].Path
		f.Projects = append(f.Projects, p)
		for j := range 8 {
			id := fmt.Sprintf("%s-w%d", p.ID, j)
			f.Workspaces = append(f.Workspaces, Workspace{ID: id, ProjectID: p.ID, Name: id})
		}
	}
	if err := stateKind.Write(s.path, f); err != nil {
		b.Fatal(err)
	}
	calls := 0
	s.SetLinked(func(p Project) []Root {
		calls++
		return append(p.Roots, Root{Path: p.Path + "-linked", Kind: "worktree", Worktree: "topic", Linked: p.Path})
	})
	for _, bench := range []struct {
		name string
		run  func() error
	}{
		{"ManualRoots", func() error { _, err := ManualRoots(paths, nil); return err }},
		{"ColdList", func() error {
			fresh := &Store{path: s.path, linked: s.linked}
			_, err := fresh.List()
			return err
		}},
		{"List", func() error { _, err := s.List(); return err }},
		{"ListReadOnly", func() error { _, _, err := s.ListReadOnlyWithRevision(); return err }},
		{"Plan", func() error { _, err := s.ProjectRootRemovalPlan("p0", paths[0]); return err }},
		{"Rename", func() error { name := "renamed"; _, err := s.Update("p0-w0", &name, nil); return err }},
	} {
		b.Run(bench.name, func(b *testing.B) {
			calls = 0
			for b.Loop() {
				if err := bench.run(); err != nil {
					b.Fatal(err)
				}
			}
			b.ReportMetric(float64(calls)/float64(b.N), "linked/op")
		})
	}
}
