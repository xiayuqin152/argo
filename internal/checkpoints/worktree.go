package checkpoints

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"loom/internal/gitx"
	"loom/internal/paths"
)

// WorktreeCommit records repo's working tree the way a checkpoint does
// (tracked changes plus untracked, not ignored files up to maxFileSize,
// through a private temporary index seeded from the real one) and returns
// it as a commit on HEAD (no parent on an unborn branch). Only git objects
// are written: no ref, and the user's index and work tree stay untouched.
// The commit is unreferenced, so git's prune (default two weeks after it
// became unreachable) may remove it. The review uses it for 「上次审阅之后」
// and an Agent's start (RV-01, RV-07). Commit metadata is fixed, so the same
// tree on the same HEAD gives the same commit id.
//
// override replaces paths with existing blobs (the content a file had when
// it was marked 已看); a path whose blob is missing keeps the working-tree
// content. The file mode of the recorded path is kept (100644 for a path the
// tree does not have).
// globalGCMu coordinates destructive `git gc --prune=now` / loose-object
// removal across both Service instances and standalone WorktreeCommit calls so
// unreferenced intermediate snapshot objects are never pruned mid-write.
// Lock order: globalGCMu -> Service.gcMu -> opMu -> stateMu.
var globalGCMu sync.RWMutex

var reviewCommitEnv = []string{
	"GIT_AUTHOR_NAME=Argo Review", "GIT_AUTHOR_EMAIL=argo-review@localhost", "GIT_AUTHOR_DATE=1970-01-01T00:00:00Z",
	"GIT_COMMITTER_NAME=Argo Review", "GIT_COMMITTER_EMAIL=argo-review@localhost", "GIT_COMMITTER_DATE=1970-01-01T00:00:00Z",
}

