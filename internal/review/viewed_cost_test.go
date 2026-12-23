package review

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"testing"

	"loom/internal/workspace"
)

// gitCounter puts a git wrapper first on PATH that logs every invocation;
// count returns how many ran since the last call.
func gitCounter(t *testing.T, dir string) (count func() int) {
	t.Helper()
	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "gitbin")
	os.MkdirAll(bin, 0755)
	log := filepath.Join(dir, "git.log")
	script := fmt.Sprintf("#!/bin/sh\necho \"$*\" >> %q\nexec %q \"$@\"\n", log, real)
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	seen := 0
	return func() int {
		b, _ := os.ReadFile(log)
		lines := strings.Count(string(b), "\n")
		n := lines - seen
		seen = lines
		return n
	}
}

// RV-06: reading the 「已看」 marks costs one git process for the working
// tree and two for a commit (resolve + ls-tree), plus the repository's
// toplevel, not one per viewed file;
// the answer is the same as the per-file blobOf.
func TestViewedReadsAllMarksInOneGitProcess(t *testing.T) {
	e := newTestEnv(t)
	const n = 40
	for i := 0; i < n; i++ {
		write(t, filepath.Join(e.repo, fmt.Sprintf("pkg/d%d/f %d.go", i%4, i)), fmt.Sprintf("package p%d\n", i))
	}
	write(t, filepath.Join(e.repo, "app/[id]/page.tsx"), "x\n") // glob characters stay literal
	run(t, e.repo, "add", "-A")
	run(t, e.repo, "commit", "-q", "-m", "files")
	var paths []string
	for i := 0; i < n; i++ {
		paths = append(paths, fmt.Sprintf("pkg/d%d/f %d.go", i%4, i))
	}
	paths = append(paths, "app/[id]/page.tsx", "README.md")
	for _, p := range paths {
		if code := e.do(t, "POST", "/api/review/viewed", map[string]any{"ws": e.ws.ID, "repo": e.repo, "path": p, "viewed": true}, nil); code != 200 {
			t.Fatalf("%s: %d", p, code)
		}
	}
	// One changed in the working tree, one deleted, one replaced by a symlink.
	write(t, filepath.Join(e.repo, "pkg/d1/f 1.go"), "changed\n")
	os.Remove(filepath.Join(e.repo, "pkg/d2/f 2.go"))
	os.Remove(filepath.Join(e.repo, "pkg/d3/f 3.go"))
	os.Symlink("README.md", filepath.Join(e.repo, "pkg/d3/f 3.go"))
	count := gitCounter(t, e.base)
	var v struct{ Paths []string }
	if code := e.do(t, "GET", "/api/review/viewed?"+q("ws", e.ws.ID, "repo", e.repo), nil, &v); code != 200 {
		t.Fatal(code)
	}
	if c := count(); c != 2 {
		t.Errorf("working tree: %d git processes for %d viewed files, want 2 (toplevel + hash-object)", c, len(paths))
	}
	want := map[string]bool{}
	for _, p := range paths {
		want[p] = true
	}
	delete(want, "pkg/d1/f 1.go")
	delete(want, "pkg/d2/f 2.go")
	delete(want, "pkg/d3/f 3.go")
	if got := strings.Join(v.Paths, "|"); got != strings.Join(keys(want), "|") {
		t.Fatalf("working tree viewed:\n got %s\nwant %s", got, strings.Join(keys(want), "|"))
	}
	// At a commit every file is as it was marked.
	head := run(t, e.repo, "rev-parse", "HEAD")
	count()
	if code := e.do(t, "GET", "/api/review/viewed?"+q("ws", e.ws.ID, "repo", e.repo, "ref", head), nil, &v); code != 200 {
		t.Fatal(code)
	}
	if c := count(); c != 3 {
		t.Errorf("commit: %d git processes, want 3 (toplevel + resolve + ls-tree)", c)
	}
	sort.Strings(paths)
	if got := strings.Join(v.Paths, "|"); got != strings.Join(paths, "|") {
		t.Fatalf("commit viewed:\n got %s\nwant %s", got, strings.Join(paths, "|"))
	}
}

