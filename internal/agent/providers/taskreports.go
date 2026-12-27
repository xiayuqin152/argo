package providers

import (
	"errors"
	"os"

	"loom/internal/agent/store"
)

// TaskReportSnapshot projects only the stored self-report and its recorded
// per-index crosscheck. No process, transcript or report-file reads are needed.
type TaskReportSnapshot struct {
	ExecutionID string               `json:"execution_id"`
	TaskID      string               `json:"task_id"`
	Report      *TaskReport          `json:"report"`
	ReportError string               `json:"report_error,omitempty"`
	Crosscheck  []VerifiedCrosscheck `json:"crosscheck"`
}

// ReportStepPair aligns equal command text by occurrence, without deduplication
// or shell normalization. Nil means that side did not list this occurrence.
type ReportStepPair struct {
	PreviousIndex *int `json:"previous_index"`
	CurrentIndex  *int `json:"current_index"`
}

type TaskReportProblem struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (p *TaskReportProblem) Error() string { return p.Message }

type PreviousTaskReports struct {
	Current     TaskReportSnapshot  `json:"current"`
	PreviousID  string              `json:"previous_id"`
	Previous    *TaskReportSnapshot `json:"previous"`
	Unavailable *TaskReportProblem  `json:"unavailable,omitempty"`
	Verified    []ReportStepPair    `json:"verified"`
}

// ReadPreviousTaskReports reads exactly one execution and its recorded Prev.
// Team membership uses the same trusted run metadata as task members. A prev
// must also retain the exact originating run, team and family. Latest, Again
// and parent links are deliberately irrelevant. All state reads are read-only.
func ReadPreviousTaskReports(run, workspace, execution string) (PreviousTaskReports, error) {
	var out PreviousTaskReports
	problem := func(code, message string) *TaskReportProblem {
		return &TaskReportProblem{Code: code, Message: message}
	}
	if run == "" || workspace == "" {
		return out, problem("scope_missing", "比较汇报需要明确的 run 和工作区")
	}
	runs, err := TeamRuns(run)
	if err != nil {
		return out, problem("scope_unreadable", "无法读取团队归属")
	}
	read := func(id string) (TaskMeta, *TaskReportProblem) {
		if _, err := taskDir(id); err != nil {
			return TaskMeta{}, problem("invalid_id", "执行 ID 无效")
		}
		t, _, err := readTask(id, true, 0)
		if errors.Is(err, os.ErrNotExist) {
			return TaskMeta{}, problem("not_found", "执行元数据不存在")
		}
		if errors.Is(err, errTaskIDMismatch) {
			return TaskMeta{}, problem("id_mismatch", "执行元数据的 ID 与请求不符")
		}
		if err != nil {
			return TaskMeta{}, problem("unreadable", "执行元数据不可读")
		}
		if !runs[t.Run] {
			return TaskMeta{}, problem("run_mismatch", "执行不属于当前团队 run")
		}
		m, err := store.ManifestReadOnly(t.Run)
		if err != nil {
			return TaskMeta{}, problem("workspace_unreadable", "无法核对执行的工作区归属")
		}
		if m.ID != t.Run || m.WorkspaceID != workspace {
			return TaskMeta{}, problem("workspace_mismatch", "执行不属于当前工作区")
		}
		return t, nil
	}
	current, issue := read(execution)
	if issue != nil {
		return out, issue
	}
	snapshot := func(t TaskMeta) TaskReportSnapshot {
		return TaskReportSnapshot{ExecutionID: t.ID, TaskID: FamilyID(t), Report: t.Report, ReportError: t.ReportError, Crosscheck: t.Crosscheck}
	}
	out.Current, out.PreviousID = snapshot(current), current.Prev
	if current.Prev == "" {
		out.Unavailable = problem("no_previous", "当前执行未记录 prev，上一轮汇报未知")
		return out, nil
	}
	previous, issue := read(current.Prev)
	if issue == nil {
		switch {
		case previous.ID == current.ID:
			issue = problem("previous_is_current", "prev 指向当前执行，无法对照上一轮")
		case previous.Run != current.Run || previous.Team != current.Team:
			issue = problem("run_mismatch", "prev 与当前执行的 run 或团队不一致")
		case FamilyID(previous) != FamilyID(current):
			issue = problem("family_mismatch", "prev 与当前执行不属于同一任务族")
		}
	}
	if issue != nil {
		out.Unavailable = issue
		return out, nil
	}
	prev := snapshot(previous)
	out.Previous = &prev
	// Missing reports are unknown, rather than an empty set of checks.
	if previous.Report != nil && current.Report != nil {
		out.Verified = alignReportSteps(previous.Report.Verified, current.Report.Verified)
	}
	return out, nil
}

func alignReportSteps(previous, current []VerifiedStep) []ReportStepPair {
	positions := map[string][]int{}
	for i, step := range previous {
		positions[step.Cmd] = append(positions[step.Cmd], i)
	}
	used := make([]bool, len(previous))
	rows := make([]ReportStepPair, 0, len(current)+len(previous))
	for i, step := range current {
		row := ReportStepPair{CurrentIndex: &i}
		if matches := positions[step.Cmd]; len(matches) > 0 {
			index := matches[0]
			row.PreviousIndex = &index
			used[index] = true
			positions[step.Cmd] = matches[1:]
		}
		rows = append(rows, row)
	}
	for i := range previous {
		if !used[i] {
			rows = append(rows, ReportStepPair{PreviousIndex: &i})
		}
	}
	return rows
}
