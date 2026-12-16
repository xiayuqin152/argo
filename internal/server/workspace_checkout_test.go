package server

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
	"time"

	"loom/internal/discover"
	"loom/internal/gitx"
	"loom/internal/watch"
	"loom/internal/workspace"
)

func TestRepeatedLinkedStartKeepsOneSyncLoop(t *testing.T) {
	store := workspace.OpenAt(filepath.Join(t.TempDir(), "workspaces.json"))
	repo := t.TempDir()
	git(t, repo, "init", "-q")
	if _, _, err := store.CreateProject("project", repo); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	l := newLinkedWorktrees(store, nil)
	s := &Server{WS: store, linked: l, ctx: ctx}
	started := make(chan struct{}, 2)
	l.listFn = func(ctx context.Context, _ string) (*linkedRepo, error) {
		started <- struct{}{}
		<-ctx.Done()
		return nil, ctx.Err()
	}
	s.StartLinkedWorktrees()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		cancel()
		s.bg.Wait()
		t.Fatal("initial linked sync did not start")
	}
	rev := store.Revision()
	s.StartLinkedWorktrees()
	cancel()
	s.bg.Wait()
	if store.Revision() != rev || len(started) != 0 {
		t.Fatalf("duplicate linked start: revision %d -> %d, extra lists %d", rev, store.Revision(), len(started))
	}
}

