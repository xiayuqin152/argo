package worktrees

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"loom/internal/agent/providers"
	"loom/internal/apierr"
	"loom/internal/gitx"
	"loom/internal/paths"
	"loom/internal/workspace"
	"loom/internal/worktreeguard"
)

// RemoveRequest deletes one worktree of one Project.
type RemoveRequest struct {
	Project      string
	Path         string
	Force        bool
	DeleteBranch bool
	// ConfirmIgnored acknowledges that the checkout contains files matched by
	// .gitignore and that deleting it loses them. An otherwise safe worktree
	// with ignored files is never removed without it.
	ConfirmIgnored bool
	// Fingerprint is the Entry.Fingerprint the user confirmed. When set, an
	// entry that reads differently now is refused with ChangedSinceConfirm.
	// Without it the state at the start of this request is what is deleted.
	Fingerprint string
	// IgnoreProtection confirms that the caller listed the non-Git keep
	// reasons (unsaved editor buffers, unresolved or unsent review comments,
	// Tracker/MR links) and accepted losing them. --force covers Git changes
	// and ignored files only; it never covers these. Unreadable protection
	// stays a refusal even with this set.
	IgnoreProtection bool
	// IgnoreOccupants confirms that the caller saw the external processes in
	// the worktree and accepted deleting the directory under them. An external
	// Agent is always refused; Force alone (Git/ignored files) never covers a
	// process. Unknown occupancy needs the same explicit confirmation.
	IgnoreOccupants bool
	// ExpectedHead is the branch HEAD named by the confirmation. Batch cleanup
	// requires it; the same check also protects a reviewed forced deletion.
	ExpectedHead string
	// RequireStale refuses (ErrNotStale) unless the freshly read entry is
	// still Stale. The 「陈旧可删」 batch sets it so a worktree that got a
	// commit or a change since the list was read is kept.
	RequireStale bool
}

// RemoveResult says what happened to one worktree. BranchError is set when
// the worktree was removed but its branch was kept (not merged, checked out
// elsewhere, or git refused).
type RemoveResult struct {
	Path          string   `json:"path"`
	Branch        string   `json:"branch,omitempty"`
	Removed       bool     `json:"removed"`
	BranchDeleted bool     `json:"branchDeleted"`
	BranchError   string   `json:"branchError,omitempty"`
	Tasks         []string `json:"tasks,omitempty"` // task records marked worktreeRemoved
	Message       string   `json:"message,omitempty"`
}

// BatchResult is the answer of the one-click safe removal.
type BatchResult struct {
	Removed []RemoveResult `json:"removed"`
	Failed  []FailedItem   `json:"failed"`
}

// FailedItem is one worktree a batch operation could not remove. Error,
// Detail and Code are the error response fields (apierr); Archive is the
// structured failure an error may expose (v1.43: failed archive command,
// exit code and log tail).
type FailedItem struct {
	Path    string         `json:"path"`
	Error   string         `json:"error"`
	Detail  string         `json:"detail,omitempty"`
	Code    string         `json:"code,omitempty"`
	Archive map[string]any `json:"archive,omitempty"`
}

// DetailedError is implemented by hook errors that can explain a failure in
// structured form without the worktrees package importing their package.
type DetailedError interface {
	error
	Detail() map[string]any
}

// PruneRepo is one repository's stale-record cleanup.
type PruneRepo struct {
	Repo    string   `json:"repo"`
	Name    string   `json:"name"`
	Removed []string `json:"removed"`
	Error   string   `json:"error,omitempty"`
}

// PruneResult is the answer of the confirmed stale-record cleanup.
type PruneResult struct {
	Repos        []PruneRepo  `json:"repos"`
	RemovedCount int          `json:"removedCount"`
	Failed       []FailedItem `json:"failed"`
	Rescued      []RescuedRef `json:"rescued"`
}

// RescuedRef is a ref created so that a stale record's HEAD commit stays
// reachable after its registration (and HEAD reflog) is gone.
type RescuedRef struct {
	Path   string `json:"path"`
	Ref    string `json:"ref"`
	Commit string `json:"commit"`
}

// PruneRequest clears the stale records the user confirmed (BG80-01).
// Rescue lists the confirmed paths whose unreferenced HEAD commit may be
// saved under refs/argo/rescue/ first; without it such a record is kept.
type PruneRequest struct {
	Project string
	Paths   []string
	Rescue  []string
}

