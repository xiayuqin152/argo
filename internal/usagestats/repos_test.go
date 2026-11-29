package usagestats

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// makeGitRepo creates the metadata gitx.WorkTreeOf recognises: a .git
// directory with HEAD, objects and refs. No git command runs.
func makeGitRepo(t *testing.T, root string) {
	t.Helper()
	for _, dir := range []string{".git/objects", ".git/refs"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0700); err != nil {
			t.Fatal(err)
		}
	}
	writeFile(t, filepath.Join(root, ".git", "HEAD"), "ref: refs/heads/main\n")
}

// makeLinkedWorktree adds a worktree whose .git file points at the main
// repository's administrative directory, the way git worktree add writes it.
func makeLinkedWorktree(t *testing.T, main, worktree, name string) {
	t.Helper()
	admin := filepath.Join(main, ".git", "worktrees", name)
	writeFile(t, filepath.Join(admin, "HEAD"), "ref: refs/heads/"+name+"\n")
	writeFile(t, filepath.Join(admin, "commondir"), "../..\n")
	if err := os.MkdirAll(worktree, 0700); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(worktree, ".git"), "gitdir: "+admin+"\n")
}

func TestRepoOfMergesLinkedWorktrees(t *testing.T) {
	base := t.TempDir()
	main := filepath.Join(base, "repos", "loom", "main")
	worktree := filepath.Join(base, "repos", "loom", "worktrees", "feat-x")
	makeGitRepo(t, main)
	makeLinkedWorktree(t, main, worktree, "feat-x")
	sub := filepath.Join(main, "internal", "server")
	wtSub := filepath.Join(worktree, "web")
	for _, dir := range []string{sub, wtSub} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}

	var cache repoCache
	for _, cwd := range []string{main, sub} {
		info := cache.repoOf(cwd)
		if !info.ok || info.worktree != main || info.repo != main {
			t.Errorf("%s: %+v, want worktree and repo %s", cwd, info, main)
		}
	}
	info := cache.repoOf(filepath.Join(worktree, "web"))
	if !info.ok || info.worktree != worktree || info.repo != main {
		t.Errorf("linked worktree: %+v, want worktree %s repo %s", info, worktree, main)
	}
	if name := repoName(main); name != "loom" {
		t.Errorf("repoName(%s) = %q, want loom (the directory above main)", main, name)
	}
	top := newTopLevel(base)
	if got := top.worktreeName(main, worktree); got != "worktrees/feat-x" {
		t.Errorf("worktreeName = %q", got)
	}
	if got := top.worktreeName(main, main); got != "main" {
		t.Errorf("main worktree name = %q", got)
	}
}

func TestRepoOfFallsBackForMissingAndNonGitDirectories(t *testing.T) {
	base := t.TempDir()
	plain := filepath.Join(base, "plain")
	if err := os.MkdirAll(plain, 0700); err != nil {
		t.Fatal(err)
	}
	var cache repoCache
	if info := cache.repoOf(plain); info.ok {
		t.Errorf("a plain directory resolved as a repository: %+v", info)
	}
	if info := cache.repoOf(filepath.Join(base, "cleaned")); info.ok {
		t.Errorf("a missing cwd resolved as a repository: %+v", info)
	}
	if info := cache.repoOf(""); info.ok {
		t.Errorf("an empty cwd resolved as a repository: %+v", info)
	}
}

func TestRepoCacheFallsBackWhenCachedCWDDisappears(t *testing.T) {
	main := filepath.Join(t.TempDir(), "repo")
	makeGitRepo(t, main)
	cwd := filepath.Join(main, "removed-subdirectory")
	if err := os.Mkdir(cwd, 0700); err != nil {
		t.Fatal(err)
	}
	var cache repoCache
	if info := cache.repoOf(cwd); !info.ok {
		t.Fatal("existing cwd did not resolve")
	}
	if err := os.Remove(cwd); err != nil {
		t.Fatal(err)
	}
	if info := cache.repoOf(cwd); info.ok {
		t.Fatalf("missing cwd kept its cached repository: %+v", info)
	}
}

// A cached cwd is re-resolved when its .git entry changes or disappears, so
// a worktree that was moved to another repository or removed does not keep
// its old row.
func TestRepoCacheInvalidatesOnGitMTime(t *testing.T) {
	base := t.TempDir()
	mainA := filepath.Join(base, "a")
	mainB := filepath.Join(base, "b")
	worktree := filepath.Join(base, "wt")
	makeGitRepo(t, mainA)
	makeGitRepo(t, mainB)
	makeLinkedWorktree(t, mainA, worktree, "one")
	var cache repoCache
	if info := cache.repoOf(worktree); !info.ok || info.repo != mainA {
		t.Fatalf("initial: %+v", info)
	}
	adminB := filepath.Join(mainB, ".git", "worktrees", "two")
	writeFile(t, filepath.Join(adminB, "HEAD"), "ref: refs/heads/two\n")
	writeFile(t, filepath.Join(adminB, "commondir"), "../..\n")
	writeFile(t, filepath.Join(worktree, ".git"), "gitdir: "+adminB+"\n")
	future := time.Now().Add(time.Hour)
	if err := os.Chtimes(filepath.Join(worktree, ".git"), future, future); err != nil {
		t.Fatal(err)
	}
	if info := cache.repoOf(worktree); !info.ok || info.repo != mainB {
		t.Errorf("changed .git kept the old repository: %+v", info)
	}
	if err := os.Remove(filepath.Join(worktree, ".git")); err != nil {
		t.Fatal(err)
	}
	if info := cache.repoOf(worktree); info.ok {
		t.Errorf("removed .git was still cached: %+v", info)
	}
}

