package worktrees

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"loom/internal/agent/providers"
	"loom/internal/paths"
	"loom/internal/workspace"
)

// External discovery (2026-11-10): a second repository the Project does not
// contain, whose worktrees live under an explicitly added scan root. They are
// discovered without a git process and stay hidden until shown or adopted.
type externalFixture struct {
	*fixture
	extRepo  string
	scanRoot string
	extWT    string // a linked worktree of extRepo under scanRoot
}

func newExternalFixture(t *testing.T) *externalFixture {
	t.Helper()
	f := newFixture(t)
	base := filepath.Dir(f.repo)

	extRepo := filepath.Join(base, "other-repo")
	if err := os.MkdirAll(extRepo, 0700); err != nil {
		t.Fatal(err)
	}
	git(t, extRepo, "init", "-q", "-b", "main")
	git(t, extRepo, "commit", "--allow-empty", "-qm", "base")

	scanRoot := filepath.Join(base, "scan")
	extWT := filepath.Join(scanRoot, "hand-made")
	git(t, extRepo, "worktree", "add", "-q", "-b", "hand-made", extWT)

	if _, err := f.store.AddScanRoots(f.project.ID, []string{scanRoot}); err != nil {
		t.Fatal(err)
	}
	return &externalFixture{fixture: f, extRepo: extRepo, scanRoot: scanRoot, extWT: extWT}
}

func extEntryOf(t *testing.T, list []ExternalEntry, path string) ExternalEntry {
	t.Helper()
	for _, e := range list {
		if paths.Canonical(e.Path) == paths.Canonical(path) {
			return e
		}
	}
	t.Fatalf("external list has no %s: %+v", path, list)
	return ExternalEntry{}
}

