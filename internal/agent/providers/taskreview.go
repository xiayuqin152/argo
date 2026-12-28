package providers

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"

	"loom/internal/agent/model"
	"loom/internal/control"
	"loom/internal/gitx"
	"loom/internal/paths"
	"loom/internal/statefile"
)

// The LD's review state of a task family (UT-09): pending, changes (sent
// back), accepted (at a head + tree SHA) or merged (by a commit). By default
// it is a record rather than a gate unless `task merge --require-reviewed` is
// explicitly requested. It lives in the family's first execution directory as
// review.json; review notes are copied beside it so the next send attaches
// exactly what was reviewed.

const (
	ReviewPending  = "pending"
	ReviewChanges  = "changes"
	ReviewAccepted = "accepted"
	ReviewMerged   = "merged"
)

// TaskReviewNotes is a notes file given to `task review --notes`, sent once
// with the family's next send/answer.
type TaskReviewNotes struct {
	Source   string `json:"source"`
	SHA256   string `json:"sha256"`
	Attached string `json:"attached,omitempty"` // the execution that carried them
}

// TaskReview is a family's review record.
type TaskReview struct {
	State   string           `json:"state"`
	Head    string           `json:"head,omitempty"`
	TreeSHA string           `json:"tree_sha,omitempty"`
	Merge   string           `json:"merge,omitempty"`
	Into    string           `json:"into,omitempty"` // the checkout it was merged into
	Notes   *TaskReviewNotes `json:"notes,omitempty"`
	At      time.Time        `json:"at"`
}

// A state change or merge advances At. Keep the original submission time
// on disk when it differs, without changing the public review format.
type taskReviewFile struct {
	TaskReview
	NotesAt time.Time `json:"notes_at,omitzero"`
}

// maxReviewNotes bounds a notes file; review notes are a message, not a log.
const maxReviewNotes = 1 << 20

func reviewUsage(format string, a ...any) error {
	return &control.Error{Msg: fmt.Sprintf(format, a...), Code: control.CodeUsage}
}

// ReadTaskReview reads a family's review record; nil when it has none.
func ReadTaskReview(family string) (*TaskReview, error) {
	r, err := readTaskReview(family, false)
	if r == nil {
		return nil, err
	}
	return &r.TaskReview, nil
}

// Writers settle an interrupted replacement under the family lock before
// overwriting its staged record. Readers can use the same verified snapshot.
func readTaskReview(family string, settle bool) (*taskReviewFile, error) {
	path, err := TaskFile(family, "review.json")
	if err != nil {
		return nil, err
	}
	r, err := readTaskReviewAt(path)
	if err != nil {
		return nil, err
	}
	staged, err := readTaskReviewAt(path + ".tmp")
	if err != nil || staged == nil || staged.Notes == nil ||
		r != nil && r.Notes != nil && r.Notes.SHA256 == staged.Notes.SHA256 {
		return r, nil // the staged record alone has not replaced the notes
	}
	b, err := readReviewFile(reviewNotesPath(path), maxReviewNotes+1)
	if err != nil || !matchesReviewNotes(b, staged.Notes.SHA256) {
		return r, nil
	}
	if settle {
		if err := publishTaskReview(path); err != nil {
			return nil, err
		}
	}
	return staged, nil
}

func readTaskReviewAt(path string) (*taskReviewFile, error) {
	b, err := readReviewFile(path, 0)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var r taskReviewFile
	if err := json.Unmarshal(b, &r); err != nil {
		return nil, fmt.Errorf("审查记录 %s 读取失败：%v", path, err)
	}
	if r.Notes != nil && r.NotesAt.IsZero() {
		r.NotesAt = r.At
	}
	return &r, nil
}

func reviewNotesPath(reviewPath string) string {
	return filepath.Join(filepath.Dir(reviewPath), "review-notes.md")
}

