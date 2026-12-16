package review

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"os"
	"path/filepath"
	"time"

	"loom/internal/agent/store"
	"loom/internal/checkpoints"
	"loom/internal/gitx"
)

// Working-tree snapshots of the review (RV-01, RV-07). A snapshot is the
// working tree (tracked changes and untracked, not ignored files up to
// checkpoints.DefaultMaxFileSize) as an unreferenced commit on HEAD; making
// one writes git objects only (checkpoints.WorktreeCommit), and only at a
// review point and an Agent's start. A comparison with a snapshot base reads
// the working tree through a private index that also holds the untracked
// files (Compare.diffEnv), so they line up on both sides without recording
// the working tree again; the diff's right side is the editable working tree.

// KindSince is 「上次审阅之后」: the repository's last review point → now.
const KindSince = "since"

// Why a review point was taken.
const (
	SinceViewed = "viewed" // a file was marked 已看
	SinceFix    = "fix"    // comments were sent with 让 Agent 改
)

// SincePoint is a repository's latest review point.
type SincePoint struct {
	Commit string    `json:"commit"`
	At     time.Time `json:"at"`
	Why    string    `json:"why"`
}

// snapshotCommit is checkpoints.WorktreeCommit with the review's limits. It
// runs only for a review point and an Agent's start (BG1-12): reading a
// comparison never records anything.
var snapshotCommit = func(ctx context.Context, repo string, override map[string]string) (string, error) {
	c, _, err := checkpoints.WorktreeCommit(ctx, repo, 0, override)
	return c, err
}

// snapshotCommitPair takes both the unmodified send snapshot and the override
// review-point snapshot from a single working-tree scan.
var snapshotCommitPair = func(ctx context.Context, repo string, override map[string]string) (string, string, error, error) {
	base, over, _, baseErr, overErr := checkpoints.WorktreeCommitPair(ctx, repo, 0, override)
	return base, over, baseErr, overErr
}

// worktreeIndexFn is a hookable alias of checkpoints.WorktreeIndex for tests.
var worktreeIndexFn = checkpoints.WorktreeIndex

// Share the read environment and the private diff index for one request.
// ls-files and check-attr must still see the original tracked paths.
type worktreeIndexCache struct {
	env     []string
	discard func()
	idx     string
	done    func()
}

func (c *worktreeIndexCache) close() {
	if c.done != nil {
		c.done()
	}
	if c.discard != nil {
		c.discard()
	}
	*c = worktreeIndexCache{}
}

// A standalone call owns its temporary files. HTTP callers close them
// after the last query, including Agent attribution and unchanged files.
func (c *Compare) prepareIndex(ctx context.Context) (func(), error) {
	done := func() {}
	if c.sharedIdx == nil {
		c.sharedIdx = &worktreeIndexCache{}
		done = c.sharedIdx.close
	}
	idx := c.sharedIdx
	if idx.discard == nil {
		var err error
		idx.env, idx.discard, err = checkpoints.IndexReadEnv(ctx, c.Repo, false)
		if err != nil {
			return nil, err
		}
	}
	return done, nil
}

// Git can refresh the index after checking stat-only changes even with
// optional locks off. Let it do so on a copy. A snapshot comparison also
// needs the untracked files that WorktreeCommit would record.
func (c Compare) diffEnv(ctx context.Context) ([]string, error) {
	cache := c.sharedIdx
	if c.Head != "" {
		return cache.env, nil
	}
	if cache.idx == "" {
		var err error
		if c.snapshotBase {
			cache.idx, cache.done, err = worktreeIndexFn(ctx, c.Repo, 0)
		} else {
			cache.idx, cache.done, err = checkpoints.CopyIndex(c.Repo)
		}
		if err != nil {
			return nil, err
		}
	}
	return append(cache.env, "GIT_INDEX_FILE="+cache.idx), nil
}

// A snapshot depends on every viewed path. Queue writers per repository
// from reading the marks through taking the snapshot and saving any mark.
// Readers and other repositories never wait for git under the notes lock.
func (s *Service) lockReviewPoint(repo string) func() {
	done := make(chan struct{})
	if prev, ok := s.reviewWriters.Swap(repo, done); ok {
		<-prev.(chan struct{})
	}
	return func() {
		close(done)
		s.reviewWriters.CompareAndDelete(repo, done)
	}
}