// Remove validates and deletes one worktree. Without Force a worktree that is
// not safe returns *ForceRequired (the caller shows Entry first). A locked or
// running worktree is always refused; the main checkout is never removed.
func (s *Service) Remove(ctx context.Context, req RemoveRequest) (RemoveResult, error) {
	if req.Project == "" || req.Project == "all" {
		return RemoveResult{}, fmt.Errorf("%w：删除需要具体项目", ErrInvalid)
	}
	if strings.TrimSpace(req.Path) == "" || !filepath.IsAbs(req.Path) {
		return RemoveResult{}, fmt.Errorf("%w：需要绝对路径", ErrInvalid)
	}
	if s.opts.Store == nil {
		return RemoveResult{}, errors.New("worktrees: Store 未配置")
	}
	p, err := s.opts.Store.GetProject(req.Project)
	if err != nil {
		return RemoveResult{}, err
	}
	_, repos, _ := s.projectRepos([]workspace.Project{p})
	if len(repos) == 0 {
		return RemoveResult{}, ErrNotWorktree
	}
	lockTarget := req.Path
	if len(repos) == 1 {
		lockTarget = repos[0].Path
	}
	// Serialize with task-worktree creation and send/--again reuse. The lock
	// is taken before lookup: otherwise a start could add a checkout and
	// publish its task between our safety check and the deletion. When the
	// lock file itself is unusable, still run lookup first so a broken task
	// store keeps its actionable error; nothing is deleted without the lock.
	lockedKey := providers.WorktreeMutationLockKey(lockTarget)
	unlock, lockErr := providers.LockWorktreeMutationKey(lockedKey)
	defer func() {
		if unlock != nil {
			unlock()
		}
	}()
	repo, raw, entry, err := s.lookup(ctx, req.Project, req.Path)
	if err != nil {
		return RemoveResult{}, err
	}
	if lockErr != nil {
		return RemoveResult{}, fmt.Errorf("%w：无法锁定工作树变更，拒绝删除：%v", ErrTasksFail, lockErr)
	}
	if repoKey := providers.WorktreeMutationLockKey(repo.Path); repoKey != lockedKey {
		unlock()
		unlock = nil
		unlock, lockErr = providers.LockWorktreeMutationKey(repoKey)
		if lockErr != nil {
			return RemoveResult{}, fmt.Errorf("%w：无法锁定工作树变更，拒绝删除：%v", ErrTasksFail, lockErr)
		}
		lockedKey = repoKey
		repo, raw, entry, err = s.lookup(ctx, req.Project, req.Path)
		if err != nil {
			return RemoveResult{}, err
		}
		if providers.WorktreeMutationLockKey(repo.Path) != lockedKey {
			return RemoveResult{}, fmt.Errorf("%w：无法锁定工作树变更，拒绝删除", ErrTasksFail)
		}
	}
	if err := guardEntry(entry, req, req.ExpectedHead, req.Fingerprint); err != nil {
		return RemoveResult{}, err
	}
	if s.opts.BeforeRemove != nil {
		if err := s.opts.BeforeRemove(ctx, BeforeRemoveRequest{
			Project: req.Project, Repo: repo.Path, Path: raw.Path, Branch: raw.Branch, Force: req.Force,
		}); err != nil {
			return RemoveResult{}, fmt.Errorf("删除前钩子失败：%w", err)
		}
	}
	// WS-2 / WT-FD: the archive hook can run for a while. Re-read the complete
	// fingerprint (HEAD, files and non-Git work) and the adopted/reading guards.
	// Anything different from the confirmed entry keeps the checkout.
	_, _, fresh, freshErr := s.lookup(ctx, req.Project, req.Path)
	if freshErr != nil {
		return RemoveResult{}, freshErr
	}
	// Re-apply the complete refusal set, not just the fingerprint: the archive
	// can start a setup command, a Git status read can fail, a task check can
	// start, or an Agent/ordinary process can appear. The same guard is used
	// for the initial decision and for the background-task deletion paths.
	if err := guardEntry(fresh, req, entry.Head, entry.Fingerprint); err != nil {
		return RemoveResult{}, err
	}
	// BG150-01: a terminal or Agent opened here while the hook ran keeps the
	// worktree (files it wrote are caught by the fingerprint above). The same
	// recheck covers an Agent started outside Argo during the hook. New
	// ordinary occupants change the confirmation fingerprint above.
	if err := s.recheckTerminals(raw.Path); err != nil {
		return RemoveResult{}, err
	}
	if s.opts.DetachShared != nil {
		if err := gitx.CheckWorktreeID(raw.Path, entry.checkoutID); err != nil {
			return RemoveResult{}, err
		}
		if err := s.opts.DetachShared(raw.Path); err != nil {
			return RemoveResult{}, fmt.Errorf("共享路径解链失败，工作树未删除：%w", err)
		}
	}
	if err := gitx.CheckWorktreeID(raw.Path, entry.checkoutID); err != nil {
		return RemoveResult{}, err
	}
	args := []string{"worktree", "remove"}
	if req.Force {
		args = append(args, "--force")
	}
	args = append(args, "--", raw.Path)
	if _, err := gitx.Run(ctx, repo.Path, nil, args...); err != nil {
		return RemoveResult{}, fmt.Errorf("删除工作树失败：%w", err)
	}
	if s.opts.AfterRemove != nil {
		s.opts.AfterRemove(ctx, BeforeRemoveRequest{
			Project: req.Project, Repo: repo.Path, Path: raw.Path, Branch: raw.Branch, Force: req.Force,
		})
	}
	res := RemoveResult{Path: raw.Path, Branch: raw.Branch, Removed: true}
	// An unreadable process table was already shown as unknown in the listing;
	// a delete that forced through it says so in its own answer too.
	if entry.OccupantsUnknown || fresh.OccupantsUnknown {
		res.Message = "删除前没能读取工作树里的其他进程，是否有人正在使用未能判断"
	}
	note := func(msg string) {
		if res.Message != "" {
			res.Message += "；"
		}
		res.Message += msg
	}
	if ids, err := providers.MarkWorktreeRemoved(raw.Path); err != nil {
		note("工作树已删除，但更新任务记录失败：" + err.Error())
	} else {
		res.Tasks = ids
	}
	if req.DeleteBranch {
		deleted, why := s.deleteBranch(ctx, repo.Path, raw, entry)
		res.BranchDeleted = deleted
		res.BranchError = why
	}
	return res, nil
}

