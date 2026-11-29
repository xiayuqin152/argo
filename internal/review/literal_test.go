package review

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"testing"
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
