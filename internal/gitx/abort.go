package gitx

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// BG35-01: `git merge/cherry-pick/revert/am --abort` reset every staged entry
// (reset --merge) and `git rebase --abort` resets hard, unstaged changes
// included. An Agent resolving conflicts with `git add -A` stages the user's
// unrelated edits with its resolution, and the abort then deletes them for
// good. PlanAbort names those edits, Backup records them before the abort and
// RestoreBackup puts them back.

// BackupPrefix is where Backup keeps its commits (shared by linked worktrees).
const BackupPrefix = "refs/argo/abort-backup/"

// AbortPlan is what an abort throws away besides the operation's own work.
type AbortPlan struct {
	// Backup: paths relative to the work tree top whose changes the abort
	// discards although the operation does not touch them.
	Backup []string `json:"backup"`
	// Unstaged: the abort discards unstaged changes to tracked files too
	// (rebase); otherwise only staged ones go and unstaged ones stay.
	Unstaged bool `json:"unstaged"`
}

// PlanAbort reads what aborting op in the work tree at top would discard.
func PlanAbort(ctx context.Context, top, gitDir string, op Operation) (AbortPlan, error) {
	plan := AbortPlan{Backup: []string{}, Unstaged: op.Kind == "rebase"}
	discard := []string{"diff", "--cached", "--no-renames", "--name-only", "-z", "HEAD"}
	if plan.Unstaged {
		discard = []string{"diff", "--no-renames", "--name-only", "-z", "HEAD"}
	}
	lost, err := names(ctx, top, discard...)
	if err != nil {
		return AbortPlan{}, err
	}
	own, err := operationPaths(ctx, top, gitDir, op)
	if err != nil {
		return AbortPlan{}, err
	}
	for _, p := range lost {
		if !slices.Contains(own, p) {
			plan.Backup = append(plan.Backup, p)
		}
	}
	return plan, nil
}

// operationPaths are the paths the operation itself changes: what the merge
// brings in, the picked or reverted commit, the rebase step being applied, the
// mailed patch.
func operationPaths(ctx context.Context, top, gitDir string, op Operation) ([]string, error) {
	switch op.Kind {
	case "merge":
		return names(ctx, top, "diff", "--no-renames", "--name-only", "-z", "HEAD...MERGE_HEAD")
	case "cherry-pick":
		return commitPaths(ctx, top, "CHERRY_PICK_HEAD")
	case "revert":
		return commitPaths(ctx, top, "REVERT_HEAD")
	case "rebase":
		if _, err := os.Stat(filepath.Join(gitDir, "REBASE_HEAD")); err != nil {
			return nil, nil // stopped by exec/break: no commit is being applied
		}
		return commitPaths(ctx, top, "REBASE_HEAD")
	case "am":
		out, err := Run(ctx, top, nil, "apply", "--numstat", "-z", filepath.Join(gitDir, "rebase-apply", "patch"))
		if err != nil {
			return nil, err
		}
		// added \t deleted \t path \0, or for a rename added \t deleted \t \0 old \0 new \0
		var paths []string
		for _, f := range strings.Split(string(out), "\x00") {
			if i := strings.LastIndexByte(f, '\t'); i >= 0 {
				f = f[i+1:]
			}
			if f != "" {
				paths = append(paths, f)
			}
		}
		return paths, nil
	}
	return nil, fmt.Errorf("不支持的 git 操作 %q", op.Kind)
}

// commitPaths are the paths a commit changes against its first parent.
func commitPaths(ctx context.Context, top, rev string) ([]string, error) {
	if _, err := Run(ctx, top, nil, "rev-parse", "--verify", "--quiet", rev+"^1"); err == nil {
		return names(ctx, top, "diff", "--no-renames", "--name-only", "-z", rev+"^1", rev)
	}
	return names(ctx, top, "diff-tree", "-r", "-z", "--name-only", "--no-commit-id", "--root", rev)
}

func names(ctx context.Context, dir string, args ...string) ([]string, error) {
	out, err := Run(ctx, dir, nil, append([]string{"-c", "core.quotePath=false"}, args...)...)
	if err != nil {
		return nil, err
	}
	var list []string
	for _, p := range strings.Split(string(out), "\x00") {
		if p != "" && !slices.Contains(list, p) {
			list = append(list, p)
		}
	}
	return list, nil
}

var backupEnv = []string{
	"GIT_AUTHOR_NAME=Argo", "GIT_AUTHOR_EMAIL=argo@localhost",
	"GIT_COMMITTER_NAME=Argo", "GIT_COMMITTER_EMAIL=argo@localhost",
}

