package worktreesetup

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func resultFor(results []copyResult, path string) copyResult {
	for _, r := range results {
		if r.Path == path {
			return r
		}
	}
	return copyResult{}
}

func TestCopyModesOrdinaryCloneAndShared(t *testing.T) {
	testEnv(t)
	repo := testRepo(t)
	for _, dir := range []string{"ordinary", "clone", "shared"} {
		writeFile(t, filepath.Join(repo, dir, "pkg", "file.txt"), dir+"\n")
	}
	wt := testWorktree(t, repo, "feat/copy-modes")
	oldClone := cloneRegularFile
	cloneRegularFile = func(root *os.Root, rel, realSrc string, mode os.FileMode) error {
		return copyRegularFile(root, rel, realSrc, mode)
	}
	t.Cleanup(func() { cloneRegularFile = oldClone })

	if _, err := SaveConfig(repo, Config{Copy: []string{"node_modules"}, CopyModes: map[string]CopyMode{
		"node_modules": CopyModeShared,
	}}); err == nil || !strings.Contains(err.Error(), "必须逐路径确认") {
		t.Fatalf("shared without confirmation: %v", err)
	}
	if _, err := SaveConfig(repo, Config{Copy: []string{"deps/*"}, CopyModes: map[string]CopyMode{
		"deps/*": CopyModeShared,
	}, SharedConfirmed: []string{"deps/*"}}); err == nil || !strings.Contains(err.Error(), "不能使用 glob") {
		t.Fatalf("shared glob: %v", err)
	}
	cfg := Config{
		Copy:            []string{"ordinary", "clone", "shared"},
		CopyModes:       map[string]CopyMode{"clone": CopyModeClone, "shared": CopyModeShared},
		SharedConfirmed: []string{"shared"},
	}
	if _, err := SaveConfig(repo, cfg); err != nil {
		t.Fatal(err)
	}
	loaded, _, err := LoadConfig(repo)
	if err != nil || loaded.copyMode("node_modules") != CopyModeCopy || loaded.copyMode("clone") != CopyModeClone || loaded.copyMode("shared") != CopyModeShared {
		t.Fatalf("saved modes: %+v, %v", loaded, err)
	}
	st, err := RunSync(repo, wt)
	if err != nil || st.State != StateSucceeded {
		t.Fatalf("run: %+v %v\n%s", st, err, st.LogTail)
	}
	for _, dir := range []string{"ordinary", "clone"} {
		path := filepath.Join(wt, dir, "pkg", "file.txt")
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() {
			t.Fatalf("%s is not an independent file: %v %+v", dir, err, info)
		}
		if got := readFile(t, path); got != dir+"\n" {
			t.Fatalf("%s content: %q", dir, got)
		}
	}
	sharedPath := filepath.Join(wt, "shared")
	info, err := os.Lstat(sharedPath)
	if err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("shared is not a symlink: %v %+v", err, info)
	}
	target, err := os.Readlink(sharedPath)
	if err != nil || filepath.Clean(target) != filepath.Join(repo, "shared") {
		t.Fatalf("shared target: %q, %v", target, err)
	}
	writeFile(t, filepath.Join(wt, "shared", "pkg", "from-worktree.txt"), "shared write\n")
	if got := readFile(t, filepath.Join(repo, "shared", "pkg", "from-worktree.txt")); got != "shared write\n" {
		t.Fatalf("write did not reach the shared main directory: %q", got)
	}
	for _, want := range []string{"ordinary/pkg/file.txt：copied", "clone/pkg/file.txt：cloned", "shared：shared", "多个工作树共享写入同一目录"} {
		if !strings.Contains(st.LogTail, want) {
			t.Fatalf("log lacks %q:\n%s", want, st.LogTail)
		}
	}
	// Clone and ordinary files stay independent of later main-checkout edits.
	writeFile(t, filepath.Join(repo, "clone", "pkg", "file.txt"), "main changed\n")
	if got := readFile(t, filepath.Join(wt, "clone", "pkg", "file.txt")); got != "clone\n" {
		t.Fatalf("clone followed the source content: %q", got)
	}
	// Retrying an existing shared path is idempotent, not a symlink refusal.
	results, err := copyWorktreeFiles(repo, wt, cfg)
	if err != nil || resultFor(results, "shared").Action != "exists" {
		t.Fatalf("shared retry: %+v, %v", results, err)
	}
}

