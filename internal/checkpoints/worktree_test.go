package checkpoints

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"loom/internal/gitx"
	"loom/internal/workspace"
)

// RV-01/RV-07: the review's snapshot holds tracked changes and untracked,
// not ignored files, leaves oversize untracked files out, writes no ref and
// does not touch the user's index, work tree or stash; the same state gives
// the same commit, and an override puts back an older blob of one path.
func TestWorktreeCommit(t *testing.T) {
	base := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
	repo := filepath.Join(base, "r")
	initRepo(t, repo, map[string]string{"a.txt": "one\n", ".gitignore": "build/\n", "bin/x.sh": "#!/bin/sh\n"})
	os.Chmod(filepath.Join(repo, "bin/x.sh"), 0755)
	gitRun(t, repo, "add", "-A")
	gitRun(t, repo, "commit", "-qm", "mode")
	writeFile(t, filepath.Join(repo, "a.txt"), "two\n")
	writeFile(t, filepath.Join(repo, "new.txt"), "new\n")
	writeFile(t, filepath.Join(repo, "build/out.txt"), "ignored\n")
	writeFile(t, filepath.Join(repo, "big.bin"), strings.Repeat("x", 2048))
	writeFile(t, filepath.Join(repo, "bin/x.sh"), "#!/bin/sh\necho changed\n")
	idx, st, refs := indexHash(t, repo), status(t, repo), gitRun(t, repo, "for-each-ref")
	ctx := context.Background()
	c1, oversize, err := WorktreeCommit(ctx, repo, 1024, nil)
	if err != nil {
		t.Fatal(err)
	}
	if indexHash(t, repo) != idx || status(t, repo) != st || gitRun(t, repo, "for-each-ref") != refs || stashList(t, repo) != "" {
		t.Fatal("the snapshot changed the user's git state")
	}
	if len(oversize) != 1 || oversize[0] != "big.bin" {
		t.Fatalf("oversize %v", oversize)
	}
	files := gitRun(t, repo, "ls-tree", "-r", "--name-only", c1)
	for _, want := range []string{"a.txt", "new.txt", "bin/x.sh"} {
		if !strings.Contains(files, want) {
			t.Fatalf("%s missing from %s", want, files)
		}
	}
	if strings.Contains(files, "build/") || strings.Contains(files, "big.bin") {
		t.Fatalf("ignored or oversize file recorded: %s", files)
	}
	if got := gitRun(t, repo, "show", c1+":a.txt"); got != "two" {
		t.Fatalf("a.txt = %q", got)
	}
	if gitRun(t, repo, "rev-parse", c1+"^") != head(t, repo) {
		t.Fatal("snapshot is not on HEAD")
	}
	if again, _, err := WorktreeCommit(ctx, repo, 1024, nil); err != nil || again != c1 {
		t.Fatalf("same state, different commit: %s %s %v", c1, again, err)
	}
	// An override with the committed blob of a.txt, and of the executable.
	oldA := gitRun(t, repo, "rev-parse", "HEAD:a.txt")
	oldX := gitRun(t, repo, "rev-parse", "HEAD:bin/x.sh")
	c2, _, err := WorktreeCommit(ctx, repo, 1024, map[string]string{"a.txt": oldA, "bin/x.sh": oldX, "new.txt": strings.Repeat("0", 40)})
	if err != nil {
		t.Fatal(err)
	}
	if got := gitRun(t, repo, "show", c2+":a.txt"); got != "one" {
		t.Fatalf("override a.txt = %q", got)
	}
	if mode := strings.Fields(gitRun(t, repo, "ls-tree", c2, "--", "bin/x.sh"))[0]; mode != "100755" {
		t.Fatalf("override lost the mode: %s", mode)
	}
	if got := gitRun(t, repo, "show", c2+":new.txt"); got != "new" {
		t.Fatalf("a missing override blob replaced the content: %q", got)
	}
	if indexHash(t, repo) != idx || status(t, repo) != st {
		t.Fatal("the override changed the user's git state")
	}
}

