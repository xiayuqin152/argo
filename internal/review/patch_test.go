package review

import (
	"bytes"
	"context"
	"errors"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"loom/internal/gitx"
)

func (e *rootEnv) preview(t *testing.T, path, status string, extra ...string) patchResponse {
	t.Helper()
	query := q(append([]string{"ws", e.ws.ID, "repo", e.pack, "status", status}, extra...)...)
	var got struct {
		patchResponse
		Error string
	}
	if code := e.do(t, "GET", "/api/review/patch?"+query+"&path="+url.QueryEscape(path), nil, &got); code != 200 {
		t.Fatalf("patch %q: HTTP %d %s", path, code, got.Error)
	}
	return got.patchResponse
}

func TestPreviewCancelStopsGitFilter(t *testing.T) {
	e := newRootEnv(t)
	write(t, filepath.Join(e.pack, ".gitattributes"), "README.md filter=slow\n")
	write(t, filepath.Join(e.pack, "README.md"), "first file\n")
	write(t, filepath.Join(e.pack, "src/app.go"), "second file\n")
	fifo := filepath.Join(e.pack, ".git", "filter-input")
	if err := syscall.Mkfifo(fifo, 0600); err != nil {
		t.Fatal(err)
	}
	run(t, e.pack, "config", "filter.slow.clean", "cat .git/filter-input")

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	query := q("ws", e.ws.ID, "repo", e.pack, "path", "README.md", "status", "M")
	req := httptest.NewRequestWithContext(ctx, "GET", "/api/review/patch?"+query, nil)
	done := make(chan struct{})
	go func() {
		defer close(done)
		e.mux.ServeHTTP(httptest.NewRecorder(), req)
	}()

	// Wait until Git's filter is reading the FIFO before switching files.
	var input *os.File
	for deadline := time.Now().Add(3 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		var err error
		input, err = os.OpenFile(fifo, os.O_WRONLY|syscall.O_NONBLOCK, 0)
		if err == nil {
			break
		}
		if !errors.Is(err, syscall.ENXIO) || time.Now().After(deadline) {
			t.Fatalf("waiting for Git filter: %v", err)
		}
	}
	defer input.Close()
	cancel()
	if got := e.preview(t, "src/app.go", "M"); !strings.Contains(got.Patch, "+second file\n") {
		t.Fatalf("second patch: %q", got.Patch)
	}
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("canceled patch did not return")
	}
	if _, err := input.Write([]byte("x")); !errors.Is(err, syscall.EPIPE) {
		t.Fatalf("Git filter still reading after patch cancellation: write error = %v", err)
	}
}

func wantUnchangedFile(t *testing.T, path string) {
	t.Helper()
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if after, err := os.Stat(path); err != nil || !os.SameFile(before, after) || !before.ModTime().Equal(after.ModTime()) {
			t.Errorf("review touched %s: %v", path, err)
		}
		if b, err := os.ReadFile(path); err != nil || !bytes.Equal(b, data) {
			t.Errorf("review changed %s: %v", path, err)
		}
	})
}

func TestPreviewSplitIndex(t *testing.T) {
	e := newRootEnv(t)
	e.pack = e.exp
	run(t, e.pack, "config", "extensions.worktreeConfig", "true")
	run(t, e.pack, "config", "--worktree", "core.autocrlf", "input")
	run(t, e.pack, "config", "core.splitIndex", "true")
	run(t, e.pack, "update-index", "--split-index")
	shared := run(t, e.pack, "rev-parse", "--path-format=absolute", "--shared-index-path")
	write(t, filepath.Join(e.pack, "README.md"), "hello\r\n")
	write(t, filepath.Join(e.pack, "src/app.go"), "package app\n")
	write(t, filepath.Join(e.pack, "untracked"), "new\n")
	wantUnchangedFile(t, shared)
	wantUnchangedFile(t, run(t, e.pack, "rev-parse", "--path-format=absolute", "--git-path", "index"))
	hook := filepath.Join(e.base, "hooks", "post-index-change")
	write(t, hook, "#!/bin/sh\n: > \"$0.called\"\nexit 1\n")
	if err := os.Chmod(hook, 0700); err != nil {
		t.Fatal(err)
	}
	run(t, e.pack, "config", "core.hooksPath", filepath.Dir(hook))
	run(t, e.pack, "config", "core.fsmonitor", hook)
	var list filesResponse
	query := q("ws", e.ws.ID, "repo", e.pack, "unchanged", "1")
	if code := e.do(t, "GET", "/api/review/files?"+query, nil, &list); code != 200 ||
		strings.Join(statusList(list.Files), ",") != "? untracked,M src/app.go" {
		t.Fatalf("split index: HTTP %d %+v", code, list)
	}
	for _, f := range list.Files {
		e.preview(t, f.Path, f.Status)
	}
	// Disabling the setting leaves the index split until its next write.
	run(t, e.pack, "config", "core.splitIndex", "false")
	c := Compare{Repo: e.pack, Base: "HEAD", snapshotBase: true}
	if files, _, err := Files(t.Context(), c); err != nil || strings.Join(statusList(files), ",") != "A untracked,M src/app.go" {
		t.Errorf("split snapshot: %+v %v", files, err)
	}
	if _, err := os.Stat(hook + ".called"); !os.IsNotExist(err) {
		t.Error("preview ran a repository hook")
	}
}