func publishTaskReview(path string) error {
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer dir.Close()
	if err := os.Rename(path+".tmp", path); err != nil {
		return err
	}
	return dir.Sync()
}

func (r taskReviewFile) write(family string, notes []byte) error {
	path, err := TaskFile(family, "review.json")
	if err != nil {
		return err
	}
	if r.Notes == nil || r.NotesAt.Equal(r.At) {
		r.NotesAt = time.Time{}
	}
	b, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	// Stage the record before replacing pending notes. Replace both files
	// by name so a preexisting link never turns into a write to its target.
	tmp := path + ".tmp"
	if err := statefile.WriteAtomic(tmp, b); err != nil {
		return err
	}
	if notes != nil {
		if err := statefile.WriteAtomic(reviewNotesPath(path), notes); err != nil {
			os.Remove(tmp) // the old copy is still in place
			return err
		}
	}
	return publishTaskReview(path)
}

// ReviewChange is one `task review` call. Empty fields keep their value,
// except that a changed head retires the previous merge and its target unless
// merge is explicitly supplied again.
type ReviewChange struct {
	State, Head, Merge, Notes string
}

// SetTaskReview records the review state of the family execution id belongs
// to. accepted without a head takes the family branch's tip; a notes file is
// copied and replaces notes that were not sent yet.
func SetTaskReview(id string, c ReviewChange) (TaskReview, error) {
	cap, err := callerTaskCapReadOnly()
	if err != nil {
		return TaskReview{}, err
	}
	if err := cap.checkReadonlyMutation("修改审查记录"); err != nil {
		return TaskReview{}, err
	}
	auth, err := callerTaskTeamAuth()
	if err != nil {
		return TaskReview{}, err
	}
	var preTarget TaskMeta
	if auth.scoped {
		preTarget, err = auth.authorizeTaskReadOnly(id)
		if err != nil {
			return TaskReview{}, err
		}
	} else if cap.restricted() {
		preTarget, err = ReadTaskReadOnly(id)
		if err != nil {
			return TaskReview{}, err
		}
	}
	if cap.restricted() {
		if err := cap.checkTargetAutonomy("修改审查记录", preTarget); err != nil {
			return TaskReview{}, err
		}
	}
	var roTasks []TaskMeta
	if auth.scoped || cap.restricted() {
		roTasks, err = ListTasksReadOnly()
		if err != nil {
			return TaskReview{}, err
		}
		roByID := make(map[string]TaskMeta, len(roTasks))
		for _, rt := range roTasks {
			roByID[rt.ID] = rt
		}
		for _, r := range familyRounds(roTasks, FamilyID(preTarget)) {
			if err := auth.authorizeTaskRecord(r, roByID, false); err != nil {
				return TaskReview{}, err
			}
			if err := cap.checkTargetAutonomy("修改审查记录", r); err != nil {
				return TaskReview{}, err
			}
		}
	}
	t, err := ReadTask(id)
	if err != nil {
		return TaskReview{}, err
	}
	if err := auth.authorizeTaskRecord(t, nil, false); err != nil {
		return TaskReview{}, err
	}
	if err := cap.checkTargetAutonomy("修改审查记录", t); err != nil {
		return TaskReview{}, err
	}
	family := FamilyID(t)
	switch c.State {
	case ReviewPending, ReviewChanges, ReviewAccepted, ReviewMerged:
	default:
		return TaskReview{}, reviewUsage("--state 只能是 pending、changes、accepted、merged")
	}
	var w *TaskWorktree
	if c.Head != "" || c.Merge != "" || c.State == ReviewAccepted {
		tasks := roTasks
		if !auth.scoped && !cap.restricted() {
			tasks, err = ListTasks()
			if err != nil {
				return TaskReview{}, err
			}
		}
		for _, r := range familyRounds(tasks, family) {
			if err := auth.authorizeRun("task", r.ID, r.Run); err != nil {
				return TaskReview{}, err
			}
			if err := cap.checkTargetAutonomy("修改审查记录", r); err != nil {
				return TaskReview{}, err
			}
			if r.Worktree != nil {
				w = r.Worktree
			}
		}
	}
	commit := func(flag, ref string) (string, error) {
		if ref == "" {
			return "", nil
		}
		if w == nil {
			return "", reviewUsage("任务没有工作树，%s 无从核对", flag)
		}
		sha, err := gitTrim(w.Repo, "rev-parse", "--verify", "--quiet", "--end-of-options", ref+"^{commit}")
		if err != nil || sha == "" {
			return "", reviewUsage("%s %q 不是仓库 %s 里的提交", flag, ref, w.Repo)
		}
		return sha, nil
	}
	var out taskReviewFile
	err = withTaskLock(family, func() error {
		if auth.scoped || cap.restricted() {
			curTask, err := ReadTaskReadOnly(id)
			if err != nil {
				return err
			}
			if err := auth.authorizeTaskRecord(curTask, nil, false); err != nil {
				return err
			}
			if err := cap.checkTargetAutonomy("修改审查记录", curTask); err != nil {
				return err
			}
			if family != id {
				if famTask, err := ReadTaskReadOnly(family); err == nil {
					if err := auth.authorizeTaskRecord(famTask, nil, false); err != nil {
						return err
					}
					if err := cap.checkTargetAutonomy("修改审查记录", famTask); err != nil {
						return err
					}
				} else if !errors.Is(err, os.ErrNotExist) {
					return err
				}
			}
			if cap.restricted() || auth.enforceSubtree {
				lockedTasks, err := ListTasksReadOnly()
				if err != nil {
					return err
				}
				lockedByID := make(map[string]TaskMeta, len(lockedTasks))
				for _, lt := range lockedTasks {
					lockedByID[lt.ID] = lt
				}
				for _, r := range familyRounds(lockedTasks, family) {
					if err := auth.authorizeTaskRecord(r, lockedByID, false); err != nil {
						return err
					}
					if err := cap.checkTargetAutonomy("修改审查记录", r); err != nil {
						return err
					}
				}
			}
		}
		cur, err := readTaskReview(family, true)
		if err != nil {
			return err
		}
		if cur != nil {
			out = *cur
		}
		previousHead := out.Head
		out.State, out.At = c.State, time.Now().UTC()
		if c.Head == "" && c.State == ReviewAccepted && w != nil {
			c.Head = "refs/heads/" + w.Branch
		}
		if sha, err := commit("--head", c.Head); err != nil {
			return err
		} else if sha != "" {
			tree, terr := gitTreeSHA(w.Repo, sha)
			if terr != nil {
				return reviewUsage("读取提交 %s 的 tree SHA 失败：%v", sha, terr)
			}
			out.Head = sha
			out.TreeSHA = tree
		}
		if sha, err := commit("--merge", c.Merge); err != nil {
			return err
		} else if sha != "" {
			out.Merge = sha
		}
		if out.Head != previousHead && c.Merge == "" {
			// An earlier merge stays evidence for that earlier revision; it
			// must not be presented as this newly accepted revision's merge.
			out.Merge, out.Into = "", ""
		}
		var notes []byte
		if c.Notes != "" {
			var n *TaskReviewNotes
			n, notes, err = loadReviewNotes(c.Notes)
			if err != nil {
				return err
			}
			out.Notes, out.NotesAt = n, out.At
		}
		return out.write(family, notes)
	})
	return out.TaskReview, err
}