// A same-size edit made in the same timestamp tick as the index write is
// "racily clean" in git's eyes: only its content tells it apart. The private
// index copies must keep that, or the snapshot records the old content (int41)
// and a diff through WorktreeIndex misses the change.
// The tick is pinned with Chtimes and core.trustctime=false, since ctime
// cannot be set.
func TestSnapshotSeesRacilyCleanEdit(t *testing.T) {
	base := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
	repo := filepath.Join(base, "r")
	initRepo(t, repo, map[string]string{"a.txt": "one\n"})
	gitRun(t, repo, "config", "core.trustctime", "false")
	tick := time.Now().Add(-time.Hour).Truncate(time.Second)
	a, idx := filepath.Join(repo, "a.txt"), filepath.Join(repo, ".git", "index")
	os.Chtimes(a, tick, tick)
	gitRun(t, repo, "update-index", "--refresh") // the entry now records tick
	writeFile(t, a, "two\n")
	for _, p := range []string{a, idx} {
		if err := os.Chtimes(p, tick, tick); err != nil {
			t.Fatal(err)
		}
	}
	ctx := context.Background()
	c, _, err := WorktreeCommit(ctx, repo, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := gitRun(t, repo, "show", c+":a.txt"); got != "two" {
		t.Fatalf("snapshot a.txt = %q", got)
	}
	private, done, err := WorktreeIndex(ctx, repo, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	cmd := exec.Command("git", "diff", "--name-only", "HEAD")
	cmd.Dir, cmd.Env = repo, append(os.Environ(), "GIT_INDEX_FILE="+private)
	if out, err := cmd.Output(); err != nil || strings.TrimSpace(string(out)) != "a.txt" {
		t.Fatalf("diff through the private index: %q %v", out, err)
	}
}

func installGitCounter(t *testing.T) func() []string {
	t.Helper()
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatalf("git not found: %v", err)
	}
	dir := t.TempDir()
	logPath := filepath.Join(dir, "git.log")
	script := fmt.Sprintf("#!/bin/sh\necho \"$*\" >> %q\nexec %q \"$@\"\n", logPath, realGit)
	wrapper := filepath.Join(dir, "git")
	if err := os.WriteFile(wrapper, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return func() []string {
		raw, err := os.ReadFile(logPath)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			t.Fatal(err)
		}
		trimmed := strings.TrimSpace(string(raw))
		if trimmed == "" {
			return nil
		}
		return strings.Split(trimmed, "\n")
	}
}

func TestOverrideTreeSpecialFilenamesAndMalformedOIDs(t *testing.T) {
	base := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
	repo := filepath.Join(base, "r")
	initRepo(t, repo, map[string]string{
		"a.txt":                  "v1\n",
		"bin/run.sh":             "#!/bin/sh\necho v1\n",
		"glob*.txt":              "glob-v1\n",
		"file[1].txt":            "bracket-v1\n",
		"foo:bar.txt":            "colon-v1\n",
		"dir with space/a b.txt": "space-v1\n",
		"keep1.txt":              "keep1-v1\n",
		"keep2.txt":              "keep2-v1\n",
		"keep3.txt":              "keep3-v1\n",
		"keep4.txt":              "keep4-v1\n",
		"keep5.txt":              "keep5-v1\n",
		"keep6.txt":              "keep6-v1\n",
		"keep7.txt":              "keep7-v1\n",
		"keep8.txt":              "keep8-v1\n",
	})
	if err := os.Chmod(filepath.Join(repo, "bin/run.sh"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("a.txt", filepath.Join(repo, "link.txt")); err != nil {
		t.Fatal(err)
	}
	gitRun(t, repo, "add", "-A")
	gitRun(t, repo, "commit", "-qm", "v1")

	oldBlobs := map[string]string{}
	for _, p := range []string{"a.txt", "bin/run.sh", "link.txt", "glob*.txt", "file[1].txt", "foo:bar.txt", "dir with space/a b.txt"} {
		oldBlobs[p] = gitRun(t, repo, "rev-parse", "HEAD:"+p)
	}
	headCommit := gitRun(t, repo, "rev-parse", "HEAD")
	headTree := gitRun(t, repo, "rev-parse", "HEAD^{tree}")

	// Modify all files in working tree.
	writeFile(t, filepath.Join(repo, "a.txt"), "v2\n")
	writeFile(t, filepath.Join(repo, "bin/run.sh"), "#!/bin/sh\necho v2\n")
	os.Remove(filepath.Join(repo, "link.txt"))
	if err := os.Symlink("foo:bar.txt", filepath.Join(repo, "link.txt")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(repo, "glob*.txt"), "glob-v2\n")
	writeFile(t, filepath.Join(repo, "file[1].txt"), "bracket-v2\n")
	writeFile(t, filepath.Join(repo, "foo:bar.txt"), "colon-v2\n")
	writeFile(t, filepath.Join(repo, "dir with space/a b.txt"), "space-v2\n")
	for i := 1; i <= 8; i++ {
		writeFile(t, filepath.Join(repo, fmt.Sprintf("keep%d.txt", i)), fmt.Sprintf("keep%d-v2\n", i))
	}

	override := map[string]string{
		"a.txt":                  oldBlobs["a.txt"],
		"bin/run.sh":             oldBlobs["bin/run.sh"],
		"link.txt":               oldBlobs["link.txt"],
		"glob*.txt":              oldBlobs["glob*.txt"],
		"file[1].txt":            oldBlobs["file[1].txt"],
		"foo:bar.txt":            oldBlobs["foo:bar.txt"],
		"dir with space/a b.txt": oldBlobs["dir with space/a b.txt"],
		"brand-new.txt":          oldBlobs["a.txt"], // path absent from tree -> mode 100644
		// Invalid / non-blob / malformed OIDs must be skipped without desyncing valid entries.
		"keep1.txt": strings.Repeat("0", 40),
		"keep2.txt": headCommit,
		"keep3.txt": headTree,
		"keep4.txt": "",
		"keep5.txt": "bad oid",
		"keep6.txt": "bad\noid",
		"keep7.txt": "bad\toid\r",
		"keep8.txt": "bad\x00oid",
	}

	c, _, err := WorktreeCommit(context.Background(), repo, 0, override)
	if err != nil {
		t.Fatalf("WorktreeCommit: %v", err)
	}

	wantContent := map[string]string{
		"a.txt":                  "v1",
		"bin/run.sh":             "#!/bin/sh\necho v1",
		"link.txt":               "a.txt",
		"glob*.txt":              "glob-v1",
		"file[1].txt":            "bracket-v1",
		"foo:bar.txt":            "colon-v1",
		"dir with space/a b.txt": "space-v1",
		"brand-new.txt":          "v1",
	}
	for p, want := range wantContent {
		if got := gitRun(t, repo, "show", c+":"+p); got != want {
			t.Errorf("%s content = %q, want %q", p, got, want)
		}
	}
	wantModes := map[string]string{
		"bin/run.sh":             "100755",
		"link.txt":               "120000",
		"glob*.txt":              "100644",
		"foo:bar.txt":            "100644",
		"dir with space/a b.txt": "100644",
		"brand-new.txt":          "100644",
	}
	for p, want := range wantModes {
		fields := strings.Fields(gitRun(t, repo, "ls-tree", "--full-tree", c, "--", ":(literal)"+p))
		if len(fields) == 0 || fields[0] != want {
			t.Errorf("%s mode = %v, want %s", p, fields, want)
		}
	}
	for i := 1; i <= 8; i++ {
		p := fmt.Sprintf("keep%d.txt", i)
		want := fmt.Sprintf("keep%d-v2", i)
		if got := gitRun(t, repo, "show", c+":"+p); got != want {
			t.Errorf("invalid override for %s replaced working-tree content: got %q, want %q", p, got, want)
		}
	}
}

func TestOverrideTreeConstantForkCount(t *testing.T) {
	base := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
	repo := filepath.Join(base, "r")
	initial := map[string]string{}
	for i := 0; i < 25; i++ {
		initial[fmt.Sprintf("f%02d.txt", i)] = fmt.Sprintf("old-%02d\n", i)
	}
	initRepo(t, repo, initial)

	override5 := map[string]string{}
	override25 := map[string]string{}
	for i := 0; i < 25; i++ {
		p := fmt.Sprintf("f%02d.txt", i)
		oid := gitRun(t, repo, "rev-parse", "HEAD:"+p)
		override25[p] = oid
		if i < 5 {
			override5[p] = oid
		}
		writeFile(t, filepath.Join(repo, p), fmt.Sprintf("new-%02d\n", i))
	}

	s := &Service{maxFileSize: DefaultMaxFileSize, gitTimeout: time.Minute, now: time.Now}
	ctx := context.Background()
	snap, err := s.snapshot(ctx, repo, true)
	if err != nil {
		t.Fatal(err)
	}

	calls := installGitCounter(t)
	if _, err := s.overrideTree(ctx, repo, snap.Tree, override5); err != nil {
		t.Fatal(err)
	}
	count5 := len(calls())
	if _, err := s.overrideTree(ctx, repo, snap.Tree, override25); err != nil {
		t.Fatal(err)
	}
	count25 := len(calls()) - count5
	if count5 != 5 || count25 != 5 {
		t.Fatalf("expected constant 5 git spawns for overrideTree (5 vs 25 overrides), got %d and %d: %v", count5, count25, calls())
	}
}

func TestSnapshotMetadataLinkedWorktreeAndHeadStates(t *testing.T) {
	base := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
	s := &Service{maxFileSize: DefaultMaxFileSize, gitTimeout: time.Minute, now: time.Now}
	ctx := context.Background()

	// Normal repo with spaces in directory name.
	repo := filepath.Join(base, "my repo ")
	initRepo(t, repo, map[string]string{"a.txt": "one\n"})
	writeFile(t, filepath.Join(repo, "a.txt"), "two\n")

	t.Run("normal repo merges rev-parse and skips symbolic-ref and HEAD^{tree}", func(t *testing.T) {
		calls := installGitCounter(t)
		snap, err := s.snapshot(ctx, repo, true)
		if err != nil {
			t.Fatalf("snapshot: %v", err)
		}
		if snap.Branch != "refs/heads/main" {
			t.Fatalf("Branch = %q, want refs/heads/main", snap.Branch)
		}
		if snap.GitDir != snap.CommonDir || snap.GitDir == "" {
			t.Fatalf("GitDir=%q CommonDir=%q", snap.GitDir, snap.CommonDir)
		}
		if snap.Files != 1 {
			t.Fatalf("Files = %d, want 1", snap.Files)
		}
		for _, c := range calls() {
			if strings.Contains(c, "symbolic-ref") || strings.Contains(c, "HEAD^{tree}") {
				t.Errorf("unexpected redundant git call: %s", c)
			}
		}
	})

	// Linked worktree.
	wt := filepath.Join(base, "linked wt")
	gitRun(t, repo, "worktree", "add", "-q", "-b", "feat/linked", wt)
	snapWT, err := s.snapshot(ctx, wt, true)
	if err != nil {
		t.Fatalf("linked worktree snapshot: %v", err)
	}
	if snapWT.Branch != "refs/heads/feat/linked" {
		t.Fatalf("linked worktree Branch = %q, want refs/heads/feat/linked", snapWT.Branch)
	}
	if snapWT.GitDir == snapWT.CommonDir || !strings.HasSuffix(snapWT.CommonDir, ".git") {
		t.Fatalf("linked worktree GitDir=%q CommonDir=%q", snapWT.GitDir, snapWT.CommonDir)
	}

	// Detached HEAD.
	gitRun(t, wt, "checkout", "-q", "--detach", "HEAD")
	t.Run("detached HEAD", func(t *testing.T) {
		calls := installGitCounter(t)
		snapDet, err := s.snapshot(ctx, wt, true)
		if err != nil {
			t.Fatalf("detached snapshot: %v", err)
		}
		if snapDet.Branch != "HEAD" {
			t.Fatalf("detached Branch = %q, want HEAD", snapDet.Branch)
		}
		for _, c := range calls() {
			if strings.Contains(c, "symbolic-ref") {
				t.Errorf("detached HEAD should not spawn symbolic-ref: %s", c)
			}
		}
	})

	// Unborn branch.
	unborn := filepath.Join(base, "unborn")
	if err := os.MkdirAll(unborn, 0o700); err != nil {
		t.Fatal(err)
	}
	gitRun(t, unborn, "init", "-q", "-b", "fresh")
	writeFile(t, filepath.Join(unborn, "u.txt"), "hello\n")
	snapUnborn, err := s.snapshot(ctx, unborn, true)
	if err != nil {
		t.Fatalf("unborn snapshot: %v", err)
	}
	if snapUnborn.Head != "" || snapUnborn.Branch != "refs/heads/fresh" || snapUnborn.Files != 1 {
		t.Fatalf("unborn snap = %+v", snapUnborn)
	}

	// Bare repo, inside .git, and non-git dir all fail with "不是 Git 工作区".
	bare := filepath.Join(base, "bare.git")
	gitRun(t, base, "init", "-q", "--bare", bare)
	plain := filepath.Join(base, "plain")
	os.MkdirAll(plain, 0o700)
	for name, dir := range map[string]string{
		"bare":       bare,
		"inside.git": filepath.Join(repo, ".git"),
		"plain":      plain,
	} {
		if _, err := s.snapshot(ctx, dir, true); err == nil || !strings.Contains(err.Error(), "不是 Git 工作区") {
			t.Errorf("%s: err = %v, want 不是 Git 工作区", name, err)
		}
	}

	// Reftable stub (ref: refs/heads/.invalid) and symlink HEAD both fall back to symbolic-ref.
	t.Run("readHeadBranch falls back for reftable stub and symlink", func(t *testing.T) {
		fakeGitDir := filepath.Join(base, "fake-gitdir-reftable")
		os.MkdirAll(fakeGitDir, 0o700)
		writeFile(t, filepath.Join(fakeGitDir, "HEAD"), "ref: refs/heads/.invalid\n")
		calls := installGitCounter(t)
		got := s.readHeadBranch(ctx, repo, fakeGitDir)
		if got != "refs/heads/main" {
			t.Fatalf("reftable stub fallback = %q, want refs/heads/main", got)
		}
		if len(calls()) != 1 || !strings.Contains(calls()[0], "symbolic-ref") {
			t.Fatalf("reftable stub did not fall back to symbolic-ref: %v", calls())
		}

		fakeSymDir := filepath.Join(base, "fake-gitdir-sym")
		os.MkdirAll(fakeSymDir, 0o700)
		if err := os.Symlink(filepath.Join(repo, ".git", "HEAD"), filepath.Join(fakeSymDir, "HEAD")); err != nil {
			t.Fatal(err)
		}
		nBefore := len(calls())
		gotSym := s.readHeadBranch(ctx, repo, fakeSymDir)
		if gotSym != "refs/heads/main" {
			t.Fatalf("symlink HEAD fallback = %q, want refs/heads/main", gotSym)
		}
		if len(calls())-nBefore != 1 || !strings.Contains(calls()[nBefore], "symbolic-ref") {
			t.Fatalf("symlink HEAD did not fall back to symbolic-ref: %v", calls()[nBefore:])
		}
	})
}

func TestChangedCountMatchesHeadTreeAcrossCommitShapes(t *testing.T) {
	base := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
	s := &Service{maxFileSize: DefaultMaxFileSize, gitTimeout: time.Minute, now: time.Now}
	ctx := context.Background()

	assertMatchesHeadTree := func(t *testing.T, repo string, want int) {
		t.Helper()
		snap, err := s.snapshot(ctx, repo, true)
		if err != nil {
			t.Fatalf("snapshot: %v", err)
		}
		if snap.Files != want {
			t.Fatalf("snap.Files = %d, want %d", snap.Files, want)
		}
		headTree := gitRun(t, repo, "rev-parse", "HEAD^{tree}")
		outTree, err := s.git(ctx, repo, nil, nil, "diff-tree", "-r", "-z", "--name-status", "--no-renames", headTree, snap.Tree)
		if err != nil {
			t.Fatal(err)
		}
		outHead, err := s.git(ctx, repo, nil, nil, "diff-tree", "-r", "-z", "--name-status", "--no-renames", snap.Head, snap.Tree)
		if err != nil {
			t.Fatal(err)
		}
		if string(outHead) != string(outTree) {
			t.Fatalf("diff-tree output differed:\nhead: %q\ntree: %q", outHead, outTree)
		}
	}

	// Root commit: clean, content change, mode-only change.
	repo := filepath.Join(base, "r")
	initRepo(t, repo, map[string]string{"a.txt": "one\n", "b.sh": "#!/bin/sh\n"})
	assertMatchesHeadTree(t, repo, 0)
	writeFile(t, filepath.Join(repo, "a.txt"), "two\n")
	assertMatchesHeadTree(t, repo, 1)
	if err := os.Chmod(filepath.Join(repo, "b.sh"), 0o755); err != nil {
		t.Fatal(err)
	}
	assertMatchesHeadTree(t, repo, 2)

	// Merge commit: clean and dirty.
	gitRun(t, repo, "add", "-A")
	gitRun(t, repo, "commit", "-qm", "on main")
	gitRun(t, repo, "checkout", "-q", "-b", "side", "HEAD~1")
	writeFile(t, filepath.Join(repo, "side.txt"), "side\n")
	gitRun(t, repo, "add", "-A")
	gitRun(t, repo, "commit", "-qm", "on side")
	gitRun(t, repo, "checkout", "-q", "main")
	gitRun(t, repo, "merge", "-q", "--no-edit", "side")
	assertMatchesHeadTree(t, repo, 0)
	writeFile(t, filepath.Join(repo, "side.txt"), "side edited\n")
	assertMatchesHeadTree(t, repo, 1)
}

func TestSnapshotAndWorktreeIndexRejectMissingNestedAndFileInsideParentRepo(t *testing.T) {
	base := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
	parent := filepath.Join(base, "parent")
	initRepo(t, parent, map[string]string{"a.txt": "committed\n"})
	// Untracked sentinel file in parent: if snapshotWith wrongly resolves to
	// parent, git add -A hashes this file into parent/.git/objects.
	writeFile(t, filepath.Join(parent, "untracked-sentinel.txt"), "do not hash into parent\n")
	sentinelOID := gitRun(t, parent, "hash-object", "untracked-sentinel.txt")
	hasObject := func(oid string) bool {
		cmd := exec.Command("git", "cat-file", "-e", oid)
		cmd.Dir = parent
		return cmd.Run() == nil
	}
	if hasObject(sentinelOID) {
		t.Fatalf("sentinel blob %s unexpectedly exists before test", sentinelOID)
	}

	deletedWT := filepath.Join(parent, ".worktrees", "deleted-wt")
	regularFile := filepath.Join(parent, "a.txt")
	danglingLink := filepath.Join(parent, "dangling-wt")
	if err := os.Symlink(filepath.Join(parent, "no-such-dir"), danglingLink); err != nil {
		t.Fatal(err)
	}

	s := &Service{maxFileSize: DefaultMaxFileSize, gitTimeout: time.Minute, now: time.Now}
	ctx := context.Background()
	for name, bad := range map[string]string{
		"deleted nested worktree": deletedWT,
		"regular file in repo":    regularFile,
		"dangling symlink":        danglingLink,
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := s.snapshot(ctx, bad, true); err == nil || !strings.Contains(err.Error(), "不是 Git 工作区") {
				t.Fatalf("snapshot(%s) = %v, want 不是 Git 工作区", bad, err)
			}
			if _, _, err := WorktreeCommit(ctx, bad, 0, nil); err == nil || !strings.Contains(err.Error(), "不是 Git 工作区") {
				t.Fatalf("WorktreeCommit(%s) = %v, want 不是 Git 工作区", bad, err)
			}
			if idx, done, err := WorktreeIndex(ctx, bad, 0); err == nil {
				done()
				t.Fatalf("WorktreeIndex(%s) unexpectedly succeeded with %s", bad, idx)
			}
			if hasObject(sentinelOID) {
				t.Fatalf("%s caused parent repo to be snapshotted (hashed %s)", name, sentinelOID)
			}
		})
	}
}

func sharedIndexFiles(t *testing.T, gitDir string) map[string][]byte {
	t.Helper()
	entries, err := os.ReadDir(gitDir)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string][]byte{}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "sharedindex.") {
			b, err := os.ReadFile(filepath.Join(gitDir, e.Name()))
			if err != nil {
				t.Fatal(err)
			}
			out[e.Name()] = b
		}
	}
	return out
}