func TestCloneFallsBackToOrdinaryCopyWithReason(t *testing.T) {
	testEnv(t)
	repo := testRepo(t)
	writeFile(t, filepath.Join(repo, "deps", "pkg", "file.txt"), "dependency\n")
	wt := testWorktree(t, repo, "feat/clone-fallback")
	oldClone := cloneRegularFile
	cloneRegularFile = func(_ *os.Root, _, _ string, _ os.FileMode) error {
		return fmt.Errorf("%w：%v", errCloneUnsupported, errors.New("FICLONE not supported"))
	}
	t.Cleanup(func() { cloneRegularFile = oldClone })
	if _, err := SaveConfig(repo, Config{Copy: []string{"deps"}, CopyModes: map[string]CopyMode{"deps": CopyModeClone}}); err != nil {
		t.Fatal(err)
	}
	st, err := RunSync(repo, wt)
	if err != nil || st.State != StateSucceeded {
		t.Fatalf("fallback run: %+v %v", st, err)
	}
	if got := readFile(t, filepath.Join(wt, "deps", "pkg", "file.txt")); got != "dependency\n" {
		t.Fatalf("fallback content: %q", got)
	}
	if !strings.Contains(st.LogTail, "FICLONE not supported") || !strings.Contains(st.LogTail, "已退回普通复制") {
		t.Fatalf("fallback reason is not logged:\n%s", st.LogTail)
	}
}

