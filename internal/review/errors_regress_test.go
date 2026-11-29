package review

import (
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// objectPath is the loose object file of sha in repo.
func objectPath(repo, sha string) string {
	return filepath.Join(repo, ".git", "objects", sha[:2], sha[2:])
}

// OR-13 (docs/api.md v1.15): Orca swallowed diff read failures and showed
// an empty diff. Every read failure of a comparison is an error response
// with git's message, never a 200 with no (or made-up) changes: a missing
// blob, an unreadable object directory, a corrupt HEAD commit.
//
// Mutations: return an empty list instead of the numstat error in Files
// (missing blob red); treat any unreadable HEAD as an unborn branch in
// Resolve (corrupt HEAD red).
func TestRegressOR13ReadFailuresAreErrorsNotEmptyDiffs(t *testing.T) {
	type filesResp struct {
		Files []File `json:"files"`
		Error string `json:"error"`
	}
	check := func(t *testing.T, e *testEnv, kind, what string) {
		t.Helper()
		var out filesResp
		code := e.do(t, "GET", "/api/review/files?"+q("ws", e.ws.ID, "repo", e.repo, "kind", kind), nil, &out)
		if code == 200 || out.Error == "" {
			t.Fatalf("%s: HTTP %d with %d files and error %q; want an error", what, code, len(out.Files), out.Error)
		}
		t.Logf("%s → %d %s", what, code, out.Error)
	}

	t.Run("missing blob", func(t *testing.T) {
		e := newTestEnv(t)
		blob := run(t, e.repo, "rev-parse", "HEAD:src/app.go")
		write(t, filepath.Join(e.repo, "src/app.go"), "package app\n\nfunc A() { println(1) }\n")
		if err := os.Remove(objectPath(e.repo, blob)); err != nil {
			t.Fatal(err)
		}
		check(t, e, KindWorktree, "missing blob")
	})

	t.Run("unreadable objects", func(t *testing.T) {
		e := newTestEnv(t)
		tree := run(t, e.repo, "rev-parse", "HEAD^{tree}")
		dir := filepath.Dir(objectPath(e.repo, tree))
		write(t, filepath.Join(e.repo, "README.md"), "changed\n")
		if err := os.Chmod(dir, 0); err != nil {
			t.Fatal(err)
		}
		defer os.Chmod(dir, 0755)
		if _, err := os.ReadDir(dir); err == nil {
			t.Skip("running as a user that ignores permissions")
		}
		check(t, e, KindWorktree, "unreadable objects")
	})

	t.Run("corrupt HEAD commit", func(t *testing.T) {
		e := newTestEnv(t)
		head := run(t, e.repo, "rev-parse", "HEAD")
		p := objectPath(e.repo, head)
		os.Chmod(p, 0644)
		if err := os.WriteFile(p, []byte("not a zlib stream"), 0644); err != nil {
			t.Fatal(err)
		}
		check(t, e, KindWorktree, "corrupt HEAD commit")
		check(t, e, KindBranch, "corrupt HEAD commit (branch)")
	})

	// A repository without commits is not a failure: everything is new.
	t.Run("unborn branch is fine", func(t *testing.T) {
		e := newTestEnv(t)
		fresh := filepath.Join(e.base, "home/repos/r/fresh")
		os.MkdirAll(fresh, 0755)
		run(t, fresh, "init", "-q", "-b", "main")
		write(t, filepath.Join(fresh, "a.txt"), "a\n")
		c, err := Resolve(t.Context(), fresh, Spec{Kind: KindWorktree})
		if err != nil || c.Base != emptyTree {
			t.Fatalf("unborn: %+v %v", c, err)
		}
		files, _, err := Files(t.Context(), c)
		if err != nil || len(files) != 1 || !strings.HasSuffix(files[0].Path, "a.txt") {
			t.Fatalf("unborn files: %+v %v", files, err)
		}
	})
	_ = url.QueryEscape
}
