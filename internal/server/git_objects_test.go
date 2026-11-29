package server

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// FT80-01: POST /api/git/objects answers only the tokens that are commits of
// the repository at dir, with the base 「审阅这个提交」 compares against.
func TestGitObjects(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	repo, plain := filepath.Join(e.home, "repo"), filepath.Join(e.home, "plain")
	write(t, filepath.Join(repo, "src", "a.go"), "package a\n")
	write(t, filepath.Join(plain, "x"), "x")
	git(t, repo, "init", "-q")
	git(t, repo, "add", "-A")
	git(t, repo, "commit", "-q", "-m", "init")
	root := git(t, repo, "rev-parse", "HEAD")
	write(t, filepath.Join(repo, "src", "a.go"), "package a // 2\n")
	git(t, repo, "commit", "-q", "-am", "修复：限流 ✓ `x` | y")
	head := git(t, repo, "rev-parse", "HEAD")
	blob := git(t, repo, "rev-parse", "HEAD:src/a.go")
	// The terminal's directory reached through a symlink outside the root.
	link := filepath.Join(e.home, "lnk")
	if err := os.Symlink(filepath.Join(repo, "src"), link); err != nil {
		t.Fatal(err)
	}
	ws := e.workspace(repo, plain)
	type view struct {
		Top     string      `json:"top"`
		Commits []gitCommit `json:"commits"`
	}
	ask := func(dir string, tokens ...string) view {
		var v view
		e.api(http.MethodPost, "/api/git/objects", map[string]any{"ws": ws, "dir": dir, "tokens": tokens}, &v)
		return v
	}
	v := ask(link, head[:7], root, blob, "0123456789abc", head)
	realRepo, _ := filepath.EvalSymlinks(repo)
	if v.Top != realRepo || len(v.Commits) != 3 {
		t.Fatalf("want the two commits (one named twice) of %s: %+v", realRepo, v)
	}
	byToken := map[string]gitCommit{}
	for _, c := range v.Commits {
		byToken[c.Token] = c
	}
	if c := byToken[head[:7]]; c.SHA != head || c.Base != root || c.Title != "修复：限流 ✓ `x` | y" || c.Author != "t" || !strings.Contains(c.Time, "T") {
		t.Fatalf("short id of HEAD: %+v", c)
	}
	if c := byToken[head]; c.SHA != head {
		t.Fatalf("full id of HEAD: %+v", c)
	}
	// A root commit is reviewed against this repository's empty tree.
	if c := byToken[root]; c.SHA != root || c.Base != "4b825dc642cb6eb9a060e54bf8d69288fbee4904" || c.Title != "init" {
		t.Fatalf("root commit: %+v", c)
	}
	if v := ask(plain, head); v.Top != "" || len(v.Commits) != 0 {
		t.Fatalf("a folder outside git has no commits: %+v", v)
	}
	for _, c := range []struct {
		name   string
		dir    string
		tokens []string
		code   int
	}{
		{"upper case", repo, []string{"ABCDEF12"}, http.StatusBadRequest},
		{"too short", repo, []string{head[:6]}, http.StatusBadRequest},
		{"option", repo, []string{"--all"}, http.StatusBadRequest},
		{"too many", repo, make([]string, gitObjectsMax+1), http.StatusBadRequest},
		{"outside the workspace", t.TempDir(), []string{head}, http.StatusForbidden},
	} {
		if w := e.do(http.MethodPost, "/api/git/objects", map[string]any{"ws": ws, "dir": c.dir, "tokens": c.tokens}, bearer); w.Code != c.code {
			t.Errorf("%s: %d %s", c.name, w.Code, w.Body)
		}
	}
}