func keys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func TestReviewViewedLiteralAndReplacedPaths(t *testing.T) {
	repo := newRepo(t, filepath.Join(isolate(t), "repo"))
	ws := workspace.Workspace{Roots: []workspace.Root{{Path: repo}}}
	s := Service{Notes: openNotesAt(t.TempDir())}
	const path, quoted = "README.md", `"README.md"`
	write(t, filepath.Join(repo, quoted), "quoted\n")
	hashes := blobsOf(t.Context(), ws, repo, "", []string{path, quoted})
	if hashes[quoted] != run(t, repo, "hash-object", "--", quoted) {
		t.Error("quoted path used a different file's blob")
	}
	n, err := s.createNote(t.Context(), ws, repo, NewNote{
		Path: path, StartLine: 1, EndLine: 1, Body: "?",
	}, AuthorUser, "")
	if err != nil {
		t.Fatal(err)
	}
	run(t, repo, "mv", path, "moved")
	write(t, filepath.Join(repo, path, "child"), "other\n")
	run(t, repo, "add", "-A")
	run(t, repo, "commit", "-qm", "replace file with directory")
	got, err := s.listNotes(t.Context(), ws, repo, path, false)
	if err != nil || len(got) != 1 || got[0].ID != n.ID || !got[0].Outdated {
		t.Errorf("old path not outdated: %+v, %v", got, err)
	}
	if id, err := blobOf(t.Context(), ws, repo, "HEAD^", path); err != nil || id != hashes[path] {
		t.Errorf("old blob = %q, %v", id, err)
	}
	if id, err := blobOf(t.Context(), ws, repo, "HEAD", path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("directory accepted as blob: %q, %v", id, err)
	}
}

func TestViewedRepeatKeepsReviewPoint(t *testing.T) {
	e := newRootEnv(t)
	mark := func() os.FileInfo {
		t.Helper()
		if code := e.do(t, "POST", "/api/review/viewed", map[string]any{"ws": e.ws.ID, "repo": e.pack, "path": "README.md", "viewed": true}, nil); code != 200 {
			t.Fatal(code)
		}
		info, err := os.Stat(filepath.Join(e.base, "state/loom/notes", RepoKey(e.pack)+".json"))
		if err != nil {
			t.Fatal(err)
		}
		return info
	}
	before := mark()
	write(t, filepath.Join(e.pack, "src/app.go"), "a change the user has not seen\n")
	if !os.SameFile(before, mark()) {
		t.Fatal("duplicate viewed request advanced the review point")
	}
	// Re-marking is also how the API tells the user to recover a pruned point.
	run(t, e.pack, "prune", "--expire=now")
	mark()
	if code := e.do(t, "GET", "/api/review/files?"+q("ws", e.ws.ID, "repo", e.pack, "kind", KindSince), nil, nil); code != 200 {
		t.Fatalf("re-marking did not recover the pruned point: %d", code)
	}
}

func TestViewedSnapshotKeepsConcurrentMark(t *testing.T) {
	s := Service{Notes: openNotesAt(t.TempDir())}
	original := snapshotCommit
	defer func() { snapshotCommit = original }()
	snapshotCommit = func(_ context.Context, repo string, _ map[string]string) (string, error) {
		return "older", s.Notes.SetViewed(repo, "a", "new")
	}
	err := s.markViewed(t.Context(), "/repo", "a", "old")
	marks, readErr := s.Notes.Viewed("/repo")
	if !errors.Is(err, errInvalid) || readErr != nil || marks["a"] != "new" {
		t.Fatalf("older snapshot overwrote a concurrent mark: %v, %v, %v", marks, err, readErr)
	}
}