func TestWorkspaceRelativeGitPathsFollowPhysicalDirectories(t *testing.T) {
	base := gitx.RealPath(t.TempDir())
	common := filepath.Join(base, "main", ".git")
	admin := filepath.Join(common, "worktrees", "linked")
	wt := filepath.Join(base, "work", "linked")
	git(t, base, "init", "-q", filepath.Dir(common))
	write(t, filepath.Join(admin, "HEAD"), "ref: refs/heads/topic\n")
	write(t, filepath.Join(admin, "gitdir"), filepath.Join(wt, ".git")+"\n")
	write(t, filepath.Join(admin, "commondir"), "../..\n")
	if err := os.Symlink(admin, filepath.Join(base, "admin")); err != nil {
		t.Fatal(err)
	}
	for _, pointer := range []string{"../../admin", "../../admin/../linked", base + "/admin/../linked"} {
		write(t, filepath.Join(wt, ".git"), "gitdir: "+pointer+"\n")
		if got := git(t, wt, "rev-parse", "--absolute-git-dir"); got != admin {
			t.Fatalf("git resolved %q to %q", pointer, got)
		}
		if c, err := discover.Inspect(wt); err != nil || c.Common != common {
			t.Fatalf("checkout %q: %+v, %v", pointer, c, err)
		}
		if paths := gitx.WritePaths(wt, nil); len(paths) != 3 || paths[1] != common {
			t.Fatalf("write paths for %q = %q", pointer, paths)
		}
		cache := newGitStatusCache()
		before := cache.stampOf(wt)
		if !before.known || !before.config.ok || before != stampOf(wt) {
			t.Fatalf("cached and direct stamps disagree for %q", pointer)
		}
		ref := filepath.Join(common, "refs", "heads", "topic")
		write(t, ref, "1234567890123456789012345678901234567890\n")
		if after := cache.stampOf(wt); after == before || !after.branchRef.ok || after != stampOf(wt) {
			t.Fatalf("missed a branch ref change for %q", pointer)
		}
		if err := os.Remove(ref); err != nil {
			t.Fatal(err)
		}
	}
	// Keep both pointer files intact while their physical parent changes.
	link := filepath.Join(base, "admin")
	write(t, filepath.Join(wt, ".git"), "gitdir: "+link+"\n")
	cache := newGitStatusCache()
	before := cache.stampOf(wt)
	other := filepath.Join(base, "other", ".git")
	moved := filepath.Join(other, "worktrees", "linked")
	git(t, base, "init", "-q", filepath.Dir(other))
	if err := os.MkdirAll(filepath.Dir(moved), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(admin, moved); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(moved, link+".new"); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(link+".new", link); err != nil {
		t.Fatal(err)
	}
	if after := cache.stampOf(wt); !after.config.ok || after.config == before.config || after != stampOf(wt) {
		t.Fatal("cached status kept the old common directory after moving commondir")
	}
}

func TestCheckoutMoveAndReuseRefreshBothCaches(t *testing.T) {
	first, second := gitx.RealPath(t.TempDir()), gitx.RealPath(t.TempDir())
	for _, repo := range []string{first, second} {
		admin := filepath.Join(repo, ".git", "worktrees", "one")
		write(t, filepath.Join(admin, "HEAD"), "ref: refs/heads/topic\n")
		write(t, filepath.Join(admin, "commondir"), "../..\n")
		write(t, filepath.Join(admin, "gitdir"), filepath.Join(repo, "wt", ".git")+"\n")
	}
	old, moved := filepath.Join(first, "wt"), filepath.Join(second, "wt")
	write(t, filepath.Join(old, ".git"), "gitdir: ../.git/worktrees/one\n")
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(old, alias); err != nil {
		t.Fatal(err)
	}
	cache := newGitStatusCache()
	before := cache.stampOf(alias)
	l := newLinkedWorktrees(nil, nil)
	defer l.close()
	if r, ok := l.label(old); !ok || r.Repo != first || !before.known {
		t.Fatalf("initial checkout = %+v, %v", r, ok)
	}
	// The .git file moves intact. Its relative target has changed.
	if err := os.Rename(old, moved); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(moved, alias+".new"); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(alias+".new", alias); err != nil {
		t.Fatal(err)
	}
	if after := cache.stampOf(alias); !after.known || after == before || after != stampOf(alias) {
		t.Error("cached status kept the previous checkout's HEAD")
	}
	// The second repository also takes over the first path.
	admin := filepath.Join(second, ".git", "worktrees", "two")
	write(t, filepath.Join(admin, "HEAD"), "ref: refs/heads/other\n")
	write(t, filepath.Join(admin, "commondir"), "../..\n")
	write(t, filepath.Join(admin, "gitdir"), filepath.Join(old, ".git")+"\n")
	write(t, filepath.Join(old, ".git"), "gitdir: "+admin+"\n")
	if r, ok := l.label(old); !ok || r.Repo != second {
		t.Fatalf("reused checkout = %+v, %v", r, ok)
	}
}

func TestLinkedListRechecksAdminAlias(t *testing.T) {
	base := gitx.RealPath(t.TempDir())
	root := filepath.Join(base, "topic")
	alias := filepath.Join(base, "first", "admin")
	// Initially the physical path and filepath.Clean agree. After a
	// repoint, ".." follows the link into the second repository.
	write(t, filepath.Join(root, ".git"), "gitdir: ../first/admin/../.git/worktrees/topic\n")
	l := newLinkedWorktrees(nil, nil)
	defer l.close()
	var first string
	for _, name := range []string{"first", "second"} {
		repo := filepath.Join(base, name)
		git(t, base, "init", "-q", "--template=", repo)
		common := filepath.Join(repo, ".git")
		admin := filepath.Join(common, "worktrees", "topic")
		write(t, filepath.Join(admin, "HEAD"), "ref: refs/heads/topic\n")
		write(t, filepath.Join(admin, "commondir"), "../..\n")
		write(t, filepath.Join(admin, "gitdir"), filepath.Join(root, ".git")+"\n")
		// Repoint the alias without touching either the gitfile or the old
		// registration. Only the new repository owns this checkout now.
		if err := os.Symlink(common, alias+".next"); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(alias+".next", alias); err != nil {
			t.Fatal(err)
		}
		if got := git(t, root, "rev-parse", "--absolute-git-dir"); got != admin {
			t.Fatalf("Git resolved the registration to %q, want %q", got, admin)
		}
		got, err := l.list(t.Context(), common)
		if err != nil || len(got.checkouts) != 2 || got.checkouts[1].root.Repo != repo {
			t.Fatalf("list %s after alias switch = %+v, %v", name, got, err)
		}
		if first == "" {
			first = common
		}
	}
	if got, err := l.list(t.Context(), first); err != nil || len(got.checkouts) != 1 {
		t.Fatalf("previous repository retained checkout = %+v, %v", got, err)
	}
}

func TestWorkspaceGitReadersSkipNamedPipes(t *testing.T) {
	for _, name := range []string{".git", "admin/commondir"} {
		root := t.TempDir()
		if name != ".git" {
			write(t, filepath.Join(root, ".git"), "gitdir: admin\n")
			write(t, filepath.Join(root, "admin", "HEAD"), "ref: refs/heads/topic\n")
		}
		path := filepath.Join(root, name)
		if err := syscall.Mkfifo(path, 0600); err != nil {
			t.Fatal(err)
		}
		check := func(what string, rejected func() bool) {
			t.Helper()
			// Release a regressed reader so this test also finishes on failure.
			hold, err := os.OpenFile(path, os.O_RDWR|syscall.O_NONBLOCK, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer hold.Close()
			timer := time.AfterFunc(2*time.Second, func() { hold.Close() })
			ok := rejected()
			if !timer.Stop() || !ok {
				t.Fatalf("%s blocked on or accepted a FIFO at %s", what, name)
			}
		}
		check("status", func() bool { return !newGitStatusCache().stampOf(root).known })
		check("linked checkout", func() bool {
			_, err := discover.Inspect(root)
			return err != nil
		})
		check("write paths", func() bool {
			got := gitx.WritePaths(root, nil)
			return len(got) == 1 && got[0] == root
		})
		if name == ".git" {
			check("sparse checkout", func() bool {
				_, err := gitx.SparseDirs(t.Context(), root)
				return err != nil
			})
		}
	}
}

func TestLinkedSyncFindsGitInitializedInSavedFolder(t *testing.T) {
	base := gitx.RealPath(t.TempDir())
	repo := filepath.Join(base, " checkout ")
	if err := os.Mkdir(repo, 0700); err != nil {
		t.Fatal(err)
	}
	store := workspace.OpenAt(filepath.Join(base, "workspaces.json"))
	_, saved, err := store.CreateProject("project", repo)
	if err != nil || len(saved.Roots) != 1 || saved.Roots[0].Kind != workspace.KindFolder {
		t.Fatalf("registration before git init = %+v, %v", saved, err)
	}
	if _, err := store.Get(saved.ID); err != nil {
		t.Fatal(err)
	}
	common := filepath.Join(base, " metadata ")
	linked := filepath.Join(base, " linked ")
	git(t, repo, "init", "-q", "--separate-git-dir", common)
	git(t, repo, "commit", "-q", "--allow-empty", "-m", "initial")
	git(t, repo, "worktree", "add", "-qb", "feature", linked)
	admin, _, ok := gitx.Dirs(linked)
	if !ok {
		t.Fatalf("Git metadata missing for %q", linked)
	}
	write(t, filepath.Join(admin, "commondir"), common+"\n")

	hub := watch.NewHub()
	t.Cleanup(func() { hub.Close() })
	l := newLinkedWorktrees(store, hub)
	t.Cleanup(l.close)
	store.SetLinked(l.roots)
	l.sync(context.Background())

	got, err := store.Get(saved.ID)
	if err != nil || got.Name != "default" || got.Path != repo || len(got.Roots) != 2 {
		t.Fatalf("workspace after linked sync = %+v, %v", got, err)
	}
	if got.Roots[0].Path != repo || got.Roots[1].Path != linked || got.Roots[1].Linked != repo || got.Roots[1].Worktree != filepath.Base(linked) {
		t.Fatalf("linked roots after git init = %+v", got.Roots)
	}
	if !l.known(common) {
		t.Fatalf("linked sync did not register %q", common)
	}
	if c, err := discover.Inspect(linked); err != nil || c.GitDir != admin {
		t.Fatalf("linked administrative directory = %q, want %q, err=%v", c.GitDir, admin, err)
	}
	sub, err := hub.Subscribe([]string{linked})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := sub.Ready(ctx); err != nil {
		t.Fatal(err)
	}
	// The space at the end of commondir is significant for loose refs too.
	write(t, filepath.Join(common, "refs", "heads", "feature"), git(t, repo, "rev-parse", "HEAD")+"\n")
	for {
		select {
		case ev := <-sub.C:
			if ev.Type == "git" && ev.Root == linked {
				return
			}
		case <-ctx.Done():
			t.Fatalf("no Git event from %q, watch status %+v", common, hub.Status(linked))
		}
	}
}

func TestLinkedWorkspaceRecoversPrimaryAcrossStoreRestart(t *testing.T) {
	base := gitx.RealPath(t.TempDir())
	main, saved, peer := filepath.Join(base, "main"), filepath.Join(base, "selected"), filepath.Join(base, "peer")
	git(t, base, "init", "-q", "-b", "main", main)
	tree := git(t, main, "mktree")
	head := git(t, main, "commit-tree", tree, "-m", "fixture")
	git(t, main, "update-ref", "refs/heads/main", head)
	for _, path := range []string{saved, peer} {
		git(t, main, "worktree", "add", "-q", "--detach", path)
	}
	state := filepath.Join(base, "state", "workspaces.json")
	store := workspace.OpenAt(state)
	_, ws, err := store.CreateProject("project", saved)
	if err != nil {
		t.Fatal(err)
	}
	hub := watch.NewHub()
	t.Cleanup(func() { hub.Close() })
	warm := newLinkedWorktrees(store, hub)
	t.Cleanup(warm.close)
	store.SetLinked(warm.roots)
	warm.sync(t.Context())
	assertPaths := func(store *workspace.Store, want ...string) workspace.Workspace {
		t.Helper()
		got, err := store.GetReadOnly(ws.ID)
		if err != nil || !slices.Equal(got.Paths(), want) {
			t.Fatalf("workspace roots = %v, want %v, error %v", got.Paths(), want, err)
		}
		return got
	}
	assertPaths(store, saved, main, peer)
	if err := os.Rename(saved, filepath.Join(base, "offline")); err != nil {
		t.Fatal(err)
	}
	assertPaths(store, saved, main, peer)
	reopened := workspace.OpenAt(state)
	cold := newLinkedWorktrees(reopened, hub)
	t.Cleanup(cold.close)
	reopened.SetLinked(cold.roots)
	got := assertPaths(reopened, saved, main)
	if repos, err := got.RepoRoots([]string{main}); err != nil || len(repos) != 1 || repos[0].Linked != saved {
		t.Fatalf("recovered repository = %+v, %v", repos, err)
	}
	if _, err := got.Resolve(peer); !errors.Is(err, workspace.ErrForbidden) {
		t.Fatalf("cold view resolved peer directory: %v", err)
	}
	git(t, main, "worktree", "prune", "--expire=now")
	assertPaths(store, saved)
	assertPaths(reopened, saved)
}

func TestWorkspaceGitOperationUsesTheExactGitDirectory(t *testing.T) {
	base := gitx.RealPath(t.TempDir())
	repo := filepath.Join(base, "repo ")
	gitDir := filepath.Join(base, "gitdir ")
	git(t, base, "init", "-q", "--separate-git-dir", filepath.Join(base, "gitdir"), filepath.Join(base, "repo"))
	git(t, base, "init", "-q", "--separate-git-dir", gitDir, repo)
	write(t, filepath.Join(gitDir, "MERGE_HEAD"), "0000000000000000000000000000000000000001\n")
	cache := newGitStatusCache()
	if stamp := cache.stampOf(repo); !stamp.known || stamp.op.Kind != "merge" {
		t.Errorf("status cache did not read the merge from %q", gitDir)
	}
	sub := filepath.Join(repo, "sub")
	if err := os.Mkdir(sub, 0700); err != nil {
		t.Fatal(err)
	}
	s := &Server{WS: workspace.OpenAt(filepath.Join(base, "workspaces.json"))}
	_, w, err := s.WS.CreateProject("project", sub)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if op := operationOf(ctx, sub); op == nil || op.Kind != "merge" {
		t.Fatalf("operation under the registered subdirectory = %+v", op)
	}
	target, err := s.abortTargetOf(ctx, w.ID, sub)
	if err != nil || target.top != repo || target.gitDir != gitDir || target.op == nil || target.op.Kind != "merge" {
		t.Fatalf("workspace operation target = %+v, %v", target, err)
	}
}

// Read a Git worktree list repeatedly, including the registration of each checkout.
func BenchmarkLinkedRelist(b *testing.B) {
	base := gitx.RealPath(b.TempDir())
	main := filepath.Join(base, "main")
	common := filepath.Join(main, ".git")
	if _, err := gitx.Run(b.Context(), base, nil, "init", "-q", "--template=", "-b", "main", main); err != nil {
		b.Fatal(err)
	}
	const count = 64
	for i := range count {
		name := fmt.Sprintf("linked-%02d", i)
		path, admin := filepath.Join(base, name), filepath.Join(common, "worktrees", name)
		for _, dir := range []string{path, admin} {
			if err := os.MkdirAll(dir, 0700); err != nil {
				b.Fatal(err)
			}
		}
		for file, data := range map[string]string{
			filepath.Join(path, ".git"):       "gitdir: " + admin + "\n",
			filepath.Join(admin, "commondir"): "../..\n",
			filepath.Join(admin, "gitdir"):    filepath.Join(path, ".git") + "\n",
			filepath.Join(admin, "HEAD"):      "ref: refs/heads/" + name + "\n",
		} {
			if err := os.WriteFile(file, []byte(data), 0600); err != nil {
				b.Fatal(err)
			}
		}
	}
	hub := watch.NewHub()
	defer hub.Close()
	l := newLinkedWorktrees(nil, hub)
	defer l.close()
	if err := hub.WatchWorktrees([]string{common}); err != nil {
		b.Fatal(err)
	}
	read := func() {
		repo, err := l.list(b.Context(), common)
		if err != nil {
			b.Fatal(err)
		}
		if len(repo.checkouts) != count+1 {
			b.Fatalf("got %d checkouts", len(repo.checkouts))
		}
		for _, co := range repo.checkouts[1:] {
			if co.root.Repo != main || co.root.Worktree != filepath.Base(co.root.Path) || co.activity.IsZero() {
				b.Fatalf("invalid label or activity: %+v", co)
			}
		}
	}
	read()
	b.ReportAllocs()
	for b.Loop() {
		read()
	}
}
