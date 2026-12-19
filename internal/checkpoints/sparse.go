package checkpoints

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"loom/internal/gitx"
)

// absentOnDiskPaths returns the unique valid repo-relative paths from rels
// whose working-tree path does not exist on disk (os.ErrNotExist). Paths whose
// ancestor is a non-directory (ENOTDIR) are intentionally excluded so file/dir
// replacements follow the normal restore path.
func absentOnDiskPaths(repoPath string, rels []string) []string {
	if len(rels) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(rels))
	var absent []string
	for _, rel := range rels {
		if !isTreeRelPath(rel) || seen[rel] {
			continue
		}
		seen[rel] = true
		_, err := os.Lstat(filepath.Join(repoPath, filepath.FromSlash(rel)))
		if errors.Is(err, os.ErrNotExist) {
			absent = append(absent, rel)
		}
	}
	return absent
}

// absentSkipWorktreePaths inspects the current index read-only (via
// IndexReadEnv so sparse-index expansion or split-index reads never write into
// the user's repository) and partitions absent into:
//   - skipWT: paths present in the index with CE_SKIP_WORKTREE ('S'/'s'),
//   - notInIndex: paths absent from the current index altogether.
func (s *Service) absentSkipWorktreePaths(ctx context.Context, repo string, absent []string) (skipWT map[string]bool, notInIndex []string, err error) {
	if len(absent) == 0 {
		return nil, nil, nil
	}
	env, discard, err := IndexReadEnv(ctx, repo, false)
	if err != nil {
		return nil, nil, err
	}
	defer discard()

	needSet := make(map[string]bool, len(absent))
	totalSpecBytes := 0
	for _, rel := range absent {
		needSet[rel] = true
		totalSpecBytes += len(":(literal)") + len(rel) + 1
	}
	var args []string
	if len(absent) <= maxScopedLsTreePaths && totalSpecBytes <= maxScopedLsTreeBytes {
		base := make([]string, 0, 4+len(absent))
		base = append(base, "ls-files", "-v", "-z", "--")
		for _, rel := range absent {
			base = append(base, literalSpec(rel))
		}
		args = gitx.WithoutHooks(base...)
	} else {
		args = gitx.WithoutHooks("ls-files", "-v", "-z")
	}
	out, err := s.git(ctx, repo, env, nil, args...)
	if err != nil {
		return nil, nil, err
	}
	inIndex := make(map[string]bool, len(absent))
	for _, rec := range splitZ(out) {
		if len(rec) < 3 || rec[1] != ' ' {
			continue
		}
		tag, rel := rec[0], rec[2:]
		if !needSet[rel] {
			continue
		}
		inIndex[rel] = true
		if tag == 'S' || tag == 's' {
			if skipWT == nil {
				skipWT = map[string]bool{}
			}
			skipWT[rel] = true
		}
	}
	for _, rel := range absent {
		if !inIndex[rel] {
			notInIndex = append(notInIndex, rel)
		}
	}
	return skipWT, notInIndex, nil
}

// splitConflictFreePaths partitions paths into batches where no path in a
// batch is an ancestor directory of another path in the same batch, so Git's
// index can hold every path in the batch simultaneously.
func splitConflictFreePaths(paths []string) [][]string {
	sorted := slices.Clone(paths)
	slices.Sort(sorted)
	var batches [][]string
	remaining := sorted
	for len(remaining) > 0 {
		batch := make([]string, 0, len(remaining))
		inBatch := make(map[string]bool, len(remaining))
		var next []string
		for _, p := range remaining {
			conflict := false
			for i := 0; i < len(p); i++ {
				if p[i] == '/' && inBatch[p[:i]] {
					conflict = true
					break
				}
			}
			if conflict {
				next = append(next, p)
				continue
			}
			batch = append(batch, p)
			inBatch[p] = true
		}
		batches = append(batches, batch)
		remaining = next
	}
	return batches
}