// TestCloneLeakDoesNotBlockTheFallback is bughunt6 #2 on the darwin path,
// simulated on any platform: Clonefileat creates the destination and then
// fails on a filesystem that does not support it. Without cleanup the plain
// copy's O_EXCL sees os.ErrExist and reports the still-missing file as
// "exists" (a success), so no retry ever writes it.
func TestCloneLeakDoesNotBlockTheFallback(t *testing.T) {
	testEnv(t)
	repo := testRepo(t)
	writeFile(t, filepath.Join(repo, "deps", "pkg", "file.txt"), "dependency\n")
	wt := testWorktree(t, repo, "feat/clone-leak")
	oldClone := cloneRegularFile
	cloneRegularFile = func(root *os.Root, rel, realSrc string, mode os.FileMode) error {
		// What darwin's platformCloneRegularFile leaves behind: the clone
		// target, 0 bytes, before the API refuses it.
		out, err := root.OpenFile(rel, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
		if err != nil {
			return err
		}
		out.Close()
		return fmt.Errorf("%w：%v", errCloneUnsupported, errors.New("clonefile: operation not supported"))
	}
	t.Cleanup(func() { cloneRegularFile = oldClone })
	if _, err := SaveConfig(repo, Config{Copy: []string{"deps"}, CopyModes: map[string]CopyMode{"deps": CopyModeClone}}); err != nil {
		t.Fatal(err)
	}
	st, err := RunSync(repo, wt)
	if err != nil || st.State != StateSucceeded {
		t.Fatalf("fallback run: %+v %v\n%s", st, err, st.LogTail)
	}
	results, err := copyWorktreeFiles(repo, wt, Config{Copy: []string{"deps"}, CopyModes: map[string]CopyMode{"deps": CopyModeClone}})
	if err != nil {
		t.Fatal(err)
	}
	if r := resultFor(results, filepath.Join("deps", "pkg", "file.txt")); r.Action != "exists" {
		t.Fatalf("second run overwrote: %+v", r)
	}
	if got := readFile(t, filepath.Join(wt, "deps", "pkg", "file.txt")); got != "dependency\n" {
		t.Fatalf("the first run reported success but wrote no content: %q\n%s", got, st.LogTail)
	}
	if !strings.Contains(st.LogTail, "已退回普通复制") {
		t.Fatalf("fallback is not logged:\n%s", st.LogTail)
	}
}

// TestCloneCleanupFailureFailsTheInitialization: when the destination the
// failed clone created cannot be removed, the plain copy cannot run. The
// initialization must fail rather than report the missing file as success.
func TestCloneCleanupFailureFailsTheInitialization(t *testing.T) {
	testEnv(t)
	repo := testRepo(t)
	writeFile(t, filepath.Join(repo, "deps", "pkg", "file.txt"), "dependency\n")
	wt := testWorktree(t, repo, "feat/clone-cleanup-fails")
	oldClone := cloneRegularFile
	cloneRegularFile = func(root *os.Root, rel, realSrc string, mode os.FileMode) error {
		// A non-empty directory at rel: root.Remove(rel) fails, so the
		// fallback could not create the file either.
		if err := root.Mkdir(rel, 0755); err != nil {
			return err
		}
		out, err := root.OpenFile(filepath.Join(rel, "keep"), os.O_CREATE|os.O_WRONLY, mode)
		if err != nil {
			return err
		}
		out.Close()
		return fmt.Errorf("%w：%v", errCloneUnsupported, errors.New("clonefile: operation not supported"))
	}
	t.Cleanup(func() { cloneRegularFile = oldClone })
	if _, err := SaveConfig(repo, Config{Copy: []string{"deps"}, CopyModes: map[string]CopyMode{"deps": CopyModeClone}}); err != nil {
		t.Fatal(err)
	}
	st, err := RunSync(repo, wt)
	if err == nil || st.State != StateFailed {
		t.Fatalf("a copy that never happened was reported as success: %+v %v", st, err)
	}
	if !strings.Contains(st.LogTail, "无法清理残留目标") {
		t.Fatalf("failure reason missing:\n%s", st.LogTail)
	}
}

func TestCloneModeUsesFilesystemOrFallsBack(t *testing.T) {
	testEnv(t)
	repo := testRepo(t)
	writeFile(t, filepath.Join(repo, "deps", "file.txt"), "dependency\n")
	wt := testWorktree(t, repo, "feat/clone-real")
	results, err := copyWorktreeFiles(repo, wt, Config{Copy: []string{"deps"}, CopyModes: map[string]CopyMode{"deps": CopyModeClone}})
	if err != nil {
		t.Fatal(err)
	}
	r := resultFor(results, filepath.Join("deps", "file.txt"))
	switch r.Action {
	case "cloned":
		if got := readFile(t, filepath.Join(wt, "deps", "file.txt")); got != "dependency\n" {
			t.Fatalf("reflink content: %q", got)
		}
	case "copied":
		if !strings.Contains(r.Detail, "已退回普通复制") || r.Detail == "已退回普通复制" {
			t.Fatalf("fallback lacks its cause: %+v", r)
		}
		t.Logf("filesystem does not support reflink; fallback verified: %s", r.Detail)
	default:
		t.Fatalf("clone result: %+v", r)
	}
}

func TestEveryCopyModeRefusesEscapingSourceSymlink(t *testing.T) {
	for _, mode := range []CopyMode{CopyModeCopy, CopyModeClone, CopyModeShared} {
		t.Run(string(mode), func(t *testing.T) {
			testEnv(t)
			repo := testRepo(t)
			outside := t.TempDir()
			writeFile(t, filepath.Join(outside, "secret.txt"), "outside\n")
			if err := os.Symlink(outside, filepath.Join(repo, "deps")); err != nil {
				t.Fatal(err)
			}
			wt := testWorktree(t, repo, "feat/source-link-"+string(mode))
			results, err := copyWorktreeFiles(repo, wt, Config{
				Copy: []string{"deps"}, CopyModes: map[string]CopyMode{"deps": mode}, SharedConfirmed: []string{"deps"},
			})
			if err == nil || !strings.Contains(err.Error(), "符号链接指向主 checkout 之外") {
				t.Fatalf("escaping source: %+v %v", results, err)
			}
			if _, statErr := os.Lstat(filepath.Join(wt, "deps")); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("destination created after source refusal: %v", statErr)
			}
			if got := readFile(t, filepath.Join(outside, "secret.txt")); got != "outside\n" {
				t.Fatalf("outside source changed: %q", got)
			}
		})
	}
}

func TestEveryCopyModeRefusesDestinationSymlink(t *testing.T) {
	for _, mode := range []CopyMode{CopyModeCopy, CopyModeClone, CopyModeShared} {
		t.Run(string(mode), func(t *testing.T) {
			testEnv(t)
			repo := testRepo(t)
			writeFile(t, filepath.Join(repo, "deps", "file.txt"), "dependency\n")
			wt := testWorktree(t, repo, "feat/dest-link-"+string(mode))
			outside := t.TempDir()
			if err := os.Symlink(outside, filepath.Join(wt, "deps")); err != nil {
				t.Fatal(err)
			}
			results, err := copyWorktreeFiles(repo, wt, Config{
				Copy: []string{"deps"}, CopyModes: map[string]CopyMode{"deps": mode}, SharedConfirmed: []string{"deps"},
			})
			if err == nil || !strings.Contains(err.Error(), "是符号链接") {
				t.Fatalf("destination symlink: %+v %v", results, err)
			}
			if entries, readErr := os.ReadDir(outside); readErr != nil || len(entries) != 0 {
				t.Fatalf("write escaped through destination link: %v %v", entries, readErr)
			}
		})
	}
}

