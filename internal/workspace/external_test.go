package workspace

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"

	"loom/internal/discover"
	pathutil "loom/internal/paths"
)

func runGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
}

// External worktree records (2026-11-10): the Store keeps only the user's
// explicit choices; discovery never writes anything. These tests cover the
// scan-root set and the hidden → shown → adopted state machine.
func newExternalStore(t *testing.T) (*Store, string) {
	t.Helper()
	base := t.TempDir()
	repo := filepath.Join(base, "repo")
	if err := os.MkdirAll(repo, 0700); err != nil {
		t.Fatal(err)
	}
	runGit(t, repo, "init", "-q", "-b", "main")
	runGit(t, repo, "-c", "user.name=t", "-c", "user.email=t@invalid", "commit", "--allow-empty", "-qm", "base")
	s := OpenAt(filepath.Join(base, "store", "workspaces.json"))
	p, _, err := s.CreateProject("p", repo)
	if err != nil {
		t.Fatal(err)
	}
	return s, p.ID
}

func TestAdoptedWorktreePaths(t *testing.T) {
	s, id := newExternalStore(t)
	p, err := s.GetProject(id)
	if err != nil {
		t.Fatal(err)
	}
	other, _, err := s.CreateProject("other", p.Path)
	if err != nil {
		t.Fatal(err)
	}
	parent := t.TempDir()
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(parent, alias); err != nil {
		t.Fatal(err)
	}
	// The missing child models a stale registration; its existing parent is
	// enough to identify both spellings of the same protected checkout.
	wt := filepath.Join(parent, "missing", "worktree")
	for _, pid := range []string{id, other.ID} {
		if _, err := s.SetExternalWorktree(pid, filepath.Join(alias, "missing", "worktree"), ExternalAdopted); err != nil {
			t.Fatal(err)
		}
	}
	shown := filepath.Join(parent, "shown")
	if _, err := s.SetExternalWorktree(other.ID, shown, ExternalShown); err != nil {
		t.Fatal(err)
	}
	paths, err := s.AdoptedWorktreePaths()
	if err != nil || len(paths) != 1 || !paths[pathutil.Canonical(wt)] {
		t.Fatalf("all Projects' canonical adoptions: %v, %v", paths, err)
	}
	if _, err := s.SetExternalWorktree(id, filepath.Join(alias, "missing", "worktree"), ExternalHidden); err != nil {
		t.Fatal(err)
	}
	paths, err = s.AdoptedWorktreePaths()
	if err != nil || !paths[pathutil.Canonical(wt)] {
		t.Fatalf("another Project still protects the checkout: %v, %v", paths, err)
	}
	// A directory at the file path causes an I/O error, rather than the
	// Store's supported JSON quarantine/recovery behavior.
	if err := os.Remove(s.path); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(s.path, 0700); err != nil {
		t.Fatal(err)
	}
	if paths, err := s.AdoptedWorktreePaths(); err == nil || paths != nil {
		t.Fatalf("unreadable adoption records must fail: %v, %v", paths, err)
	}
}