// A repeated mark must not move the review point past unrelated changes.
// Snapshot outside the notes lock, then save the mark and point together.
func (s *Service) markViewed(ctx context.Context, repo, path, blob string) error {
	unlock := s.lockReviewPoint(repo)
	defer unlock()
	marks, err := s.Notes.Viewed(repo)
	if err != nil {
		return err
	}
	previous := marks[path]
	if previous == blob {
		if p, err := s.Notes.Since(repo); err != nil || p != nil && hasCommit(ctx, repo, p.Commit) {
			return err
		}
	}
	marks[path] = blob
	point := SincePoint{At: s.Notes.now().UTC(), Why: SinceViewed}
	point.Commit, err = snapshotCommit(ctx, repo, marks)
	if err != nil {
		log.Printf("review: review point of %s: %v", repo, err)
		point.Commit = "" // store the mark but keep the previous point
	}
	return s.Notes.update(repo, func(f *notesFile) error {
		if current := f.Viewed[path]; current != previous {
			if current == blob {
				return errUnchanged
			}
			return invalid("文件的已看状态已变化，请刷新后重试")
		}
		f.setViewed(path, blob)
		f.advance(point)
		return nil
	})
}

// resolve is Resolve plus the comparisons that need the service's state.
func (s *Service) resolve(ctx context.Context, repo string, spec Spec) (Compare, error) {
	return s.resolveWithCache(ctx, repo, spec, nil)
}

func (s *Service) resolveWithCache(ctx context.Context, repo string, spec Spec, sharedIdx *worktreeIndexCache) (Compare, error) {
	if spec.Kind != KindSince {
		return resolveCompare(ctx, repo, spec, sharedIdx)
	}
	c := Compare{Kind: KindSince, Repo: repo, Branch: currentBranch(ctx, repo), Uncommitted: true, sharedIdx: sharedIdx}
	p, err := s.Notes.Since(repo)
	if err != nil {
		return c, err
	}
	if p == nil {
		return c, invalid("这个仓库还没有审阅记录：标「已看」或「让 Agent 改」之后才有「上次审阅之后」")
	}
	if !hasCommit(ctx, repo, p.Commit) {
		return c, invalid("上次审阅的快照已被 git 清理，请重新标记已看")
	}
	c.BaseRef, c.Base, c.snapshotBase, c.Since = "上次审阅", p.Commit, true, p
	return c, nil
}

// AgentBase is the working tree an Agent run started from in one
// repository: review-base.json in its run directory (RV-07). Why tells when
// it was taken: at the launch (cwd's repository) or before the run's first
// edit of a file in it (FT174-01, Claude's PreToolUse hook).
type AgentBase struct {
	Repo   string    `json:"repo"`
	Commit string    `json:"commit"`
	At     time.Time `json:"at"`
	Why    string    `json:"why,omitempty"` // BaseStart ("" in older records) or BaseEdit
}

// When an AgentBase was taken.
const (
	BaseStart = "start"
	BaseEdit  = "edit"
)

// agentBases is the file: the first record keeps the old one-repository
// shape, the others follow in More.
type agentBases struct {
	AgentBase
	More []AgentBase `json:"more,omitempty"`
}

func (b agentBases) list() []AgentBase {
	var out []AgentBase
	if b.Commit != "" {
		out = append(out, b.AgentBase)
	}
	return append(out, b.More...)
}

const agentBaseFile = "review-base.json"

// RecordAgentStart snapshots the repository of cwd for run unless the run
// already has a snapshot of it. loomd calls it when it launches an Agent;
// a directory outside any repository records nothing.
func RecordAgentStart(ctx context.Context, run, cwd string) {
	recordAgentBase(ctx, run, cwd, BaseStart)
}

// fileEditTools are Claude's tools that write a file named by file_path
// (notebook_path for NotebookEdit).
var fileEditTools = map[string]bool{"Edit": true, "MultiEdit": true, "Write": true, "NotebookEdit": true}