func TestSharedDirectoryWithTrackedFilesIsNotLinked(t *testing.T) {
	testEnv(t)
	repo := testRepo(t)
	writeFile(t, filepath.Join(repo, "deps", "tracked.txt"), "tracked dependency\n")
	gitRun(t, repo, "add", "deps/tracked.txt")
	gitRun(t, repo, "commit", "-qm", "tracked dependency")
	writeFile(t, filepath.Join(repo, "deps", "local.txt"), "local\n")
	wt := testWorktree(t, repo, "feat/shared-tracked")
	results, err := copyWorktreeFiles(repo, wt, Config{
		Copy: []string{"deps"}, CopyModes: map[string]CopyMode{"deps": CopyModeShared}, SharedConfirmed: []string{"deps"},
	})
	if err != nil || resultFor(results, "deps").Action != "tracked" {
		t.Fatalf("tracked shared directory: %+v %v", results, err)
	}
	if got := readFile(t, filepath.Join(wt, "deps", "tracked.txt")); got != "tracked dependency\n" {
		t.Fatalf("branch-owned tracked file changed: %q", got)
	}
	if info, err := os.Lstat(filepath.Join(wt, "deps")); err != nil || info.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("tracked directory became a shared link: %+v %v", info, err)
	}
}

func TestSharedStatusAndDetachRejectRetargetedLink(t *testing.T) {
	testEnv(t)
	repo := testRepo(t)
	writeFile(t, filepath.Join(repo, ".gitignore"), "node_modules/\n")
	gitRun(t, repo, "add", ".gitignore")
	gitRun(t, repo, "commit", "-qm", "ignore dependencies")
	writeFile(t, filepath.Join(repo, "node_modules", "pkg", "index.js"), "main\n")
	wt := testWorktree(t, repo, "feat/shared-status")
	if _, err := SaveConfig(repo, Config{
		Copy: []string{"node_modules"}, CopyModes: map[string]CopyMode{"node_modules": CopyModeShared}, SharedConfirmed: []string{"node_modules"},
	}); err != nil {
		t.Fatal(err)
	}
	if st, err := RunSync(repo, wt); err != nil || st.State != StateSucceeded {
		t.Fatalf("setup: %+v %v", st, err)
	}
	st, err := ReadWorkTreeStatus(context.Background(), wt, 10, 10)
	if err != nil || st.Tracked+st.Untracked+st.Ignored != 0 || len(st.SharedPaths) != 1 || st.SharedPaths[0] != "node_modules" {
		t.Fatalf("shared status: %+v %v", st, err)
	}

	outside := t.TempDir()
	writeFile(t, filepath.Join(outside, "keep.txt"), "keep\n")
	if err := os.Remove(filepath.Join(wt, "node_modules")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(wt, "node_modules")); err != nil {
		t.Fatal(err)
	}
	st, err = ReadWorkTreeStatus(context.Background(), wt, 10, 10)
	if err != nil || len(st.SharedPaths) != 0 || st.Tracked+st.Untracked+st.Ignored == 0 {
		t.Fatalf("retargeted link was treated as shared: %+v %v", st, err)
	}
	if err := DetachSharedLinks(wt); err != nil {
		t.Fatal(err)
	}
	if target, err := os.Readlink(filepath.Join(wt, "node_modules")); err != nil || filepath.Clean(target) != filepath.Clean(outside) {
		t.Fatalf("unrecognised link was detached: %q %v", target, err)
	}
	if got := readFile(t, filepath.Join(outside, "keep.txt")); got != "keep\n" {
		t.Fatalf("outside target changed: %q", got)
	}

	if err := os.Remove(filepath.Join(wt, "node_modules")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(repo, "node_modules"), filepath.Join(wt, "node_modules")); err != nil {
		t.Fatal(err)
	}
	if err := DetachSharedLinks(wt); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(wt, "node_modules")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("verified link still exists: %v", err)
	}
	if got := readFile(t, filepath.Join(repo, "node_modules", "pkg", "index.js")); got != "main\n" {
		t.Fatalf("detach removed main content: %q", got)
	}
}