// An explicit --notes path may be a symlink. Keep the supplied path in
// the receipt, and hash exactly the bytes that will be copied.
func loadReviewNotes(src string) (*TaskReviewNotes, []byte, error) {
	abs, err := filepath.Abs(src)
	if err != nil {
		return nil, nil, reviewUsage("--notes 路径无效：%v", err)
	}
	real, err := filepath.EvalSymlinks(src)
	if err != nil {
		return nil, nil, reviewUsage("--notes 读不了：%v", err)
	}
	b, err := readReviewFile(real, maxReviewNotes+1)
	if err != nil {
		return nil, nil, reviewUsage("--notes 读不了：%v", err)
	}
	if len(b) > maxReviewNotes {
		return nil, nil, reviewUsage("--notes 超过 1 MiB")
	}
	if len(bytes.TrimSpace(b)) == 0 {
		return nil, nil, reviewUsage("--notes 是空文件")
	}
	sum := sha256.Sum256(b)
	return &TaskReviewNotes{Source: abs, SHA256: hex.EncodeToString(sum[:])}, b, nil
}

// Read only regular files. History needs just the prefix, and both copies
// of a notes file use the same size limit.
func readReviewFile(src string, limit int) ([]byte, error) {
	f, err := paths.OpenRegular(src, os.O_RDONLY, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if limit > 0 {
		return io.ReadAll(io.LimitReader(f, int64(limit)))
	}
	return io.ReadAll(f)
}

func matchesReviewNotes(b []byte, sha string) bool {
	sum := sha256.Sum256(b)
	return len(b) <= maxReviewNotes && hex.EncodeToString(sum[:]) == sha
}

// A send either carries the prefix or repairs a previous carrier's receipt.
// Keep the selected record intact for comparison under the write lock.
type reviewDelivery struct {
	notes              TaskReviewNotes
	submitted, created time.Time
	prefix, carrier    string
}

func pendingReviewNotes(orig TaskMeta, tasks []TaskMeta) (*reviewDelivery, error) {
	family := FamilyID(orig)
	path, err := TaskFile(family, "review.json")
	if err != nil {
		return nil, err
	}
	// Historical executions can outlive their first round. Do not create
	// a lock file just to check for an absent review.
	_, err = os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		_, err = os.Lstat(path + ".tmp")
	}
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	copyPath := reviewNotesPath(path)
	var d *reviewDelivery
	var b []byte
	err = withTaskReadLock(family, func() error {
		r, err := readTaskReview(family, false)
		if err != nil || r == nil || r.Notes == nil {
			return err
		}
		if id := r.Notes.Attached; id != "" && !undeliveredReviewAttachment(tasks, family, id) {
			return nil
		}
		// Date the successor under the same lock as the copy. A concurrent
		// resubmission of identical notes must come after it in history.
		d = &reviewDelivery{notes: *r.Notes, submitted: r.NotesAt, created: time.Now().UTC()}
		b, err = readReviewFile(copyPath, maxReviewNotes+1)
		if err != nil {
			return fmt.Errorf("审查意见 %s 读取失败：%v", copyPath, err)
		}
		return nil
	})
	if err != nil || d == nil {
		return nil, err
	}
	if !matchesReviewNotes(b, d.notes.SHA256) {
		return nil, fmt.Errorf("审查意见 %s 与记录的 sha256 不一致；重新 argo task review --notes", copyPath)
	}
	prefix := func(source string) string {
		return fmt.Sprintf("审查意见（argo task review --notes %s，sha256 %s）：\n%s\n\n---\n", source, d.notes.SHA256[:12], b)
	}
	source := d.notes.Source
	var legacy string
	if strings.ContainsFunc(source, unicode.IsControl) || strings.ContainsAny(source, "\u2028\u2029") {
		// Earlier releases interpolated the raw path, even across lines.
		if orig.Created.After(d.submitted) {
			legacy = prefix(source)
		}
		source = strconv.Quote(source)
	}
	d.prefix = prefix(source)
	if orig.Created.After(d.submitted) {
		d.carrier, err = reviewNotesCarrier(familyRounds(tasks, family), d.submitted, d.prefix, legacy)
		if err != nil {
			return nil, err
		}
		if d.carrier != "" {
			d.prefix = ""
		}
	}
	return d, nil
}