func TestExternalDiscoveryIsHiddenByDefaultAndBoundedToScanRoots(t *testing.T) {
	f := newExternalFixture(t)
	svc := f.service()

	out, warnings, err := svc.ScanExternal(context.Background(), f.project.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(warnings) != 0 {
		t.Fatalf("unexpected warnings: %v", warnings)
	}
	e := extEntryOf(t, out, f.extWT)
	if e.State != workspace.ExternalHidden {
		t.Fatalf("newly discovered worktree must be hidden, got %q", e.State)
	}
	if e.RepoName != "other-repo" || e.Branch != "hand-made" || e.ScanRoot == "" {
		t.Fatalf("entry metadata: %+v", e)
	}

	// The main List carries the same external section and the scan roots.
	res, err := svc.List(context.Background(), f.project.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.ScanRoots) != 1 || paths.Canonical(res.ScanRoots[0]) != paths.Canonical(f.scanRoot) {
		t.Fatalf("scan roots: %+v", res.ScanRoots)
	}
	if len(res.External) != 1 || paths.Canonical(res.External[0].Path) != paths.Canonical(f.extWT) {
		t.Fatalf("list external section: %+v", res.External)
	}
	// A hidden external worktree is never mixed into the managed Worktrees list.
	for _, wt := range res.Worktrees {
		if paths.Canonical(wt.Path) == paths.Canonical(f.extWT) {
			t.Fatal("hidden external worktree leaked into the managed list")
		}
	}

	// The "all projects" view reads no scan roots and offers no external data.
	all, err := svc.List(context.Background(), "all")
	if err != nil {
		t.Fatal(err)
	}
	if len(all.External) != 0 || len(all.ScanRoots) != 0 {
		t.Fatalf("all-projects view must not expose external data: %+v", all)
	}
}

func TestExternalShowAdoptHideRoundTrip(t *testing.T) {
	f := newExternalFixture(t)
	svc := f.service()
	ctx := context.Background()

	if _, err := svc.SetExternal(ctx, f.project.ID, f.extWT, workspace.ExternalShown); err != nil {
		t.Fatalf("show: %v", err)
	}
	out, _, err := svc.ScanExternal(ctx, f.project.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got := extEntryOf(t, out, f.extWT); got.State != workspace.ExternalShown {
		t.Fatalf("shown state: %+v", got)
	}

	if _, err := svc.SetExternal(ctx, f.project.ID, f.extWT, workspace.ExternalAdopted); err != nil {
		t.Fatalf("adopt: %v", err)
	}
	out, _, _ = svc.ScanExternal(ctx, f.project.ID)
	if got := extEntryOf(t, out, f.extWT); got.State != workspace.ExternalAdopted {
		t.Fatalf("adopted state: %+v", got)
	}
	// An adopted worktree of a foreign repository is still external to the
	// managed Worktrees list, but its record is now protected.
	res, _ := svc.List(ctx, f.project.ID)
	for _, wt := range res.Worktrees {
		if paths.Canonical(wt.Path) == paths.Canonical(f.extWT) {
			t.Fatal("foreign-repo worktree must not join the managed list")
		}
	}

	// Release drops protection but keeps it shown; hide forgets the record.
	if _, err := svc.SetExternal(ctx, f.project.ID, f.extWT, workspace.ExternalShown); err != nil {
		t.Fatalf("release: %v", err)
	}
	if _, err := svc.SetExternal(ctx, f.project.ID, f.extWT, workspace.ExternalHidden); err != nil {
		t.Fatalf("hide: %v", err)
	}
	out, _, _ = svc.ScanExternal(ctx, f.project.ID)
	if got := extEntryOf(t, out, f.extWT); got.State != workspace.ExternalHidden {
		t.Fatalf("hidden after forget: %+v", got)
	}
}

func TestSetExternalRejectsArbitraryAndMainCheckoutPaths(t *testing.T) {
	f := newExternalFixture(t)
	svc := f.service()
	ctx := context.Background()

	// A plain non-git directory is an invalid target, not an external one.
	elsewhere := filepath.Join(t.TempDir(), "stranger")
	if err := os.MkdirAll(elsewhere, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.SetExternal(ctx, f.project.ID, elsewhere, workspace.ExternalShown); !errors.Is(err, ErrInvalid) {
		t.Fatalf("plain dir: %v", err)
	}
	// A real linked worktree of a repository the Project neither contains nor
	// reaches through a scan root is ErrNotExternal.
	strangerRepo := filepath.Join(t.TempDir(), "stranger-repo")
	if err := os.MkdirAll(strangerRepo, 0700); err != nil {
		t.Fatal(err)
	}
	git(t, strangerRepo, "init", "-q", "-b", "main")
	git(t, strangerRepo, "commit", "--allow-empty", "-qm", "base")
	strangerWT := filepath.Join(t.TempDir(), "stranger-wt")
	git(t, strangerRepo, "worktree", "add", "-q", "-b", "x", strangerWT)
	if _, err := svc.SetExternal(ctx, f.project.ID, strangerWT, workspace.ExternalShown); !errors.Is(err, ErrNotExternal) {
		t.Fatalf("unreachable worktree: %v", err)
	}
	// The Project repository's own main checkout is not a linked worktree.
	if _, err := svc.SetExternal(ctx, f.project.ID, f.repo, workspace.ExternalShown); !errors.Is(err, ErrMainCheckout) {
		t.Fatalf("main checkout: %v", err)
	}
	// A non-git directory under the scan root is refused too.
	plain := filepath.Join(f.scanRoot, "plain-dir")
	if err := os.MkdirAll(plain, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.SetExternal(ctx, f.project.ID, plain, workspace.ExternalShown); !errors.Is(err, ErrInvalid) {
		t.Fatalf("plain dir under scan root: %v", err)
	}
	// Hiding an arbitrary path still only validates the state/path shape, then
	// forgets a possibly-existing record; it never grants visibility.
	if _, err := svc.SetExternal(ctx, f.project.ID, elsewhere, workspace.ExternalHidden); err != nil {
		t.Fatalf("hide must not require the target to be discovered: %v", err)
	}
}

func TestAdoptedProjectWorktreeIsProtectedFromEveryDeletePath(t *testing.T) {
	f := newFixture(t)
	// A clean, merged, otherwise-safe worktree of the Project's own repository.
	wt := f.add("adopt-me")
	git(t, f.repo, "merge", "-q", "--ff-only", "adopt-me")
	ctx := context.Background()

	// Sanity: before adoption the entry is safe to delete.
	before := entryOf(t, f.listed(t), wt)
	if !before.Safe || before.Adopted {
		t.Fatalf("precondition: %+v", before)
	}

	if _, err := f.service().SetExternal(ctx, f.project.ID, wt, workspace.ExternalAdopted); err != nil {
		t.Fatalf("adopt project worktree: %v", err)
	}
	entry := entryOf(t, f.listed(t), wt)
	if !entry.Adopted || entry.Safe {
		t.Fatalf("adopted entry must be flagged and never safe: %+v", entry)
	}
	if !strings.Contains(entry.Unremovable, "Argo 不删除") {
		t.Fatalf("unremovable reason: %q", entry.Unremovable)
	}
	svc := f.service()

	// Single remove, even forced, is refused and the directory survives.
	if _, err := svc.Remove(ctx, RemoveRequest{Project: f.project.ID, Path: wt, Force: true}); !errors.Is(err, ErrAdopted) {
		t.Fatalf("forced remove of adopted worktree: %v", err)
	}
	if _, err := os.Stat(wt); err != nil {
		t.Fatal("adopted worktree directory was deleted")
	}
	// The safe batch refuses it too, leaving the directory in place. The
	// expectedHead is the reviewed HEAD (batch re-confirmation); adoption is
	// refused before it would ever be deleted.
	batch, err := svc.RemoveSafe(ctx, f.project.ID, BatchOptions{
		Paths:         []string{wt},
		ExpectedHeads: map[string]string{wt: entry.Head},
	})
	if err != nil {
		t.Fatalf("safe batch: %v", err)
	}
	if len(batch.Removed) != 0 || len(batch.Failed) != 1 {
		t.Fatalf("adopted worktree must fail in batch: %+v", batch)
	}
	if !strings.Contains(batch.Failed[0].Error, "Argo 不删除") {
		t.Fatalf("batch failure must name the takeover: %+v", batch.Failed)
	}
	if _, err := os.Stat(wt); err != nil {
		t.Fatal("safe batch deleted the adopted worktree")
	}

	// Prune only clears missing directories; make the registration stale and
	// confirm the adopted record is still refused rather than cleared.
	if err := os.RemoveAll(wt); err != nil {
		t.Fatal(err)
	}
	pr, err := svc.Prune(ctx, PruneRequest{Project: f.project.ID, Paths: []string{wt}})
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	if pr.RemovedCount != 0 || len(pr.Failed) != 1 {
		t.Fatalf("adopted stale record must not be pruned: %+v", pr)
	}
	if registered := git(t, f.repo, "worktree", "list", "--porcelain"); !strings.Contains(registered, wt) {
		t.Fatal("adopted registration was pruned")
	}
}

func TestAdoptionAcrossProjects(t *testing.T) {
	for _, action := range []string{"list", "remove", "force", "safe", "prune", "prune-task"} {
		t.Run(action, func(t *testing.T) {
			f := newFixture(t)
			wt := f.add("shared")
			ctx := context.Background()
			head := git(t, wt, "rev-parse", "HEAD")
			other, _, err := f.store.CreateProject("adopter", f.repo)
			if err != nil {
				t.Fatal(err)
			}
			// A different spelling of the same physical worktree must protect
			// it even after the directory is gone and only its parent remains.
			alias := filepath.Join(filepath.Dir(f.repo), "worktrees-alias")
			if err := os.Symlink(f.wts, alias); err != nil {
				t.Fatal(err)
			}
			if _, err := f.service().SetExternal(ctx, other.ID, filepath.Join(alias, "shared"), workspace.ExternalAdopted); err != nil {
				t.Fatal(err)
			}
			svc := f.service()
			switch action {
			case "list":
				e := entryOf(t, f.listed(t), wt)
				if !e.Adopted || e.Safe || e.GitSafe || !strings.Contains(e.Unremovable, "Argo 不删除") {
					t.Fatalf("another Project's adoption must be visible and protected: %+v", e)
				}
			case "remove", "force":
				_, err := svc.Remove(ctx, RemoveRequest{Project: f.project.ID, Path: wt, Force: action == "force"})
				if !errors.Is(err, ErrAdopted) {
					t.Fatalf("remove of another Project's adopted worktree: %v", err)
				}
			case "safe":
				res, err := svc.RemoveSafe(ctx, f.project.ID, BatchOptions{Paths: []string{wt}, ExpectedHeads: map[string]string{wt: head}})
				if err != nil || len(res.Removed) != 0 || len(res.Failed) != 1 || !strings.Contains(res.Failed[0].Error, ErrAdopted.Error()) {
					t.Fatalf("safe cleanup must refuse another Project's adoption: %+v, %v", res, err)
				}
			case "prune", "prune-task":
				if action == "prune-task" {
					f.task("shared-task", "done", wt)
					git(t, f.repo, "worktree", "remove", wt)
				} else if err := os.RemoveAll(wt); err != nil {
					t.Fatal(err)
				}
				res, err := svc.Prune(ctx, PruneRequest{Project: f.project.ID, Paths: []string{wt}})
				if err != nil || res.RemovedCount != 0 || len(res.Failed) != 1 || !strings.Contains(res.Failed[0].Error, ErrAdopted.Error()) {
					t.Fatalf("prune must refuse another Project's adoption: %+v, %v", res, err)
				}
				if action == "prune" && !strings.Contains(git(t, f.repo, "worktree", "list", "--porcelain"), wt) {
					t.Fatal("adopted worktree registration was pruned")
				}
				if action == "prune-task" {
					task, err := providers.ReadTask("shared-task")
					if err != nil || task.Worktree.RemovedAt != nil {
						t.Fatalf("adopted task's record was marked removed: %+v, %v", task, err)
					}
				}
				return
			}
			if _, err := os.Stat(wt); err != nil {
				t.Fatalf("adopted worktree must survive %s: %v", action, err)
			}
		})
	}
}

func TestExternalMainCheckoutScanRoot(t *testing.T) {
	for _, rootKind := range []string{"checkout", "parent", "symlink"} {
		t.Run(rootKind, func(t *testing.T) {
			f := newExternalFixture(t)
			svc := f.service()
			if _, err := svc.RemoveScanRoot(f.project.ID, f.scanRoot); err != nil {
				t.Fatal(err)
			}
			root := f.extRepo
			if rootKind == "parent" {
				root = filepath.Dir(root)
			} else if rootKind == "symlink" {
				root = filepath.Join(filepath.Dir(root), "repo-alias")
				if err := os.Symlink(f.extRepo, root); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := svc.AddScanRoot(f.project.ID, root); err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()
			entries, warnings, err := svc.ScanExternal(ctx, f.project.ID)
			if err != nil || len(warnings) != 0 {
				t.Fatalf("scan: %v, %v", warnings, err)
			}
			e := extEntryOf(t, entries, f.extWT)
			if e.State != workspace.ExternalHidden {
				t.Fatalf("discovered worktree must start hidden: %+v", e)
			}
			if id, err := svc.ExternalProject(f.extWT); err != nil || id != f.project.ID {
				t.Errorf("infer Project for discovered worktree: %q, %v", id, err)
			}
			for _, state := range []string{workspace.ExternalShown, workspace.ExternalAdopted, workspace.ExternalHidden} {
				if _, err := svc.SetExternal(ctx, f.project.ID, f.extWT, state); err != nil {
					t.Errorf("discovered worktree must accept %s: %v", state, err)
				}
			}
		})
	}
}

func TestCoversRoot(t *testing.T) {
	for _, tc := range []struct {
		root, path string
		want       bool
	}{
		{"/", "/", true},
		{"/", "/tmp/worktree", true},
		{"/scan", "/scan", true},
		{"/scan/", "/scan/repo/../worktree", true},
		{"/scan", "/scanner/worktree", false},
		{"/scan", "/elsewhere/worktree", false},
		{"/scan", "/", false},
	} {
		t.Run(tc.root+":"+tc.path, func(t *testing.T) {
			if got := coversRoot(tc.root, tc.path); got != tc.want {
				t.Fatalf("coversRoot(%q, %q) = %v, want %v", tc.root, tc.path, got, tc.want)
			}
		})
	}
}

func TestExternalProjectInfersSingleOwningProject(t *testing.T) {
	f := newExternalFixture(t)
	svc := f.service()

	id, err := svc.ExternalProject(f.extWT)
	if err != nil || id != f.project.ID {
		t.Fatalf("infer project: %q %v", id, err)
	}
	// A path no project can see is an explicit error.
	if _, err := svc.ExternalProject(filepath.Join(t.TempDir(), "nobody")); !errors.Is(err, ErrNotExternal) {
		t.Fatalf("unseen path: %v", err)
	}
}

func TestMissingSavedExternalRecordStaysListed(t *testing.T) {
	f := newExternalFixture(t)
	ctx := context.Background()
	if _, err := f.service().SetExternal(ctx, f.project.ID, f.extWT, workspace.ExternalAdopted); err != nil {
		t.Fatal(err)
	}
	// Remove the checkout on disk; the saved record must remain listed as
	// missing so the user can release it, instead of disappearing silently.
	if err := os.RemoveAll(f.extWT); err != nil {
		t.Fatal(err)
	}
	out, _, err := f.service().ScanExternal(ctx, f.project.ID)
	if err != nil {
		t.Fatal(err)
	}
	got := extEntryOf(t, out, f.extWT)
	if !got.Missing || got.State != workspace.ExternalAdopted {
		t.Fatalf("missing record: %+v", got)
	}
}
