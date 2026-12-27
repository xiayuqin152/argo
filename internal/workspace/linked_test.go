package workspace

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"loom/internal/discover"
	"loom/internal/gitx"
	"loom/internal/statefile/statefiletest"
)

func linkedFixture(t *testing.T, repo string, paths ...string) {
	t.Helper()
	repoGit(t, filepath.Dir(repo), "init", "-q", "--template=", "-b", "main", repo)
	tree := repoGit(t, repo, "hash-object", "-w", "-t", "tree", "--stdin")
	body := "tree " + tree + "\nauthor Test <test@invalid> 1700000000 +0000\ncommitter Test <test@invalid> 1700000000 +0000\n\nfixture\n"
	head, err := gitx.Run(t.Context(), repo, []byte(body), "hash-object", "-w", "-t", "commit", "--stdin")
	if err != nil {
		t.Fatal(err)
	}
	repoGit(t, repo, "update-ref", "refs/heads/main", strings.TrimSpace(string(head)))
	for _, path := range paths {
		repoGit(t, repo, "worktree", "add", "-q", "--detach", path)
	}
}

func TestMissingWorktreePrimary(t *testing.T) {
	base := gitx.RealPath(t.TempDir())
	main := filepath.Join(base, "repo ")
	peer, saved := filepath.Join(base, "a", "topic"), filepath.Join(base, "b", "topic")
	// Two identically named worktrees have different administrative IDs.
	linkedFixture(t, main, peer, saved)
	store := filepath.Join(base, "state", "workspaces.json")
	project, w, err := OpenAt(store).CreateProject("linked", saved)
	if err != nil {
		t.Fatal(err)
	}
	before := statefiletest.Read(t, store)
	admin, _, ok := gitx.Dirs(saved)
	if !ok {
		t.Fatal("missing worktree administrative directory")
	}
	if err := os.Rename(saved, filepath.Join(base, "offline")); err != nil {
		t.Fatal(err)
	}
	s := OpenAt(store)
	if local, err := s.Get(w.ID); err != nil || !slices.Equal(local.Paths(), []string{saved}) {
		t.Fatalf("linked views disabled = %+v, %v", local.Roots, err)
	}
	// The cold linked cache has no source when the only saved root is gone.
	s.SetLinked(func(p Project) []Root { return p.Roots })
	got, err := s.Get(w.ID)
	if err != nil || got.Path != saved || got.ProjectID != project.ID || !slices.Equal(got.Paths(), []string{saved, main}) {
		t.Fatalf("cold workspace = %+v, %v", got, err)
	}
	if r := got.Roots[1]; r.Linked != saved || r.Kind != discover.KindMain || r.Repo != main || r.Name != filepath.Base(main) {
		t.Fatalf("recovered root = %+v", r)
	}
	if _, err := got.Resolve(main); err != nil {
		t.Fatal(err)
	}
	if _, err := got.Resolve(peer); !errors.Is(err, ErrForbidden) {
		t.Fatalf("unregistered sibling = %v", err)
	}
	list, _, err := s.ListReadOnlyWithRevision()
	if err != nil || len(list) != 1 || !slices.Equal(list[0].Roots, got.Roots) {
		t.Fatalf("read-only list = %+v, %v", list, err)
	}
	if p, err := s.GetProject(project.ID); err != nil || !slices.Equal(p.Roots, project.Roots) || !bytes.Equal(before, statefiletest.Read(t, store)) {
		t.Fatalf("registration changed = %+v, %v", p, err)
	}
	// A populated linked cache may outlive the saved directory and even
	// its registration. Keep the original row only while it still belongs.
	cached := got.Roots[1]
	cached.Activity = time.Unix(123, 0)
	formerPeer := filepath.Join(base, "c", "topic")
	linkedFixture(t, filepath.Join(base, "other"), formerPeer)
	stale := Root{Path: formerPeer, Repo: main, Kind: discover.KindWorktree, Worktree: "topic", Linked: saved}
	s.SetLinked(func(p Project) []Root { return append(p.Roots, cached, stale) })
	if warm, err := s.Get(w.ID); err != nil || len(warm.Roots) != 2 || warm.Roots[1] != cached {
		t.Fatalf("cached primary = %+v, %v", warm.Roots, err)
	}
	backlink := filepath.Join(admin, "gitdir")
	absolute := statefiletest.Read(t, backlink)
	relative, err := filepath.Rel(admin, filepath.Join(saved, ".git"))
	if err != nil {
		t.Fatal(err)
	}
	statefiletest.Write(t, backlink, []byte(relative+"\n"))
	if got, err := s.GetReadOnly(w.ID); err != nil || !slices.Equal(got.Paths(), []string{saved, main}) {
		t.Fatalf("relative offline backlink = %+v, %v", got.Roots, err)
	}
	statefiletest.Write(t, backlink, absolute)
	head := filepath.Join(admin, "HEAD")
	validHead := statefiletest.Read(t, head)
	statefiletest.Write(t, head, []byte("broken\n"))
	if got, err := s.GetReadOnly(w.ID); err != nil || !slices.Equal(got.Paths(), []string{saved}) || len(got.Tasks()) != 1 {
		t.Fatalf("corrupt offline registration = %+v, %v", got.Roots, err)
	}
	statefiletest.Write(t, head, validHead)
	// The peer, with exactly the same directory name, remains registered.
	repoGit(t, main, "worktree", "prune", "--expire=now")
	if got, err := s.Get(w.ID); err != nil || !slices.Equal(got.Paths(), []string{saved}) {
		t.Fatalf("retained primary after prune = %+v, %v", got.Roots, err)
	}
}