func (s *Service) commitReviewTree(ctx context.Context, repo, tree, head string) (string, error) {
	args := []string{"commit-tree", tree}
	if head != "" {
		args = append(args, "-p", head)
	}
	out, err := s.git(ctx, repo, reviewCommitEnv, []byte("argo review snapshot\n"), args...)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

func WorktreeCommit(ctx context.Context, repo string, maxFileSize int64, override map[string]string) (commit string, oversize []string, err error) {
	globalGCMu.RLock()
	defer globalGCMu.RUnlock()
	if maxFileSize <= 0 {
		maxFileSize = DefaultMaxFileSize
	}
	s := &Service{maxFileSize: maxFileSize, gitTimeout: time.Minute, now: time.Now}
	dir, err := s.dir()
	if err != nil {
		return "", nil, err
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", nil, err
	}
	snap, err := s.snapshotOpts(ctx, repo, snapshotOptions{allowBusy: true, copyIndex: true})
	if err != nil {
		return "", nil, err
	}
	tree := snap.Tree
	if len(override) > 0 {
		if tree, err = s.overrideTree(ctx, repo, tree, override); err != nil {
			return "", nil, err
		}
	}
	c, err := s.commitReviewTree(ctx, repo, tree, snap.Head)
	if err != nil {
		return "", nil, err
	}
	return c, snap.Oversize, nil
}

// WorktreeCommitPair snapshots repo's working tree once and commits both the
// unmodified working tree (baseCommit) and the override-applied review-point
// tree (overrideCommit). When override is empty, overrideCommit == baseCommit.
// If overrideTree or its commit fails after baseCommit succeeded, baseCommit is
// still returned alongside overrideErr.
func WorktreeCommitPair(ctx context.Context, repo string, maxFileSize int64, override map[string]string) (baseCommit, overrideCommit string, oversize []string, baseErr, overrideErr error) {
	globalGCMu.RLock()
	defer globalGCMu.RUnlock()
	if maxFileSize <= 0 {
		maxFileSize = DefaultMaxFileSize
	}
	s := &Service{maxFileSize: maxFileSize, gitTimeout: time.Minute, now: time.Now}
	dir, err := s.dir()
	if err != nil {
		return "", "", nil, err, nil
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", "", nil, err, nil
	}
	snap, err := s.snapshotOpts(ctx, repo, snapshotOptions{allowBusy: true, copyIndex: true})
	if err != nil {
		return "", "", nil, err, nil
	}
	baseCommit, err = s.commitReviewTree(ctx, repo, snap.Tree, snap.Head)
	if err != nil {
		return "", "", nil, err, nil
	}
	if len(override) == 0 {
		return baseCommit, baseCommit, snap.Oversize, nil, nil
	}
	overTree, oerr := s.overrideTree(ctx, repo, snap.Tree, override)
	if oerr != nil {
		return baseCommit, "", snap.Oversize, nil, oerr
	}
	if overTree == snap.Tree {
		return baseCommit, baseCommit, snap.Oversize, nil, nil
	}
	overrideCommit, oerr = s.commitReviewTree(ctx, repo, overTree, snap.Head)
	return baseCommit, overrideCommit, snap.Oversize, nil, oerr
}

// overrideTree is tree with the paths of override set to their blobs, built
// in a private temporary index.
func (s *Service) overrideTree(ctx context.Context, repo, tree string, override map[string]string) (string, error) {
	paths := make([]string, 0, len(override))
	for p := range override {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	candidates := make([]string, 0, len(paths))
	for _, p := range paths {
		blob := override[p]
		if blob == "" || strings.ContainsAny(blob, " \t\r\n\x00") {
			continue
		}
		candidates = append(candidates, p)
	}
	if len(candidates) == 0 {
		return tree, nil
	}
	var batchIn bytes.Buffer
	for _, p := range candidates {
		batchIn.WriteString(override[p])
		batchIn.WriteString("^{blob}\n")
	}
	batchOut, err := s.git(ctx, repo, nil, batchIn.Bytes(), "cat-file", "--batch-check=%(objecttype)")
	if err != nil {
		return "", err
	}
	lines := strings.Split(strings.TrimSuffix(string(batchOut), "\n"), "\n")
	validPaths := make([]string, 0, len(candidates))
	for i, p := range candidates {
		if i < len(lines) && strings.TrimSpace(lines[i]) == "blob" {
			validPaths = append(validPaths, p)
		}
	}
	if len(validPaths) == 0 {
		return tree, nil
	}

	const (
		maxBatchPaths = 500
		maxBatchBytes = 64 << 10
	)
	modes := make(map[string]string)
	parseLsTree := func(out []byte) {
		for _, rec := range splitZ(out) {
			meta, p, ok := strings.Cut(rec, "\t")
			if !ok {
				continue
			}
			if f := strings.Fields(meta); len(f) > 0 && (f[0] == "100755" || f[0] == "120000") {
				modes[p] = f[0]
			}
		}
	}
	for start := 0; start < len(validPaths); {
		end := start
		argBytes := 0
		for end < len(validPaths) && end-start < maxBatchPaths {
			specLen := len(":(literal)") + len(validPaths[end]) + 1
			if end > start && argBytes+specLen > maxBatchBytes {
				break
			}
			argBytes += specLen
			end++
		}
		chunk := validPaths[start:end]
		start = end

		args := make([]string, 0, 5+len(chunk))
		args = append(args, "ls-tree", "-z", "--full-tree", tree, "--")
		for _, p := range chunk {
			args = append(args, ":(literal)"+p)
		}
		if out, err := s.git(ctx, repo, nil, nil, args...); err == nil {
			parseLsTree(out)
		} else {
			for _, p := range chunk {
				if out, err := s.git(ctx, repo, nil, nil, "ls-tree", "-z", "--full-tree", tree, "--", ":(literal)"+p); err == nil {
					parseLsTree(out)
				}
			}
		}
	}

	var info bytes.Buffer
	for _, p := range validPaths {
		mode := modes[p]
		if mode == "" {
			mode = "100644"
		}
		fmt.Fprintf(&info, "%s %s\t%s\x00", mode, override[p], p)
	}
	if info.Len() == 0 {
		return tree, nil
	}
	idx, err := s.tempIndex()
	if err != nil {
		return "", err
	}
	defer os.Remove(idx)
	defer os.Remove(idx + ".lock")
	env := []string{"GIT_INDEX_FILE=" + idx}
	if _, err := s.git(ctx, repo, env, nil, "-c", "core.splitIndex=false", "read-tree", tree); err != nil {
		return "", err
	}
	if _, err := s.git(ctx, repo, env, info.Bytes(), "-c", "core.splitIndex=false", "update-index", "-z", "--index-info"); err != nil {
		return "", err
	}
	return s.gitTextEnv(ctx, repo, env, "-c", "core.splitIndex=false", "write-tree")
}

// CopyIndex returns a private copy of the worktree's index for Git commands
// that can refresh it. The path stays absent on an unborn, unstaged branch.
// Call done to remove the copy and any lock left by a cancelled command.
func CopyIndex(repo string) (index string, done func(), err error) {
	gitDir, _, ok := gitx.Dirs(repo)
	if !ok {
		return "", nil, gitx.ErrNotWorkTree
	}
	idx, err := new(Service).tempIndex()
	if err != nil {
		return "", nil, err
	}
	done = func() { os.Remove(idx); os.Remove(idx + ".lock") }
	// git replaces the index by renaming index.lock over it, so the file
	// read here is always a complete one, even while a writer holds the lock.
	// The copy keeps the index's time (keepIndexTime).
	if err := copyIndexFile(filepath.Join(gitDir, "index"), idx, true); err != nil {
		done()
		return "", nil, err
	}
	return idx, done, nil
}

func copyIndexFile(from, to string, allowMissing bool) error {
	src, err := paths.OpenRegular(from, os.O_RDONLY, 0)
	if allowMissing && errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer src.Close()
	dst, err := os.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	_, err = io.Copy(dst, src)
	if err = errors.Join(err, dst.Close()); err != nil {
		os.Remove(to)
		return err
	}
	if err := keepIndexTime(src, to); err != nil {
		os.Remove(to)
		return err
	}
	return nil
}

// IndexReadEnv keeps incidental writes by Git out of a preview's repository.
// Sparse expansion (even ls-files or check-attr) can write trees, and add -N
// writes the empty blob. A split index also refreshes its shared file's mtime.
func IndexReadEnv(ctx context.Context, repo string, intentToAdd bool) ([]string, func(), error) {
	gitDir, common, ok := gitx.Dirs(repo)
	if !ok {
		return nil, nil, gitx.ErrNotWorkTree
	}
	files, err := os.ReadDir(gitDir)
	if err != nil {
		return nil, nil, err
	}
	split := slices.ContainsFunc(files, func(e os.DirEntry) bool { return strings.HasPrefix(e.Name(), "sharedindex.") })
	if !intentToAdd && !split {
		if _, err := os.Stat(filepath.Join(gitDir, "info", "sparse-checkout")); errors.Is(err, os.ErrNotExist) {
			return nil, func() {}, nil
		} else if err != nil {
			return nil, nil, err
		}
	}
	dir, err := os.MkdirTemp("", "loom-review-objects-")
	if err != nil {
		return nil, nil, err
	}
	done := func() { os.RemoveAll(dir) }
	alt := strconv.Quote(filepath.Join(common, "objects"))
	if inherited := os.Getenv("GIT_ALTERNATE_OBJECT_DIRECTORIES"); inherited != "" {
		alt += string(os.PathListSeparator) + inherited
	}
	env := []string{"GIT_OBJECT_DIRECTORY=" + dir, "GIT_ALTERNATE_OBJECT_DIRECTORIES=" + alt}
	if split {
		env, err = splitIndexEnv(ctx, repo, gitDir, common, dir, env)
		if err != nil {
			done()
			return nil, nil, err
		}
	}
	return env, done, nil
}

// Git freshens sharedindex.* in GIT_DIR even with optional locks off. Use
// a private gitdir for that lookup. Git reads the base from beside the
// original index when absent here, so it can tell us which one to copy.
func splitIndexEnv(ctx context.Context, repo, gitDir, common, dir string, env []string) ([]string, error) {
	head, err := gitx.ReadGitFileWithError(filepath.Join(gitDir, "HEAD"))
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(dir, "HEAD"), head, 0600); err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(dir, "commondir"), []byte(common+"\n"), 0600); err != nil {
		return nil, err
	}
	if err := os.Symlink(filepath.Join(gitDir, "config.worktree"), filepath.Join(dir, "config.worktree")); err != nil {
		return nil, err
	}
	private := append(env, "GIT_DIR="+dir, "GIT_WORK_TREE="+repo, "GIT_INDEX_FILE="+filepath.Join(gitDir, "index"))
	// core.splitIndex=false hides a still-referenced base. Force the probe
	// to report it, or a zero ID for an index that is no longer split.
	args := gitx.WithoutHooks("-c", "index.sparse=false", "-c", "core.splitIndex=true", "rev-parse", "--shared-index-path")
	out, err := gitx.RunEnv(ctx, repo, private, nil, args...)
	if err != nil || len(out) == 0 {
		return env, err
	}
	name := filepath.Base(strings.TrimSuffix(string(out), "\n"))
	if oid, ok := strings.CutPrefix(name, "sharedindex."); ok && strings.Trim(oid, "0") == "" {
		return env, nil
	}
	return private, copyIndexFile(filepath.Join(gitDir, name), filepath.Join(dir, name), false)
}