// entrySnapshot maps one Entry to the shared guard's input.
func entrySnapshot(e Entry, expectedHead, expectedFingerprint string) worktreeguard.Snapshot {
	occupants := make([]worktreeguard.Occupant, len(e.Occupants))
	for i, o := range e.Occupants {
		occupants[i] = worktreeguard.Occupant{PID: o.PID, Command: o.Command, Agent: o.Agent, Engine: o.Engine, Host: o.Host, IdleSeconds: o.IdleSeconds}
	}
	reasons := make([]string, len(e.KeepReasons))
	for i, r := range e.KeepReasons {
		reasons[i] = r.Label
	}
	return worktreeguard.Snapshot{
		Path: e.Path, Main: e.Main, Bare: e.Bare, Adopted: e.Adopted, Locked: e.Locked,
		Missing: e.Missing, Prunable: e.Prunable, Running: e.Running, CheckBusy: e.CheckBusy,
		Initializing: e.Initializing, SetupUnknown: e.setupUnknown, Error: e.Error,
		ProtectionError: e.ProtectionError, ProtectionReasons: reasons,
		Occupants: occupants, OccupantsUnknown: e.OccupantsUnknown,
		Head: e.Head, ExpectedHead: expectedHead, Fingerprint: e.Fingerprint, ExpectedFingerprint: expectedFingerprint,
		Safe: e.Safe, GitSafe: e.GitSafe, Stale: e.GitStale, Ignored: e.Ignored,
	}
}

func guardEntry(e Entry, req RemoveRequest, expectedHead, expectedFingerprint string) error {
	ref := worktreeguard.Check(entrySnapshot(e, expectedHead, expectedFingerprint), worktreeguard.Options{
		Force: req.Force, IgnoreProtection: req.IgnoreProtection, IgnoreOccupants: req.IgnoreOccupants,
		ConfirmIgnored: req.ConfirmIgnored, RequireStale: req.RequireStale,
	})
	if ref == nil {
		return nil
	}
	switch ref.Code {
	case worktreeguard.CodeMain:
		return ErrMainCheckout
	case worktreeguard.CodeBare:
		return fmt.Errorf("%w：裸工作树不能删除", ErrInvalid)
	case worktreeguard.CodeAdopted:
		return ErrAdopted
	case worktreeguard.CodeLocked:
		return ErrLocked
	case worktreeguard.CodeInvalid:
		return fmt.Errorf("%w：%s", ErrInvalid, ref.Message)
	case worktreeguard.CodeAgents, worktreeguard.CodeCheck:
		return fmt.Errorf("%w：%s", ErrRunning, ref.Message)
	case worktreeguard.CodeRunning:
		return ErrRunning
	case worktreeguard.CodeProtection:
		return fmt.Errorf("%w：%s", ErrProtection, ref.Message)
	case worktreeguard.CodeSetup:
		return ErrInitializing
	case worktreeguard.CodeSetupUnknown:
		return fmt.Errorf("%s，%w", ref.Message, ErrSetupUnknown)
	case worktreeguard.CodeError:
		return fmt.Errorf("%w：%s", ErrInvalid, ref.Message)
	case worktreeguard.CodeChanged:
		changed := &ChangedSinceConfirm{Entry: e}
		if expectedHead != "" && expectedHead != e.Head {
			changed.ExpectedHead, changed.ActualHead = expectedHead, e.Head
		}
		return changed
	case worktreeguard.CodeOccupants, worktreeguard.CodeProtectionReasons, worktreeguard.CodeForce, worktreeguard.CodeIgnored:
		return &ForceRequired{Entry: e}
	case worktreeguard.CodeNotStale:
		return ErrNotStale
	default:
		return fmt.Errorf("%s", ref.Message)
	}
}

