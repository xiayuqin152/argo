package checkpoints

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"

	"loom/internal/redact"
)

// Match the checkpoint review's 400-line preview and 512 KiB content limit.
// The budget covers the whole A→B message, including every staging area.
const MaxCompareLines = 400
const MaxCompareBytes = MaxDiffSide

type SnapshotDiff struct {
	Spec      CompareSpec `json:"spec"`
	Text      string      `json:"text"`
	Truncated bool        `json:"truncated"`
}

type SnapshotRepoCompare struct {
	Repo         string        `json:"repo"`
	Path         string        `json:"path"`
	Name         string        `json:"name"`
	Worktree     *SnapshotDiff `json:"worktree,omitempty"`
	Staged       *SnapshotDiff `json:"staged,omitempty"`
	Reason       string        `json:"reason,omitempty"`
	StagedReason string        `json:"stagedReason,omitempty"`
}

type SnapshotComparison struct {
	Base      Checkpoint            `json:"base"`
	Head      Checkpoint            `json:"head"`
	Repos     []SnapshotRepoCompare `json:"repos"`
	MaxLines  int                   `json:"maxLines"`
	MaxBytes  int                   `json:"maxBytes"`
	Truncated bool                  `json:"truncated"`
}

// CompareSnapshots reads two existing checkpoints' metadata under the workspace
// lock, then releases opMu before verifying refs and running read-only git diffs
// against the immutable commit SHAs. It creates no object or ref and never reads
// the live working tree or index. Distinct worktrees of the same repository
// remain distinct entries.
func (s *Service) CompareSnapshots(ctx context.Context, wsID, baseID, headID string) (SnapshotComparison, error) {
	if _, err := s.ws.Get(wsID); err != nil {
		return SnapshotComparison{}, err
	}
	get := func(id string) (Checkpoint, error) {
		cp, err := s.getLocked(wsID, id)
		if err != nil {
			return cp, fmt.Errorf("检查点 %s 已被清理或无法读取：%w", id, err)
		}
		return cp, nil
	}
	unlock := s.lock(wsID)
	a, err := get(baseID)
	if err != nil {
		unlock()
		return SnapshotComparison{}, err
	}
	b, err := get(headID)
	unlock()
	if err != nil {
		return SnapshotComparison{}, err
	}
	unlockGC := s.rlockGC()
	defer unlockGC()
	out := SnapshotComparison{Base: a, Head: b, Repos: []SnapshotRepoCompare{}, MaxLines: MaxCompareLines, MaxBytes: MaxCompareBytes}
	// Path is the canonical worktree identity; CommonDir would collapse two
	// independent worktrees, and Root can change when a symlink is renamed.
	left, right := map[string]Repo{}, map[string]Repo{}
	var paths []string
	for _, r := range a.Repos {
		key := filepath.Clean(r.Path)
		left[key] = r
		paths = append(paths, key)
	}
	for _, r := range b.Repos {
		key := filepath.Clean(r.Path)
		right[key] = r
		if _, exists := left[key]; !exists {
			paths = append(paths, key)
		}
	}
	budget := compareBudget{lines: MaxCompareLines, bytes: MaxCompareBytes}
	for _, p := range paths {
		x, hasA := left[p]
		y, hasB := right[p]
		r := y
		if !hasB {
			r = x
		}
		item := SnapshotRepoCompare{Repo: r.Root, Path: r.Path, Name: r.Name}
		if !hasA || !hasB {
			end := "A"
			if !hasB {
				end = "B"
			}
			item.Reason = "快照 " + end + " 未收录此仓库，无法对比（关注目录或跳过项不同）"
			out.Repos = append(out.Repos, item)
			continue
		}
		for _, end := range []struct {
			cp Checkpoint
			r  Repo
		}{{a, x}, {b, y}} {
			ref := repoRef(wsID, end.cp.ID, end.r)
			got, err := s.refGit(ctx, refDir(end.r), "rev-parse", "--quiet", "--verify", ref+"^{commit}")
			if err != nil && gitExit(err) != 1 {
				return SnapshotComparison{}, fmt.Errorf("读取检查点 %s 的仓库 %s 引用失败：%w", end.cp.ID, end.r.Name, err)
			}
			if err != nil || strings.TrimSpace(string(got)) != end.r.Commit {
				return SnapshotComparison{}, fmt.Errorf("%w：检查点 %s 的仓库 %s 引用已被清理或改变，请刷新检查点列表", ErrNotFound, end.cp.ID, end.r.Name)
			}
		}
		item.Worktree, err = s.snapshotDiff(ctx, r, x.Commit, y.Commit, &budget)
		if err != nil {
			return SnapshotComparison{}, err
		}
		if x.Index == "" || y.Index == "" {
			item.StagedReason = "至少一端没有记录暂存区，无法比较暂存区"
		} else {
			// The index commit is the last parent, also for an unborn HEAD
			// where it is the only parent (git.go: commit).
			indexRef := func(r Repo) string {
				if r.Head == "" {
					return r.Commit + "^1"
				}
				return r.Commit + "^2"
			}
			item.Staged, err = s.snapshotDiff(ctx, r, indexRef(x), indexRef(y), &budget)
			if err != nil {
				return SnapshotComparison{}, err
			}
		}
		out.Truncated = out.Truncated || item.Worktree.Truncated || (item.Staged != nil && item.Staged.Truncated)
		out.Repos = append(out.Repos, item)
	}
	return out, nil
}