// sparseExcludedPaths evaluates the worktree's active sparse-checkout rules
// (cone, sparse-index, or non-cone) against paths absent from the current
// index, using an isolated private index, temporary worktree, and temporary
// object directory so zero bytes are written to the user's repository or git
// directory. Entries are staged as mode 160000 (gitlink) so smudge filters can
// never execute.
func (s *Service) sparseExcludedPaths(ctx context.Context, repo, gitDir, commonDir, oidTemplate string, paths []string) (map[string]bool, error) {
	if len(paths) == 0 || gitDir == "" {
		return nil, nil
	}
	fi, err := os.Stat(filepath.Join(gitDir, "info", "sparse-checkout"))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	if fi.Size() == 0 {
		return nil, nil
	}
	if commonDir == "" {
		commonDir = gitDir
	}
	tmpDir, err := os.MkdirTemp("", "loom-sparse-probe-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmpDir)
	objDir := filepath.Join(tmpDir, "objects")
	probeWT := filepath.Join(tmpDir, "wt")
	probeIdx := filepath.Join(tmpDir, "index")
	if err := os.Mkdir(objDir, 0700); err != nil {
		return nil, err
	}
	if err := os.Mkdir(probeWT, 0700); err != nil {
		return nil, err
	}
	alt := strconv.Quote(filepath.Join(commonDir, "objects"))
	if inherited := os.Getenv("GIT_ALTERNATE_OBJECT_DIRECTORIES"); inherited != "" {
		alt += string(os.PathListSeparator) + inherited
	}
	env := []string{
		"GIT_DIR=" + gitDir,
		"GIT_WORK_TREE=" + probeWT,
		"GIT_INDEX_FILE=" + probeIdx,
		"GIT_OBJECT_DIRECTORY=" + objDir,
		"GIT_ALTERNATE_OBJECT_DIRECTORIES=" + alt,
	}
	oidLen := len(oidTemplate)
	if oidLen != 40 && oidLen != 64 {
		oidLen = 40
	}
	dummyOID := strings.Repeat("1", oidLen)

	var excluded map[string]bool
	batches := splitConflictFreePaths(paths)
	for bi, batch := range batches {
		if bi > 0 {
			_ = os.Remove(probeIdx)
			_ = os.Remove(probeIdx + ".lock")
			if err := os.RemoveAll(probeWT); err != nil {
				return nil, err
			}
			if err := os.Mkdir(probeWT, 0700); err != nil {
				return nil, err
			}
		}
		var info bytes.Buffer
		for _, p := range batch {
			fmt.Fprintf(&info, "160000 %s\t%s\x00", dummyOID, p)
		}
		if _, err := s.git(ctx, repo, env, info.Bytes(), gitx.WithoutHooks("-c", "core.splitIndex=false", "update-index", "-z", "--index-info")...); err != nil {
			return nil, err
		}
		if _, err := s.git(ctx, repo, env, nil, gitx.WithoutHooks("-c", "core.splitIndex=false", "-c", "index.sparse=false", "sparse-checkout", "reapply")...); err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			var ge *gitError
			if errors.As(err, &ge) && strings.Contains(ge.stderr, "must be in a sparse-checkout") {
				return nil, nil
			}
			return nil, err
		}
		out, err := s.git(ctx, repo, env, nil, gitx.WithoutHooks("-c", "core.splitIndex=false", "ls-files", "-v", "-z")...)
		if err != nil {
			return nil, err
		}
		for _, rec := range splitZ(out) {
			if len(rec) < 3 || rec[1] != ' ' {
				continue
			}
			if rec[0] == 'S' || rec[0] == 's' {
				if excluded == nil {
					excluded = map[string]bool{}
				}
				excluded[rec[2:]] = true
			}
		}
	}
	return excluded, nil
}

// absentSparseState classifies the paths in rels that are currently absent on
// disk into absent CE_SKIP_WORKTREE index entries (skipWT) and absent
// not-in-index paths excluded by active sparse-checkout rules (sparseExcluded).
func (s *Service) absentSparseState(ctx context.Context, repo, gitDir, commonDir, oidTemplate string, rels []string) (skipWT, sparseExcluded map[string]bool, err error) {
	absent := absentOnDiskPaths(repo, rels)
	if len(absent) == 0 {
		return nil, nil, nil
	}
	skipWT, notInIndex, err := s.absentSkipWorktreePaths(ctx, repo, absent)
	if err != nil {
		return nil, nil, err
	}
	if len(notInIndex) > 0 {
		sparseExcluded, err = s.sparseExcludedPaths(ctx, repo, gitDir, commonDir, oidTemplate, notInIndex)
		if err != nil {
			return nil, nil, err
		}
	}
	return skipWT, sparseExcluded, nil
}