// refuseRunning names the live Agent(s) when the entry holds an external one;
// Argo's own terminals keep the generic refusal.
func refuseRunning(e Entry) error {
	if agents := agentOccupants(e.Occupants); len(agents) > 0 {
		return fmt.Errorf("%w：外部 Agent %s 正在这个工作树里运行，先停止它或换一个工作树再删除", ErrRunning, occupantList(agents))
	}
	return ErrRunning
}

// recheckTerminals refuses a removal when a live terminal or Agent now covers
// path (BG150-01): one opened there while the archive hook ran.
func (s *Service) recheckTerminals(path string) error {
	terms, err := s.terminals()
	if err != nil {
		return fmt.Errorf("%w：%v", ErrTerminalsFail, err)
	}
	canon := paths.Canonical(path)
	for _, t := range terms {
		if t.Alive && coversCanon(t, canon) {
			return ErrRunning
		}
	}
	return nil
}

// deleteBranch removes only a branch that is merged into the entry's base and
// is not the base itself. `git branch -d` is used, so git refuses an unmerged
// or checked-out branch even if the entry became stale.
func (s *Service) deleteBranch(ctx context.Context, repo string, raw rawWorktree, e Entry) (bool, string) {
	if raw.Branch == "" || raw.Detached {
		return false, "分离 HEAD，没有分支可删"
	}
	if raw.Branch == e.Base {
		return false, "这是基准分支，保留"
	}
	if !e.Merged {
		return false, "分支未合入 base，保留"
	}
	// The removal hook can move even a merged branch to another merged tip.
	tip, target, err := gitx.BranchTip(ctx, repo, raw.Branch, e.checkoutID)
	if err != nil {
		return false, "无法核对分支，保留：" + err.Error()
	}
	if tip == "" || tip != raw.Head || target != "" {
		return false, "工作树删除后分支已变化，保留"
	}
	if _, err := gitx.Run(ctx, repo, nil, "branch", "-d", "--", raw.Branch); err != nil {
		return false, "git 拒绝删除分支：" + err.Error()
	}
	return true, ""
}

// BatchOptions selects what RemoveSafe deletes. Every option only narrows the
// safe set.
type BatchOptions struct {
	DeleteBranch bool
	// IncludeIgnored: the user confirmed the separate deletion of safe
	// worktrees that hold .gitignore-matched files.
	IncludeIgnored bool
	// StaleOnly: only Stale entries (「陈旧可删」), re-checked at removal.
	StaleOnly bool
	// Paths are the worktrees the user saw and confirmed (required). Nothing
	// outside this set is removed, even if it is safe by now.
	Paths []string
	// ExpectedHeads names the exact HEAD reviewed for every path. It is
	// mandatory: a branch moved after confirmation is reported and kept.
	ExpectedHeads map[string]string
}

