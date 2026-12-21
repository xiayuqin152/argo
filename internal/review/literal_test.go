package review

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
)

func runGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	c := exec.Command("git", append([]string{"-c", "user.email=a@b", "-c", "user.name=a"}, args...)...)
	c.Dir = dir
	if out, err := c.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v %s", args, err, out)
	}
}

// 审计 #5：Agent 改动文件名里的 []*? 与前导 ":" 必须按字面处理。
func TestAgentPathsAreLiteralPathspecs(t *testing.T) {
	repo := t.TempDir()
	runGit(t, repo, "init", "-q")
	names := []string{"a[1].txt", "a1.txt", "x*y.txt", "xzzy.txt"}
	for _, n := range names {
		os.WriteFile(filepath.Join(repo, n), []byte("1\n"), 0644)
	}
	runGit(t, repo, "add", ".")
	runGit(t, repo, "commit", "-qm", "i")
	for _, n := range names {
		os.WriteFile(filepath.Join(repo, n), []byte("1\n2\n"), 0644)
	}
	os.WriteFile(filepath.Join(repo, ":new.txt"), []byte("n\n"), 0644)
	c := Compare{Kind: KindAgent, Repo: repo, Base: "HEAD", Paths: []string{"a[1].txt", "x*y.txt", ":new.txt"}}
	files, _, err := Files(context.Background(), c)
	if err != nil {
		t.Fatalf("Files: %v", err)
	}
	var got []string
	for _, f := range files {
		got = append(got, f.Path)
	}
	sort.Strings(got)
	want := []string{":new.txt", "a[1].txt", "x*y.txt"}
	if len(got) != len(want) {
		t.Fatalf("got %v want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %v want %v", got, want)
		}
	}
}

// A path that was a file at the start of a run can now be a directory.
// Only the run that changed both names should see this as a rename.
func TestAgentFileReplacedByDirectory(t *testing.T) {
	repo := newRepo(t, filepath.Join(isolate(t), "repo"))
	const old, moved, sibling = "README.md", "README.md/moved", `[\R]EADME.md`
	run(t, repo, "rm", "-q", old)
	write(t, filepath.Join(repo, moved), "hello\n")
	run(t, repo, "add", moved)
	write(t, filepath.Join(repo, old, "other"), "unrelated\n")
	write(t, filepath.Join(repo, sibling), "literal sibling\n")
	t.Setenv("GIT_LITERAL_PATHSPECS", "1")
	for _, tc := range []struct {
		paths []string
		want  string
	}{
		{[]string{old}, "D " + old},
		{[]string{moved}, "A " + moved},
		{[]string{old, moved}, "R " + moved},
		{[]string{old, moved, sibling}, "? " + sibling + ",R " + moved},
	} {
		c := Compare{Kind: KindAgent, Repo: repo, Base: "HEAD", Paths: tc.paths}
		files, _, err := Files(t.Context(), c)
		if err != nil || strings.Join(statusList(files), ",") != tc.want {
			t.Errorf("paths %q: %+v, %v; want %s", tc.paths, files, err, tc.want)
		}
		for _, f := range files {
			got, err := filePatch(t.Context(), c, f.Path, f.Status)
			if err != nil || got.Patch == "" || strings.Contains(got.Patch, "unrelated") {
				t.Errorf("preview %q %s: %q, %v", tc.paths, f.Status, got.Patch, err)
			}
		}
	}
}

func TestReviewSkipsUntrackedEmbeddedRepo(t *testing.T) {
	repo := newRepo(t, filepath.Join(isolate(t), "repo"))
	newRepo(t, filepath.Join(repo, "nested"))
	run(t, repo, "rm", "-q", "README.md")
	write(t, filepath.Join(repo, "README.md", "new"), "new\n")
	c := Compare{Kind: KindWorktree, Repo: repo, Base: "HEAD"}
	files, _, err := Files(t.Context(), c)
	if err != nil || strings.Join(statusList(files), ",") != "? README.md/new,D README.md" {
		t.Errorf("files: %+v, %v", files, err)
	}
	// Neither the embedded checkout nor the replacement directory has a file mtime.
	c.Kind = KindAgent
	snap := model.Snapshot{Agents: []model.Agent{{Status: model.Active, Started: time.Now().Add(-time.Minute)}}}
	err = commandChanges(t.Context(), &c, model.Manifest{CWD: repo}, model.Runtime{}, false, snap)
	if err != nil || len(c.Shell) != 1 || c.Shell[0] != "README.md/new" {
		t.Errorf("command changes: %q, %v", c.Shell, err)
	}
}
