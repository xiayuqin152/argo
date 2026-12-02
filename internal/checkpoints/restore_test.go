package checkpoints

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func confirmAllFiles(plan Plan) RestoreOptions {
	files := make([]FileRef, 0, plan.Files)
	for _, rp := range plan.Repos {
		for _, c := range rp.Rewrite {
			files = append(files, FileRef{Repo: rp.Path, Rel: c.Rel, Kind: KindRewrite})
		}
		for _, c := range rp.Delete {
			files = append(files, FileRef{Repo: rp.Path, Rel: c.Rel, Kind: KindDelete})
		}
	}
	return RestoreOptions{Files: files}
}

func TestRestoreDirToFileReplacement(t *testing.T) {
	f := newFixture(t, Options{})
	repo := f.repos[0]

	writeFile(t, filepath.Join(repo, "foo/bar"), "dir-content\n")
	writeFile(t, filepath.Join(repo, "foo/nested/baz"), "nested-content\n")
	cp := f.create(TriggerManual)

	if err := os.RemoveAll(filepath.Join(repo, "foo")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(repo, "foo"), "now-a-file\n")

	plan, err := f.svc.PlanRestore(f.ws.ID, cp.ID, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := f.svc.Restore(f.ws.ID, cp.ID, "", nil, confirmAllFiles(plan))
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if len(res.Skipped) != 0 || len(res.Failed) != 0 {
		t.Fatalf("unexpected skipped=%+v failed=%+v", res.Skipped, res.Failed)
	}
	info, err := os.Lstat(filepath.Join(repo, "foo"))
	if err != nil || !info.IsDir() {
		t.Fatalf("foo should be restored as dir, got info=%v err=%v", info, err)
	}
	if got := readFile(t, filepath.Join(repo, "foo/bar")); got != "dir-content\n" {
		t.Fatalf("foo/bar = %q", got)
	}
	if got := readFile(t, filepath.Join(repo, "foo/nested/baz")); got != "nested-content\n" {
		t.Fatalf("foo/nested/baz = %q", got)
	}
}

func TestRestoreFileToDirReplacement(t *testing.T) {
	f := newFixture(t, Options{})
	repo := f.repos[0]

	writeFile(t, filepath.Join(repo, "foo"), "original-file\n")
	cp := f.create(TriggerManual)

	if err := os.Remove(filepath.Join(repo, "foo")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(repo, "foo/bar"), "child1\n")
	writeFile(t, filepath.Join(repo, "foo/sub/baz"), "child2\n")

	plan, err := f.svc.PlanRestore(f.ws.ID, cp.ID, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := f.svc.Restore(f.ws.ID, cp.ID, "", nil, confirmAllFiles(plan))
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if len(res.Skipped) != 0 || len(res.Failed) != 0 {
		t.Fatalf("unexpected skipped=%+v failed=%+v", res.Skipped, res.Failed)
	}
	info, err := os.Lstat(filepath.Join(repo, "foo"))
	if err != nil || !info.Mode().IsRegular() {
		t.Fatalf("foo should be restored as regular file, got info=%v err=%v", info, err)
	}
	if got := readFile(t, filepath.Join(repo, "foo")); got != "original-file\n" {
		t.Fatalf("foo = %q", got)
	}
}

func TestRestoreFileToDirPreservesUnrecordedFile(t *testing.T) {
	f := newFixture(t, Options{})
	repo := f.repos[0]

	writeFile(t, filepath.Join(repo, "foo"), "original-file\n")
	cp := f.create(TriggerManual)

	if err := os.Remove(filepath.Join(repo, "foo")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(repo, "foo/bar"), "recorded-child\n")
	// Secret-like filename is excluded from checkpoints (unrecorded).
	writeFile(t, filepath.Join(repo, "foo/.env"), "SECRET=keep\n")

	plan, err := f.svc.PlanRestore(f.ws.ID, cp.ID, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := f.svc.Restore(f.ws.ID, cp.ID, "", nil, confirmAllFiles(plan))
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if len(res.Failed) != 0 {
		t.Fatalf("unexpected failures: %+v", res.Failed)
	}
	// foo/.env must survive untouched, and foo must be skipped rather than clobbering foo/.env.
	if got := readFile(t, filepath.Join(repo, "foo/.env")); got != "SECRET=keep\n" {
		t.Fatalf("unrecorded secret file lost: %q", got)
	}
	if _, err := os.Stat(filepath.Join(repo, "foo/bar")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("recorded child foo/bar should have been deleted, err=%v", err)
	}
	var skippedFoo bool
	for _, s := range res.Skipped {
		if s.Rel == "foo" {
			skippedFoo = true
		}
	}
	if !skippedFoo {
		t.Fatalf("expected 'foo' to be skipped, got skipped=%+v", res.Skipped)
	}
}

func TestRestoreScopedPartialDoesNotCorruptBlockingFile(t *testing.T) {
	f := newFixture(t, Options{})
	repo := f.repos[0]

	writeFile(t, filepath.Join(repo, "foo/bar"), "dir-content\n")
	cp := f.create(TriggerManual)

	if err := os.RemoveAll(filepath.Join(repo, "foo")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(repo, "foo"), "keep-blocking-file\n")

	// Scoped restore targeting ONLY foo/bar leaves blocking file `foo` out of scope.
	plan, err := f.svc.PlanRestore(f.ws.ID, cp.ID, repo, []string{"foo/bar"})
	if err != nil {
		t.Fatal(err)
	}
	res, err := f.svc.Restore(f.ws.ID, cp.ID, repo, []string{"foo/bar"}, confirmAllFiles(plan))
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if got := readFile(t, filepath.Join(repo, "foo")); got != "keep-blocking-file\n" {
		t.Fatalf("blocking file foo corrupted: %q", got)
	}
	var skippedBar bool
	for _, s := range res.Skipped {
		if s.Rel == "foo/bar" {
			skippedBar = true
		}
	}
	if !skippedBar {
		t.Fatalf("expected foo/bar to be skipped when blocking ancestor foo is out of scope, got skipped=%+v failed=%+v", res.Skipped, res.Failed)
	}
}

func TestListAndGetDoNotBlockBehindWorkspaceOpLock(t *testing.T) {
	f := newFixture(t, Options{})
	cp := f.create(TriggerManual)

	// Hold the workspace opMu as Create/Restore would during a multi-second snapshot.
	unlock := f.svc.lock(f.ws.ID)
	defer unlock()

	done := make(chan error, 1)
	go func() {
		list, err := f.svc.List(f.ws.ID)
		if err != nil {
			done <- err
			return
		}
		if len(list) != 1 || list[0].ID != cp.ID {
			done <- errors.New("unexpected checkpoint list")
			return
		}
		got, err := f.svc.Get(f.ws.ID, cp.ID)
		if err != nil {
			done <- err
			return
		}
		if got.ID != cp.ID {
			done <- errors.New("unexpected checkpoint get")
			return
		}
		done <- nil
	}()

	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("List/Get blocked behind workspace opMu")
	}
}

func TestCreateNeverSpawnsGitCountObjects(t *testing.T) {
	f := newFixture(t, Options{})
	repo := f.repos[0]
	writeFile(t, filepath.Join(repo, "changed.txt"), "hello world\n")

	origPath := os.Getenv("PATH")
	gitBin, err := findInPath("git", origPath)
	if err != nil {
		t.Skip("git binary not found in PATH")
	}
	logFile := filepath.Join(t.TempDir(), "git-calls.log")
	shimDir := t.TempDir()
	shim := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> " + logFile + "\nexec " + gitBin + " \"$@\"\n"
	if err := os.WriteFile(filepath.Join(shimDir, "git"), []byte(shim), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", shimDir+string(os.PathListSeparator)+origPath)

	res1, err := f.svc.Create(f.ws.ID, TriggerAuto, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if res1.Unchanged {
		t.Fatal("first checkpoint unexpectedly unchanged")
	}
	var addedTotal int64
	for _, r := range res1.Checkpoint.Repos {
		addedTotal += r.AddedBytes
	}
	if addedTotal <= 0 {
		t.Fatalf("expected AddedBytes > 0 for new changed.txt, got %d", addedTotal)
	}

	res2, err := f.svc.Create(f.ws.ID, TriggerAuto, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if !res2.Unchanged {
		t.Fatal("second identical checkpoint should be unchanged")
	}

	calls, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(calls), "count-objects") {
		t.Fatalf("Create spawned git count-objects:\n%s", string(calls))
	}
}

func findInPath(bin, pathEnv string) (string, error) {
	for _, dir := range filepath.SplitList(pathEnv) {
		p := filepath.Join(dir, bin)
		if info, err := os.Stat(p); err == nil && !info.IsDir() && info.Mode()&0111 != 0 {
			return p, nil
		}
	}
	return "", os.ErrNotExist
}