// RemoveSafe deletes the confirmed worktrees (o.Paths) that are still safe.
// Entries are re-validated one by one; a listed worktree that became dirty,
// busy, not stale (StaleOnly) or now holds .gitignore-matched files without
// IncludeIgnored is reported in Failed and never forced. A worktree outside
// o.Paths is never touched (WS-1): the user confirmed a list, not a rule.
func (s *Service) RemoveSafe(ctx context.Context, project string, o BatchOptions) (BatchResult, error) {
	if len(o.Paths) == 0 {
		return BatchResult{}, fmt.Errorf("%w：批量删除需要确认过的工作树路径", ErrInvalid)
	}
	wanted := map[string]bool{}
	expected := map[string]string{}
	for _, p := range o.Paths {
		if strings.TrimSpace(p) == "" || !filepath.IsAbs(p) {
			return BatchResult{}, fmt.Errorf("%w：需要绝对路径：%q", ErrInvalid, p)
		}
		head := o.ExpectedHeads[p]
		if head == "" {
			return BatchResult{}, fmt.Errorf("%w：批量删除需要每个工作树确认时的 expectedHead：%q", ErrInvalid, p)
		}
		wanted[paths.Canonical(p)] = true
		expected[paths.Canonical(p)] = head
	}
	for p := range o.ExpectedHeads {
		if !wanted[paths.Canonical(p)] {
			return BatchResult{}, fmt.Errorf("%w：expectedHead 的路径不在确认清单里：%q", ErrInvalid, p)
		}
	}
	list, err := s.list(ctx, project, listOptions{onlyPaths: wanted, skipExtras: true, skipMeasure: true})
	if err != nil {
		return BatchResult{}, err
	}
	out := BatchResult{Removed: []RemoveResult{}, Failed: []FailedItem{}}
	found := map[string]bool{}
	for _, e := range list.Worktrees {
		key := paths.Canonical(e.Path)
		if !wanted[key] {
			continue
		}
		found[key] = true
		var refuse string
		switch {
		case e.Adopted:
			refuse = ErrAdopted.Error()
		case expected[key] != e.Head:
			refuse = (&ChangedSinceConfirm{Entry: e, ExpectedHead: expected[key], ActualHead: e.Head}).Error()
		case !e.Safe:
			refuse = "不再可以安全删除：" + e.Unremovable
		case o.StaleOnly && !e.Stale:
			refuse = ErrNotStale.Error()
		case e.Ignored > 0 && !o.IncludeIgnored:
			refuse = fmt.Sprintf("包含 %d 个被 .gitignore 忽略的文件，需要单独确认", e.Ignored)
		}
		if refuse != "" {
			item := FailedItem{Path: e.Path, Error: refuse}
			if expected[key] != e.Head {
				item.Code = "worktree_changed"
			}
			out.Failed = append(out.Failed, item)
			continue
		}
		res, err := s.Remove(ctx, RemoveRequest{
			Project: project, Path: e.Path, DeleteBranch: o.DeleteBranch, ConfirmIgnored: e.Ignored > 0,
			RequireStale: o.StaleOnly, ExpectedHead: expected[key], Fingerprint: e.Fingerprint,
		})
		if err != nil {
			body := apierr.BodyOf(err)
			item := FailedItem{Path: e.Path, Error: body.Error, Detail: body.Detail, Code: body.Code}
			var detailed DetailedError
			if errors.As(err, &detailed) {
				item.Archive = detailed.Detail()
			}
			out.Failed = append(out.Failed, item)
			continue
		}
		out.Removed = append(out.Removed, res)
	}
	for _, p := range o.Paths {
		if key := paths.Canonical(p); !found[key] {
			found[key] = true
			out.Failed = append(out.Failed, FailedItem{Path: p, Error: ErrNotWorktree.Error()})
		}
	}
	return out, nil
}

