package providers

import (
	"bytes"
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

	"loom/internal/control"
	"loom/internal/paths"
	"loom/internal/statefile"
)

// The LD's review state of a task family (UT-09): pending, changes (sent
// back), accepted (at a head) or merged (by a commit). It is a record, never
// a gate: no task operation reads it to refuse anything. It lives in the
// family's first execution directory as review.json; review notes are copied
// beside it so the next send attaches exactly what was reviewed.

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
	State string           `json:"state"`
	Head  string           `json:"head,omitempty"`
	Merge string           `json:"merge,omitempty"`
	Into  string           `json:"into,omitempty"` // the checkout it was merged into
	Notes *TaskReviewNotes `json:"notes,omitempty"`
	At    time.Time        `json:"at"`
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
		for _, r := range familyRounds(roTasks, FamilyID(preTarget)) {
			if err := auth.authorizeRun("task", r.ID, r.Run); err != nil {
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
	if err := auth.authorizeRun("task", id, t.Run); err != nil {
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
			if err := auth.authorizeRun("task", id, curTask.Run); err != nil {
				return err
			}
			if err := cap.checkTargetAutonomy("修改审查记录", curTask); err != nil {
				return err
			}
			if family != id {
				if famTask, err := ReadTaskReadOnly(family); err == nil {
					if err := auth.authorizeRun("task", family, famTask.Run); err != nil {
						return err
					}
					if err := cap.checkTargetAutonomy("修改审查记录", famTask); err != nil {
						return err
					}
				} else if !errors.Is(err, os.ErrNotExist) {
					return err
				}
			}
			if cap.restricted() {
				lockedTasks, err := ListTasksReadOnly()
				if err != nil {
					return err
				}
				for _, r := range familyRounds(lockedTasks, family) {
					if err := auth.authorizeRun("task", r.ID, r.Run); err != nil {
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
			out.Head = sha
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