// WorktreeIndex adds intent-to-add entries for the untracked files included
// by WorktreeCommit to a private copy of the user's index. With GIT_INDEX_FILE
// set to this copy (and -c index.sparse=false so Git does not re-collapse
// out-of-cone intent-to-add entries on sparse-index repos), `git diff
// <snapshot>` lines up untracked files on both sides without recording
// anything in the repository (BG1-12). Call done to remove the index.
func WorktreeIndex(ctx context.Context, repo string, maxFileSize int64) (index string, done func(), err error) {
	env, discard, err := IndexReadEnv(ctx, repo, true)
	if err != nil {
		return "", nil, err
	}
	defer discard()
	idx, done, err := CopyIndex(repo)
	if err != nil {
		return "", nil, err
	}
	env = append(env, "GIT_INDEX_FILE="+idx)
	if maxFileSize <= 0 {
		maxFileSize = DefaultMaxFileSize
	}
	s := &Service{maxFileSize: maxFileSize, gitTimeout: time.Minute, now: time.Now}
	var picked snapshot
	if _, err := s.pickUntracked(ctx, repo, env, &picked); err != nil {
		done()
		return "", nil, err
	}
	if len(picked.Untracked) > 0 {
		// Git 2.39 `add -N` does not expand collapsed sparse-directory entries
		// before inserting an out-of-cone intent-to-add path, which corrupts a
		// sparse-index copy. Expand the private index first when sparse rules
		// are present; real .git/index and objects stay untouched via env.
		if gitDir, _, ok := gitx.Dirs(repo); ok {
			if _, serr := os.Stat(filepath.Join(gitDir, "info", "sparse-checkout")); serr == nil {
				if _, ierr := os.Stat(idx); ierr == nil {
					expand := gitx.WithoutHooks("-c", "core.splitIndex=false", "-c", "index.sparse=false", "update-index", "--index-info")
					if _, err := s.git(ctx, repo, env, []byte{}, expand...); err != nil {
						done()
						return "", nil, err
					}
				}
			}
		}
		var spec bytes.Buffer
		for _, rel := range picked.Untracked {
			spec.WriteString(rel + "\x00")
		}
		// The private index also needs untracked files outside the cone. Keep
		// index.sparse=false so Git 2.39 does not re-collapse the expanded
		// private index around out-of-cone CE_INTENT_TO_ADD entries (which
		// segfaults when an out-of-cone directory has only untracked files).
		args := gitx.WithoutHooks("--literal-pathspecs", "-c", "core.splitIndex=false", "-c", "index.sparse=false",
			"add", "--sparse", "-N", "--pathspec-from-file=-", "--pathspec-file-nul")
		if _, err := s.git(ctx, repo, env, spec.Bytes(), args...); err != nil {
			done()
			return "", nil, err
		}
	}
	return idx, done, nil
}