func TestPreviewSparseIndex(t *testing.T) {
	e := newRootEnv(t)
	e.pack = e.exp // linked worktree
	// A sharedindex file may outlive the split index.
	run(t, e.pack, "update-index", "--split-index")
	run(t, e.pack, "update-index", "--no-split-index")
	run(t, e.pack, "sparse-checkout", "set", "--cone", "--sparse-index", "docs")
	if !strings.HasSuffix(run(t, e.pack, "ls-files", "--sparse"), "\nsrc/") {
		t.Fatal("expected a sparse directory entry")
	}
	run(t, e.pack, "config", "core.autocrlf", "input")
	run(t, e.pack, "config", "diff.autoRefreshIndex", "false")
	write(t, filepath.Join(e.pack, "README.md"), "staged\n")
	write(t, filepath.Join(e.pack, "docs/guide"), "first\n")
	run(t, e.pack, "add", "--", "README.md", "docs/guide")
	write(t, filepath.Join(e.pack, "README.md"), "hello\r\n") // same as HEAD after normalization
	write(t, filepath.Join(e.pack, "docs/guide"), "first\r\nsecond")
	write(t, filepath.Join(e.pack, "docs/new"), "inside\n")
	write(t, filepath.Join(e.pack, "src/new"), "outside\n") // inside the collapsed directory
	t.Setenv("GIT_LITERAL_PATHSPECS", "1")
	index := run(t, e.pack, "rev-parse", "--path-format=absolute", "--git-path", "index")
	objects := looseObjects(t, e.style)
	for _, path := range []string{index, index + ".lock"} {
		if path != index {
			if _, err := os.Lstat(path); !os.IsNotExist(err) {
				t.Fatalf("unexpected index lock after preview: %v", err)
			}
			write(t, path, "busy")
		}
		wantUnchangedFile(t, path)
		var list filesResponse
		query := q("ws", e.ws.ID, "repo", e.pack, "unchanged", "1")
		code := e.do(t, "GET", "/api/review/files?"+query, nil, &list)
		if code != 200 || strings.Join(statusList(list.Files), ",") != "? docs/new,? src/new,A docs/guide" {
			t.Fatalf("list: HTTP %d %+v", code, list.Files)
		}
		if strings.Join(list.Unchanged, ",") != "README.md,src/app.go" {
			t.Fatalf("unchanged: %v", list.Unchanged)
		}
		want := map[string]string{"docs/new": "+inside\n", "src/new": "+outside\n", "docs/guide": "+first\n+second\n"}
		for _, f := range list.Files {
			if got := e.preview(t, f.Path, f.Status); !strings.Contains(got.Patch, want[f.Path]) {
				t.Errorf("%s: %+v", f.Path, got)
			}
		}
	}
	// Since and Agent comparisons add untracked files to a snapshot index.
	c := Compare{Repo: e.pack, Base: "HEAD", snapshotBase: true}
	if files, _, err := Files(t.Context(), c); err != nil || strings.Join(statusList(files), ",") != "A docs/guide,A docs/new,A src/new" {
		t.Errorf("snapshot list: %+v %v", files, err)
	}
	if got, err := filePatch(t.Context(), c, "src/new", "A"); err != nil || !strings.Contains(got.Patch, "+outside\n") {
		t.Errorf("snapshot comparison: %+v %v", got, err)
	}
	if looseObjects(t, e.style) != objects {
		t.Error("preview wrote to the repository's object store")
	}
}