// RecordEditBase handles a Claude hook payload (loomd hook, before the
// tool runs): a PreToolUse of a file edit snapshots the file's repository
// unless the run has a snapshot of it, so the review of a repository the
// Agent reached from elsewhere (a workspace root) starts from its state
// before the Agent's first edit there (FT174-01). Codex has no such hook;
// its review keeps the inferred base.
func RecordEditBase(ctx context.Context, run string, payload []byte) {
	var h struct {
		Event string `json:"hook_event_name"`
		Tool  string `json:"tool_name"`
		CWD   string `json:"cwd"`
		Input struct {
			File     string `json:"file_path"`
			Notebook string `json:"notebook_path"`
		} `json:"tool_input"`
	}
	if json.Unmarshal(payload, &h) != nil || h.Event != "PreToolUse" || !fileEditTools[h.Tool] {
		return
	}
	p := h.Input.File
	if p == "" {
		p = h.Input.Notebook
	}
	if p == "" {
		return
	}
	if !filepath.IsAbs(p) {
		if h.CWD == "" {
			return
		}
		p = filepath.Join(h.CWD, p)
	}
	// The file (or its directories) may not exist yet: the nearest one that does.
	dir := filepath.Dir(filepath.Clean(p))
	for {
		if info, err := os.Stat(dir); err == nil && info.IsDir() {
			break
		}
		up := filepath.Dir(dir)
		if up == dir {
			return
		}
		dir = up
	}
	recordAgentBase(ctx, run, dir, BaseEdit)
}

// recordAgentBase adds a snapshot of dir's repository to run's records
// unless one is there. The snapshot is taken outside the run lock; the
// record is added under it, so a launch and a hook do not lose each other's.
func recordAgentBase(ctx context.Context, run, dir, why string) {
	top := gitx.Toplevel(dir)
	if top == "" {
		return
	}
	if real, err := filepath.EvalSymlinks(top); err == nil {
		top = real
	}
	has := func() bool {
		var old agentBases
		if store.Read(run, agentBaseFile, &old) != nil {
			return false
		}
		for _, b := range old.list() {
			if b.Repo == top {
				return true
			}
		}
		return false
	}
	if has() {
		return
	}
	commit, err := snapshotCommit(ctx, top, nil)
	if err != nil {
		log.Printf("review: agent %s snapshot of %s: %v", run, top, err)
		return
	}
	b := AgentBase{Repo: top, Commit: commit, At: time.Now().UTC(), Why: why}
	err = store.WithRunLock(run, func() error {
		var cur agentBases
		if err := store.Read(run, agentBaseFile, &cur); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		for _, old := range cur.list() {
			if old.Repo == top {
				return nil
			}
		}
		if cur.Commit == "" {
			cur.AgentBase = b
		} else {
			cur.More = append(cur.More, b)
		}
		return store.Write(run, agentBaseFile, cur)
	})
	if err != nil {
		log.Printf("review: agent %s snapshot of %s: %v", run, top, err)
	}
}

// AgentStartedAt is when run's start snapshot was taken, for loomd's
// same-file hints between Agents (FT10-03). A snapshot taken before an edit
// (FT174-01) is later than the start and not one: the caller then falls
// back to the launch time.
func AgentStartedAt(run string) (time.Time, bool) {
	var bs agentBases
	if store.Read(run, agentBaseFile, &bs) != nil {
		return time.Time{}, false
	}
	for _, b := range bs.list() {
		if b.Why != BaseEdit && !b.At.IsZero() {
			return b.At, true
		}
	}
	return time.Time{}, false
}

// agentBase is the run's snapshot of repo, when it has a usable one.
func agentBase(ctx context.Context, run, repo string) (AgentBase, bool) {
	var bs agentBases
	if store.Read(run, agentBaseFile, &bs) != nil {
		return AgentBase{}, false
	}
	real, _ := filepath.EvalSymlinks(repo)
	for _, b := range bs.list() {
		same := b.Repo == repo
		if !same && real != "" {
			r, err := filepath.EvalSymlinks(b.Repo)
			same = err == nil && r == real
		}
		if same {
			return b, hasCommit(ctx, repo, b.Commit)
		}
	}
	return AgentBase{}, false
}