// A saved prompt can outlive a failed, cancelled or interrupted launch.
func reviewUndelivered(t TaskMeta) bool {
	return t.RunnerPID == 0 && (t.Status == TaskFailed || t.Status == TaskCancelled || t.Status == TaskCrashed)
}

// A queued send records its attachment before dispatch. Retry if that same
// execution ended before starting a runner.
func undeliveredReviewAttachment(tasks []TaskMeta, family, id string) bool {
	for i := range tasks {
		if tasks[i].ID == id {
			return FamilyID(tasks[i]) == family && reviewUndelivered(tasks[i])
		}
	}
	return false
}

// The prompt is saved before the attachment is recorded. Look for the
// original send/answer even if an automatic round or --again followed it.
func reviewNotesCarrier(rounds []TaskMeta, since time.Time, prefix, legacy string) (string, error) {
	for _, round := range rounds {
		if !round.Created.After(since) || round.Prev == "" || round.AutoReason != "" || reviewUndelivered(round) {
			continue
		}
		path, err := TaskFile(round.ID, "prompt.md")
		if err != nil {
			return "", err
		}
		b, err := readReviewFile(path, len(prefix))
		if err != nil {
			return "", fmt.Errorf("无法核对执行 %s 是否已附审查意见：%v", round.ID, err)
		}
		if string(b) == prefix || legacy != "" && strings.HasPrefix(string(b), legacy) {
			return round.ID, nil
		}
	}
	return "", nil
}

