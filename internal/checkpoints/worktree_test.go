package checkpoints

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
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