func TestPreviewDeepPathAndReplacement(t *testing.T) {
	e := newRootEnv(t)
	name := strings.Repeat("module/", 32) + "tests/[id] + 文.go"
	write(t, filepath.Join(e.pack, name), "original\n")
	run(t, e.pack, "add", ".")
	run(t, e.pack, "commit", "-qm", "original")
	run(t, e.pack, "rm", "-q", "--cached", "--", name)
	write(t, filepath.Join(e.pack, name), "replacement\nlast")
	// Git would normally refresh this stat-only change during the list diff.
	write(t, filepath.Join(e.pack, "README.md"), "hello\n")
	wantUnchangedFile(t, filepath.Join(e.pack, ".git", "index"))
	t.Setenv("GIT_EXTERNAL_DIFF", "/bin/false")
	objects := looseObjects(t, e.pack)
	var list filesResponse
	query := q("ws", e.ws.ID, "repo", e.pack)
	if code := e.do(t, "GET", "/api/review/files?"+query, nil, &list); code != 200 ||
		list.Totals.Test != (Count{Files: 2, Added: 2, Removed: 1}) || list.Totals.Count != list.Totals.Test {
		t.Fatalf("deep path: HTTP %d %+v", code, list)
	}
	if code := e.do(t, "GET", "/api/review/patch?"+query+"&path="+url.QueryEscape(name), nil, nil); code != 400 {
		t.Errorf("ambiguous path: HTTP %d", code)
	}
	for status, want := range map[string]string{"D": "-original\n", "?": "+replacement\n+last\n"} {
		if got := e.preview(t, name, status); !strings.Contains(got.Patch, want) {
			t.Errorf("status %s: %q", status, got.Patch)
		}
	}
	if looseObjects(t, e.pack) != objects {
		t.Error("untracked preview wrote Git objects")
	}
}

func TestPreviewNestedRepository(t *testing.T) {
	e := newRootEnv(t)
	const name = "子 仓库[1]"
	nested := newRepo(t, filepath.Join(e.exp, name))
	run(t, e.exp, "--literal-pathspecs", "add", "--", name)
	write(t, filepath.Join(nested, "新 文件.txt"), "child only\n")

	for _, tc := range []struct{ repo, path, status, want string }{
		{e.exp, name, "A", "+Subproject commit " + run(t, nested, "rev-parse", "HEAD")},
		{nested, "新 文件.txt", "?", "+child only\n"},
	} {
		e.pack = tc.repo
		var list filesResponse
		query := q("ws", e.ws.ID, "repo", tc.repo)
		if code := e.do(t, "GET", "/api/review/files?"+query, nil, &list); code != 200 ||
			len(list.Files) != 1 || list.Files[0].Path != tc.path || list.Files[0].Status != tc.status {
			t.Fatalf("list for %q: HTTP %d %+v", tc.path, code, list.Files)
		}
		if got := e.preview(t, tc.path, tc.status); !strings.Contains(got.Patch, tc.want) {
			t.Errorf("patch for %q: %q", tc.path, got.Patch)
		}
	}
}

func TestPreviewComparedVersions(t *testing.T) {
	e := newRootEnv(t)
	const path = "src/app.go"
	run(t, e.pack, "checkout", "-qb", "feature")
	write(t, filepath.Join(e.pack, path), "committed\n")
	run(t, e.pack, "commit", "-qam", "feature")
	write(t, filepath.Join(e.pack, path), "at review\n")
	if code := e.do(t, "POST", "/api/review/viewed", map[string]any{
		"ws": e.ws.ID, "repo": e.pack, "path": path, "viewed": true,
	}, nil); code != 200 {
		t.Fatalf("review point: HTTP %d", code)
	}
	write(t, filepath.Join(e.pack, path), "working\n")
	for _, tc := range []struct {
		query        []string
		old, current string
	}{
		{[]string{"kind", KindRefs, "base", "main", "head", "feature"}, "package app", "committed"},
		{[]string{"kind", KindBranch, "base", "main", "committed", "1"}, "package app", "committed"},
		{[]string{"kind", KindBranch, "base", "main"}, "package app", "working"},
		{[]string{"kind", KindSince}, "at review", "working"},
	} {
		got := e.preview(t, path, "M", tc.query...)
		if !strings.Contains(got.Patch, "-"+tc.old+"\n") || !strings.Contains(got.Patch, "+"+tc.current+"\n") {
			t.Errorf("%v: %q", tc.query, got.Patch)
		}
	}
}