type compareBudget struct{ lines, bytes int }

// Keep a prefix and notify onCut when output exceeds the remaining budget so
// the child git diff process can be aborted immediately instead of draining
// gigabytes of discarded patch text.
type compareWriter struct {
	budget *compareBudget
	buf    bytes.Buffer
	cut    bool
	onCut  func()
}

func (w *compareWriter) Write(p []byte) (int, error) {
	n := len(p)
	for len(p) > 0 && w.budget.bytes > 0 && w.budget.lines > 0 {
		end := bytes.IndexByte(p, '\n') + 1
		if end == 0 || end > w.budget.bytes {
			end = min(len(p), w.budget.bytes)
		}
		part := p[:end]
		w.buf.Write(part)
		w.budget.bytes -= end
		w.budget.lines -= bytes.Count(part, []byte{'\n'})
		p = p[end:]
	}
	if len(p) > 0 {
		w.cut = true
		if w.onCut != nil {
			w.onCut()
		}
	}
	return n, nil
}

func (s *Service) snapshotDiff(ctx context.Context, r Repo, base, head string, budget *compareBudget) (*SnapshotDiff, error) {
	dir := refDir(r)
	if budget.lines <= 0 || budget.bytes <= 0 {
		args := []string{"diff", "--no-ext-diff", "--no-textconv", "--quiet", base, head, "--"}
		if isGitDir(dir) {
			args = append([]string{"--git-dir=" + dir}, args...)
		}
		err := s.runGit(ctx, dir, nil, nil, io.Discard, args...)
		if err != nil && gitExit(err) != 1 {
			return nil, fmt.Errorf("读取检查点差异 %s 失败：%w", r.Name, err)
		}
		return &SnapshotDiff{
			Spec:      CompareSpec{Kind: "refs", Base: base, Head: head, Mode: "direct"},
			Truncated: err != nil,
		}, nil
	}
	diffCtx, cancelDiff := context.WithCancel(ctx)
	defer cancelDiff()
	w := compareWriter{budget: budget, onCut: cancelDiff}
	args := []string{"diff", "--no-ext-diff", "--no-textconv", "--no-color", "--stat", "--patch", "-M", base, head, "--"}
	if isGitDir(dir) {
		args = append([]string{"--git-dir=" + dir}, args...)
	}
	err := s.runGit(diffCtx, dir, nil, nil, &w, args...)
	if err != nil && !(w.cut && ctx.Err() == nil && errors.Is(err, context.Canceled)) {
		return nil, fmt.Errorf("读取检查点差异 %s 失败：%w", r.Name, err)
	}
	return &SnapshotDiff{
		Spec: CompareSpec{Kind: "refs", Base: base, Head: head, Mode: "direct"},
		Text: redact.Text(strings.ToValidUTF8(w.buf.String(), "�")), Truncated: w.cut,
	}, nil
}
