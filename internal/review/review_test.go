package review

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"loom/internal/workspace/workspacetest"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"loom/internal/gitx"
	"loom/internal/workspace"
)

const emptyTree = "4b825dc642cb6eb9a060e54bf8d69288fbee4904" // SHA-1 fixtures

// isolate points HOME and XDG_* at a temp dir.
func isolate(t *testing.T) string {
	t.Helper()
	base, err := os.MkdirTemp("/tmp", "loom-rv-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(base) })
	base, _ = filepath.EvalSymlinks(base)
	for _, d := range []string{"home", "state", "config", "cache"} {
		os.MkdirAll(filepath.Join(base, d), 0700)
	}
	t.Setenv("HOME", filepath.Join(base, "home"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "config"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(base, "cache"))
	t.Setenv("LOOM_RUN_ID", "")
	t.Setenv("LOOM_TERMINAL_ID", "")
	t.Setenv("LOOM_TASK_ID", "")
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_AUTHOR_NAME", "t")
	t.Setenv("GIT_AUTHOR_EMAIL", "t@example.com")
	t.Setenv("GIT_COMMITTER_NAME", "t")
	t.Setenv("GIT_COMMITTER_EMAIL", "t@example.com")
	return base
}

func run(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func write(t *testing.T, path, content string) {
	t.Helper()
	os.MkdirAll(filepath.Dir(path), 0755)
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
}

func newRepo(t *testing.T, dir string) string {
	t.Helper()
	os.MkdirAll(dir, 0755)
	run(t, dir, "init", "-q", "-b", "main")
	write(t, filepath.Join(dir, "src/app.go"), "package app\n\nfunc A() {}\n")
	write(t, filepath.Join(dir, "README.md"), "hello\n")
	run(t, dir, "add", "-A")
	run(t, dir, "commit", "-q", "-m", "init")
	return dir
}

func TestIsTest(t *testing.T) {
	cases := map[string]bool{
		"a_test.go": true, "web/x.spec.ts": true, "pkg/test_y.py": true, "testdata/z": true,
		"src/latest.go": false, "x/tests/a.go": true, "x/__tests__/a.js": true, "test/a.c": true,
		"contest/a.go": false, "test_y.go": false, "a.test.js": true, "attest.go": false, "foo_test": false,
		"test": false, "a/test": false, "tests": false, "a/tests": false,
	}
	for p, want := range cases {
		if got := IsTest(p); got != want {
			t.Errorf("IsTest(%q) = %v, want %v", p, got, want)
		}
	}
}

// D-GIT-04: production/test split; merge-base and direct differ.
func TestFilesSplitAndModes(t *testing.T) {
	base := isolate(t)
	repo := newRepo(t, filepath.Join(base, "home/r"))
	run(t, repo, "checkout", "-q", "-b", "feature")
	write(t, filepath.Join(repo, "a_test.go"), "package a\n")
	write(t, filepath.Join(repo, "x.spec.ts"), "1\n2\n")
	write(t, filepath.Join(repo, "test_y.py"), "1\n")
	write(t, filepath.Join(repo, "testdata/z"), "1\n")
	write(t, filepath.Join(repo, "src/latest.go"), "package src\nvar x = 1\n")
	run(t, repo, "add", "-A")
	run(t, repo, "commit", "-q", "-m", "feature")
	run(t, repo, "checkout", "-q", "main")
	write(t, filepath.Join(repo, "README.md"), "hello\nmain moved\n")
	run(t, repo, "commit", "-q", "-am", "main")
	run(t, repo, "checkout", "-q", "feature")
	ctx := context.Background()

	c, err := Resolve(ctx, repo, Spec{Kind: KindRefs, Base: "main", Head: "feature"})
	if err != nil {
		t.Fatal(err)
	}
	files, tot, err := Files(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 5 || tot.Test.Files != 4 || tot.Prod.Files != 1 || tot.Prod.Added != 2 || tot.Test.Added != 5 {
		t.Fatalf("merge-base: %+v %+v", files, tot)
	}
	c, err = Resolve(ctx, repo, Spec{Kind: KindRefs, Base: "main", Head: "feature", Mode: ModeDirect})
	if err != nil {
		t.Fatal(err)
	}
	files, tot, _ = Files(ctx, c)
	if len(files) != 6 || tot.Prod.Files != 2 || tot.Prod.Removed != 1 {
		t.Fatalf("direct should also show README reverted: %+v %+v", files, tot)
	}

	// branch kind includes uncommitted work; committed leaves it out.
	write(t, filepath.Join(repo, "src/app.go"), "package app\n\nfunc A() {}\nfunc B() {}\n")
	write(t, filepath.Join(repo, "new.txt"), "a\nb\nc\n")
	c, _ = Resolve(ctx, repo, Spec{Kind: KindBranch, Base: "main"})
	files, _, _ = Files(ctx, c)
	if len(files) != 7 || !c.Uncommitted {
		t.Fatalf("branch: %+v", files)
	}
	c, _ = Resolve(ctx, repo, Spec{Kind: KindBranch, Base: "main", Committed: true})
	files, _, _ = Files(ctx, c)
	if len(files) != 5 {
		t.Fatalf("branch committed: %+v", files)
	}

	// worktree kind: unstaged + staged + untracked + rename against HEAD.
	run(t, repo, "mv", "README.md", "READ.md")
	c, _ = Resolve(ctx, repo, Spec{})
	files, tot, _ = Files(ctx, c)
	got := map[string]File{}
	for _, f := range files {
		got[f.Path] = f
	}
	if got["src/app.go"].Status != "M" || got["src/app.go"].Added != 1 || got["new.txt"].Status != "?" || got["new.txt"].Added != 3 ||
		got["READ.md"].Status != "R" || got["READ.md"].OldPath != "README.md" || tot.Files != 3 {
		t.Fatalf("worktree: %+v", files)
	}
}

func TestParseNumstatNames(t *testing.T) {
	if empty := parseRawNumstat(nil); empty == nil || len(empty) != 0 {
		t.Fatalf("empty parseRawNumstat = %#v, want non-nil empty slice", empty)
	}
	// Mix SHA-1 (40 hex) and SHA-256 (64 hex) OIDs, spaces, newlines, Unicode,
	// binary, and filenames starting with ':'.
	oid1 := strings.Repeat("a", 40)
	oid2 := strings.Repeat("b", 40)
	oid256a := strings.Repeat("c", 64)
	oid256b := strings.Repeat("d", 64)
	raw := strings.Join([]string{
		":100644 100644 " + oid1 + " " + oid2 + " M\x00a b\x00",
		":100644 100644 " + oid256a + " " + oid256b + " R100\x00old\x00new\nline\x00",
		":100644 000000 " + oid1 + " " + strings.Repeat("0", 40) + " D\x00中文\x00",
		":000000 100644 " + strings.Repeat("0", 40) + " " + oid2 + " A\x00bin\x00",
		":000000 100644 " + strings.Repeat("0", 40) + " " + oid2 + " A\x00:new.txt\x00",
		":100644 100644 " + oid1 + " " + oid2 + " R095\x00:old\x00:new\x00",
		"1\t2\ta b\x00",
		"3\t0\t\x00old\x00new\nline\x00",
		"0\t5\t中文\x00",
		"-\t-\tbin\x00",
		"4\t0\t:new.txt\x00",
		"2\t1\t\x00:old\x00:new\x00",
	}, "")
	got := parseRawNumstat([]byte(raw))
	if len(got) != 6 {
		t.Fatalf("len=%d: %+v", len(got), got)
	}
	if got[0].Status != "M" || got[0].Path != "a b" || got[0].Added != 1 || got[0].Removed != 2 {
		t.Fatalf("got[0]: %+v", got[0])
	}
	if got[1].Status != "R" || got[1].OldPath != "old" || got[1].Path != "new\nline" || got[1].Added != 3 || got[1].Removed != 0 {
		t.Fatalf("got[1]: %+v", got[1])
	}
	if got[2].Status != "D" || got[2].Path != "中文" || got[2].Removed != 5 {
		t.Fatalf("got[2]: %+v", got[2])
	}
	if got[3].Status != "A" || got[3].Path != "bin" || !got[3].Binary {
		t.Fatalf("got[3]: %+v", got[3])
	}
	if got[4].Status != "A" || got[4].Path != ":new.txt" || got[4].Added != 4 {
		t.Fatalf("got[4]: %+v", got[4])
	}
	if got[5].Status != "R" || got[5].OldPath != ":old" || got[5].Path != ":new" || got[5].Added != 2 || got[5].Removed != 1 {
		t.Fatalf("got[5]: %+v", got[5])
	}
}

func TestCountLinesStreaming(t *testing.T) {
	dir := t.TempDir()
	cfg := diffConfig{bigFileThreshold: 512 << 20}
	// Small buffer forces multiple Read() calls to exercise cross-read binary probe and last-byte tracking.
	smallBuf := make([]byte, generatedHead)

	// Empty file.
	pEmpty := filepath.Join(dir, "empty.txt")
	write(t, pEmpty, "")
	if n, bin, _ := cfg.untrackedStats(pEmpty, smallBuf, ""); n != 0 || bin {
		t.Fatalf("empty = (%d, %v), want (0, false)", n, bin)
	}

	// Trailing newline vs no trailing newline across chunk boundary.
	pTrail := filepath.Join(dir, "trail.txt")
	write(t, pTrail, strings.Repeat("abcde\n", 100))
	if n, bin, _ := cfg.untrackedStats(pTrail, smallBuf, ""); n != 100 || bin {
		t.Fatalf("trail = (%d, %v), want (100, false)", n, bin)
	}
	pNoTrail := filepath.Join(dir, "notrail.txt")
	write(t, pNoTrail, strings.Repeat("abcde\n", 100)+"tail")
	if n, bin, _ := cfg.untrackedStats(pNoTrail, smallBuf, ""); n != 101 || bin {
		t.Fatalf("notrail = (%d, %v), want (101, false)", n, bin)
	}

	// A NUL inside the probe overrides a generated marker in an earlier block.
	const marker = "// Code generated by tool. DO NOT EDIT."
	pBinEdge := filepath.Join(dir, "bin_edge.dat")
	bEdge := bytes.Repeat([]byte("a"), 8000)
	copy(bEdge, marker)
	bEdge[7999] = 0
	if err := os.WriteFile(pBinEdge, bEdge, 0644); err != nil {
		t.Fatal(err)
	}
	if n, bin, gen := cfg.untrackedStats(pBinEdge, smallBuf, ""); n != 0 || !bin || gen {
		t.Fatalf("nul at 7999 = (%d, %v, %v), want (0, true, false)", n, bin, gen)
	}

	// NUL byte at index 8000 (outside 8000-byte probe): treated as text.
	pAfterProbe := filepath.Join(dir, "after_probe.txt")
	bAfter := bytes.Repeat([]byte("a"), 8001)
	copy(bAfter, marker)
	bAfter[8000] = 0
	if err := os.WriteFile(pAfterProbe, bAfter, 0644); err != nil {
		t.Fatal(err)
	}
	if n, bin, gen := cfg.untrackedStats(pAfterProbe, smallBuf, ""); n != 1 || bin || !gen {
		t.Fatalf("nul at 8000 = (%d, %v, %v), want (1, false, true)", n, bin, gen)
	}

	// File exceeding maxCountBytes counts 0 and not binary.
	pLarge := filepath.Join(dir, "large.txt")
	if err := os.WriteFile(pLarge, bytes.Repeat([]byte("a"), maxCountBytes+1), 0644); err != nil {
		t.Fatal(err)
	}
	if n, bin, _ := cfg.untrackedStats(pLarge, smallBuf, ""); n != 0 || bin {
		t.Fatalf("large = (%d, %v), want (0, false)", n, bin)
	}

	// Symlink is never followed.
	pLink := filepath.Join(dir, "link.txt")
	if err := os.Symlink(pTrail, pLink); err != nil {
		t.Fatal(err)
	}
	if n, bin, _ := cfg.untrackedStats(pLink, smallBuf, ""); n != 0 || bin {
		t.Fatalf("symlink = (%d, %v), want (0, false)", n, bin)
	}
}

func TestUntrackedGeneratedStats(t *testing.T) {
	repo := newRepo(t, filepath.Join(isolate(t), "repo"))
	write(t, filepath.Join(repo, ".git/info/attributes"), "manual_test.go linguist-generated=false\nlarge.go diff\n")
	for _, name := range []string{"manual_test.go", "large.go"} {
		write(t, filepath.Join(repo, name), "// Code generated by tool. DO NOT EDIT.\n")
	}
	// Forced text keeps its header even above the line-count limit.
	if err := os.Truncate(filepath.Join(repo, "large.go"), maxCountBytes+1); err != nil {
		t.Fatal(err)
	}
	files, totals, err := Files(t.Context(), Compare{Repo: repo, Base: "HEAD"})
	if err != nil || totals.Generated != (Count{Files: 1}) || totals.Test != (Count{Files: 1, Added: 1}) {
		t.Fatalf("files: %+v totals: %+v err: %v", files, totals, err)
	}
}

func TestFilesUsesSingleGitDiff(t *testing.T) {
	base := isolate(t)
	repo := newRepo(t, filepath.Join(base, "home/r"))
	run(t, repo, "checkout", "-q", "-b", "feature")
	write(t, filepath.Join(repo, "src/app.go"), "package app\n\nfunc A() {}\nfunc B() {}\n")
	write(t, filepath.Join(repo, ":colon.txt"), "hello\n")
	run(t, repo, "add", "-A")
	run(t, repo, "commit", "-q", "-m", "feature")
	write(t, filepath.Join(repo, "untracked.txt"), "u1\nu2\n")

	ctx := context.Background()
	cRefs, err := Resolve(ctx, repo, Spec{Kind: KindRefs, Base: "main", Head: "feature"})
	if err != nil {
		t.Fatal(err)
	}
	cWT, err := Resolve(ctx, repo, Spec{Kind: KindWorktree})
	if err != nil {
		t.Fatal(err)
	}

	count := gitCounter(t, base)
	gitLog := filepath.Join(base, "git.log")
	countDiffs := func() int {
		b, _ := os.ReadFile(gitLog)
		n := 0
		for _, line := range strings.Split(string(b), "\n") {
			if strings.Contains(line, " diff ") {
				n++
			}
		}
		return n
	}

	files, _, err := Files(ctx, cRefs)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 2 {
		t.Fatalf("refs files: %+v", files)
	}
	if total := count(); total == 0 {
		t.Fatal("gitCounter recorded 0 git invocations")
	}
	if diffs := countDiffs(); diffs != 1 {
		b, _ := os.ReadFile(gitLog)
		t.Fatalf("refs Files() executed %d git diff processes, want 1:\n%s", diffs, b)
	}

	// Worktree compare runs 1 git diff + 1 git ls-files concurrently.
	_ = os.WriteFile(gitLog, nil, 0644)
	files, _, err = Files(ctx, cWT)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 1 || files[0].Path != "untracked.txt" || files[0].Added != 2 {
		t.Fatalf("worktree files: %+v", files)
	}
	if diffs := countDiffs(); diffs != 1 {
		b, _ := os.ReadFile(gitLog)
		t.Fatalf("worktree Files() executed %d git diff processes, want 1:\n%s", diffs, b)
	}
}

// D-GIT-06: default base order.
func TestDefaultBase(t *testing.T) {
	base := isolate(t)
	ctx := context.Background()
	repo := newRepo(t, filepath.Join(base, "home/r"))
	run(t, repo, "branch", "-m", "trunk")
	if _, err := DefaultBase(ctx, repo); err == nil || !strings.Contains(err.Error(), "找不到默认基准分支") {
		t.Fatalf("no base: %v", err)
	}
	run(t, repo, "branch", "master")
	if b, _ := DefaultBase(ctx, repo); b != "master" {
		t.Fatalf("master: %q", b)
	}
	run(t, repo, "branch", "main")
	if b, _ := DefaultBase(ctx, repo); b != "main" {
		t.Fatalf("main: %q", b)
	}
	run(t, repo, "update-ref", "refs/remotes/origin/dev", "HEAD")
	run(t, repo, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/dev")
	if b, _ := DefaultBase(ctx, repo); b != "origin/dev" {
		t.Fatalf("origin/HEAD: %q", b)
	}
}

// D-GIT-05: fixed strings, case-insensitive, limits, "-" queries.
func TestGrep(t *testing.T) {
	base := isolate(t)
	ctx := context.Background()
	repo := newRepo(t, filepath.Join(base, "home/r"))
	run(t, repo, "checkout", "-q", "-b", "other")
	var many strings.Builder
	for i := 0; i < 10; i++ {
		many.WriteString("Needle.*[x] 中文 -v\n")
	}
	for i := 0; i < 40; i++ {
		write(t, filepath.Join(repo, fmt.Sprintf("d/f%02d.txt", i)), many.String())
	}
	run(t, repo, "add", "-A")
	run(t, repo, "commit", "-q", "-m", "x")
	run(t, repo, "checkout", "-q", "main") // head is not the checkout
	res, err := Grep(ctx, repo, "other", "needle.*[X]")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Matches) != GrepMax || !res.Truncated {
		t.Fatalf("limit: %d %v", len(res.Matches), res.Truncated)
	}
	perFile := map[string]int{}
	for _, m := range res.Matches {
		perFile[m.Path]++
		if m.Line < 1 || !strings.Contains(m.Text, "Needle") {
			t.Fatalf("match %+v", m)
		}
	}
	for p, n := range perFile {
		if n > GrepPerFile || !strings.HasPrefix(p, "d/f") {
			t.Fatalf("%s: %d", p, n)
		}
	}
	if res, err := Grep(ctx, repo, "other", "中文"); err != nil || len(res.Matches) == 0 {
		t.Fatalf("chinese: %v %v", err, res)
	}
	if res, err := Grep(ctx, repo, "other", "-v"); err != nil || len(res.Matches) == 0 {
		t.Fatalf("dash query must be a pattern: %v %+v", err, res)
	}
	if res, _ := Grep(ctx, repo, "", "Needle"); len(res.Matches) != 0 {
		t.Fatalf("working tree of main has no needle: %+v", res)
	}
	if _, err := Grep(ctx, repo, "--output=/tmp/x", "a"); err == nil {
		t.Fatal("option-like ref accepted")
	}
}

func TestRelocate(t *testing.T) {
	note := Note{StartLine: 3, EndLine: 3, Side: SideNew, Anchor: Anchor{Before: []string{"a", "b"}, Selected: "x", After: []string{"c"}}}
	if s, e, ok := Relocate([]string{"a", "b", "x", "c"}, note); !ok || s != 3 || e != 3 {
		t.Fatal("unchanged", s, e, ok)
	}
	// Two lines inserted above, and a decoy "x" without context near the old line.
	lines := []string{"x", "new", "new", "a", "b", "x", "c"}
	if s, _, ok := Relocate(lines, note); !ok || s != 6 {
		t.Fatal("shifted", s, ok)
	}
	if _, _, ok := Relocate([]string{"a", "b", "y", "c"}, note); ok {
		t.Fatal("should be outdated")
	}
}

func TestRelocateBlankLinesAndPersistence(t *testing.T) {
	// 1. Multi-line selection ending on a blank line ("foo\n").
	trailing := Note{StartLine: 1, EndLine: 2, Side: SideNew, Anchor: Anchor{Before: []string{}, Selected: "foo\n", After: []string{"bar"}}}
	if s, e, ok := Relocate([]string{"foo", "", "bar"}, trailing); !ok || s != 1 || e != 2 {
		t.Fatalf("trailing blank unchanged: got (%d,%d,%v), want (1,2,true)", s, e, ok)
	}
	if s, e, ok := Relocate([]string{"x", "y", "foo", "", "bar"}, trailing); !ok || s != 3 || e != 4 {
		t.Fatalf("trailing blank shifted: got (%d,%d,%v), want (3,4,true)", s, e, ok)
	}
	if _, _, ok := Relocate([]string{"foo", "edited", "bar"}, trailing); ok {
		t.Fatal("trailing blank edited must be outdated")
	}
	if _, _, ok := Relocate([]string{}, trailing); ok {
		t.Fatal("trailing blank on deleted file must be outdated")
	}

	// Two blank lines selected ("\n").
	twoBlanks := Note{StartLine: 2, EndLine: 3, Side: SideNew, Anchor: Anchor{Before: []string{"a"}, Selected: "\n", After: []string{"b"}}}
	if s, e, ok := Relocate([]string{"a", "", "", "b"}, twoBlanks); !ok || s != 2 || e != 3 {
		t.Fatalf("two blanks unchanged: got (%d,%d,%v), want (2,3,true)", s, e, ok)
	}
	if _, _, ok := Relocate([]string{"a", "", "b"}, twoBlanks); ok {
		t.Fatal("two blanks shrunk to one must be outdated")
	}

	// 2. Single-line selection on a blank line (Selected == "").
	blank := Note{StartLine: 2, EndLine: 2, Side: SideNew, Anchor: Anchor{Before: []string{"a"}, Selected: "", After: []string{"b"}}}
	if s, e, ok := Relocate([]string{"a", "", "b"}, blank); !ok || s != 2 || e != 2 {
		t.Fatalf("single blank unchanged: got (%d,%d,%v), want (2,2,true)", s, e, ok)
	}
	if s, e, ok := Relocate([]string{"x", "y", "", "z", "a", "", "b"}, blank); !ok || s != 6 || e != 6 {
		t.Fatalf("single blank shifted with context: got (%d,%d,%v), want (6,6,true)", s, e, ok)
	}
	if _, _, ok := Relocate([]string{"a", "nonblank", "b"}, blank); ok {
		t.Fatal("single blank rewritten without blank lines must be outdated")
	}
	if _, _, ok := Relocate([]string{}, blank); ok {
		t.Fatal("single blank on deleted file must be outdated")
	}

	// Invalid bounds fail closed.
	if _, _, ok := Relocate([]string{"a"}, Note{StartLine: 0, EndLine: 0}); ok {
		t.Fatal("StartLine < 1 must not match")
	}

	// 3. HTTP GET /api/review/notes (Notes.relocate persistence) and AskText.
	e := newTestEnv(t)
	app := filepath.Join(e.repo, "src/app.go")
	write(t, app, "package app\n\nfunc A() {}\n")

	var nMulti, nBlank Note
	if code := e.do(t, "POST", "/api/review/notes", map[string]any{
		"ws": e.ws.ID, "repo": e.repo, "path": "src/app.go", "startLine": 1, "endLine": 2, "body": "multi",
	}, &nMulti); code != http.StatusCreated {
		t.Fatalf("create multi note: %d", code)
	}
	if code := e.do(t, "POST", "/api/review/notes", map[string]any{
		"ws": e.ws.ID, "repo": e.repo, "path": "src/app.go", "startLine": 2, "endLine": 2, "body": "blank",
	}, &nBlank); code != http.StatusCreated {
		t.Fatalf("create blank note: %d", code)
	}

	// AskText must preserve trailing blank line in Code block.
	if ask := AskText(nMulti); !strings.Contains(ask, "Code:\n```\npackage app\n\n```\n") {
		t.Fatalf("AskText dropped trailing blank line:\n%s", ask)
	}

	var list []Note
	if code := e.do(t, "GET", "/api/review/notes?"+q("ws", e.ws.ID, "repo", e.repo), nil, &list); code != 200 || len(list) != 2 {
		t.Fatalf("list notes unchanged: %d %+v", code, list)
	}
	byID := map[string]Note{}
	for _, n := range list {
		byID[n.ID] = n
	}
	if got := byID[nMulti.ID]; got.StartLine != 1 || got.EndLine != 2 || got.Outdated {
		t.Fatalf("multi note corrupted on read: %+v", got)
	}
	if got := byID[nBlank.ID]; got.StartLine != 2 || got.EndLine != 2 || got.Outdated {
		t.Fatalf("blank note corrupted on read: %+v", got)
	}

	// Delete the file: both notes must become Outdated.
	if err := os.Remove(app); err != nil {
		t.Fatal(err)
	}
	list = nil
	if code := e.do(t, "GET", "/api/review/notes?"+q("ws", e.ws.ID, "repo", e.repo), nil, &list); code != 200 || len(list) != 2 {
		t.Fatalf("list notes deleted: %d %+v", code, list)
	}
	for _, n := range list {
		if !n.Outdated {
			t.Fatalf("note %s not marked outdated after file delete: %+v", n.ID, n)
		}
	}
}

type testEnv struct {
	base string
	repo string
	ws   workspace.Workspace
	svc  *Service
	srv  *httptest.Server
}

func newTestEnv(t *testing.T) *testEnv {
	base := isolate(t)
	repo := newRepo(t, filepath.Join(base, "home/repos/r/main"))
	store := workspace.OpenAt(filepath.Join(base, "config/loom/workspaces.json"))
	root, err := workspace.MakeRoot(repo)
	if err != nil {
		t.Fatal(err)
	}
	ws, err := workspacetest.Create(store, "w", []workspace.Root{root})
	if err != nil {
		t.Fatal(err)
	}
	svc, err := New(store, "/bin/false")
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	svc.Register(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return &testEnv{base: base, repo: repo, ws: ws, svc: svc, srv: srv}
}

func (e *testEnv) do(t *testing.T, method, path string, body any, out any) int {
	t.Helper()
	var r *bytes.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		r = bytes.NewReader(b)
	} else {
		r = bytes.NewReader(nil)
	}
	req, _ := http.NewRequest(method, e.srv.URL+path, r)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if out != nil {
		json.NewDecoder(resp.Body).Decode(out)
	}
	return resp.StatusCode
}

func q(kv ...string) string {
	var b strings.Builder
	for i := 0; i < len(kv); i += 2 {
		if i > 0 {
			b.WriteByte('&')
		}
		b.WriteString(kv[i] + "=" + urlEscape(kv[i+1]))
	}
	return b.String()
}

func urlEscape(s string) string {
	return strings.NewReplacer("%", "%25", "&", "%26", "+", "%2B", " ", "%20", "#", "%23", "?", "%3F").Replace(s)
}

// Paths and refs are checked on every route.
func TestHTTPChecksPathsAndRefs(t *testing.T) {
	e := newTestEnv(t)
	outside := newRepo(t, filepath.Join(e.base, "home/outside"))
	write(t, filepath.Join(outside, "secret.txt"), "s1\ns2\n")
	os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(e.repo, "link.txt"))
	os.Symlink(outside, filepath.Join(e.repo, "linkdir"))

	for _, path := range []string{
		"/api/review/files?" + q("ws", e.ws.ID, "repo", outside),
		"/api/review/files?" + q("ws", e.ws.ID, "repo", filepath.Join(e.repo, "linkdir")),
		"/api/review/grep?" + q("ws", e.ws.ID, "repo", outside, "q", "s"),
		"/api/review/notes?" + q("ws", e.ws.ID, "repo", outside),
	} {
		if code := e.do(t, "GET", path, nil, nil); code != http.StatusForbidden {
			t.Errorf("%s: %d, want 403", path, code)
		}
	}
	for _, ref := range []string{"-p", "--output=/tmp/x", "a b", "HEAD:secret", strings.Repeat("a", 101)} {
		path := "/api/review/files?" + q("ws", e.ws.ID, "repo", e.repo, "kind", "refs", "base", ref, "head", "HEAD")
		if code := e.do(t, "GET", path, nil, nil); code != http.StatusBadRequest {
			t.Errorf("ref %q: %d, want 400", ref, code)
		}
	}
	// A note on a symlink to a file outside the workspace is refused.
	note := map[string]any{"ws": e.ws.ID, "repo": e.repo, "path": "link.txt", "startLine": 1, "endLine": 1, "body": "?"}
	if code := e.do(t, "POST", "/api/review/notes", note, nil); code != http.StatusForbidden {
		t.Errorf("symlink note: %d, want 403", code)
	}
	note["path"] = "../outside/secret.txt"
	if code := e.do(t, "POST", "/api/review/notes", note, nil); code != http.StatusBadRequest {
		t.Errorf("dotdot note: %d, want 400", code)
	}
	if code := e.do(t, "POST", "/api/review/viewed", map[string]any{"ws": e.ws.ID, "repo": e.repo, "path": "link.txt", "viewed": true}, nil); code != http.StatusForbidden {
		t.Errorf("symlink viewed: %d, want 403", code)
	}
	// A workspace whose root is a sub-folder of a repository can not review
	// the whole repository (its top level is outside the roots).
	big := newRepo(t, filepath.Join(e.base, "home/big"))
	os.MkdirAll(filepath.Join(big, "sub"), 0755)
	root, _ := workspace.MakeRoot(filepath.Join(big, "sub"))
	sub, _ := workspacetest.Create(e.svc.WS, "sub", []workspace.Root{root})
	if code := e.do(t, "GET", "/api/review/files?"+q("ws", sub.ID, "repo", filepath.Join(big, "sub")), nil, nil); code != http.StatusForbidden {
		t.Errorf("sub-folder root: %d, want 403", code)
	}
	if code := e.do(t, "GET", "/api/review/files?"+q("ws", "nope", "repo", e.repo), nil, nil); code != http.StatusNotFound {
		t.Errorf("unknown ws: %d", code)
	}
}

// V-REV-06: the review never changes status, the index or the reflog.
func TestReadOnly(t *testing.T) {
	e := newTestEnv(t)
	write(t, filepath.Join(e.repo, "src/app.go"), "package app\n// edit\n")
	write(t, filepath.Join(e.repo, "u.txt"), "u\n")
	run(t, e.repo, "branch", "feature")
	index := filepath.Join(e.repo, ".git/index")
	status0, reflog0 := run(t, e.repo, "status", "--porcelain"), run(t, e.repo, "reflog") // may refresh the index
	st0, _ := os.Stat(index)
	for _, path := range []string{
		"/api/review/files?" + q("ws", e.ws.ID, "repo", e.repo, "unchanged", "1"),
		"/api/review/files?" + q("ws", e.ws.ID, "repo", e.repo, "kind", "branch", "base", "main"),
		"/api/review/grep?" + q("ws", e.ws.ID, "repo", e.repo, "ref", "feature", "q", "package"),
		"/api/review/notes?" + q("ws", e.ws.ID, "repo", e.repo),
		"/api/review/viewed?" + q("ws", e.ws.ID, "repo", e.repo),
	} {
		if code := e.do(t, "GET", path, nil, nil); code != 200 {
			t.Fatalf("%s: %d", path, code)
		}
	}
	e.do(t, "POST", "/api/review/viewed", map[string]any{"ws": e.ws.ID, "repo": e.repo, "path": "src/app.go", "viewed": true}, nil)
	st1, _ := os.Stat(index)
	if !st1.ModTime().Equal(st0.ModTime()) || st1.Size() != st0.Size() {
		t.Fatal("review rewrote the index")
	}
	if run(t, e.repo, "status", "--porcelain") != status0 || run(t, e.repo, "reflog") != reflog0 {
		t.Fatal("review changed the repository")
	}
}

func TestAddNoteChecksDisplayedSelection(t *testing.T) {
	e := newTestEnv(t)
	path := filepath.Join(e.repo, "src/app.go")
	body := map[string]any{"ws": e.ws.ID, "repo": e.repo, "path": "src/app.go", "startLine": 2, "endLine": 3,
		"body": "explain this", "expectedText": "alpha\nbeta"}
	for _, changed := range []string{"added\nbefore\nalpha\nbeta\n", "before\nafter\nend", "before\nalpha\nbeta \n", "before\n"} {
		write(t, path, changed)
		if got := e.do(t, "POST", "/api/review/notes", body, nil); got != http.StatusConflict {
			t.Fatalf("changed selection %q: status %d", changed, got)
		}
	}
	body["endLine"], body["expectedText"] = 2, ""
	write(t, path, "before\ncontent\n")
	if got := e.do(t, "POST", "/api/review/notes", body, nil); got != http.StatusConflict {
		t.Fatalf("empty selection was replaced: %d", got)
	}
	var list []Note
	e.do(t, "GET", "/api/review/notes?"+q("ws", e.ws.ID, "repo", e.repo), nil, &list)
	if len(list) != 0 {
		t.Fatalf("rejected selections created notes: %+v", list)
	}
	write(t, path, "before\r\nalpha\r\nbeta\r\n")
	body["endLine"], body["expectedText"] = 3, "alpha\nbeta"
	var n Note
	if got := e.do(t, "POST", "/api/review/notes", body, &n); got != http.StatusCreated || n.Anchor.Selected != "alpha\r\nbeta\r" {
		t.Fatalf("CRLF selection: status %d, anchor %+v", got, n.Anchor)
	}
}

func TestNotesLifecycle(t *testing.T) {
	e := newTestEnv(t)
	var n Note
	code := e.do(t, "POST", "/api/review/notes", map[string]any{"ws": e.ws.ID, "repo": e.repo, "path": "src/app.go", "startLine": 3, "endLine": 3, "body": "这是啥"}, &n)
	if code != http.StatusCreated || n.Status != StatusPending || n.Anchor.Selected != "func A() {}" || len(n.Anchor.Before) != 2 || !ValidNoteID(n.ID) {
		t.Fatalf("%d %+v", code, n)
	}
	file := filepath.Join(e.base, "state/loom/notes", RepoKey(e.repo)+".json")
	if info, err := os.Stat(file); err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("notes file: %v %v", err, info)
	}
	if info, _ := os.Stat(filepath.Dir(file)); info.Mode().Perm() != 0700 {
		t.Fatalf("notes dir mode %v", info.Mode())
	}
	// Ask: text with File/Lines/Code/Question and the reply command.
	var sent SendResult
	if code := e.do(t, "POST", "/api/review/notes/"+n.ID+"/send", map[string]any{"ws": e.ws.ID, "requestId": "ask-send"}, &sent); code != 200 {
		t.Fatal(code)
	}
	if code := e.do(t, "POST", "/api/review/notes/send/confirm", map[string]any{"ws": e.ws.ID, "requestId": "ask-send"}, nil); code != 200 {
		t.Fatal(code)
	}
	for _, want := range []string{"File: " + filepath.Join(e.repo, "src/app.go"), "Lines: 3", "Code:\n```\nfunc A() {}", "Question: 这是啥", "argo review reply " + n.ID} {
		if !strings.Contains(sent.Text, want) {
			t.Fatalf("missing %q in\n%s", want, sent.Text)
		}
	}
	// Agent answers through the service; status and unread follow.
	n, err := e.svc.Notes.Reply(n.ID, AgentAuthor("run1"), "dscc", "是个函数")
	if err != nil || n.Status != StatusAnswered || !n.Unread || !n.SentToAgent {
		t.Fatalf("%v %+v", err, n)
	}
	// Code moves down: the note follows; it is outdated once the line is gone.
	write(t, filepath.Join(e.repo, "src/app.go"), "package app\n\n// one\n// two\nfunc A() {}\n")
	var list []Note
	e.do(t, "GET", "/api/review/notes?"+q("ws", e.ws.ID, "repo", e.repo), nil, &list)
	if len(list) != 1 || list[0].StartLine != 5 || list[0].Outdated {
		t.Fatalf("relocate: %+v", list)
	}
	write(t, filepath.Join(e.repo, "src/app.go"), "package app\n")
	e.do(t, "GET", "/api/review/notes?"+q("ws", e.ws.ID, "repo", e.repo), nil, &list)
	if !list[0].Outdated || list[0].Anchor.Selected != "func A() {}" {
		t.Fatalf("outdated: %+v", list)
	}
	// Edit clears the sent mark; resolve; open filter.
	body := "改一下问题"
	e.do(t, "PUT", "/api/review/notes/"+n.ID, map[string]any{"ws": e.ws.ID, "body": body, "resolved": true}, &n)
	if n.SentToAgent || n.Status != StatusResolved || n.Messages[0].Body != body {
		t.Fatalf("%+v", n)
	}
	e.do(t, "GET", "/api/review/notes?"+q("ws", e.ws.ID, "repo", e.repo, "open", "1"), nil, &list)
	if len(list) != 0 {
		t.Fatalf("open filter: %+v", list)
	}
	// A user follow-up reopens it as pending.
	e.do(t, "POST", "/api/review/notes/"+n.ID+"/reply", map[string]any{"ws": e.ws.ID, "body": "再问"}, &n)
	if n.Status != StatusPending {
		t.Fatalf("%+v", n)
	}
	// Notes of another workspace's repository are not reachable from this ws.
	other := newRepo(t, filepath.Join(e.base, "home/repos/o/main"))
	root, _ := workspace.MakeRoot(other)
	ws2, _ := workspacetest.Create(e.svc.WS, "w2", []workspace.Root{root})
	var n2 Note
	e.do(t, "POST", "/api/review/notes", map[string]any{"ws": ws2.ID, "repo": other, "path": "README.md", "startLine": 1, "endLine": 1, "body": "x"}, &n2)
	if code := e.do(t, "GET", "/api/review/notes/"+n2.ID+"?ws="+e.ws.ID, nil, nil); code != http.StatusForbidden {
		t.Fatalf("cross-workspace note: %d", code)
	}
	if code := e.do(t, "DELETE", "/api/review/notes/"+n.ID+"?ws="+e.ws.ID, nil, nil); code != http.StatusNoContent {
		t.Fatal(code)
	}
	if code := e.do(t, "GET", "/api/review/notes/"+n.ID+"?ws="+e.ws.ID, nil, nil); code != http.StatusNotFound {
		t.Fatal(code)
	}
}

func TestViewedFollowsBlob(t *testing.T) {
	e := newTestEnv(t)
	set := map[string]any{"ws": e.ws.ID, "repo": e.repo, "path": "README.md", "viewed": true}
	if code := e.do(t, "POST", "/api/review/viewed", set, nil); code != 200 {
		t.Fatal(code)
	}
	var v struct{ Paths []string }
	e.do(t, "GET", "/api/review/viewed?"+q("ws", e.ws.ID, "repo", e.repo), nil, &v)
	if len(v.Paths) != 1 {
		t.Fatalf("%+v", v)
	}
	write(t, filepath.Join(e.repo, "README.md"), "changed\n")
	e.do(t, "GET", "/api/review/viewed?"+q("ws", e.ws.ID, "repo", e.repo), nil, &v)
	if len(v.Paths) != 0 {
		t.Fatalf("changed file still viewed: %+v", v)
	}
}

func TestFixTextAndTruncation(t *testing.T) {
	var code []string
	for i := 0; i < 100; i++ {
		code = append(code, fmt.Sprintf("l%d", i))
	}
	n := Note{ID: "0123456789abcdef-01234567", Repo: "/r", Path: "a.go", Side: SideOld, StartLine: 2, EndLine: 4,
		Anchor: Anchor{Selected: strings.Join(code, "\n")}, Messages: []Message{{Author: AuthorUser, Body: "q"}}, MR: &MRLink{URL: "https://code.example.com/g/r/merge_requests/1"}}
	ask := AskText(n)
	if !strings.Contains(ask, "l79\n```") || strings.Contains(ask, "l80") || !strings.Contains(ask, "已截断") || !strings.Contains(ask, "Lines: 2-4 (旧版本)") {
		t.Fatal(ask)
	}
	fix := FixText([]Note{n}, "")
	for _, want := range []string{DefaultFixInstruction, "MR: https://code.example.com/g/r/merge_requests/1", "File: /r/a.go", "Lines: 2-4 (旧版本)", "Comment: q"} {
		if !strings.Contains(fix, want) {
			t.Fatalf("missing %q:\n%s", want, fix)
		}
	}
}

func TestReviewPromptsMaskCredentials(t *testing.T) {
	const secret = "SyntheticAa1234567890Zz0987654321"
	const key = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	n := Note{ID: "0123456789abcdef-01234567", Repo: "/r", Path: "a.go", StartLine: 1, EndLine: 1,
		Anchor:   Anchor{Selected: strings.Repeat("line\n", maxCodeLines-1) + "-----BEGIN PRIVATE KEY-----\n" + key + "\n-----END PRIVATE KEY-----"},
		Messages: []Message{{Author: "Codex", Body: strings.Repeat("文", 392) + secret}, {Author: AuthorUser, Body: "password=" + secret}},
	}
	for _, text := range []string{AskText(n), FixText([]Note{n}, "Authorization: Bearer "+secret)} {
		if strings.Contains(text, secret[:8]) || strings.Contains(text, key) || !strings.Contains(text, "***") {
			t.Fatal("review prompt must mask credentials before truncating code or thread history")
		}
	}
}

// RV-02: one send carries one repository's comments, whatever the target.
// A batch mixing repositories is refused and nothing is marked sent, so a
// terminal never gets another repository's comments.
func TestSendRefusesCommentsOfSeveralRepos(t *testing.T) {
	e := newTestEnv(t)
	other := newRepo(t, filepath.Join(e.base, "home/repos/o/main"))
	ra, _ := workspace.MakeRoot(e.repo)
	rb, _ := workspace.MakeRoot(other)
	ws, err := workspacetest.Create(e.svc.WS, "two", []workspace.Root{ra, rb})
	if err != nil {
		t.Fatal(err)
	}
	var a, b Note
	e.do(t, "POST", "/api/review/notes", map[string]any{"ws": ws.ID, "repo": e.repo, "path": "src/app.go", "startLine": 3, "endLine": 3, "body": "a"}, &a)
	e.do(t, "POST", "/api/review/notes", map[string]any{"ws": ws.ID, "repo": other, "path": "src/app.go", "startLine": 3, "endLine": 3, "body": "b"}, &b)
	for _, target := range []map[string]any{{"target": "terminal"}, {"target": "new", "cli": "claude"}, {}} {
		req := map[string]any{"ws": ws.ID, "ids": []string{a.ID, b.ID}, "mode": "fix"}
		for k, v := range target {
			req[k] = v
		}
		var res struct {
			Error string `json:"error"`
		}
		if code := e.do(t, "POST", "/api/review/notes/send", req, &res); code != http.StatusBadRequest || !strings.Contains(res.Error, "同一个仓库") {
			t.Fatalf("%v: %d %q", target, code, res.Error)
		}
	}
	for _, id := range []string{a.ID, b.ID} {
		if n, _ := e.svc.Notes.Get(id); n.SentToAgent {
			t.Fatalf("%s marked sent", id)
		}
	}
	var sent SendResult
	if code := e.do(t, "POST", "/api/review/notes/send", map[string]any{"ws": ws.ID, "ids": []string{a.ID}, "mode": "fix", "requestId": "one-repo"}, &sent); code != 200 || !strings.Contains(sent.Text, filepath.Join(e.repo, "src/app.go")) {
		t.Fatalf("one repo: %d %q", code, sent.Text)
	}
}

// WF-10: with no base given, a branch with a recorded start commit compares
// against it, not against the guessed default branch; a stale local main
// would otherwise drag commits the task never made into the diff.
func TestBranchCompareUsesTheRecordedTaskBase(t *testing.T) {
	base := isolate(t)
	ctx := context.Background()
	repo := newRepo(t, filepath.Join(base, "home/r"))
	// origin moved on (fetched by the task dialog); local main did not and
	// there is no origin/HEAD, so the default base is the stale main.
	run(t, repo, "checkout", "-q", "-b", "upstream")
	write(t, filepath.Join(repo, "theirs.txt"), "merged by someone else\n")
	run(t, repo, "add", "-A")
	run(t, repo, "commit", "-q", "-m", "theirs")
	start := run(t, repo, "rev-parse", "HEAD")
	run(t, repo, "update-ref", "refs/remotes/origin/main", start)
	run(t, repo, "checkout", "-q", "-b", "task", start)
	if err := gitx.SetBranchBase(repo, "task", start); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(repo, "mine.txt"), "task work\n")
	run(t, repo, "add", "-A")
	run(t, repo, "commit", "-q", "-m", "mine")
	c, err := Resolve(ctx, repo, Spec{Kind: KindBranch})
	if err != nil {
		t.Fatal(err)
	}
	if c.Base != start || !c.TaskBase || !strings.HasPrefix(c.BaseRef, "任务基线 ") {
		t.Fatalf("compare %+v, want task base %s", c, start)
	}
	// An explicit base still wins, and a branch without a record keeps the
	// default branch.
	if c, err = Resolve(ctx, repo, Spec{Kind: KindBranch, Base: "main"}); err != nil || c.TaskBase || c.BaseRef != "main" {
		t.Fatalf("explicit base: %+v, %v", c, err)
	}
	run(t, repo, "checkout", "-q", "-b", "plain")
	if c, err = Resolve(ctx, repo, Spec{Kind: KindBranch}); err != nil || c.TaskBase || c.BaseRef != "main" {
		t.Fatalf("no record: %+v, %v", c, err)
	}
	// A record naming a commit that is gone falls back as well.
	run(t, repo, "config", "branch.plain."+gitx.BranchBaseKey, strings.Repeat("ab", 20))
	if c, err = Resolve(ctx, repo, Spec{Kind: KindBranch}); err != nil || c.TaskBase || c.BaseRef != "main" {
		t.Fatalf("missing commit: %+v, %v", c, err)
	}
}

// FT80-01: 「审阅这个提交」 of a root commit compares it with the empty tree;
// any other tree is still no base.
func TestRefsRootCommitAgainstEmptyTree(t *testing.T) {
	base := isolate(t)
	repo := newRepo(t, filepath.Join(base, "home/r"))
	ctx := context.Background()
	root := run(t, repo, "rev-parse", "HEAD")
	c, err := Resolve(ctx, repo, Spec{Kind: KindRefs, Base: emptyTree, Head: root})
	if err != nil || c.Base != emptyTree || c.Head != root {
		t.Fatalf("root commit: %+v %v", c, err)
	}
	files, tot, err := Files(ctx, c)
	if err != nil || len(files) != 2 || tot.Prod.Added != 4 {
		t.Fatalf("every file of the root commit is added: %+v %+v %v", files, tot, err)
	}
	if _, err := Resolve(ctx, repo, Spec{Kind: KindRefs, Base: run(t, repo, "rev-parse", "HEAD^{tree}"), Head: root}); err == nil {
		t.Fatal("a non-empty tree must not be accepted as a base")
	}
}