// Record the carrier unless a new review replaced the notes.
func (d *reviewDelivery) markSent(next TaskMeta) error {
	if d.carrier == "" {
		if reviewUndelivered(next) {
			return nil
		}
		d.carrier = next.ID
	}
	family := FamilyID(next)
	return withTaskLock(family, func() error {
		r, err := readTaskReview(family, true)
		if err != nil || r == nil || r.Notes == nil {
			return err
		}
		if *r.Notes != d.notes || !r.NotesAt.Equal(d.submitted) {
			return nil
		}
		r.Notes.Attached = d.carrier
		return r.write(family, nil)
	})
}

func gitTreeSHA(repo, rev string) (string, error) {
	if repo == "" || rev == "" {
		return "", errors.New("missing repo or revision")
	}
	return gitTrim(repo, "rev-parse", "--verify", "--quiet", "--end-of-options", rev+"^{tree}")
}

func shortSHA(s string) string {
	if len(s) > 12 {
		return s[:12]
	}
	return s
}

// TaskReviewFreshness reports whether an accepted review record is stale
// against w's current branch tree SHA (even across commit-message amends or
// tree-preserving rebases, matching tree SHA stays fresh; any content change on
// the branch turns it stale).
func TaskReviewFreshness(r *TaskReview, w *TaskWorktree) (stale bool, reason string) {
	if r == nil || w == nil || r.State != ReviewAccepted {
		return false, ""
	}
	curHead, err := gitTrim(w.Repo, "rev-parse", "--verify", "--quiet", "--end-of-options", "refs/heads/"+w.Branch+"^{commit}")
	if err != nil || curHead == "" {
		return true, "无法读取分支当前提交"
	}
	curTree, err := gitTreeSHA(w.Repo, curHead)
	if err != nil || curTree == "" {
		return true, "无法读取分支当前 tree SHA"
	}
	return checkReviewFreshnessAgainst(w.Repo, r, curHead, curTree)
}