// TestSummaryMergesReposAndShowsWorktrees covers feat/usage-by-repo: usage
// outside every Project is grouped by main repository, a linked worktree is
// merged into it, and each row carries its worktrees with the newest day.
func TestSummaryMergesReposAndShowsWorktrees(t *testing.T) {
	base := t.TempDir()
	home := filepath.Join(base, "home")
	main := filepath.Join(home, "workspaces", "repos", "loom", "main")
	worktree := filepath.Join(home, "workspaces", "repos", "loom", "worktrees", "feat-x")
	plain := filepath.Join(home, "style_demand")
	makeGitRepo(t, main)
	makeLinkedWorktree(t, main, worktree, "feat-x")
	for _, dir := range []string{filepath.Join(main, "internal"), filepath.Join(worktree, "web"), plain} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	claude := filepath.Join(base, "claude")
	var projects []Project
	writeFile(t, filepath.Join(claude, "projects", "-w", "s.jsonl"),
		claudeRecord("main-1", "2026-11-01T10:00:00+08:00", filepath.Join(main, "internal"), "m1", 100, 0, 0, 0)+
			claudeRecord("wt-1", "2026-11-02T10:00:00+08:00", filepath.Join(worktree, "web"), "m1", 200, 0, 0, 0)+
			claudeRecord("wt-2", "2026-11-02T11:00:00+08:00", worktree, "m1", 50, 0, 0, 0)+
			claudeRecord("plain-1", "2026-11-02T12:00:00+08:00", plain, "m1", 7, 0, 0, 0))
	svc, err := New(Options{
		StateFile: filepath.Join(t.TempDir(), "usage-stats.json"), Location: fixedNow().Location(), Now: fixedNow,
		UserHome: home,
		Projects: func() ([]Project, error) { return projects, nil },
		Homes:    []Home{{Path: claude, Engine: "claude", Label: "Claude Code"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	scan(t, svc)
	rows := svc.Summary(7).ByOther
	if len(rows) != 2 {
		t.Fatalf("byOther: %+v", rows)
	}
	repo := rows[0]
	if repo.Name != "loom" || repo.Path != main || !repo.Repo || !repo.Addable || repo.Input != 350 {
		t.Fatalf("repo row: %+v", repo)
	}
	// P2-2: expansion keeps one row per actual cwd (the two worktree cwds are
	// no longer folded together), while the parent total stays at 350.
	if len(repo.Children) != 3 {
		t.Fatalf("children per cwd: %+v", repo.Children)
	}
	byPath := map[string]OtherChild{}
	for _, c := range repo.Children {
		byPath[c.Path] = c
	}
	web := byPath[filepath.Join(worktree, "web")]
	if web.Input != 200 || web.LastDay != "2026-11-02" || web.Name != "worktrees/feat-x/web" {
		t.Errorf("worktree/web cwd child: %+v", web)
	}
	root := byPath[worktree]
	if root.Input != 50 || root.LastDay != "2026-11-02" || root.Name != "worktrees/feat-x" {
		t.Errorf("worktree root cwd child: %+v", root)
	}
	internal := byPath[filepath.Join(main, "internal")]
	if internal.Input != 100 || internal.LastDay != "2026-11-01" || internal.Name != "main/internal" {
		t.Errorf("main/internal cwd child: %+v", internal)
	}
	if dir := rows[1]; dir.Name != "~/style_demand" || dir.Path != plain || dir.Repo || !dir.Addable || dir.Input != 7 {
		t.Errorf("fallback row: %+v", dir)
	}
	if got := svc.Summary(7).Pricing; got.Configured || len(got.UnpricedModels) != 1 || got.UnpricedModels[0] != "m1" {
		t.Errorf("unpriced models without a table: %+v", got)
	}
	projects = []Project{{Name: "loom", Roots: []string{main}}}
	result := svc.Summary(7)
	if len(result.ByOther) != 1 || result.ByOther[0].Path != plain {
		t.Fatalf("linked worktree stayed in other after adding the repository: %+v", result.ByOther)
	}
	if result.ByWorkspace[0].Name != "loom" || result.ByWorkspace[0].Input != 350 {
		t.Fatalf("Project did not include every checkout: %+v", result.ByWorkspace)
	}
	// An explicitly added worktree keeps its own Project attribution.
	projects = append(projects, Project{Name: "feature", Roots: []string{worktree}})
	byProject := map[string]int64{}
	for _, row := range svc.Summary(7).ByWorkspace {
		byProject[row.Name] = row.Input
	}
	if byProject["feature"] != 250 || byProject["loom"] != 100 {
		t.Fatalf("explicit worktree Project lost its attribution: %+v", byProject)
	}
}