// checkpointTreeDiffPaths reports which paths in want differ between base
// (a checkpoint's Index tree or Head commit) and tree (its working-tree
// snapshot). Paths not in the returned map were tracked in base with the exact
// same entry as in tree (not untracked or working-tree edits at checkpoint
// time).
func (s *Service) checkpointTreeDiffPaths(ctx context.Context, repo, base, tree string, want []string) (map[string]bool, error) {
	if len(want) == 0 || base == tree {
		return nil, nil
	}
	if base == "" {
		all := make(map[string]bool, len(want))
		for _, rel := range want {
			all[rel] = true
		}
		return all, nil
	}
	wantSet := make(map[string]bool, len(want))
	totalSpecBytes := 0
	for _, rel := range want {
		wantSet[rel] = true
		totalSpecBytes += len(":(literal)") + len(rel) + 1
	}
	var args []string
	if len(want) <= maxScopedLsTreePaths && totalSpecBytes <= maxScopedLsTreeBytes {
		args = make([]string, 0, 8+len(want))
		args = append(args, "diff-tree", "-r", "-z", "--name-only", "--no-renames", base, tree, "--")
		for _, rel := range want {
			args = append(args, literalSpec(rel))
		}
	} else {
		args = []string{"diff-tree", "-r", "-z", "--name-only", "--no-renames", base, tree}
	}
	out, err := s.git(ctx, repo, nil, nil, args...)
	if err != nil {
		return nil, err
	}
	changed := map[string]bool{}
	for _, rel := range splitZ(out) {
		if wantSet[rel] {
			changed[rel] = true
		}
	}
	return changed, nil
}

// checkpointWorktreeChangedPaths reports which paths in want were modified,
// added, or deleted in the checkpoint's working tree snapshot relative to the
// checkpoint's HEAD commit or staged index tree. On an unborn branch
// (head == ""), every path in want is considered changed by the checkpoint.
func (s *Service) checkpointWorktreeChangedPaths(ctx context.Context, repo, head, index, tree string, want []string) (map[string]bool, error) {
	if len(want) == 0 {
		return nil, nil
	}
	if head == "" {
		all := make(map[string]bool, len(want))
		for _, rel := range want {
			all[rel] = true
		}
		return all, nil
	}
	changed, err := s.checkpointTreeDiffPaths(ctx, repo, head, tree, want)
	if err != nil {
		return nil, err
	}
	if index == "" || index == tree {
		return changed, nil
	}
	var remaining []string
	for _, rel := range want {
		if !changed[rel] {
			remaining = append(remaining, rel)
		}
	}
	if len(remaining) == 0 {
		return changed, nil
	}
	idxChanged, err := s.checkpointTreeDiffPaths(ctx, repo, index, tree, remaining)
	if err != nil {
		return nil, err
	}
	if len(idxChanged) == 0 {
		return changed, nil
	}
	if changed == nil {
		return idxChanged, nil
	}
	for rel := range idxChanged {
		changed[rel] = true
	}
	return changed, nil
}

// filterStagedSparseWithState omits pure HEAD-drift (!Carried and unchanged in
// the checkpoint's index relative to cpHead) entries on absent out-of-cone
// paths using precomputed skipWT/sparseExcluded maps, and returns the
// remaining staged entries alongside the subset that are absent out-of-cone.
func (s *Service) filterStagedSparseWithState(ctx context.Context, repo, cpHead, cpIndex string, staged []StagedChange, skipWT, sparseExcluded map[string]bool) (kept []StagedChange, absentSparse map[string]bool, err error) {
	if len(staged) == 0 {
		return []StagedChange{}, nil, nil
	}
	var checkCP []string
	for _, c := range staged {
		if !c.Carried && (skipWT[c.Rel] || sparseExcluded[c.Rel]) && !(cpHead == "" && c.Status == "A") {
			checkCP = append(checkCP, c.Rel)
		}
	}
	var cpIndexChanged map[string]bool
	if len(checkCP) > 0 {
		cpIndexChanged, err = s.checkpointTreeDiffPaths(ctx, repo, cpHead, cpIndex, checkCP)
		if err != nil {
			return nil, nil, err
		}
	}
	kept = make([]StagedChange, 0, len(staged))
	for _, c := range staged {
		isAbsentSparse := skipWT[c.Rel] || sparseExcluded[c.Rel]
		if isAbsentSparse && !c.Carried && ((cpHead == "" && c.Status == "A") || !cpIndexChanged[c.Rel]) {
			continue
		}
		kept = append(kept, c)
		if isAbsentSparse {
			if absentSparse == nil {
				absentSparse = map[string]bool{}
			}
			absentSparse[c.Rel] = true
		}
	}
	return kept, absentSparse, nil
}

