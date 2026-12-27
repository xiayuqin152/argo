package checkpoints

import (
	"context"
	"encoding/base64"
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

func (f *fixture) requireOK(err error) {
	f.t.Helper()
	if err != nil {
		f.t.Fatal(err)
	}
}

func TestRestoreRejectsReplacedRootWithOriginalGitfile(t *testing.T) {
	f := newFixture(t, Options{})
	ws, _, trees := worktreeFixture(t, f, "task")
	f.ws = ws
	cp := f.create(TriggerManual)
	wt := trees[0]
	f.requireOK(os.Rename(wt, wt+".old"))
	f.requireOK(os.Mkdir(wt, 0700))
	f.requireOK(os.Rename(filepath.Join(wt+".old", ".git"), filepath.Join(wt, ".git")))
	writeFile(t, filepath.Join(wt, "extra"), "keep")
	if _, err := f.svc.PlanRestore(ws.ID, cp.ID, "", nil); !errors.Is(err, ErrUnsafe) {
		t.Fatalf("planned a restore into a replaced root: %v", err)
	}
}

func TestRestorePinsLegacyCheckoutDuringUndoSnapshot(t *testing.T) {
	f := newFixture(t, Options{})
	ws, _, trees := worktreeFixture(t, f, "task")
	f.ws = ws
	cp := f.create(TriggerManual)
	state, err := f.svc.readState(ws.ID)
	f.requireOK(err)
	state.Checkpoints[0].Repos[0].CheckoutID = ""
	f.requireOK(f.svc.writeState(ws.ID, state))
	wt := trees[0]
	file := filepath.Join(wt, "m.txt")
	writeFile(t, file, "keep")
	marker := filepath.Join(gitRun(t, wt, "rev-parse", "--absolute-git-dir"), "commondir")
	afterStagedCheck = func() {
		f.requireOK(os.Rename(marker, marker+".old"))
		writeFile(t, marker, readFile(t, marker+".old"))
	}
	t.Cleanup(func() { afterStagedCheck = func() {} })
	if _, err := f.restoreConfirmed(ws.ID, cp.ID, "", nil, RestoreOptions{}); !errors.Is(err, ErrUnsafe) || readFile(t, file) != "keep" {
		t.Fatalf("legacy restore missed checkout change: %v", err)
	}
	if got := checkpointRefs(t, wt); got != refName(ws.ID, cp.ID) {
		t.Fatalf("created an undo ref in the replacement checkout: %q", got)
	}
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

func TestGCLockOrderingAcrossRestorePlanCompareAndDiffReads(t *testing.T) {
	origPath := os.Getenv("PATH")
	gitBin, err := findInPath("git", origPath)
	if err != nil {
		t.Skip("git binary not found in PATH")
	}

	// Minimal valid 1x1 PNG so ImageFileBytesContext("before") passes imageMime.
	pngBytes, err := base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII=")
	if err != nil {
		t.Fatal(err)
	}

	f := newFixture(t, Options{})
	repo := realPath(t, f.repos[0])
	writeFile(t, filepath.Join(repo, "file.txt"), "v1\n")
	if err := os.WriteFile(filepath.Join(repo, "pic.png"), pngBytes, 0644); err != nil {
		t.Fatal(err)
	}
	cp1 := f.create(TriggerManual)
	writeFile(t, filepath.Join(repo, "file.txt"), "v2\n")
	cp2 := f.create(TriggerManual)
	writeFile(t, filepath.Join(repo, "file.txt"), "v3\n")

	// Pre-compute a confirmed restore plan for cp1 before installing the pause shim.
	restorePlan, err := f.svc.PlanRestore(f.ws.ID, cp1.ID, "", nil)
	if err != nil {
		t.Fatal(err)
	}

	gateDir := t.TempDir()
	shimDir := t.TempDir()
	// Pause ONLY the first git invocation after gateDir/arm is created.
	shim := "#!/bin/sh\n" +
		"if [ -f " + gateDir + "/arm ] && mkdir " + gateDir + "/hit 2>/dev/null; then\n" +
		"  : > " + gateDir + "/entered\n" +
		"  while [ ! -f " + gateDir + "/release ]; do sleep 0.01; done\n" +
		"fi\n" +
		"exec " + gitBin + " \"$@\"\n"
	if err := os.WriteFile(filepath.Join(shimDir, "git"), []byte(shim), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", shimDir+string(os.PathListSeparator)+origPath)

	armGate := func() {
		_ = os.RemoveAll(filepath.Join(gateDir, "hit"))
		_ = os.Remove(filepath.Join(gateDir, "entered"))
		_ = os.Remove(filepath.Join(gateDir, "release"))
		writeFile(t, filepath.Join(gateDir, "arm"), "1")
	}
	waitEntered := func(t *testing.T) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(filepath.Join(gateDir, "entered")); err == nil {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal("timed out waiting for operation to enter git I/O")
	}
	releaseGate := func() {
		_ = os.Remove(filepath.Join(gateDir, "arm"))
		writeFile(t, filepath.Join(gateDir, "release"), "1")
	}

	cases := []struct {
		name           string
		opMuMustBeFree bool
		gcOp           string // "gc" or "remove"
		run            func() error
	}{
		{
			name: "PlanRestoreContext_blocks_GCPrune",
			gcOp: "gc",
			run: func() error {
				_, err := f.svc.PlanRestoreContext(context.Background(), f.ws.ID, cp1.ID, "", nil)
				return err
			},
		},
		{
			name: "Restore_blocks_RemovePath",
			gcOp: "remove",
			run: func() error {
				_, err := f.svc.Restore(f.ws.ID, cp1.ID, "", nil, confirmAllFiles(restorePlan))
				return err
			},
		},
		{
			name: "CompareCheckpoint_blocks_GCPrune",
			gcOp: "gc",
			run: func() error {
				_, err := f.svc.CompareCheckpoint(f.ws.ID, cp1.ID, repo)
				return err
			},
		},
		{
			name:           "DiffFileContext_blocks_RemovePath_and_releases_opMu",
			opMuMustBeFree: true,
			gcOp:           "remove",
			run: func() error {
				_, err := f.svc.DiffFileContext(context.Background(), f.ws.ID, cp1.ID, repo, "file.txt")
				return err
			},
		},
		{
			name:           "ImageFileBytesContext_before_blocks_GCPrune_and_releases_opMu",
			opMuMustBeFree: true,
			gcOp:           "gc",
			run: func() error {
				_, err := f.svc.ImageFileBytesContext(context.Background(), f.ws.ID, cp1.ID, repo, "pic.png", "before")
				return err
			},
		},
		{
			name:           "CompareSnapshots_blocks_RemovePath_and_releases_opMu",
			opMuMustBeFree: true,
			gcOp:           "remove",
			run: func() error {
				_, err := f.svc.CompareSnapshots(context.Background(), f.ws.ID, cp1.ID, cp2.ID)
				return err
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			armGate()
			opDone := make(chan error, 1)
			go func() { opDone <- tc.run() }()
			waitEntered(t)

			// While the operation is paused in git I/O, both globalGCMu and s.gcMu
			// must be read-locked so neither can be write-locked.
			if globalGCMu.TryLock() {
				globalGCMu.Unlock()
				releaseGate()
				t.Fatal("globalGCMu was NOT read-locked during git I/O")
			}
			if f.svc.gcMu.TryLock() {
				f.svc.gcMu.Unlock()
				releaseGate()
				t.Fatal("Service.gcMu was NOT read-locked during git I/O")
			}

			// Verify opMu is released before git I/O for lock-free read paths.
			if tc.opMuMustBeFree {
				lockDone := make(chan struct{})
				go func() {
					unlock := f.svc.lock(f.ws.ID)
					unlock()
					close(lockDone)
				}()
				select {
				case <-lockDone:
				case <-time.After(2 * time.Second):
					releaseGate()
					t.Fatal("opMu remained held during git I/O")
				}
			}

			// Launch concurrent GCPrune or RemovePath and confirm it blocks behind
			// the in-flight operation rather than racing git objects.
			gcDone := make(chan error, 1)
			go func() {
				if tc.gcOp == "gc" {
					gcDone <- f.svc.GCPrune(repo)
				} else {
					_, err := f.svc.RemovePath(repo, "nonexistent-sentinel.txt")
					gcDone <- err
				}
			}()
			select {
			case err := <-gcDone:
				releaseGate()
				t.Fatalf("concurrent %s completed while operation held GC read lock (err=%v)", tc.gcOp, err)
			case <-time.After(80 * time.Millisecond):
			}

			releaseGate()
			select {
			case err := <-opDone:
				if err != nil {
					t.Fatalf("operation error: %v", err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("operation deadlocked")
			}
			select {
			case err := <-gcDone:
				if err != nil {
					t.Fatalf("concurrent %s error: %v", tc.gcOp, err)
				}
			case <-time.After(10 * time.Second):
				t.Fatalf("concurrent %s deadlocked", tc.gcOp)
			}
		})
	}
}

func (f *fixture) afterRefCommit(r Repo, script string) {
	f.t.Helper()
	hook := filepath.Join(r.CommonDir, "hooks", "reference-transaction")
	writeFile(f.t, hook, "#!/bin/sh\nset -e\nif test \"$1\" = committed; then\n"+script+"\nfi\n")
	f.requireOK(os.Chmod(hook, 0700))
}

func TestRestoreRejectsPlainFolderInParent(t *testing.T) {
	f := newFixture(t, Options{})
	parent := f.repos[0]
	wt := filepath.Join(parent, "task")
	gitRun(t, parent, "worktree", "add", "-q", "--detach", wt)
	_, ws, err := f.store.CreateProject("task", wt)
	f.requireOK(err)
	f.ws = ws
	cp := f.create(TriggerManual)
	gitRun(t, parent, "worktree", "remove", wt)
	file := filepath.Join(wt, "new")
	writeFile(t, file, "replacement")
	oid := gitRun(t, parent, "hash-object", file)
	if _, err := f.svc.PlanRestore(ws.ID, cp.ID, "", nil); err == nil {
		t.Error("planned against the parent repository")
	}
	if _, err := gitTry(t, parent, "cat-file", "-e", oid); err == nil {
		t.Fatal("preview added a replacement folder's contents to its parent repository")
	}
}

func TestRestorePreservesReplacedDirectory(t *testing.T) {
	f := newFixture(t, Options{})
	cp := f.create(TriggerManual)
	r := cp.Repos[0]
	src := filepath.Join(f.base, "source")
	writeFile(t, filepath.Join(src, "extra"), "original")
	writeFile(t, filepath.Join(r.Path, "generated", "extra"), "discard")
	writeFile(t, filepath.Join(r.Path, "sub", "b.txt"), "old edit")
	t.Setenv("CHECKOUT", r.Path)
	t.Setenv("SOURCE", src)
	f.afterRefCommit(r, `mv "$CHECKOUT/generated" "$CHECKOUT/old"
ln -s "$SOURCE" "$CHECKOUT/generated"
mv "$CHECKOUT/sub" "$CHECKOUT/previous"
mkdir "$CHECKOUT/sub"
echo keep > "$CHECKOUT/sub/b.txt"`)
	if _, err := f.restoreConfirmed(f.ws.ID, cp.ID, r.Path, nil, RestoreOptions{}); !errors.Is(err, ErrUnsafe) {
		t.Fatalf("replacement during snapshot: %v", err)
	}
	if got := readFile(t, filepath.Join(src, "extra")); got != "original" {
		t.Fatalf("removed a shared source: %q", got)
	}
	if got := readFile(t, filepath.Join(r.Path, "sub", "b.txt")); got != "keep\n" {
		t.Fatalf("overwrote a new edit: %q", got)
	}
}

func TestRestoreNeedsCurrentCheckpointRefs(t *testing.T) {
	f := newFixture(t, Options{})
	cp := f.create(TriggerManual)
	r := cp.Repos[0]
	ref := repoRef(f.ws.ID, cp.ID, r)
	gitRun(t, r.Path, "update-ref", "-d", ref, r.Commit)
	if next := f.create(TriggerManual); next.ID == cp.ID {
		t.Fatal("reused a missing checkpoint ref for an identical tree")
	}
	gitRun(t, r.Path, "update-ref", ref, r.Commit, "")
	extra := filepath.Join(r.Path, "extra")
	writeFile(t, extra, "keep")
	afterStagedCheck = func() { gitRun(t, r.Path, "update-ref", ref, r.Head, r.Commit) }
	t.Cleanup(func() { afterStagedCheck = func() {} })
	if _, err := f.restoreConfirmed(f.ws.ID, cp.ID, r.Path, nil, RestoreOptions{}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("changed target ref: %v", err)
	}
	if got := readFile(t, extra); got != "keep" {
		t.Fatalf("deleted after ref drift: %q", got)
	}
}

func TestDiffFileAndImageFileBytesFileDirReplacements(t *testing.T) {
	pngBytes, err := base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII=")
	if err != nil {
		t.Fatal(err)
	}

	f := newFixture(t, Options{})
	repo := realPath(t, f.repos[0])

	// Checkpoint state:
	// - foo/ is a directory containing foo/a.txt and foo/pic.png (will become a file)
	// - bar is a regular file (will become a directory)
	// - dir2img.png/ is a directory (will become a PNG file)
	// - img2dir.png is a PNG file (will become a directory)
	// - plaindir/ remains a directory in both checkpoint and working tree
	writeFile(t, filepath.Join(repo, "foo/a.txt"), "dir-file-a\n")
	if err := os.WriteFile(filepath.Join(repo, "foo/pic.png"), pngBytes, 0644); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(repo, "bar"), "original-bar\n")
	writeFile(t, filepath.Join(repo, "dir2img.png/child.txt"), "in-dir\n")
	if err := os.WriteFile(filepath.Join(repo, "img2dir.png"), pngBytes, 0644); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(repo, "plaindir/keep.txt"), "keep\n")

	cp := f.create(TriggerManual)

	// Working-tree replacements.
	f.requireOK(os.RemoveAll(filepath.Join(repo, "foo")))
	writeFile(t, filepath.Join(repo, "foo"), "now-a-file\n")

	f.requireOK(os.Remove(filepath.Join(repo, "bar")))
	writeFile(t, filepath.Join(repo, "bar/nested.txt"), "child-under-bar\n")

	f.requireOK(os.RemoveAll(filepath.Join(repo, "dir2img.png")))
	if err := os.WriteFile(filepath.Join(repo, "dir2img.png"), pngBytes, 0644); err != nil {
		t.Fatal(err)
	}

	f.requireOK(os.Remove(filepath.Join(repo, "img2dir.png")))
	writeFile(t, filepath.Join(repo, "img2dir.png/nested.txt"), "now-a-dir\n")

	ctx := context.Background()

	// Dir-to-file: foo (tree in checkpoint, regular file now) -> addition diff.
	d, err := f.svc.DiffFileContext(ctx, f.ws.ID, cp.ID, repo, "foo")
	if err != nil {
		t.Fatalf("DiffFileContext(foo): %v", err)
	}
	if d.Before || !d.After || !strings.Contains(d.Diff, "+now-a-file") {
		t.Fatalf("DiffFileContext(foo) = %+v", d)
	}

	// Dir-to-file child: foo/a.txt (blob in checkpoint, ENOTDIR now) -> deletion diff.
	d, err = f.svc.DiffFileContext(ctx, f.ws.ID, cp.ID, repo, "foo/a.txt")
	if err != nil {
		t.Fatalf("DiffFileContext(foo/a.txt): %v", err)
	}
	if !d.Before || d.After || !strings.Contains(d.Diff, "-dir-file-a") {
		t.Fatalf("DiffFileContext(foo/a.txt) = %+v", d)
	}

	// Dir-to-file image child: foo/pic.png (PNG blob in checkpoint, ENOTDIR now) -> deleted-image diff.
	d, err = f.svc.DiffFileContext(ctx, f.ws.ID, cp.ID, repo, "foo/pic.png")
	if err != nil {
		t.Fatalf("DiffFileContext(foo/pic.png): %v", err)
	}
	if !d.Before || d.After || d.Image != "image/png" {
		t.Fatalf("DiffFileContext(foo/pic.png) = %+v", d)
	}

	// File-to-dir: bar (blob in checkpoint, directory now) -> deletion diff.
	d, err = f.svc.DiffFileContext(ctx, f.ws.ID, cp.ID, repo, "bar")
	if err != nil {
		t.Fatalf("DiffFileContext(bar): %v", err)
	}
	if !d.Before || d.After || !strings.Contains(d.Diff, "-original-bar") {
		t.Fatalf("DiffFileContext(bar) = %+v", d)
	}

	// File-to-dir child: bar/nested.txt -> addition diff.
	d, err = f.svc.DiffFileContext(ctx, f.ws.ID, cp.ID, repo, "bar/nested.txt")
	if err != nil {
		t.Fatalf("DiffFileContext(bar/nested.txt): %v", err)
	}
	if d.Before || !d.After || !strings.Contains(d.Diff, "+child-under-bar") {
		t.Fatalf("DiffFileContext(bar/nested.txt) = %+v", d)
	}

	// Image dir-to-file: dir2img.png (tree in checkpoint, PNG now) -> added-image diff.
	d, err = f.svc.DiffFileContext(ctx, f.ws.ID, cp.ID, repo, "dir2img.png")
	if err != nil {
		t.Fatalf("DiffFileContext(dir2img.png): %v", err)
	}
	if d.Before || !d.After || d.Image != "image/png" {
		t.Fatalf("DiffFileContext(dir2img.png) = %+v", d)
	}

	// Image file-to-dir: img2dir.png (PNG in checkpoint, directory now) -> deleted-image diff.
	d, err = f.svc.DiffFileContext(ctx, f.ws.ID, cp.ID, repo, "img2dir.png")
	if err != nil {
		t.Fatalf("DiffFileContext(img2dir.png): %v", err)
	}
	if !d.Before || d.After || d.Image != "image/png" {
		t.Fatalf("DiffFileContext(img2dir.png) = %+v", d)
	}

	// Directory that was never a file still returns ErrInvalid.
	if _, err := f.svc.DiffFileContext(ctx, f.ws.ID, cp.ID, repo, "plaindir"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("DiffFileContext(plaindir) = %v, want ErrInvalid", err)
	}

	// ImageFileBytesContext: tree on before -> ErrNotFound; valid PNG on after -> ok.
	if _, err := f.svc.ImageFileBytesContext(ctx, f.ws.ID, cp.ID, repo, "dir2img.png", "before"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ImageFileBytesContext(dir2img.png, before) = %v, want ErrNotFound", err)
	}
	img, err := f.svc.ImageFileBytesContext(ctx, f.ws.ID, cp.ID, repo, "dir2img.png", "after")
	if err != nil || img.Mime != "image/png" {
		t.Fatalf("ImageFileBytesContext(dir2img.png, after) = %+v, %v", img, err)
	}

	// ImageFileBytesContext: ENOTDIR on after -> ErrNotFound; valid PNG on before -> ok.
	img, err = f.svc.ImageFileBytesContext(ctx, f.ws.ID, cp.ID, repo, "foo/pic.png", "before")
	if err != nil || img.Mime != "image/png" {
		t.Fatalf("ImageFileBytesContext(foo/pic.png, before) = %+v, %v", img, err)
	}
	if _, err := f.svc.ImageFileBytesContext(ctx, f.ws.ID, cp.ID, repo, "foo/pic.png", "after"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ImageFileBytesContext(foo/pic.png, after) = %v, want ErrNotFound", err)
	}

	// ImageFileBytesContext: image replaced by directory -> before ok, after ErrInvalid.
	img, err = f.svc.ImageFileBytesContext(ctx, f.ws.ID, cp.ID, repo, "img2dir.png", "before")
	if err != nil || img.Mime != "image/png" {
		t.Fatalf("ImageFileBytesContext(img2dir.png, before) = %+v, %v", img, err)
	}
	if _, err := f.svc.ImageFileBytesContext(ctx, f.ws.ID, cp.ID, repo, "img2dir.png", "after"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("ImageFileBytesContext(img2dir.png, after) = %v, want ErrInvalid", err)
	}

	// checkpointBlobSize rejects tree and commit (gitlink) objects.
	head := gitRun(t, repo, "rev-parse", "HEAD")
	gitRun(t, repo, "update-index", "--add", "--cacheinfo", "160000,"+head+",submod")
	tree := gitRun(t, repo, "write-tree")
	gitlinkCommit := gitRun(t, repo, "commit-tree", tree, "-m", "with gitlink")
	if size, ok, err := f.svc.checkpointBlobSize(ctx, repo, gitlinkCommit, "submod"); err != nil || ok || size != 0 {
		t.Fatalf("checkpointBlobSize(gitlink) = (%d, %v, %v), want (0, false, nil)", size, ok, err)
	}
}