// Backup records the work tree content of paths (relative to top; a missing
// file is recorded as deleted) in a commit on top of HEAD, kept under
// BackupPrefix, and returns that ref. The work tree, the index and HEAD are
// not touched.
func Backup(ctx context.Context, top string, paths []string, message string) (string, error) {
	tmp, err := os.MkdirTemp("", "argo-abort-backup-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmp)
	env := append([]string{"GIT_INDEX_FILE=" + filepath.Join(tmp, "index")}, backupEnv...)
	if _, err := RunEnv(ctx, top, env, nil, "-c", "core.splitIndex=false", "read-tree", "HEAD"); err != nil {
		return "", err
	}
	if _, err := RunEnv(ctx, top, env, []byte(strings.Join(paths, "\x00")+"\x00"), "-c", "core.splitIndex=false", "update-index", "--add", "--remove", "-z", "--stdin"); err != nil {
		return "", err
	}
	tree, err := RunEnv(ctx, top, env, nil, "-c", "core.splitIndex=false", "write-tree")
	if err != nil {
		return "", err
	}
	commit, err := RunEnv(ctx, top, env, nil, "commit-tree", strings.TrimSpace(string(tree)), "-p", "HEAD", "-m", message)
	if err != nil {
		return "", err
	}
	ref := BackupPrefix + strconv.FormatInt(time.Now().UnixNano(), 10)
	if _, err := Run(ctx, top, nil, "update-ref", ref, strings.TrimSpace(string(commit))); err != nil {
		return "", err
	}
	return ref, nil
}

// BackupConflictError: restoring would overwrite paths changed since the abort.
type BackupConflictError struct{ Paths []string }

func (e *BackupConflictError) Error() string {
	return "这些文件在中止之后又有改动，没有恢复：" + strings.Join(e.Paths, "、")
}

// ErrNotBackup: the ref is not one Backup wrote.
var ErrNotBackup = errors.New("不是中止前的备份")

// RestoreBackup writes the changes a backup holds back into the work tree,
// unstaged, and returns their paths. When any of them has changed since the
// abort (modified, staged or recreated), nothing is written.
func RestoreBackup(ctx context.Context, top, ref string) ([]string, error) {
	id, ok := strings.CutPrefix(ref, BackupPrefix)
	if _, err := strconv.ParseUint(id, 10, 64); !ok || err != nil {
		return nil, ErrNotBackup
	}
	out, err := Run(ctx, top, nil, "rev-parse", "--verify", "--quiet", ref+"^{commit}")
	if err != nil {
		return nil, ErrNotBackup
	}
	commit := strings.TrimSpace(string(out))
	// status \0 path \0 (no rename detection without -M)
	out, err = Run(ctx, top, nil, "-c", "core.quotePath=false", "diff-tree", "-r", "-z", "--no-commit-id", "--name-status", commit+"^", commit)
	if err != nil {
		return nil, err
	}
	fields := strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00")
	var paths, present, deleted []string
	for i := 0; i+1 < len(fields); i += 2 {
		p := fields[i+1]
		paths = append(paths, p)
		if fields[i] == "D" {
			deleted = append(deleted, p)
		} else {
			present = append(present, p)
		}
	}
	if len(paths) == 0 {
		return paths, nil
	}
	out, err = Run(ctx, top, nil, append([]string{"--literal-pathspecs", "-c", "core.quotePath=false", "status", "--porcelain=v1", "-z", "--untracked-files=all", "--"}, paths...)...)
	if err != nil {
		return nil, err
	}
	var changed []string
	recs := strings.Split(string(out), "\x00")
	for i := 0; i < len(recs); i++ {
		if len(recs[i]) > 3 { // "XY path"; a rename's original path follows it
			changed = append(changed, recs[i][3:])
			if recs[i][0] == 'R' || recs[i][0] == 'C' {
				i++
			}
		}
	}
	if len(changed) > 0 {
		return nil, &BackupConflictError{Paths: changed}
	}
	if len(present) > 0 {
		if _, err := Run(ctx, top, nil, append([]string{"--literal-pathspecs", "restore", "--source=" + commit, "--worktree", "--"}, present...)...); err != nil {
			return nil, err
		}
	}
	for _, p := range deleted {
		if err := os.Remove(filepath.Join(top, filepath.FromSlash(p))); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
	}
	return paths, nil
}