func checkReviewFreshnessAgainst(repo string, r *TaskReview, curHead, curTree string) (stale bool, reason string) {
	if r == nil || r.State != ReviewAccepted {
		return false, ""
	}
	if curTree == "" {
		return true, "无法读取分支当前 tree SHA"
	}
	wantTree := r.TreeSHA
	if wantTree == "" && r.Head != "" {
		if resolved, err := gitTreeSHA(repo, r.Head); err == nil && resolved != "" {
			wantTree = resolved
		} else if curHead != r.Head {
			return true, fmt.Sprintf("分支提交已变化（验收 head %s，当前 head %s）", shortSHA(r.Head), shortSHA(curHead))
		} else {
			return false, ""
		}
	}
	if wantTree == "" {
		return true, "审查记录缺少验收提交与 tree SHA"
	}
	if curTree != wantTree {
		return true, fmt.Sprintf("分支代码树已变化（验收 tree %s，当前 tree %s）", shortSHA(wantTree), shortSHA(curTree))
	}
	return false, ""
}

// prepareBlindReviewTask validates `--review-task <id>`, enforces team/subtree
// authorization and anti-self-review, locks autonomy to readonly, and synthesizes
// an unbiased blind-review prompt containing ONLY git diff facts and objective
// runner checks/guards — never the author's prompt, transcript, or self-report.
func prepareBlindReviewTask(spec *TaskSpec, callers []TaskMeta) (*TaskReviewTarget, error) {
	targetID := strings.TrimSpace(spec.ReviewTask)
	if targetID == "" {
		return nil, reviewUsage("--review-task 不能为空")
	}
	if spec.Again != "" || spec.Handoff || spec.Worktree != "" || spec.AdoptWorktree ||
		spec.Base != "" || spec.Sparse != "" || spec.SkipWorktreeSetup || spec.ForceShared || spec.Workdir != "" {
		return nil, reviewUsage("--review-task 不能与 --again、--handoff、--worktree、--adopt-worktree、--base、--sparse、--skip-setup、--force-shared 或 -w 同时使用")
	}
	if spec.Autonomy != "" && spec.Autonomy != AutonomyReadonly {
		return nil, reviewUsage("--review-task 强制只读（readonly），不能设置 --autonomy %s", spec.Autonomy)
	}
	auth, err := callerTaskTeamAuth()
	if err != nil {
		return nil, err
	}
	preTarget, err := ReadTaskReadOnly(targetID)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, reviewUsage("待审任务不存在：%s", model.OneLine(targetID))
		}
		return nil, err
	}
	if auth.scoped {
		if err := auth.authorizeTaskRecord(preTarget, nil, false); err != nil {
			return nil, err
		}
	}
	family := FamilyID(preTarget)
	if auth.callerTaskID != "" && (auth.callerTaskID == preTarget.ID || auth.callerFamilyID == family) {
		return nil, fmt.Errorf("不能对自身任务 %s 发起盲审（反自审约束）；请由上级或独立评审会话执行", family)
	}
	rounds := familyRounds(callers, family)
	if len(rounds) == 0 {
		return nil, reviewUsage("待审任务不存在：%s", model.OneLine(targetID))
	}
	byID := make(map[string]TaskMeta, len(callers))
	for _, t := range callers {
		byID[t.ID] = t
	}
	for _, r := range rounds {
		if err := auth.authorizeTaskRecord(r, byID, false); err != nil {
			return nil, err
		}
	}
	last := rounds[len(rounds)-1]
	if !last.Ended() {
		return nil, fmt.Errorf("待审任务 %s 的最新一轮 %s 还在 %s，结束后再发起盲审", family, last.ID, last.Status)
	}
	if CheckInProgress(last) {
		return nil, fmt.Errorf("待审任务 %s 的最新一轮 %s 的复核还在运行，结束后再发起盲审", family, last.ID)
	}
	var w *TaskWorktree
	for _, r := range rounds {
		if r.Worktree != nil {
			w = r.Worktree
		}
	}
	if w == nil || w.RemovedAt != nil {
		return nil, reviewUsage("待审任务 %s 没有活跃工作树，无法执行基于工作树快照的盲审", family)
	}
	wt := *w
	if err := checkReusableWorktree(&wt); err != nil {
		return nil, err
	}
	// Pass report=nil so author-declared commits/summary are never consulted.
	source := InspectTaskDiffSource(context.Background(), w, nil)
	if source.Error != "" || source.Head == "" || source.BaseCommit == "" {
		return nil, fmt.Errorf("无法读取待审任务 %s 的分支与基线提交：%s", family, firstNonEmpty(source.Error, source.Message))
	}
	treeSHA, err := gitTreeSHA(w.Repo, source.Head)
	if err != nil || treeSHA == "" {
		return nil, fmt.Errorf("无法读取待审任务 %s 的分支 tree SHA：%v", family, err)
	}
	spec.Autonomy = AutonomyReadonly
	spec.Workdir = w.Path
	if spec.CLI == "" && spec.Role == "" && spec.Tier == "" {
		spec.Role = "reviewer"
	}
	if strings.TrimSpace(spec.Name) == "" {
		spec.Name = "盲审 " + firstNonEmpty(last.Name, family)
	}
	prompt, err := buildBlindReviewPrompt(family, last, w, source.BaseCommit, source.Head, treeSHA, spec.Prompt)
	if err != nil {
		return nil, err
	}
	spec.Prompt = prompt
	return &TaskReviewTarget{
		TaskID:     family,
		RoundID:    last.ID,
		Head:       source.Head,
		TreeSHA:    treeSHA,
		BaseCommit: source.BaseCommit,
	}, nil
}