func TestPreviewCommitNotice(t *testing.T) {
	e := newRootEnv(t)
	empty := run(t, e.pack, "hash-object", "-t", "tree", "--stdin")
	root := run(t, e.pack, "rev-parse", "HEAD")
	write(t, filepath.Join(e.pack, "src/app.go"), "package changed\n")
	run(t, e.pack, "commit", "-qam", "second")
	child := run(t, e.pack, "rev-parse", "HEAD")

	// Commit notices use the same <sha>^ → <sha> request even for the first commit.
	for _, tc := range []struct{ sha, base, files, patch string }{
		{root, empty, "A README.md,A src/app.go", "@@ -0,0 +1,3 @@\n+package app\n"},
		{root[:8], empty, "A README.md,A src/app.go", "+func A() {}\n"},
		{child, root, "M src/app.go", "+package changed\n"},
	} {
		params := []string{"kind", KindRefs, "base", tc.sha + "^", "head", tc.sha}
		query := q(append([]string{"ws", e.ws.ID, "repo", e.pack}, params...)...)
		var got filesResponse
		code := e.do(t, "GET", "/api/review/files?"+query, nil, &got)
		if code != 200 || got.Compare.Base != tc.base || strings.Join(statusList(got.Files), ",") != tc.files {
			t.Fatalf("commit notice %s: HTTP %d, base %q, files %v", tc.sha, code, got.Compare.Base, got.Files)
		}
		f := got.Files[len(got.Files)-1]
		if got := e.preview(t, f.Path, f.Status, params...); !strings.Contains(got.Patch, tc.patch) {
			t.Errorf("commit notice %s: %q", tc.sha, got.Patch)
		}
	}
	// A shallow boundary has a parent even though Git cannot resolve <sha>^.
	write(t, filepath.Join(e.pack, ".git/shallow"), child+"\n")
	query := q("ws", e.ws.ID, "repo", e.pack, "kind", KindRefs, "base", child+"^", "head", child)
	if code := e.do(t, "GET", "/api/review/files?"+query, nil, nil); code != 400 {
		t.Errorf("shallow commit returned HTTP %d", code)
	}
}

func TestPreviewLimit(t *testing.T) {
	e := newRootEnv(t)
	long := strings.Repeat("文", maxPatchBytes/3+1)
	write(t, filepath.Join(e.pack, "multi"), numbered(15, nil))
	run(t, e.pack, "add", "multi")
	run(t, e.pack, "commit", "-qm", "two hunks")
	write(t, filepath.Join(e.pack, "multi"), numbered(15, map[int]string{1: "edit", 14: long + "\nline 14"}))
	write(t, filepath.Join(e.pack, "first"), long+"\ntail\n")
	write(t, filepath.Join(e.pack, "second"), "ok\n"+long+"\n")
	write(t, filepath.Join(e.pack, "README.md"), "one\ntwo\n"+long+"\nhello\n")
	run(t, e.pack, "add", "first")
	if got := e.preview(t, "first", "A"); !got.Truncated || got.Binary || got.Patch != "" {
		t.Errorf("oversized first line: truncated=%v binary=%v bytes=%d", got.Truncated, got.Binary, len(got.Patch))
	}
	for _, tc := range []struct{ path, status, suffix, stat string }{
		{"second", "?", "@@ -0,0 +1 @@\n+ok\n", "1\t0\tsecond\n"},
		{"README.md", "M", "@@ -0,0 +1,2 @@\n+one\n+two\n", "2\t0\tREADME.md\n"},
		{"multi", "M", "+edit\n line 2\n line 3\n line 4\n", "1\t1\tmulti\n"},
	} {
		got := e.preview(t, tc.path, tc.status)
		if !got.Truncated || got.Binary || len(got.Patch) > maxPatchBytes || !strings.HasSuffix(got.Patch, tc.suffix) {
			t.Errorf("%s: truncated=%v binary=%v bytes=%d, last hunk %q", tc.path, got.Truncated, got.Binary, len(got.Patch), got.Patch[max(0, len(got.Patch)-60):])
		}
		if stat, err := gitx.Run(t.Context(), e.pack, []byte(got.Patch), "apply", "--numstat"); err != nil || string(stat) != tc.stat {
			t.Errorf("invalid preview hunk: %q %v", stat, err)
		}
	}
}