func TestAddScanRootsValidatesAndDedupes(t *testing.T) {
	s, id := newExternalStore(t)
	base := filepath.Dir(filepath.Dir(s.path))
	root := filepath.Join(base, "roots", "one")
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(base, "roots", "two")
	if err := os.MkdirAll(other, 0700); err != nil {
		t.Fatal(err)
	}

	// Relative and missing paths are refused, nothing is written.
	if _, err := s.AddScanRoots(id, []string{"relative"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("relative root: %v", err)
	}
	if _, err := s.AddScanRoots(id, []string{filepath.Join(base, "nope")}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("missing root: %v", err)
	}
	if p, err := s.GetProject(id); err != nil || len(p.ScanRoots) != 0 {
		t.Fatalf("refused writes must not persist: %+v %v", p, err)
	}

	p, err := s.AddScanRoots(id, []string{root, other})
	if err != nil || len(p.ScanRoots) != 2 {
		t.Fatalf("add two roots: %+v %v", p, err)
	}
	// Re-adding the same root (or its cleaned spelling) changes nothing.
	p, err = s.AddScanRoots(id, []string{root + string(filepath.Separator)})
	if err != nil || len(p.ScanRoots) != 2 {
		t.Fatalf("dedupe: %+v %v", p, err)
	}
	// An unknown project is ErrNotFound.
	if _, err := s.AddScanRoots("no-such-project", []string{root}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown project: %v", err)
	}
}

func TestConcurrentScanRootAddAndWorkspaceRename(t *testing.T) {
	path := filepath.Join(t.TempDir(), "workspaces.json")
	root, scanRoot := t.TempDir(), t.TempDir()
	if err := stateKind.Write(path, file{
		Version:    stateKind.Current,
		Projects:   []Project{{ID: "p", Path: root, Roots: []Root{{Path: root, Kind: KindFolder}}}},
		Workspaces: []Workspace{{ID: "w", ProjectID: "p", Name: "original"}},
	}); err != nil {
		t.Fatal(err)
	}

	// The first inspection happens after AddScanRoots has read its snapshot.
	// Let the other Store attempt its rename before allowing the add to write.
	inspecting, resume := make(chan struct{}), make(chan struct{})
	var paused atomic.Bool
	originalInspect := inspect
	inspect = func(path string) (discover.Checkout, error) {
		if paused.CompareAndSwap(false, true) {
			close(inspecting)
			<-resume
		}
		return originalInspect(path)
	}
	defer func() { inspect = originalInspect }()

	addStore, renameStore := OpenAt(path), OpenAt(path)
	for _, s := range []*Store{addStore, renameStore} {
		if w, err := s.GetReadOnly("w"); err != nil || w.Name != "original" {
			t.Fatalf("initial workspace = %q, %v", w.Name, err)
		}
	}
	runOverlappingStoreUpdates(t, path, inspecting, resume, func() error {
		_, err := addStore.AddScanRoots("p", []string{scanRoot})
		return err
	}, func() error {
		_, err := renameStore.Update("w", ptr("renamed"), nil)
		return err
	})

	saved := OpenAt(path)
	project, projectErr := saved.GetProjectReadOnly("p")
	workspace, workspaceErr := saved.GetReadOnly("w")
	if projectErr != nil || workspaceErr != nil {
		t.Fatalf("read project error = %v, workspace error = %v", projectErr, workspaceErr)
	}
	if workspace.Name != "renamed" || !slices.Equal(project.ScanRoots, []string{scanRoot}) {
		t.Fatalf("lost concurrent workspace update: name = %q, scan roots = %v", workspace.Name, project.ScanRoots)
	}
}

func TestConcurrentTaskGroupAssignments(t *testing.T) {
	path := filepath.Join(t.TempDir(), "workspaces.json")
	first, second := OpenAt(path), OpenAt(path)
	_, w, err := first.CreateProject("project", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	a, b := t.TempDir(), t.TempDir()
	linked := func(p Project) []Root {
		return append(p.Roots, Root{Path: a, Kind: discover.KindWorktree}, Root{Path: b, Kind: discover.KindWorktree})
	}
	paused, resume := make(chan struct{}), make(chan struct{})
	pause := sync.OnceFunc(func() {
		close(paused)
		<-resume
	})
	first.SetLinked(func(p Project) []Root {
		pause()
		return linked(p)
	})
	second.SetLinked(linked)
	runOverlappingStoreUpdates(t, path, paused, resume, func() error {
		_, err := first.SetTaskOf(w.ID, a, "first")
		return err
	}, func() error {
		_, err := second.SetTaskOf(w.ID, b, "second")
		return err
	})
	got, err := OpenAt(path).GetReadOnly(w.ID)
	if err != nil || len(got.TaskOf) != 2 || got.TaskOf[a] != "first" || got.TaskOf[b] != "second" {
		t.Fatalf("lost concurrent task group assignment: %v, %v", got.TaskOf, err)
	}
}

func runOverlappingStoreUpdates(t *testing.T, path string, paused, resume chan struct{}, first, second func() error) {
	t.Helper()
	firstDone := make(chan error, 1)
	go func() { firstDone <- first() }()
	select {
	case <-paused:
	case err := <-firstDone:
		t.Fatalf("first update finished before pausing after its read: %v", err)
	}
	// Probe the lock from an independent descriptor. When the lock is absent
	// or was taken too late, force the second update to save first.
	probe, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		close(resume)
		<-firstDone
		t.Fatal(err)
	}
	err = syscall.Flock(int(probe.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	probe.Close()
	var secondErr error
	switch {
	case err == nil:
		secondErr = second()
		close(resume)
	case errors.Is(err, syscall.EWOULDBLOCK):
		secondDone := make(chan error, 1)
		go func() { secondDone <- second() }()
		close(resume)
		secondErr = <-secondDone
	default:
		close(resume)
		<-firstDone
		t.Fatal(err)
	}
	if firstErr := <-firstDone; firstErr != nil || secondErr != nil {
		t.Fatalf("updates returned %v, %v", firstErr, secondErr)
	}
}

func TestRemoveScanRootKeepsWorktreeSelections(t *testing.T) {
	s, id := newExternalStore(t)
	base := filepath.Dir(filepath.Dir(s.path))
	root := filepath.Join(base, "roots")
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddScanRoots(id, []string{root}); err != nil {
		t.Fatal(err)
	}
	wt := filepath.Join(root, "wt")
	if _, err := s.SetExternalWorktree(id, wt, ExternalAdopted); err != nil {
		t.Fatal(err)
	}

	// Dropping the root forgets the root but not the adopted selection.
	p, err := s.RemoveScanRoot(id, root)
	if err != nil || len(p.ScanRoots) != 0 {
		t.Fatalf("remove root: %+v %v", p, err)
	}
	p, _ = s.GetProject(id)
	if len(p.ExternalWorktrees) != 1 || !p.ExternalWorktrees[0].Adopted || p.ExternalWorktrees[0].Path != wt {
		t.Fatalf("adoption lost with root: %+v", p.ExternalWorktrees)
	}
	// Removing an unknown root is a no-op success.
	if _, err := s.RemoveScanRoot(id, root); err != nil {
		t.Fatalf("remove unknown root: %v", err)
	}
}

func TestSetExternalWorktreeStateMachine(t *testing.T) {
	s, id := newExternalStore(t)
	wt := filepath.Join(t.TempDir(), "wt")

	// Bad state or relative path is refused.
	if _, err := s.SetExternalWorktree(id, wt, "bogus"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("bad state: %v", err)
	}
	if _, err := s.SetExternalWorktree(id, "relative/path", ExternalShown); !errors.Is(err, ErrInvalid) {
		t.Fatalf("relative path: %v", err)
	}

	p, err := s.SetExternalWorktree(id, wt, ExternalShown)
	if err != nil || len(p.ExternalWorktrees) != 1 || p.ExternalWorktrees[0].Adopted {
		t.Fatalf("show: %+v %v", p, err)
	}
	// Shown → adopted keeps one record, flips the flag.
	p, err = s.SetExternalWorktree(id, wt, ExternalAdopted)
	if err != nil || len(p.ExternalWorktrees) != 1 || !p.ExternalWorktrees[0].Adopted {
		t.Fatalf("adopt: %+v %v", p, err)
	}
	// Adopted → shown (release) keeps the record but drops protection.
	p, err = s.SetExternalWorktree(id, wt, ExternalShown)
	if err != nil || len(p.ExternalWorktrees) != 1 || p.ExternalWorktrees[0].Adopted {
		t.Fatalf("release: %+v %v", p, err)
	}
	// Hidden forgets the record entirely.
	p, err = s.SetExternalWorktree(id, wt, ExternalHidden)
	if err != nil || len(p.ExternalWorktrees) != 0 {
		t.Fatalf("hide: %+v %v", p, err)
	}
	if _, err := s.SetExternalWorktree(id, wt, ExternalHidden); err != nil {
		t.Fatalf("hiding an unknown record must be idempotent: %v", err)
	}
}

func TestSetExternalWorktreeBoundsTheRecords(t *testing.T) {
	s, id := newExternalStore(t)
	base := t.TempDir()
	for i := 0; i < MaxExternalWorktrees; i++ {
		wt := filepath.Join(base, "wt", "w"+strconv.Itoa(i))
		if _, err := s.SetExternalWorktree(id, wt, ExternalShown); err != nil {
			t.Fatalf("record %d: %v", i, err)
		}
	}
	if _, err := s.SetExternalWorktree(id, filepath.Join(base, "one-too-many"), ExternalShown); !errors.Is(err, ErrInvalid) {
		t.Fatalf("cap: %v", err)
	}
}