// Prune clears the confirmed stale records one by one with `git worktree
// remove` (never a repository-wide `git worktree prune`). Each path is
// re-read under the worktree lock: it must still be a prunable registration
// whose directory is gone. A record whose HEAD commit no branch, tag, remote
// or Argo ref contains is kept unless its path is in Rescue, in which case
// refs/argo/rescue/<name>-<sha> is created first. Stale records outside
// Paths are not touched.
func (s *Service) Prune(ctx context.Context, req PruneRequest) (PruneResult, error) {
	if req.Project == "" || req.Project == "all" {
		return PruneResult{}, fmt.Errorf("%w：清理失效记录需要具体项目", ErrInvalid)
	}
	if len(req.Paths) == 0 {
		return PruneResult{}, fmt.Errorf("%w：清理失效记录需要确认过的路径", ErrInvalid)
	}
	wanted, rescue := map[string]bool{}, map[string]bool{}
	for _, p := range req.Paths {
		if strings.TrimSpace(p) == "" || !filepath.IsAbs(p) {
			return PruneResult{}, fmt.Errorf("%w：需要绝对路径：%q", ErrInvalid, p)
		}
		wanted[paths.Canonical(p)] = true
	}
	for _, p := range req.Rescue {
		if !wanted[paths.Canonical(p)] {
			return PruneResult{}, fmt.Errorf("%w：保存提交的路径不在清理清单里：%q", ErrInvalid, p)
		}
		rescue[paths.Canonical(p)] = true
	}
	list, err := s.selectedProjects(req.Project)
	if err != nil {
		return PruneResult{}, err
	}
	_, repos, _ := s.projectRepos(list)
	adopted, err := s.opts.Store.AdoptedWorktreePaths()
	if err != nil {
		return PruneResult{}, err
	}
	if adopted == nil {
		adopted = map[string]bool{}
	}
	tasks, err := providers.ListTasks()
	if err != nil {
		return PruneResult{}, fmt.Errorf("%w：%v", ErrTasksFail, err)
	}
	tasksByRepo := map[string][]providers.TaskMeta{}
	for _, t := range tasks {
		w := t.Worktree
		if w == nil {
			continue
		}
		if w.Adopted && w.Path != "" {
			adopted[paths.Canonical(w.Path)] = true
		}
		if w.RemovedAt != nil || w.Repo == "" || w.Path == "" {
			continue
		}
		repoKey := paths.Canonical(w.Repo)
		tasksByRepo[repoKey] = append(tasksByRepo[repoKey], t)
	}
	out := PruneResult{Repos: []PruneRepo{}, Failed: []FailedItem{}, Rescued: []RescuedRef{}}
	done := map[string]bool{}
	for _, repo := range repos {
		item := PruneRepo{Repo: repo.Path, Name: repo.Name, Removed: []string{}}
		raws, err := listRaw(ctx, repo.Path)
		if err != nil {
			item.Error = err.Error()
			out.Repos = append(out.Repos, item)
			continue
		}
		registered := map[string]bool{}
		for _, raw := range raws {
			key := paths.Canonical(raw.Path)
			registered[key] = true
			if raw.Main || !wanted[key] || done[key] {
				continue
			}
			done[key] = true
			saved, err := s.pruneOne(ctx, req.Project, repo, raw.Path, rescue[key], adopted)
			if saved != nil {
				out.Rescued = append(out.Rescued, *saved)
			}
			if err != nil {
				out.Failed = append(out.Failed, FailedItem{Path: raw.Path, Error: err.Error()})
				continue
			}
			item.Removed = append(item.Removed, raw.Path)
		}
		// A worktree removed by hand with `git worktree remove` leaves no
		// registration, but its task record still points at a path that no
		// longer exists. Mark those too so send/--again no longer dead-ends.
		// This only writes Argo's task metadata, never Git state.
		repoKey := paths.Canonical(repo.Path)
		for _, t := range tasksByRepo[repoKey] {
			w := t.Worktree
			key := paths.Canonical(w.Path)
			if registered[key] || done[key] {
				continue
			}
			if _, err := os.Lstat(w.Path); !errors.Is(err, os.ErrNotExist) {
				continue // still present (or unreadable: fail closed)
			}
			if adopted[key] {
				done[key] = true
				if wanted[key] {
					out.Failed = append(out.Failed, FailedItem{Path: w.Path, Error: ErrAdopted.Error()})
				}
				continue
			}
			marked, err := markMissingTaskWorktree(repo.Path, w.Path)
			done[key] = true
			if err != nil {
				if wanted[key] {
					out.Failed = append(out.Failed, FailedItem{Path: w.Path, Error: err.Error()})
				} else if item.Error == "" {
					item.Error = err.Error()
				} else {
					item.Error = item.Error + "；" + err.Error()
				}
				continue
			}
			if !marked {
				if wanted[key] {
					out.Failed = append(out.Failed, FailedItem{Path: w.Path, Error: ErrNotStaleRecord.Error()})
				}
				continue
			}
			if wanted[key] {
				item.Removed = append(item.Removed, w.Path)
			}
		}
		out.RemovedCount += len(item.Removed)
		out.Repos = append(out.Repos, item)
	}
	for _, p := range req.Paths {
		if !done[paths.Canonical(p)] {
			done[paths.Canonical(p)] = true
			out.Failed = append(out.Failed, FailedItem{Path: p, Error: ErrNotWorktree.Error()})
		}
	}
	return out, nil
}

// markMissingTaskWorktree verifies under repo's mutation lock that path is
// still absent on disk before recording removed_at on its task metadata.
// It returns marked=false, err=nil when path reappeared (or could not be
// confirmed absent) by the time the lock was acquired.
func markMissingTaskWorktree(repoPath, path string) (bool, error) {
	unlock, err := providers.LockWorktreeMutation(repoPath)
	if err != nil {
		return false, fmt.Errorf("%w：无法锁定工作树变更：%v", ErrTasksFail, err)
	}
	defer unlock()
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if _, err := providers.MarkWorktreeRemoved(path); err != nil {
		return false, fmt.Errorf("标记任务记录失败：%w", err)
	}
	return true, nil
}