// filterStagedSparse computes absent out-of-cone sparse state for staged and
// applies filterStagedSparseWithState so planRepo and indexResets agree.
func (s *Service) filterStagedSparse(ctx context.Context, repo, gitDir, commonDir, cpHead, cpIndex string, staged []StagedChange) (kept []StagedChange, absentSparse map[string]bool, err error) {
	if len(staged) == 0 {
		return []StagedChange{}, nil, nil
	}
	rels := make([]string, len(staged))
	for i, c := range staged {
		rels[i] = c.Rel
	}
	skipWT, sparseExcluded, err := s.absentSparseState(ctx, repo, gitDir, commonDir, cpIndex, rels)
	if err != nil {
		return nil, nil, err
	}
	return s.filterStagedSparseWithState(ctx, repo, cpHead, cpIndex, staged, skipWT, sparseExcluded)
}

// clearSkipWorktree clears CE_SKIP_WORKTREE on paths that were absent with
// CE_SKIP_WORKTREE before Restore and have just been materialized onto disk,
// so Git's index reflects the materialized working-tree files.
func (s *Service) clearSkipWorktree(ctx context.Context, repoPath, repoRoot string, done []FileChange, skipWT map[string]bool) []Failure {
	if len(done) == 0 || len(skipWT) == 0 {
		return nil
	}
	var toClear []FileChange
	for _, f := range done {
		if !skipWT[f.Rel] {
			continue
		}
		if _, err := os.Lstat(f.Path); err == nil {
			toClear = append(toClear, f)
		}
	}
	if len(toClear) == 0 {
		return nil
	}
	var stdin bytes.Buffer
	for _, f := range toClear {
		stdin.WriteString(f.Rel)
		stdin.WriteByte(0)
	}
	if _, err := s.git(ctx, repoPath, nil, stdin.Bytes(), "update-index", "--no-skip-worktree", "-z", "--stdin"); err == nil {
		return nil
	}
	var failures []Failure
	for _, f := range toClear {
		if _, err := s.git(ctx, repoPath, nil, []byte(f.Rel+"\x00"), "update-index", "--no-skip-worktree", "-z", "--stdin"); err != nil {
			failures = append(failures, Failure{Repo: repoRoot, Path: f.Path, Rel: f.Rel, Err: err.Error(), Index: true})
		}
	}
	return failures
}

// reapplySkipWorktree restores the CE_SKIP_WORKTREE bit on absent out-of-cone
// entries that git restore --staged just wrote back into the index, preventing
// Git from reporting false working-tree deletions (" D <path>").
func (s *Service) reapplySkipWorktree(ctx context.Context, repoPath, repoRoot string, done []FileChange, absentSparse map[string]bool) []Failure {
	if len(done) == 0 || len(absentSparse) == 0 {
		return nil
	}
	var toMark []FileChange
	for _, f := range done {
		if f.Status == "A" || !absentSparse[f.Rel] {
			continue
		}
		if _, err := os.Lstat(f.Path); errors.Is(err, os.ErrNotExist) {
			toMark = append(toMark, f)
		}
	}
	if len(toMark) == 0 {
		return nil
	}
	var stdin bytes.Buffer
	for _, f := range toMark {
		stdin.WriteString(f.Rel)
		stdin.WriteByte(0)
	}
	if _, err := s.git(ctx, repoPath, nil, stdin.Bytes(), "update-index", "--skip-worktree", "-z", "--stdin"); err == nil {
		return nil
	}
	var failures []Failure
	for _, f := range toMark {
		if _, err := s.git(ctx, repoPath, nil, []byte(f.Rel+"\x00"), "update-index", "--skip-worktree", "-z", "--stdin"); err != nil {
			failures = append(failures, Failure{Repo: repoRoot, Path: f.Path, Rel: f.Rel, Err: err.Error(), Index: true})
		}
	}
	return failures
}