func TestPreviewUTF8(t *testing.T) {
	e := newRootEnv(t)
	const bad, valid = "bad-\xff", "bad-\ufffd"
	write(t, filepath.Join(e.pack, bad), "invalid name\n")
	write(t, filepath.Join(e.pack, valid), "valid name\n")
	query := q("ws", e.ws.ID, "repo", e.pack)
	for _, target := range []string{"/api/review/files?" + query, "/api/review/patch?" + query + "&path=bad-%FF"} {
		var got struct{ Error string }
		if code := e.do(t, "GET", target, nil, &got); code != 400 || !strings.Contains(got.Error, "UTF-8") {
			t.Errorf("%s: HTTP %d %s", target, code, got.Error)
		}
	}
	if got := e.preview(t, valid, "?"); !strings.Contains(got.Patch, "+valid name") {
		t.Errorf("valid U+FFFD: %+v", got)
	}
	run(t, e.pack, "add", "--", bad)
	run(t, e.pack, "commit", "-qm", "original")
	if code := e.do(t, "GET", "/api/review/files?"+query+"&unchanged=1", nil, nil); code != 400 {
		t.Errorf("invalid unchanged name: HTTP %d", code)
	}
	run(t, e.pack, "mv", bad, "renamed")
	for _, target := range []string{"/api/review/files?" + query, "/api/review/patch?" + query + "&path=renamed&status=R"} {
		if code := e.do(t, "GET", target, nil, nil); code != 400 {
			t.Errorf("invalid rename source: HTTP %d", code)
		}
	}
	for _, data := range []string{"a\x00b", "\xff\xfe\nend", strings.Repeat("\xff", maxPatchBytes)} {
		write(t, filepath.Join(e.pack, "bytes"), data)
		if got := e.preview(t, "bytes", "?"); !got.Binary || got.Patch != "" || got.Truncated {
			t.Errorf("non-text patch: %+v", got)
		}
	}
}

func TestPreviewUntrackedBinary(t *testing.T) {
	e := newRootEnv(t)
	run(t, e.pack, "config", "diff.asset.binary", "true")
	run(t, e.pack, "config", "diff.data.binary", "false")
	run(t, e.pack, "config", "core.bigFileThreshold", "8")
	write(t, filepath.Join(e.pack, ".gitattributes"), "image diff=asset\ntext diff\nforced diff=data\nraw -diff\n")
	write(t, filepath.Join(e.pack, "text"), "a\x00b\n")
	write(t, filepath.Join(e.pack, "forced"), "a\x00b\nsecond")
	write(t, filepath.Join(e.pack, "raw"), "text\n")
	write(t, filepath.Join(e.pack, "threshold"), "123456789")
	write(t, filepath.Join(e.pack, "image"), "data\n")
	names := []string{"image", "text", "forced", "raw", "threshold"}
	files, total, err := Files(t.Context(), Compare{Repo: e.pack, Base: "HEAD", Paths: names})
	if err != nil || len(files) != len(names) || total.Added != 3 || total.Generated.Files != 1 {
		t.Fatalf("files: %+v %+v %v", files, total, err)
	}
	for _, f := range files {
		got := e.preview(t, f.Path, f.Status)
		if f.Binary != (f.Path != "text" && f.Path != "forced") || got.Binary != f.Binary || (got.Patch == "") != f.Binary {
			t.Errorf("%+v: binary=%v bytes=%d", f, got.Binary, len(got.Patch))
		}
	}
	run(t, e.pack, "config", "--unset", "core.bigFileThreshold")
	write(t, filepath.Join(e.pack, "large"), "\x00"+strings.Repeat("x", maxCountBytes))
	files, _, err = Files(t.Context(), Compare{Repo: e.pack, Base: "HEAD", Paths: []string{"large"}})
	if err != nil || len(files) != 1 || !files[0].Binary || !e.preview(t, "large", "?").Binary {
		t.Fatalf("binary probe above the count limit: %+v %v", files, err)
	}
}

func TestPreviewContextAndSelection(t *testing.T) {
	e := newRootEnv(t)
	const name = ":(glob)中 [1]?* +&\t\n"
	write(t, filepath.Join(e.pack, "before"), numbered(15, map[int]string{3: ""}))
	run(t, e.pack, "add", "before")
	run(t, e.pack, "commit", "-qm", "before")
	run(t, e.pack, "mv", "before", name)
	write(t, filepath.Join(e.pack, name), numbered(15, map[int]string{2: "edit", 3: "", 14: "end"}))
	run(t, e.pack, "config", "diff.suppressBlankEmpty", "true")
	run(t, e.pack, "config", "diff.context", "1")
	run(t, e.pack, "config", "diff.interHunkContext", "20")
	t.Setenv("GIT_DIFF_OPTS", "-u0")
	t.Setenv("GIT_LITERAL_PATHSPECS", "1")
	got := e.preview(t, name, "R")
	for _, s := range []string{"rename from before\n", "@@ -1,5 +1,5 @@", "+edit\n \n line 4\n", "@@ -11,5 +11,5 @@"} {
		if !strings.Contains(got.Patch, s) {
			t.Errorf("missing %q in %q", s, got.Patch)
		}
	}
	for _, path := range []string{"../escape", "src", "before", ":(glob)**"} {
		target := "/api/review/patch?" + q("ws", e.ws.ID, "repo", e.pack, "path", path)
		if code := e.do(t, "GET", target, nil, nil); code != 400 && code != 404 {
			t.Errorf("path %q: HTTP %d", path, code)
		}
	}
}