// pruneOne re-reads one confirmed record under the worktree lock and removes
// only its own registration. It returns the rescue ref it created, if any.
func (s *Service) pruneOne(ctx context.Context, project string, repo repoRef, path string, mayRescue bool, adopted map[string]bool) (*RescuedRef, error) {
	unlock, err := providers.LockWorktreeMutation(repo.Path)
	if err != nil {
		return nil, fmt.Errorf("%w：无法锁定工作树变更：%v", ErrTasksFail, err)
	}
	defer unlock()
	raws, err := listRaw(ctx, repo.Path)
	if err != nil {
		return nil, err
	}
	want := paths.Canonical(path)
	var raw *rawWorktree
	for i := range raws {
		if paths.Canonical(raws[i].Path) == want {
			raw = &raws[i]
		}
	}
	switch {
	case raw == nil:
		return nil, ErrNotWorktree
	case raw.Main:
		return nil, ErrMainCheckout
	case raw.Locked:
		return nil, ErrLocked
	case adopted[want]:
		return nil, ErrAdopted
	}
	// Only a record whose directory is gone is cleared. git also calls a
	// registration prunable when the directory is back without its .git file
	// (a remounted disk, a recreated folder); that one is kept too.
	if _, err := os.Lstat(raw.Path); !errors.Is(err, os.ErrNotExist) {
		return nil, ErrNotStaleRecord
	}
	var saved *RescuedRef
	if raw.Head != "" {
		reachable, err := headReachable(ctx, repo.Path, raw.Head)
		if err != nil {
			return nil, fmt.Errorf("无法判断提交 %s 是否还有引用，未清理：%w", short(raw.Head), err)
		}
		if !reachable {
			if !mayRescue {
				return nil, fmt.Errorf("%w（%s）", ErrUnreferenced, short(raw.Head))
			}
			ref := rescueRef(raw.Path, raw.Head)
			if _, err := gitx.Run(ctx, repo.Path, nil, "update-ref", "-m", "argo: rescue before pruning "+raw.Path, ref, raw.Head, ""); err != nil {
				return nil, fmt.Errorf("保存提交失败，未清理：%w", err)
			}
			saved = &RescuedRef{Path: raw.Path, Ref: ref, Commit: raw.Head}
		}
	}
	if _, err := gitx.Run(ctx, repo.Path, nil, "worktree", "remove", "--", raw.Path); err != nil {
		return saved, fmt.Errorf("清理失效记录失败：%w", err)
	}
	if s.opts.AfterRemove != nil {
		s.opts.AfterRemove(ctx, BeforeRemoveRequest{Project: project, Repo: repo.Path, Path: raw.Path})
	}
	if _, err := providers.MarkWorktreeRemoved(raw.Path); err != nil {
		return saved, fmt.Errorf("已清理，但标记任务记录失败：%w", err)
	}
	return saved, nil
}

// headReachable reports whether a branch, tag, remote-tracking or Argo ref
// contains commit. Other worktrees' detached HEADs do not count: they can go
// the same way.
func headReachable(ctx context.Context, repo, commit string) (bool, error) {
	out, err := gitTrim(ctx, repo, "for-each-ref", "--count=1", "--format=%(refname)", "--contains", commit,
		"refs/heads", "refs/tags", "refs/remotes", "refs/argo")
	if err != nil {
		return false, err
	}
	return out != "", nil
}

// rescueRef is refs/argo/rescue/<worktree name>-<sha8>; the name keeps only
// characters every ref accepts.
func rescueRef(path, commit string) string {
	return RescuePrefix + rescueDirName(path) + "-" + short(commit)
}

// rescueDirName is the worktree directory's name as a ref component.
func rescueDirName(path string) string {
	name := strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' {
			return r
		}
		return '-'
	}, filepath.Base(path))
	name = strings.Trim(name, "-")
	if name == "" {
		name = "worktree"
	}
	return name
}

func short(commit string) string {
	if len(commit) > 8 {
		return commit[:8]
	}
	return commit
}

// FindProject returns the Project whose repository owns path. It is used by
// the CLI when --project is omitted; an ambiguous path is an explicit error.
func (s *Service) FindProject(ctx context.Context, path string) (string, error) {
	if s.opts.Store == nil {
		return "", errors.New("worktrees: Store 未配置")
	}
	projects, err := s.opts.Store.Projects()
	if err != nil {
		return "", err
	}
	want := paths.Canonical(path)
	var found []string
	for _, p := range projects {
		_, repos, _ := s.projectRepos([]workspace.Project{p})
		for _, repo := range repos {
			raws, err := listRaw(ctx, repo.Path)
			if err != nil {
				continue
			}
			for _, raw := range raws {
				if paths.Canonical(raw.Path) == want {
					found = append(found, p.ID)
					break
				}
			}
			if len(found) > 0 && found[len(found)-1] == p.ID {
				break
			}
		}
	}
	switch len(found) {
	case 0:
		return "", ErrNotWorktree
	case 1:
		return found[0], nil
	default:
		return "", fmt.Errorf("%w：多个项目都包含这个工作树，请用 --project 指定", ErrInvalid)
	}
}

