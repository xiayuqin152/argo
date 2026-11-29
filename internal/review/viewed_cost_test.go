package review

import (
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"testing"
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