// RV-06: listing threads rewrites the notes file only when a thread moved
// or became outdated; a repository without threads gets no file at all.
func TestListNotesWritesOnlyWhenAThreadMoved(t *testing.T) {
	e := newTestEnv(t)
	file := filepath.Join(e.base, "state/loom/notes", RepoKey(e.repo)+".json")
	var list []Note
	e.do(t, "GET", "/api/review/notes?"+q("ws", e.ws.ID, "repo", e.repo), nil, &list)
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatalf("listing an empty repository created %s: %v", file, err)
	}
	var n Note
	if code := e.do(t, "POST", "/api/review/notes", map[string]any{"ws": e.ws.ID, "repo": e.repo, "path": "src/app.go", "startLine": 3, "endLine": 3, "body": "q"}, &n); code != http.StatusCreated {
		t.Fatal(code)
	}
	ino := func() uint64 {
		info, err := os.Stat(file)
		if err != nil {
			t.Fatal(err)
		}
		return info.Sys().(*syscall.Stat_t).Ino
	}
	before := ino()
	for i := 0; i < 3; i++ {
		e.do(t, "GET", "/api/review/notes?"+q("ws", e.ws.ID, "repo", e.repo), nil, &list)
	}
	if ino() != before {
		t.Fatal("listing unchanged threads rewrote the notes file")
	}
	write(t, filepath.Join(e.repo, "src/app.go"), "package app\n\n// moved\nfunc A() {}\n")
	e.do(t, "GET", "/api/review/notes?"+q("ws", e.ws.ID, "repo", e.repo), nil, &list)
	if len(list) != 1 || list[0].StartLine != 4 {
		t.Fatalf("moved: %+v", list)
	}
	moved := ino()
	if moved == before {
		t.Fatal("a moved thread was not saved")
	}
	if got, _ := e.svc.Notes.Get(n.ID); got.StartLine != 4 {
		t.Fatalf("saved line %d, want 4", got.StartLine)
	}
	write(t, filepath.Join(e.repo, "src/app.go"), "package app\n")
	e.do(t, "GET", "/api/review/notes?"+q("ws", e.ws.ID, "repo", e.repo), nil, &list)
	if got, _ := e.svc.Notes.Get(n.ID); !got.Outdated || ino() == moved {
		t.Fatalf("outdated not saved: %+v", got)
	}
}

func TestBlobsOfWorktreeBoundaryAndRegularFileRoot(t *testing.T) {
	e := newTestEnv(t)
	outside := t.TempDir()
	write(t, filepath.Join(outside, "secret.txt"), "secret\n")
	write(t, filepath.Join(e.repo, "realdir/inside.txt"), "inside\n")
	write(t, filepath.Join(e.repo, "single.txt"), "single\n")
	write(t, filepath.Join(e.repo, "other.txt"), "other\n")
	if err := os.Symlink(outside, filepath.Join(e.repo, "escape_dir")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(e.repo, "realdir"), filepath.Join(e.repo, "alias_dir")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(e.repo, "single.txt"), filepath.Join(e.repo, "leaf_link.txt")); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	got := blobsOf(ctx, e.ws, e.repo, "", []string{
		"realdir/inside.txt",
		"alias_dir/inside.txt",
		"escape_dir/secret.txt",
		"leaf_link.txt",
		"realdir",
		"missing.txt",
	})
	if got["realdir/inside.txt"] == "" || got["alias_dir/inside.txt"] == "" {
		t.Fatalf("expected valid worktree files in blobsOf: %+v", got)
	}
	for _, bad := range []string{"escape_dir/secret.txt", "leaf_link.txt", "realdir", "missing.txt"} {
		if _, ok := got[bad]; ok {
			t.Fatalf("blobsOf must reject %q, got %+v", bad, got)
		}
	}

	// Explicit "/" root boundary must be handled.
	slashWS := workspace.Workspace{Roots: []workspace.Root{{Path: "/"}}}
	slashGot := blobsOf(ctx, slashWS, e.repo, "", []string{"single.txt"})
	if slashGot["single.txt"] == "" {
		t.Fatalf("root '/' should accept regular file, got %+v", slashGot)
	}

	// Regular-file root matches only that file via rootSet, rejecting siblings.
	fileWS := workspace.Workspace{Roots: []workspace.Root{{Path: filepath.Join(e.repo, "single.txt")}}}
	fileGot := blobsOf(ctx, fileWS, e.repo, "", []string{"single.txt", "other.txt"})
	if fileGot["single.txt"] == "" {
		t.Fatalf("regular-file root should accept single.txt, got %+v", fileGot)
	}
	if _, ok := fileGot["other.txt"]; ok {
		t.Fatalf("regular-file root must reject sibling other.txt, got %+v", fileGot)
	}
}

