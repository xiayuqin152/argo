package providers

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"loom/internal/control"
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

// maxReviewNotes bounds a notes file; review notes are a message, not a log.
const maxReviewNotes = 1 << 20

func reviewUsage(format string, a ...any) error {
	return &control.Error{Msg: fmt.Sprintf(format, a...), Code: control.CodeUsage}
}

// ReadTaskReview reads a family's review record; nil when it has none.
func ReadTaskReview(family string) (*TaskReview, error) {
	path, err := TaskFile(family, "review.json")
	if err != nil {
		return nil, err
	}
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var r TaskReview
	if err := json.Unmarshal(b, &r); err != nil {
		return nil, fmt.Errorf("审查记录 %s 读取失败：%v", path, err)
	}
	return &r, nil
}

func writeTaskReview(family string, r TaskReview) error {
	path, err := TaskFile(family, "review.json")
	if err != nil {
		return err
	}
	b, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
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
	t, err := ReadTask(id)
	if err != nil {
		return TaskReview{}, err
	}
	family := FamilyID(t)
	switch c.State {
	case ReviewPending, ReviewChanges, ReviewAccepted, ReviewMerged:
	default:
		return TaskReview{}, reviewUsage("--state 只能是 pending、changes、accepted、merged")
	}
	tasks, err := ListTasks()
	if err != nil {
		return TaskReview{}, err
	}
	var w *TaskWorktree
	for _, r := range TaskFamilies(tasks)[family] {
		if r.Worktree != nil {
			w = r.Worktree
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
	var out TaskReview
	err = withTaskLock(family, func() error {
		cur, err := ReadTaskReview(family)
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
		if c.Notes != "" {
			sum, err := copyReviewNotes(family, c.Notes)
			if err != nil {
				return err
			}
			abs, _ := filepath.Abs(c.Notes)
			out.Notes = &TaskReviewNotes{Source: abs, SHA256: sum}
		}
		return writeTaskReview(family, out)
	})
	return out, err
}

func copyReviewNotes(family, src string) (string, error) {
	f, err := os.Open(src)
	if err != nil {
		return "", reviewUsage("--notes 读不了：%v", err)
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxReviewNotes+1))
	if err != nil {
		return "", err
	}
	if len(b) > maxReviewNotes {
		return "", reviewUsage("--notes 超过 1 MiB")
	}
	if strings.TrimSpace(string(b)) == "" {
		return "", reviewUsage("--notes 是空文件")
	}
	dst, err := TaskFile(family, "review-notes.md")
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(dst, b, 0600); err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}

// pendingReviewNotes is the text the family's next send carries: its review
// notes not yet attached to any execution, "" when there are none.
func pendingReviewNotes(family string) (string, *TaskReview, error) {
	r, err := ReadTaskReview(family)
	if err != nil || r == nil || r.Notes == nil || r.Notes.Attached != "" {
		return "", r, err
	}
	path, err := TaskFile(family, "review-notes.md")
	if err != nil {
		return "", r, err
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return "", r, fmt.Errorf("审查意见 %s 读取失败：%v", path, err)
	}
	sum := sha256.Sum256(b)
	if hex.EncodeToString(sum[:]) != r.Notes.SHA256 {
		return "", r, fmt.Errorf("审查意见 %s 与记录的 sha256 不一致；重新 argo task review --notes", path)
	}
	head := fmt.Sprintf("审查意见（argo task review --notes %s，sha256 %s）：\n", r.Notes.Source, r.Notes.SHA256[:12])
	return head + string(b) + "\n\n---\n", r, nil
}

// markReviewNotesSent records that execution id carried the family's notes.
func markReviewNotesSent(family, sha, id string) error {
	return withTaskLock(family, func() error {
		r, err := ReadTaskReview(family)
		if err != nil || r == nil || r.Notes == nil || r.Notes.SHA256 != sha || r.Notes.Attached != "" {
			return err
		}
		r.Notes.Attached = id
		return writeTaskReview(family, *r)
	})
}