// ListPrunable returns the prunable or missing non-main worktrees of the
// selected Project(s) without reading status, sizes, occupants, terminals or
// protections. Results are sorted stably by (Repo, Path).
func (s *Service) ListPrunable(ctx context.Context, projectID string) ([]Entry, error) {
	if s.opts.Store == nil {
		return nil, errors.New("worktrees: Store 未配置")
	}
	list, err := s.selectedProjects(projectID)
	if err != nil {
		return nil, err
	}
	_, repos, _ := s.projectRepos(list)
	type candidate struct {
		repo    repoRef
		raw     rawWorktree
		stat    os.FileInfo
		statErr error
		missing bool
	}
	var jobs []candidate
	for _, repo := range repos {
		raws, err := listRaw(ctx, repo.Path)
		if err != nil {
			continue
		}
		for _, raw := range raws {
			if raw.Main {
				continue
			}
			st, statErr := os.Stat(raw.Path)
			missing := errors.Is(statErr, os.ErrNotExist)
			if !raw.Prunable && !missing {
				continue
			}
			jobs = append(jobs, candidate{
				repo:    repo,
				raw:     raw,
				stat:    st,
				statErr: statErr,
				missing: missing,
			})
		}
	}
	entries := make([]Entry, len(jobs))
	sem := make(chan struct{}, describeWorkers)
	var wg sync.WaitGroup
	for i, j := range jobs {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer func() { <-sem; wg.Done() }()
			e := Entry{
				Repo:         j.repo.Path,
				RepoName:     j.repo.Name,
				ProjectIDs:   j.repo.ProjectIDs,
				ProjectNames: j.repo.ProjectNames,
				Path:         filepath.Clean(j.raw.Path),
				Branch:       j.raw.Branch,
				Head:         j.raw.Head,
				Main:         j.raw.Main,
				Detached:     j.raw.Detached,
				Bare:         j.raw.Bare,
				Locked:       j.raw.Locked,
				LockReason:   j.raw.LockReason,
				Prunable:     j.raw.Prunable,
				PruneReason:  j.raw.PruneReason,
				Missing:      j.missing,
				Associations: []Association{},
			}
			if j.statErr == nil && j.stat != nil {
				e.DirModified = j.stat.ModTime().UTC()
			} else if j.statErr != nil && !j.missing {
				e.Error = j.statErr.Error()
			}
			if j.raw.Head != "" {
				if ok, err := headReachable(ctx, j.repo.Path, j.raw.Head); err != nil || !ok {
					e.Unreferenced = true
				}
			}
			entries[i] = e
		}()
	}
	wg.Wait()
	sort.SliceStable(entries, func(i, j int) bool {
		if entries[i].Repo != entries[j].Repo {
			return entries[i].Repo < entries[j].Repo
		}
		return entries[i].Path < entries[j].Path
	})
	return entries, nil
}

// lookup finds path among the Project's repositories. It never resolves
// arbitrary directories: the path must be one of git's own worktree entries.
func (s *Service) lookup(ctx context.Context, projectID, path string) (repoRef, rawWorktree, Entry, error) {
	if s.opts.Store == nil {
		return repoRef{}, rawWorktree{}, Entry{}, errors.New("worktrees: Store 未配置")
	}
	p, err := s.opts.Store.GetProject(projectID)
	if err != nil {
		return repoRef{}, rawWorktree{}, Entry{}, err
	}
	_, repos, saved := s.projectRepos([]workspace.Project{p})
	tasks, tasksErr := providers.ListTasks()
	tasksByPath := tasksForPath(tasks)
	taskMatcher := providers.NewTaskWorktreeMatcher(tasks)
	terminals, terr := s.terminals()
	aliveTerms := canonicalTerminals(terminals)
	adopted, err := s.opts.Store.AdoptedWorktreePaths()
	if err != nil {
		return repoRef{}, rawWorktree{}, Entry{}, err
	}
	want := paths.Canonical(path)
	for _, repo := range repos {
		raws, err := listRaw(ctx, repo.Path)
		if err != nil {
			continue
		}
		for _, raw := range raws {
			if paths.Canonical(raw.Path) != want {
				continue
			}
			baseName, baseCommit, _ := s.repoBase(ctx, repo.Path)
			protection := Protection{}
			if s.opts.Protect != nil {
				key := protectionKey(raw.Path)
				protection = s.opts.Protect(ctx, []string{key})[key]
			}
			occ := s.scanOccupants(ctx, []string{filepath.Clean(raw.Path)}, terminals, tasksByPath, taskMatcher)
			entry := s.describe(ctx, repo, raw, baseName, baseCommit, tasksByPath, taskMatcher, aliveTerms, terr, tasksErr != nil, occ, protection, adopted, saved, nil, nil)
			if terr != nil && !raw.Main {
				return repo, raw, entry, fmt.Errorf("%w：%v", ErrTerminalsFail, terr)
			}
			if tasksErr != nil && !raw.Main {
				return repo, raw, entry, fmt.Errorf("%w：%v", ErrTasksFail, tasksErr)
			}
			return repo, raw, entry, nil
		}
	}
	return repoRef{}, rawWorktree{}, Entry{}, ErrNotWorktree
}