func mustReadBytes(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestPrivateIndexDoesNotCorruptSplitIndex(t *testing.T) {
	f := newFixture(t, Options{})
	repo := f.repos[0]
	gitDir := filepath.Join(repo, ".git")

	writeFile(t, filepath.Join(repo, "a.txt"), "staged\n")
	gitRun(t, repo, "add", "a.txt")
	gitRun(t, repo, "config", "core.splitIndex", "true")
	gitRun(t, repo, "config", "splitIndex.maxPercentChange", "0")
	gitRun(t, repo, "config", "splitIndex.sharedIndexExpire", "now")
	gitRun(t, repo, "update-index", "--split-index")

	writeFile(t, filepath.Join(repo, "a.txt"), "worktree\n")
	writeFile(t, filepath.Join(repo, "new.txt"), "untracked\n")

	sharedBefore := sharedIndexFiles(t, gitDir)
	if len(sharedBefore) != 1 {
		t.Fatalf("expected 1 sharedindex.* before test, got %d", len(sharedBefore))
	}
	indexBefore := mustReadBytes(t, filepath.Join(gitDir, "index"))
	statusBefore := status(t, repo)

	assertUntouched := func(step string) {
		t.Helper()
		sharedAfter := sharedIndexFiles(t, gitDir)
		if !maps.EqualFunc(sharedBefore, sharedAfter, bytes.Equal) {
			t.Fatalf("%s mutated sharedindex.*: before=%v after=%v", step, slices.Collect(maps.Keys(sharedBefore)), slices.Collect(maps.Keys(sharedAfter)))
		}
		if !bytes.Equal(indexBefore, mustReadBytes(t, filepath.Join(gitDir, "index"))) {
			t.Fatalf("%s mutated real .git/index", step)
		}
		if got := status(t, repo); got != statusBefore {
			t.Fatalf("%s changed git status: got %q, want %q", step, got, statusBefore)
		}
	}

	// 1) Checkpoint Create exercises snapshotOpts (seeded write-tree, add -A, final write-tree).
	cp := f.create(TriggerManual)
	assertUntouched("Create")
	var rec Repo
	for _, r := range cp.Repos {
		if r.Path == realPath(t, repo) {
			rec = r
		}
	}
	if rec.Commit == "" || rec.Index == "" {
		t.Fatalf("checkpoint missing commit or staged index tree: %+v", rec)
	}
	if got := gitRun(t, repo, "show", rec.Tree+":a.txt"); got != "worktree" {
		t.Fatalf("snapshot worktree a.txt = %q, want worktree", got)
	}
	if got := gitRun(t, repo, "show", rec.Tree+":new.txt"); got != "untracked" {
		t.Fatalf("snapshot worktree new.txt = %q, want untracked", got)
	}
	if got := gitRun(t, repo, "show", rec.Index+":a.txt"); got != "staged" {
		t.Fatalf("snapshot staged a.txt = %q, want staged", got)
	}

	// 2) WorktreeCommit with override exercises snapshotOpts + overrideTree (read-tree, update-index, write-tree).
	ctx := context.Background()
	headA := gitRun(t, repo, "rev-parse", "HEAD:a.txt")
	c, _, err := WorktreeCommit(ctx, repo, 0, map[string]string{"a.txt": headA})
	if err != nil {
		t.Fatalf("WorktreeCommit with override: %v", err)
	}
	assertUntouched("WorktreeCommit")
	if got := gitRun(t, repo, "show", c+":a.txt"); got != "one" {
		t.Fatalf("override a.txt = %q, want one", got)
	}
	if got := gitRun(t, repo, "show", c+":new.txt"); got != "untracked" {
		t.Fatalf("override new.txt = %q, want untracked", got)
	}

	// 3) RemovePath exercises treeWithout (read-tree, update-index --force-remove, write-tree).
	res, err := f.svc.RemovePath(repo, "new.txt")
	if err != nil {
		t.Fatalf("RemovePath: %v", err)
	}
	if res.Checkpoints != 1 {
		t.Fatalf("RemovePath checkpoints = %d, want 1", res.Checkpoints)
	}
	assertUntouched("RemovePath")

	// 4) Linked worktree with its own split index.
	wt := filepath.Join(f.base, "linked-split")
	gitRun(t, repo, "worktree", "add", "-q", "-b", "feat/split", wt)
	wtGitDir := gitRun(t, wt, "rev-parse", "--absolute-git-dir")
	gitRun(t, wt, "update-index", "--split-index")
	writeFile(t, filepath.Join(wt, "a.txt"), "wt changed\n")
	writeFile(t, filepath.Join(wt, "wt-new.txt"), "wt new\n")
	wtSharedBefore := sharedIndexFiles(t, wtGitDir)
	if len(wtSharedBefore) != 1 {
		t.Fatalf("expected 1 linked worktree sharedindex.*, got %d", len(wtSharedBefore))
	}
	wtIndexBefore := mustReadBytes(t, filepath.Join(wtGitDir, "index"))
	wtStatusBefore := status(t, wt)
	if _, _, err := WorktreeCommit(ctx, wt, 0, map[string]string{"a.txt": headA}); err != nil {
		t.Fatalf("linked worktree WorktreeCommit: %v", err)
	}
	if !maps.EqualFunc(wtSharedBefore, sharedIndexFiles(t, wtGitDir), bytes.Equal) {
		t.Fatalf("linked worktree WorktreeCommit mutated sharedindex.*")
	}
	if !bytes.Equal(wtIndexBefore, mustReadBytes(t, filepath.Join(wtGitDir, "index"))) {
		t.Fatalf("linked worktree WorktreeCommit mutated real index")
	}
	if got := status(t, wt); got != wtStatusBefore {
		t.Fatalf("linked worktree status changed: got %q, want %q", got, wtStatusBefore)
	}
}

func TestSnapshotLinkedWorktreeSparseCheckout(t *testing.T) {
	for _, sparseIndex := range []bool{false, true} {
		name := "cone"
		if sparseIndex {
			name = "sparse-index"
		}
		t.Run(name, func(t *testing.T) {
			base := t.TempDir()
			t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
			repo := filepath.Join(base, "repo")
			initRepo(t, repo, map[string]string{
				"top.txt":       "top\n",
				"src/in.txt":    "in\n",
				"other/out.txt": "out\n",
				".gitignore":    "ignored/\n",
			})
			ctx := context.Background()
			wt := filepath.Join(base, "wt")
			if sparseIndex {
				gitRun(t, repo, "worktree", "add", "-q", "--no-checkout", "-b", "feat-"+name, wt, "HEAD")
				gitRun(t, wt, "sparse-checkout", "init", "--cone", "--sparse-index")
				gitRun(t, wt, "sparse-checkout", "set", "src")
				gitRun(t, wt, "checkout", "-q", "HEAD")
				if sparseEntries := gitRun(t, wt, "ls-files", "--sparse"); !strings.Contains(sparseEntries, "other/") {
					t.Fatalf("expected collapsed sparse directory entry other/ in %q", sparseEntries)
				}
			} else {
				if err := gitx.AddWorktree(ctx, repo, wt, []string{"-b", "feat-" + name, wt, "HEAD"}, []string{"src"}); err != nil {
					t.Fatalf("AddWorktree: %v", err)
				}
			}
			if _, err := os.Stat(filepath.Join(wt, "other", "out.txt")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("other/out.txt should be outside sparse checkout: %v", err)
			}

			// Stage a change inside cone, then edit worktree, and add untracked files inside & outside cone.
			writeFile(t, filepath.Join(wt, "top.txt"), "top-staged\n")
			gitRun(t, wt, "add", "top.txt")
			writeFile(t, filepath.Join(wt, "top.txt"), "top-worktree\n")
			writeFile(t, filepath.Join(wt, "src", "in.txt"), "in-edited\n")
			writeFile(t, filepath.Join(wt, "src", "new-in.txt"), "new-in\n")
			writeFile(t, filepath.Join(wt, "other", "new-out.txt"), "new-out\n")
			writeFile(t, filepath.Join(wt, "extra", "untracked.txt"), "extra\n")
			writeFile(t, filepath.Join(wt, "ignored", "skip.txt"), "skip\n")
			writeFile(t, filepath.Join(wt, "other", "big.bin"), strings.Repeat("x", 2048))
			writeFile(t, filepath.Join(wt, "other", ".env"), "TOKEN=secret\n")

			wtGitDir := gitRun(t, wt, "rev-parse", "--absolute-git-dir")
			indexBefore := mustReadBytes(t, filepath.Join(wtGitDir, "index"))
			statusBefore := status(t, wt)

			s := &Service{maxFileSize: 1024, skipSecrets: true, gitTimeout: time.Minute, now: time.Now}
			snap, err := s.snapshot(ctx, wt, false)
			if err != nil {
				t.Fatalf("snapshot in sparse worktree failed: %v", err)
			}
			for path, want := range map[string]string{
				"top.txt":             "top-worktree",
				"src/in.txt":          "in-edited",
				"src/new-in.txt":      "new-in",
				"other/out.txt":       "out",
				"other/new-out.txt":   "new-out",
				"extra/untracked.txt": "extra",
			} {
				if got := gitRun(t, wt, "show", snap.Tree+":"+path); got != want {
					t.Errorf("snap.Tree %s = %q, want %q", path, got, want)
				}
			}
			files := gitRun(t, wt, "ls-tree", "-r", "--name-only", snap.Tree)
			for _, excluded := range []string{"ignored/skip.txt", "other/big.bin", "other/.env"} {
				if strings.Contains(files, excluded) {
					t.Errorf("excluded file %s unexpectedly recorded in %s", excluded, files)
				}
			}
			if !slices.Equal(snap.Oversize, []string{"other/big.bin"}) {
				t.Errorf("Oversize = %v, want [other/big.bin]", snap.Oversize)
			}
			if !slices.Equal(snap.Secrets, []string{"other/.env"}) {
				t.Errorf("Secrets = %v, want [other/.env]", snap.Secrets)
			}
			if got := gitRun(t, wt, "show", snap.Index+":top.txt"); got != "top-staged" {
				t.Errorf("snap.Index top.txt = %q, want top-staged", got)
			}
			if got := gitRun(t, wt, "show", snap.Index+":other/out.txt"); got != "out" {
				t.Errorf("snap.Index other/out.txt = %q, want out", got)
			}
			if snap.Files != 5 {
				t.Errorf("snap.Files = %d, want 5", snap.Files)
			}

			// WorktreeCommit with override must also succeed on the sparse worktree.
			headIn := gitRun(t, wt, "rev-parse", "HEAD:src/in.txt")
			c, oversize, err := WorktreeCommit(ctx, wt, 1024, map[string]string{"src/in.txt": headIn})
			if err != nil {
				t.Fatalf("WorktreeCommit in sparse worktree failed: %v", err)
			}
			if !slices.Equal(oversize, []string{"other/big.bin"}) {
				t.Errorf("WorktreeCommit oversize = %v, want [other/big.bin]", oversize)
			}
			if got := gitRun(t, wt, "show", c+":src/in.txt"); got != "in" {
				t.Errorf("WorktreeCommit override src/in.txt = %q, want in", got)
			}
			if got := gitRun(t, wt, "show", c+":other/out.txt"); got != "out" {
				t.Errorf("WorktreeCommit lost out-of-cone tracked other/out.txt: %q", got)
			}
			if got := gitRun(t, wt, "show", c+":other/new-out.txt"); got != "new-out" {
				t.Errorf("WorktreeCommit missed out-of-cone untracked other/new-out.txt: %q", got)
			}

			// Real worktree index and sparse state remain untouched.
			if !bytes.Equal(indexBefore, mustReadBytes(t, filepath.Join(wtGitDir, "index"))) {
				t.Fatal("snapshot mutated sparse worktree real index")
			}
			if got := status(t, wt); got != statusBefore {
				t.Fatalf("sparse worktree status changed: got %q, want %q", got, statusBefore)
			}
			if _, err := os.Stat(filepath.Join(wt, "other", "out.txt")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("other/out.txt unexpectedly materialized on disk: %v", err)
			}
			if sparseIndex {
				if sparseEntries := gitRun(t, wt, "ls-files", "--sparse"); !strings.Contains(sparseEntries, "other/") {
					t.Fatalf("real sparse-index collapsed entry other/ was expanded: %q", sparseEntries)
				}
			}
		})
	}
}

func TestSnapshotPreservesSparseAndForceTrackedIgnoredWhenIndexLocked(t *testing.T) {
	for _, sparseIndex := range []bool{false, true} {
		name := "cone"
		if sparseIndex {
			name = "sparse-index"
		}
		t.Run(name, func(t *testing.T) {
			base := t.TempDir()
			t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
			t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "config"))
			repo := filepath.Join(base, "repo")
			initRepo(t, repo, map[string]string{
				"dir1/a.txt": "a\n",
				"dir2/b.txt": "b\n",
				".gitignore": "*.gen\n",
			})
			writeFile(t, filepath.Join(repo, "foo.gen"), "generated\n")
			gitRun(t, repo, "add", "-f", "foo.gen")
			gitRun(t, repo, "commit", "-qm", "force-track ignored")

			ctx := context.Background()
			wt := filepath.Join(base, "wt")
			if sparseIndex {
				gitRun(t, repo, "worktree", "add", "-q", "--no-checkout", "-b", "feat-lock-"+name, wt, "HEAD")
				gitRun(t, wt, "sparse-checkout", "init", "--cone", "--sparse-index")
				gitRun(t, wt, "sparse-checkout", "set", "dir1")
				gitRun(t, wt, "checkout", "-q", "HEAD")
			} else {
				if err := gitx.AddWorktree(ctx, repo, wt, []string{"-b", "feat-lock-" + name, wt, "HEAD"}, []string{"dir1"}); err != nil {
					t.Fatalf("AddWorktree: %v", err)
				}
			}
			if _, err := os.Stat(filepath.Join(wt, "dir2", "b.txt")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("dir2/b.txt should be outside sparse checkout: %v", err)
			}

			// Create a clean checkpoint before index.lock appears, so CompareCheckpoint can run while locked.
			store := workspace.OpenAt(filepath.Join(base, "workspaces.json"))
			_, ws, err := store.CreateProject("sparse-lock", wt)
			if err != nil {
				t.Fatal(err)
			}
			svc, err := New(Options{Store: store})
			if err != nil {
				t.Fatal(err)
			}
			defer svc.Close()
			res, err := svc.Create(ws.ID, TriggerManual, "clean", "")
			if err != nil {
				t.Fatalf("Create before lock: %v", err)
			}

			// Simulate an active/stale index.lock.
			wtGitDir := gitRun(t, wt, "rev-parse", "--absolute-git-dir")
			lockPath := filepath.Join(wtGitDir, "index.lock")
			if err := os.WriteFile(lockPath, []byte("lock"), 0600); err != nil {
				t.Fatal(err)
			}
			defer os.Remove(lockPath)

			// 1) WorktreeCommit must preserve out-of-cone dir2/b.txt and force-tracked foo.gen.
			c, _, err := WorktreeCommit(ctx, wt, 0, nil)
			if err != nil {
				t.Fatalf("WorktreeCommit under index.lock: %v", err)
			}
			if diff := gitRun(t, wt, "diff-tree", "-r", "--name-status", "--no-renames", "HEAD", c); diff != "" {
				t.Fatalf("WorktreeCommit under index.lock dropped tracked files:\n%s", diff)
			}

			// 2) WorktreeCommitPair must also preserve them.
			baseC, overC, _, baseErr, overErr := WorktreeCommitPair(ctx, wt, 0, nil)
			if baseErr != nil || overErr != nil {
				t.Fatalf("WorktreeCommitPair under index.lock: baseErr=%v overErr=%v", baseErr, overErr)
			}
			if diff := gitRun(t, wt, "diff-tree", "-r", "--name-status", "--no-renames", "HEAD", baseC); diff != "" {
				t.Fatalf("WorktreeCommitPair base under index.lock dropped tracked files:\n%s", diff)
			}
			if baseC != overC {
				t.Fatalf("WorktreeCommitPair without override diverged: %s != %s", baseC, overC)
			}

			// 3) snapshot(allowBusy=true) preserves snap.Tree while leaving snap.Index empty.
			snap, err := svc.snapshot(ctx, wt, true)
			if err != nil {
				t.Fatalf("snapshot(allowBusy=true) under index.lock: %v", err)
			}
			if snap.Index != "" {
				t.Fatalf("snap.Index = %q under index.lock, want empty", snap.Index)
			}
			if diff := gitRun(t, wt, "diff-tree", "-r", "--name-status", "--no-renames", "HEAD", snap.Tree); diff != "" {
				t.Fatalf("snapshot(allowBusy=true) under index.lock dropped tracked files:\n%s", diff)
			}

			// 4) CompareCheckpoint must not skip on index.lock and must not mark tracked files deleted.
			cmp, err := svc.CompareCheckpoint(ws.ID, res.Checkpoint.ID, wt)
			if err != nil {
				t.Fatalf("CompareCheckpoint under index.lock: %v", err)
			}
			if diff := gitRun(t, wt, "diff-tree", "-r", "--name-status", "--no-renames", cmp.BaseCommit, cmp.HeadCommit); diff != "" {
				t.Fatalf("CompareCheckpoint under index.lock dropped tracked files:\n%s", diff)
			}

			// 5) Fail closed when .git/index exists as a non-regular unreadable path (never fall back to empty index).
			idxPath := filepath.Join(wtGitDir, "index")
			origIdx := mustReadBytes(t, idxPath)
			if err := os.Remove(idxPath); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(idxPath, 0700); err != nil {
				t.Fatal(err)
			}
			defer func() {
				_ = os.Remove(idxPath)
				_ = os.WriteFile(idxPath, origIdx, 0600)
			}()
			if _, err := svc.snapshot(ctx, wt, true); err == nil {
				t.Fatal("snapshot(allowBusy=true) succeeded on unreadable directory index; want fail-closed error")
			}
			os.Remove(lockPath)
			if _, err := svc.snapshot(ctx, wt, false); err == nil {
				t.Fatal("snapshot(allowBusy=false) succeeded on unreadable directory index; want fail-closed error")
			}
		})
	}
}