func buildBlindReviewPrompt(family string, last TaskMeta, w *TaskWorktree, baseCommit, head, treeSHA, focus string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	gitStat := func(dir string, args ...string) string {
		out, err := gitx.RunEnv(ctx, dir, []string{"GIT_NO_LAZY_FETCH=1"}, nil, args...)
		if err != nil {
			return ""
		}
		return model.Clip(strings.TrimSpace(string(out)), 3000)
	}
	committedStat := gitStat(w.Repo, "diff", "--stat", "--end-of-options", baseCommit+".."+head)
	stagedStat := gitStat(w.Path, "diff", "--cached", "--stat")
	unstagedStat := gitStat(w.Path, "diff", "--stat")
	untracked := gitStat(w.Path, "ls-files", "--others", "--exclude-standard")

	prevReviewedHead := ""
	deltaStat := ""
	if rev, err := ReadTaskReview(family); err == nil && rev != nil && rev.Head != "" && rev.Head != head {
		if _, aerr := gitx.RunEnv(ctx, w.Repo, []string{"GIT_NO_LAZY_FETCH=1"}, nil, "merge-base", "--is-ancestor", "--end-of-options", rev.Head, head); aerr == nil {
			prevReviewedHead = rev.Head
			deltaStat = gitStat(w.Repo, "diff", "--stat", "--end-of-options", prevReviewedHead+".."+head)
		}
	}

	var b strings.Builder
	b.WriteString("独立只读盲审任务（--review-task）：\n")
	b.WriteString("你在不接触实现者提示词、过程记录与自述报告的前提下，仅基于真实代码树与客观校验记录独立审查此改动。\n")
	b.WriteString("严禁读取或搜寻实现者的任务目录、报告或对话记录；严禁修改工作树中的任何文件或 Git 状态。\n\n")
	fmt.Fprintf(&b, "- 待审任务族：%s（最新轮次：%s）\n", family, last.ID)
	fmt.Fprintf(&b, "- 工作树目录：%s\n", w.Path)
	fmt.Fprintf(&b, "- 分支：%s（基线 %s @ %s）\n", w.Branch, w.Base, baseCommit)
	fmt.Fprintf(&b, "- 当前提交（HEAD）：%s（tree %s）\n", head, treeSHA)
	if prevReviewedHead != "" {
		fmt.Fprintf(&b, "- 上次审查提交：%s（可优先核查增量 %s..%s，同时兼顾全量 %s..%s）\n", prevReviewedHead, shortSHA(prevReviewedHead), shortSHA(head), shortSHA(baseCommit), shortSHA(head))
	}

	// Objective machine-recorded check & guard summaries only (zero author prose).
	if last.Check != nil {
		exitStr := "n/a"
		if last.Check.ExitCode != nil {
			exitStr = strconv.Itoa(*last.Check.ExitCode)
		}
		fmt.Fprintf(&b, "- Argo 自动复核（Check）：state=%s exit=%s cmd=%q\n", last.Check.State, exitStr, model.OneLineBounded(last.Check.Command, 160))
	}
	if len(last.Crosscheck) > 0 {
		okCount, badCount := 0, 0
		for _, cc := range last.Crosscheck {
			if cc.Found == CrossOK {
				okCount++
			} else {
				badCount++
			}
		}
		fmt.Fprintf(&b, "- 验证命令交叉核对（客观计数）：共 %d 条（匹配通过 %d，缺失或失败 %d）\n", len(last.Crosscheck), okCount, badCount)
	}
	if last.Guard != nil && last.Guard.Total > 0 {
		fmt.Fprintf(&b, "- 静态守卫告警（Guard）：共 %d 处命中（跳测/删测/抑制 lint）\n", last.Guard.Total)
		for i, hit := range last.Guard.Hits {
			if i >= 10 {
				break
			}
			fmt.Fprintf(&b, "  * [%s] %s:%d\n", hit.Rule, model.OneLineBounded(hit.Path, 120), hit.Line)
		}
	}

	b.WriteString("\n只读检查命令参考：\n")
	fmt.Fprintf(&b, "  git -C %s diff %s..%s\n", strconv.Quote(w.Path), baseCommit, head)
	fmt.Fprintf(&b, "  git -C %s log --oneline %s..%s\n", strconv.Quote(w.Path), baseCommit, head)
	if prevReviewedHead != "" {
		fmt.Fprintf(&b, "  git -C %s diff %s..%s\n", strconv.Quote(w.Path), prevReviewedHead, head)
	}

	if committedStat != "" {
		b.WriteString("\n全量已提交改动概览（" + shortSHA(baseCommit) + ".." + shortSHA(head) + "）：\n" + committedStat + "\n")
	} else {
		b.WriteString("\n全量已提交改动概览：（无已提交文件改动）\n")
	}
	if deltaStat != "" {
		b.WriteString("\n距上次审查的增量改动概览（" + shortSHA(prevReviewedHead) + ".." + shortSHA(head) + "）：\n" + deltaStat + "\n")
	}
	if stagedStat != "" {
		b.WriteString("\n暂存区未提交改动（风险项）：\n" + stagedStat + "\n")
	}
	if unstagedStat != "" {
		b.WriteString("\n工作区未提交改动（风险项）：\n" + unstagedStat + "\n")
	}
	if untracked != "" {
		b.WriteString("\n未跟踪文件：\n" + untracked + "\n")
	}

	b.WriteString("\n审查输出要求：\n")
	b.WriteString("1. 阅读改动文件及受影响的上下游调用链，验证正确性、并发安全、权限边界、错误处理、回归风险与测试覆盖。\n")
	b.WriteString("2. 按严重度（P0 阻断缺陷 / P1 重要错误或安全漏洞 / P2 边界或可维护性隐患 / P3 轻微改进）列出实证问题，每项必须附带准确 `file:line`、触发条件与修复建议；无实质缺陷时明确写「无阻断问题」。\n")
	b.WriteString("3. 按完成要求输出 `argo-task` `result` 帧（`report.changed` 与 `report.commits` 保持 `[]`）。\n")

	if trimmedFocus := strings.TrimSpace(focus); trimmedFocus != "" {
		b.WriteString("\n审查侧重点：\n")
		b.WriteString(trimmedFocus)
		b.WriteString("\n")
	}
	return b.String(), nil
}
