package checkpoints

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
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
	if _, err := s.git(ctx, repo, env, nil, "read-tree", tree); err != nil {
		return "", err
	}
	if _, err := s.git(ctx, repo, env, info.Bytes(), "update-index", "-z", "--index-info"); err != nil {
		return "", err
	}
	return s.gitTextEnv(ctx, repo, env, "write-tree")
}

// WorktreeIndex prepares a private index that sees the working tree the way
// WorktreeCommit records it, without writing git objects: a copy of the
// user's index plus intent-to-add entries for the untracked files a snapshot
// holds (git writes the empty blob for those once, nothing else). Run with
// GIT_INDEX_FILE=index, `git diff <snapshot>` compares a snapshot with the
// working tree: untracked files on both sides line up, and nothing is
// recorded per comparison (BG1-12). done removes the index.
func WorktreeIndex(ctx context.Context, repo string, maxFileSize int64) (index string, done func(), err error) {
	if maxFileSize <= 0 {
		maxFileSize = DefaultMaxFileSize
	}
	s := &Service{maxFileSize: maxFileSize, gitTimeout: time.Minute, now: time.Now}
	var gitDir string
	if info, err := os.Stat(repo); err == nil && info.IsDir() {
		if canon := paths.Canonical(repo); canon != "" {
			if top := gitx.WorkTreeOf(canon); top != "" {
				dotgit := filepath.Join(top, ".git")
				if canon != dotgit && !strings.HasPrefix(canon, dotgit+string(filepath.Separator)) {
					if gd, common, ok := gitx.Dirs(top); ok && gitx.IsGitDir(gd, common) {
						gitDir = gd
					}
				}
			}
		}
	}
	if gitDir == "" {
		gitDir, err = s.gitText(ctx, repo, "rev-parse", "--absolute-git-dir")
		if err != nil {
			return "", nil, err
		}
	}
	idx, err := s.tempIndex()
	if err != nil {
		return "", nil, err
	}
	done = func() { os.Remove(idx); os.Remove(idx + ".lock") }
	// git replaces the index by renaming index.lock over it, so the file
	// read here is always a complete one, even while a writer holds the lock.
	// The copy keeps the index's time (keepIndexTime).
	if src, err := os.Open(filepath.Join(gitDir, "index")); err == nil {
		dst, err := os.OpenFile(idx, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0600)
		if err == nil {
			_, copyErr := io.Copy(dst, src)
			closeErr := dst.Close()
			err = errors.Join(copyErr, closeErr)
		}
		if err == nil {
			err = keepIndexTime(src, idx)
		}
		src.Close()
		if err != nil {
			done()
			return "", nil, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		done()
		return "", nil, err
	}
	var picked snapshot
	if _, err := s.pickUntracked(ctx, repo, &picked); err != nil {
		done()
		return "", nil, err
	}
	if len(picked.Untracked) > 0 {
		var spec bytes.Buffer
		for _, rel := range picked.Untracked {
			spec.WriteString(":(literal)" + rel + "\x00")
		}
		if _, err := s.git(ctx, repo, []string{"GIT_INDEX_FILE=" + idx}, spec.Bytes(), "add", "-N", "--pathspec-from-file=-", "--pathspec-file-nul"); err != nil {
			done()
			return "", nil, err
		}
	}
	return idx, done, nil
}