func TestSavedWorktreeRejectsReplacement(t *testing.T) {
	for _, replace := range []string{"main", "borrowed registrations", "linked", "same-name peer"} {
		t.Run(replace, func(t *testing.T) {
			base := gitx.RealPath(t.TempDir())
			main, saved := filepath.Join(base, "repo"), filepath.Join(base, "topic")
			linkedFixture(t, main, saved)
			store := filepath.Join(base, "state", "workspaces.json")
			p, w, err := OpenAt(store).CreateProject("linked", saved)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(saved, filepath.Join(base, "offline")); err != nil {
				t.Fatal(err)
			}
			switch replace {
			case "linked":
				linkedFixture(t, filepath.Join(base, "other"), saved)
			case "same-name peer":
				peer := filepath.Join(base, "other", "topic")
				repoGit(t, main, "worktree", "add", "-q", "--detach", peer)
				if err := os.Symlink(peer, saved); err != nil {
					t.Fatal(err)
				}
			default:
				if err := os.Rename(main, filepath.Join(base, "old")); err != nil {
					t.Fatal(err)
				}
				if replace == "borrowed registrations" {
					linkedFixture(t, main)
					dir := filepath.Join(main, ".git", "worktrees")
					if err := os.Symlink(filepath.Join(base, "old", ".git", "worktrees"), dir); err != nil {
						t.Fatal(err)
					}
				} else {
					linkedFixture(t, main, filepath.Join(base, "other", "topic"))
				}
			}
			s := OpenAt(store)
			s.SetLinked(func(p Project) []Root { return p.Roots })
			projects, err := s.Projects()
			if err != nil || len(projects) != 1 || len(projects[0].Roots) != 1 || projects[0].Roots[0].Kind != KindFolder {
				t.Fatalf("replacement exposed as project repository = %+v, %v", projects, err)
			}
			for _, get := range []func(string) (Workspace, error){s.Get, s.GetReadOnly} {
				got, err := get(w.ID)
				if err != nil || !slices.Equal(got.Paths(), []string{saved}) {
					t.Fatalf("replacement expanded workspace = %+v, %v", got.Roots, err)
				}
				if (replace == "linked" || replace == "same-name peer") && len(got.Tasks()) != 0 {
					t.Fatalf("replacement inherited the task = %+v", got.Tasks())
				}
			}
			added, _, err := s.AddProjectRoot(p.ID, t.TempDir())
			if err != nil || len(added.Roots) != 2 || added.Roots[0].Kind != KindFolder {
				t.Fatalf("replacement became a repository after edit = %+v, %v", added.Roots, err)
			}
			if original, err := OpenAt(store).GetProjectReadOnly(p.ID); err != nil || len(original.Roots) != 2 || original.Roots[0] != p.Roots[0] {
				t.Fatalf("lost original registration = %+v, %v", original, err)
			}
		})
	}
}