func TestSendSubmitAndOpenMRBatchGitCost(t *testing.T) {
	e := newTestEnv(t)
	f := &fakeMR{on: true}
	e.svc.MR = f

	// Add a second git repository to the workspace to ensure openMR(repo != "") skips wsRepos.
	otherRepo := filepath.Join(e.base, "other-repo")
	if err := os.MkdirAll(otherRepo, 0755); err != nil {
		t.Fatal(err)
	}
	run(t, otherRepo, "init", "-q", "-b", "main")
	run(t, otherRepo, "config", "user.email", "t@example.com")
	run(t, otherRepo, "config", "user.name", "t")
	write(t, filepath.Join(otherRepo, "a.txt"), "a\n")
	run(t, otherRepo, "add", "-A")
	run(t, otherRepo, "commit", "-q", "-m", "init")
	if _, _, err := e.svc.WS.AddProjectRoots(e.ws.ProjectID, []string{otherRepo}); err != nil {
		t.Fatal(err)
	}

	run(t, e.repo, "remote", "add", "origin", "git@git.example.com:g/r.git")
	run(t, e.repo, "update-ref", "refs/remotes/origin/main", "main")
	base := run(t, e.repo, "rev-parse", "main")
	run(t, e.repo, "checkout", "-q", "-b", "feature")
	var lines []string
	lines = append(lines, "package app", "")
	for i := 1; i <= 15; i++ {
		lines = append(lines, fmt.Sprintf("func F%d() {}", i))
	}
	write(t, filepath.Join(e.repo, "src/app.go"), strings.Join(lines, "\n")+"\n")
	run(t, e.repo, "commit", "-q", "-am", "many")
	f.head = run(t, e.repo, "rev-parse", "HEAD")

	var ids []string
	for i := 1; i <= 10; i++ {
		body := map[string]any{
			"ws": e.ws.ID, "repo": e.repo, "path": "src/app.go",
			"ref": f.head, "startLine": i + 2, "endLine": i + 2,
			"body": fmt.Sprintf("note %d", i), "mr": "g/r!9", "mrHead": f.head,
		}
		if i%3 == 0 {
			body["ref"] = base
			body["side"] = "old"
			body["startLine"] = 1
			body["endLine"] = 1
		}
		var n Note
		if code := e.do(t, "POST", "/api/review/notes", body, &n); code != http.StatusCreated {
			t.Fatalf("create note %d: %d", i, code)
		}
		ids = append(ids, n.ID)
	}

	count := gitCounter(t, e.base)

	// send memoizes noteInWS per repo: 10 notes -> 1 git process (toplevel).
	if code := e.do(t, "POST", "/api/review/notes/send", map[string]any{
		"ws": e.ws.ID, "ids": ids, "mode": "ask", "target": "terminal", "requestId": "req-batch-1",
	}, nil); code != http.StatusOK {
		t.Fatalf("send: %d", code)
	}
	if c := count(); c > 2 {
		t.Fatalf("send with 10 notes spawned %d git processes, want <= 2", c)
	}

	// submit caches noteInWS + commitOf + merge-base bounds: 10 notes -> ~6 git processes, not 50+.
	if code := e.do(t, "POST", "/api/review/mr/submit", map[string]any{
		"ws": e.ws.ID, "mr": "g/r!9", "head": f.head, "notes": ids,
	}, nil); code != http.StatusOK {
		t.Fatalf("submit: %d", code)
	}
	if c := count(); c > 8 {
		t.Fatalf("submit with 10 notes spawned %d git processes, want <= 8", c)
	}

	// openMR with explicit repo skips wsRepos (does not touch otherRepo).
	var opened MROpened
	if code := e.do(t, "POST", "/api/review/mr/open", map[string]any{
		"ws": e.ws.ID, "mr": "g/r!9", "repo": e.repo,
	}, &opened); code != http.StatusOK || opened.Repo != e.repo {
		t.Fatalf("openMR: code=%d opened=%+v", code, opened)
	}
	if c := count(); c > 6 {
		t.Fatalf("openMR with explicit repo spawned %d git processes, want <= 6", c)
	}
}
