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
	"time"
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
func WorktreeCommit(ctx context.Context, repo string, maxFileSize int64, override map[string]string) (commit string, oversize []string, err error) {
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
	snap, err := s.snapshot(ctx, repo, true)
	if err != nil {
		return "", nil, err
	}
	tree := snap.Tree
	if len(override) > 0 {
		if tree, err = s.overrideTree(ctx, repo, tree, override); err != nil {
			return "", nil, err
		}
	}
	args := []string{"commit-tree", tree}
	if snap.Head != "" {
		args = append(args, "-p", snap.Head)
	}
	env := []string{
		"GIT_AUTHOR_NAME=Argo Review", "GIT_AUTHOR_EMAIL=argo-review@localhost", "GIT_AUTHOR_DATE=1970-01-01T00:00:00Z",
		"GIT_COMMITTER_NAME=Argo Review", "GIT_COMMITTER_EMAIL=argo-review@localhost", "GIT_COMMITTER_DATE=1970-01-01T00:00:00Z",
	}
	out, err := s.git(ctx, repo, env, []byte("argo review snapshot\n"), args...)
	if err != nil {
		return "", nil, err
	}
	return strings.TrimSpace(string(out)), snap.Oversize, nil
}

// overrideTree is tree with the paths of override set to their blobs, built
// in a private temporary index.
func (s *Service) overrideTree(ctx context.Context, repo, tree string, override map[string]string) (string, error) {
	paths := make([]string, 0, len(override))
	for p := range override {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	var info bytes.Buffer
	for _, p := range paths {
		blob := override[p]
		if _, err := s.git(ctx, repo, nil, nil, "cat-file", "-e", blob+"^{blob}"); err != nil {
			continue // pruned or never written: the working-tree content stays
		}
		mode := "100644"
		if out, err := s.git(ctx, repo, nil, nil, "ls-tree", "-z", tree, "--", p); err == nil {
			if f := strings.Fields(string(out)); len(f) > 0 && (f[0] == "100755" || f[0] == "120000") {
				mode = f[0]
			}
		}
		fmt.Fprintf(&info, "%s %s\t%s\x00", mode, blob, p)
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
	gitDir, err := s.gitText(ctx, repo, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return "", nil, err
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