func TestSavedWorktreeRechecksGitAdmin(t *testing.T) {
	for file, broken := range map[string]string{
		"gitdir":    "no-such-worktree/.git\n",
		"commondir": "no-such-common-dir\n",
		"HEAD":      "broken HEAD\n",
	} {
		t.Run(file, func(t *testing.T) {
			base := gitx.RealPath(t.TempDir())
			main, saved := filepath.Join(base, "repo"), filepath.Join(base, "topic")
			linkedFixture(t, main, saved)
			store := filepath.Join(base, "state", "workspaces.json")
			s := OpenAt(store)
			p, w, err := s.CreateProject("linked", saved)
			if err != nil {
				t.Fatal(err)
			}
			primary, err := MakeRoot(main)
			if err != nil {
				t.Fatal(err)
			}
			primary.Linked = saved
			s.SetLinked(func(p Project) []Root { return append(p.Roots, primary) })
			if got, err := s.Get(w.ID); err != nil || len(got.Roots) != 2 || len(got.Tasks()) != 1 {
				t.Fatalf("warm workspace = %+v, %v", got, err)
			}
			admin, _, ok := gitx.Dirs(saved)
			if !ok {
				t.Fatal("missing worktree administrative directory")
			}
			path := filepath.Join(admin, file)
			original := statefiletest.Read(t, path)
			before := statefiletest.Read(t, store)
			statefiletest.Write(t, path, []byte(broken))
			for _, get := range []func(string) (Workspace, error){s.Get, s.GetReadOnly} {
				got, err := get(w.ID)
				if err != nil || !slices.Equal(got.Roots, []Root{{Path: saved, Name: "topic", Kind: KindFolder}}) || len(got.Tasks()) != 0 {
					t.Fatalf("broken admin still exposes the worktree or linked primary: %+v, %v", got.Roots, err)
				}
			}
			statefiletest.Write(t, path, original)
			if got, err := s.GetReadOnly(w.ID); err != nil || len(got.Roots) != 2 || got.Roots[0] != p.Roots[0] || len(got.Tasks()) != 1 {
				t.Fatalf("repaired workspace = %+v, %v", got, err)
			}
			if !bytes.Equal(before, statefiletest.Read(t, store)) {
				t.Fatal("workspace reads changed the on-disk registration")
			}
		})
	}
}

func TestSavedWorktreeSymlinks(t *testing.T) {
	base := gitx.RealPath(t.TempDir())
	main := filepath.Join(base, "repo")
	worktree := filepath.Join(base, "parent", "topic")
	linkedFixture(t, main, worktree)
	parentAlias := filepath.Join(base, "parent-alias")
	leafAlias := filepath.Join(base, "leaf-alias")
	for alias, target := range map[string]string{parentAlias: filepath.Dir(worktree), leafAlias: worktree} {
		if err := os.Symlink(target, alias); err != nil {
			t.Fatal(err)
		}
	}
	store := OpenAt(filepath.Join(base, "state", "workspaces.json"))
	store.SetLinked(func(p Project) []Root { return p.Roots })
	parentPath := filepath.Join(parentAlias, "topic")
	views := map[string]string{}
	for _, path := range []string{parentPath, leafAlias} {
		_, saved, err := store.CreateProject(filepath.Base(path), path)
		if err != nil {
			t.Fatal(err)
		}
		views[path] = saved.ID
		if got, err := store.GetReadOnly(saved.ID); err != nil || got.Path != path || got.Roots[0].Kind != discover.KindWorktree || len(got.Tasks()) != 1 {
			t.Fatalf("valid alias %s = %+v, %v", path, got, err)
		}
	}
	if err := os.Rename(worktree, filepath.Join(base, "offline")); err != nil {
		t.Fatal(err)
	}
	if got, err := store.GetReadOnly(views[parentPath]); err != nil || !slices.Equal(got.Paths(), []string{parentPath, main}) || got.Roots[1].Linked != parentPath {
		t.Fatalf("offline worktree below an aliased parent = %+v, %v", got, err)
	}
	if got, err := store.GetReadOnly(views[leafAlias]); err != nil || !slices.Equal(got.Paths(), []string{leafAlias}) || got.Roots[0].Kind != KindFolder || len(got.Tasks()) != 0 {
		t.Fatalf("dangling leaf alias = %+v, %v", got, err)
	}
}

func TestSavedWorktreeSkipsNonRegularAdminMetadata(t *testing.T) {
	base := gitx.RealPath(t.TempDir())
	main, saved := filepath.Join(base, "repo"), filepath.Join(base, "topic")
	linkedFixture(t, main, saved)
	store := OpenAt(filepath.Join(base, "state", "workspaces.json"))
	_, w, err := store.CreateProject("linked", saved)
	if err != nil {
		t.Fatal(err)
	}
	store.SetLinked(func(p Project) []Root { return p.Roots })
	admin, _, ok := gitx.Dirs(saved)
	if !ok {
		t.Fatal("missing worktree administrative directory")
	}
	for _, name := range []string{"HEAD", "gitdir", "commondir"} {
		path := filepath.Join(admin, name)
		original := statefiletest.Read(t, path)
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if err := syscall.Mkfifo(path, 0600); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() {
			got, err := store.GetReadOnly(w.ID)
			if err == nil && (len(got.Roots) != 1 || got.Roots[0].Kind != KindFolder) {
				err = errors.New("expected only the saved directory as a folder")
			}
			done <- err
		}()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("FIFO %s: %v", name, err)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("workspace read blocked on FIFO %s", name)
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		statefiletest.Write(t, path, original)
	}
}
