package providers

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"time"

	"loom/internal/agent/model"
	"loom/internal/gitx"
)

// TaskDiffSource describes a read of the registered worktree, not a delivery
// manifest. Report.Commits does not distinguish deliverables from evidence.
// These observations are computed on demand and never stored in TaskMeta.
type TaskDiffSource struct {
	Kind          string                   `json:"kind"`
	Head          string                   `json:"head"`
	BaseCommit    string                   `json:"base_commit"`
	Status        string                   `json:"status"` // match, mismatch, unknown
	Message       string                   `json:"message"`
	ReportCommits []TaskReportCommitSource `json:"report_commits"`
	Error         string                   `json:"error,omitempty"`
}

type TaskReportCommitSource struct {
	Commit   string `json:"commit"`
	Hash     string `json:"hash,omitempty"`
	Relation string `json:"relation"` // in_diff, in_base, outside_branch, unknown
	Message  string `json:"message"`
}

const TaskDiffCoverageNote = "report.commits 未区分交付与证据；交付覆盖未知。"

var reportedCommitID = regexp.MustCompile(`^[0-9a-fA-F]{4,64}$`)

// InspectTaskDiffSource checks only object IDs in the registered repository.
// It never derives a path/head from report prose or searches other worktrees.
// An absent object or a failed ancestry query is unknown, not a mismatch.
func InspectTaskDiffSource(ctx context.Context, w *TaskWorktree, report *TaskReport) TaskDiffSource {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	s := TaskDiffSource{Kind: "registered_worktree", Status: "unknown", Message: "report.commits 为空；报告提交来源未知。", ReportCommits: []TaskReportCommitSource{}}
	if report != nil {
		for _, commit := range report.Commits {
			s.ReportCommits = append(s.ReportCommits, TaskReportCommitSource{Commit: commit, Relation: "unknown", Message: "来源未知：登记分支或基线尚未解析"})
		}
	}
	run := func(args ...string) (string, error) {
		out, err := gitx.RunEnv(ctx, w.Repo, []string{"GIT_NO_LAZY_FETCH=1"}, nil, args...)
		return strings.TrimSpace(string(out)), err
	}
	ancestor := func(commit, head string) (bool, error) {
		_, err := run("merge-base", "--is-ancestor", "--end-of-options", commit, head)
		if err == nil {
			return true, nil
		}
		if gitx.ExitCode(err) != 1 || ctx.Err() != nil {
			return false, err
		}
		shallow, err := run("rev-parse", "--is-shallow-repository")
		if err == nil && shallow == "true" {
			err = errors.New("浅克隆历史不完整，无法确认祖先关系")
		}
		return false, err
	}
	fail := func(err error) TaskDiffSource {
		s.Error = err.Error()
		s.Message = "登记分支或基线无法读取；报告提交来源未知。"
		return s
	}
	var err error
	s.Head, err = run("rev-parse", "--verify", "--end-of-options", "refs/heads/"+w.Branch+"^{commit}")
	if err != nil {
		return fail(err)
	}
	base := w.BaseCommit
	if base == "" {
		base = resolveBaseRef(w.Repo, w.Base)
	}
	if w.Adopted {
		// Use the same head for ancestry and the adopted worktree's live base.
		sha, mbErr := run("merge-base", "--end-of-options", resolveBaseRef(w.Repo, w.Base), s.Head)
		if mbErr != nil {
			// The base ref can be deleted after adoption. Mirror baseOf: keep
			// the diff working from the recorded base commit, but report the
			// source relation as unknown instead of failing the whole DiffTask.
			if w.BaseCommit == "" {
				return fail(mbErr)
			}
			s.BaseCommit, err = run("rev-parse", "--verify", "--end-of-options", w.BaseCommit+"^{commit}")
			if err != nil {
				return fail(err)
			}
			s.Status = "unknown"
			s.Message = "接管工作树的基线引用 " + model.OneLine(w.Base) + " 已无法解析，回退到登记基线提交；报告提交来源未知。"
			for i := range s.ReportCommits {
				s.ReportCommits[i].Relation = "unknown"
				s.ReportCommits[i].Message = "来源未知：live merge-base 无法计算（" + mbErr.Error() + "），已回退到登记基线"
			}
			return s
		}
		base = sha
	}
	s.BaseCommit, err = run("rev-parse", "--verify", "--end-of-options", base+"^{commit}")
	if err != nil {
		return fail(err)
	}
	unknown, outside := len(s.ReportCommits) == 0, false
	for i := range s.ReportCommits {
		c := &s.ReportCommits[i]
		id := strings.TrimSpace(c.Commit)
		if !reportedCommitID.MatchString(id) {
			c.Message = "来源未知：report 项不是 commit ID"
			unknown = true
			continue
		}
		// Enumerate object IDs, never revision names: a same-named ref must
		// neither choose an ambiguous ID nor mask a unique one.
		matches, err := run("rev-parse", "--disambiguate="+strings.ToLower(id))
		ids := strings.Fields(matches)
		if err == nil && len(ids) != 1 {
			err = errors.New("commit ID 不存在或不唯一")
		}
		if err == nil {
			var kind string
			kind, err = run("cat-file", "-t", ids[0])
			if err == nil && kind != "commit" {
				err = errors.New("对象不是 commit")
			}
		}
		if err != nil {
			c.Message = "来源未知：登记仓库无法解析此 commit ID"
			c.Message += "（" + err.Error() + "）"
			unknown = true
			continue
		}
		c.Hash = ids[0]
		var onBranch bool
		onBranch, err = ancestor(c.Hash, s.Head)
		if err == nil && !onBranch {
			c.Relation, c.Message = "outside_branch", "不在登记分支历史中；用途未知（交付或证据）"
			outside = true
			continue
		}
		if err == nil {
			var inBase bool
			inBase, err = ancestor(c.Hash, s.BaseCommit)
			if err == nil {
				c.Relation, c.Message = "in_diff", "在登记分支 base..head 提交范围内"
				if inBase {
					c.Relation, c.Message = "in_base", "已在基线历史中，不属于本次新增提交"
				}
				continue
			}
		}
		c.Message = "来源未知：Git 祖先关系核查失败（" + err.Error() + "）"
		unknown = true
	}
	switch {
	case outside:
		s.Status, s.Message = "mismatch", "来源不一致（source mismatch）：report 引用的部分提交不在登记分支历史中；下方展示登记工作树差量。"
	case unknown:
		if len(s.ReportCommits) > 0 {
			s.Message = "部分报告提交来源未知；下方展示登记工作树差量。"
		}
	default:
		s.Status, s.Message = "match", "report 引用的提交均在登记分支历史中。"
	}
	return s
}
