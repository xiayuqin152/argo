package main

import (
	"loom/internal/agent/model"
	"loom/internal/agent/providers"
)

// taskSummary only presents a TaskMeta already selected by status/wait. It
// never decides readiness, exit codes or which execution to follow. Missing
// coordination/report/guard stays null, distinct from a recorded false/zero.
type taskSummary struct {
	ID              string                `json:"id"`
	TaskID          string                `json:"task_id"`
	Status          string                `json:"status"`
	Outcome         string                `json:"outcome"`
	Prev            string                `json:"prev,omitempty"`
	Again           string                `json:"again,omitempty"`
	AutoNext        string                `json:"auto_next,omitempty"`
	AutoPending     bool                  `json:"auto_pending"`
	AutoError       string                `json:"auto_error,omitempty"`
	QueueReason     string                `json:"queue_reason,omitempty"`
	QueueMessage    string                `json:"queue_message,omitempty"`
	BlockedReason   string                `json:"blocked_reason,omitempty"`
	Error           string                `json:"error,omitempty"`
	ErrorSummary    string                `json:"error_summary,omitempty"`
	ErrorCode       string                `json:"error_code,omitempty"`
	CleanupWarning  string                `json:"cleanup_warning,omitempty"`
	Gateway         bool                  `json:"gateway,omitempty"`
	ProtocolVersion int                   `json:"protocol_version"`
	ProtocolError   string                `json:"protocol_error,omitempty"`
	NativeComplete  *bool                 `json:"native_complete"`
	Sequence        *uint64               `json:"sequence"`
	AckedThrough    *uint64               `json:"acked_through"`
	Progress        string                `json:"progress,omitempty"`
	Report          *taskSummaryReport    `json:"report"`
	ReportFile      string                `json:"report_file,omitempty"`
	ReportError     string                `json:"report_error,omitempty"`
	Check           taskSummaryCheck      `json:"check"`
	Questions       []taskSummaryQuestion `json:"questions"`
	Blockers        []string              `json:"blockers"`
	BlockersTotal   int                   `json:"blockers_total"`
	BlockersOmitted int                   `json:"blockers_omitted,omitempty"`
	Guard           *taskSummaryGuard     `json:"guard"`
	Verified        *taskSummaryVerified  `json:"verified"`
	Crosscheck      taskSummaryCrosscheck `json:"crosscheck"`
	Stuck           *providers.TaskStuck  `json:"stuck,omitempty"`
}

type taskSummaryReport struct {
	Status  string `json:"status"`
	Summary string `json:"summary"`
}

type taskSummaryCheck struct {
	State    string `json:"state"`
	ExitCode *int   `json:"exit_code"`
	Error    string `json:"error,omitempty"`
	Log      string `json:"log,omitempty"`
	Queue    string `json:"queue,omitempty"`
}

type taskSummaryQuestion struct {
	ID       string `json:"id"`
	Seq      uint64 `json:"seq"`
	Blocking *bool  `json:"blocking"`
	Text     string `json:"text"`
}

type taskSummaryGuard struct {
	Hits           int    `json:"hits"`
	Total          int    `json:"total"`
	Unscanned      int    `json:"unscanned"`
	UnscannedTotal int    `json:"unscanned_total"`
	Error          string `json:"error,omitempty"`
}

type taskSummaryVerified struct {
	Total  int `json:"total"`
	OK     int `json:"ok"`
	Failed int `json:"failed"`
}

type taskSummaryCrosscheck struct {
	Total      int            `json:"total"`
	ByState    map[string]int `json:"by_state"`
	Mismatches int            `json:"mismatches"`
}

func taskSummaryText(text string) string {
	// Match list --summary's cleaned, bounded text and visible ellipsis.
	return model.Clip(model.OneLine(text), 200)
}

func summarizeTask(t providers.TaskMeta) taskSummary {
	return summarizeTaskMode(t, false)
}

// snapshot mode projects published metadata only, without successor/check
// re-reads that can migrate or converge records outside the selected set.
func summarizeTaskMode(t providers.TaskMeta, snapshot bool) taskSummary {
	pending, autoErr := t.AutoPending, t.AutoError
	// A compact summary doesn't need to copy and clean the check log.
	viewTask := t
	if t.Check != nil {
		check := *t.Check
		check.Tail = nil
		viewTask.Check = &check
	}
	check := providers.RaceCheckView{State: "none"}
	if !snapshot {
		pending, autoErr = providers.AutoState(t)
		check = providers.TaskCheckView(viewTask)
	} else if t.Check != nil {
		check.State, check.ExitCode, check.Error, check.Log, check.Queue = t.Check.State, t.Check.ExitCode, t.Check.Error, t.Check.Log, t.Check.QueueMessage
	} else if t.CheckSpec != nil || t.Race != nil {
		check.State = "unrecorded"
	}
	if check.State == "none" && t.Check != nil {
		// A recorded result without a check spec is still evidence. Preserve
		// its state (including an unknown one), rather than presenting none.
		check.State, check.ExitCode, check.Error, check.Log = t.Check.State, t.Check.ExitCode, t.Check.Error, t.Check.Log
		check.Queue = t.Check.QueueMessage
	}
	row := taskSummary{
		ID: t.ID, TaskID: providers.FamilyID(t), Status: t.Status, Outcome: t.Outcome,
		Prev: t.Prev, Again: t.Again, AutoNext: t.AutoNext, AutoPending: pending, AutoError: taskSummaryText(autoErr),
		QueueReason: t.QueueReason, QueueMessage: taskSummaryText(t.QueueMessage), BlockedReason: taskSummaryText(t.BlockedReason),
		Error: taskSummaryText(t.Error), ErrorSummary: taskSummaryText(t.ErrorSummary), ErrorCode: t.ErrorCode, CleanupWarning: taskSummaryText(t.CleanupWarning), Gateway: t.Gateway,
		ProtocolVersion: t.ProtocolVersion, ReportFile: t.ReportFile, ReportError: taskSummaryText(t.ReportError),
		Check:     taskSummaryCheck{State: check.State, ExitCode: check.ExitCode, Error: taskSummaryText(check.Error), Log: check.Log, Queue: taskSummaryText(check.Queue)},
		Questions: []taskSummaryQuestion{}, Blockers: []string{},
		Crosscheck: taskSummaryCrosscheck{Total: len(t.Crosscheck), ByState: map[string]int{}, Mismatches: providers.CrosscheckMismatches(t.Report, t.Crosscheck)},
	}
	addBlockers := func(items []string) {
		row.BlockersTotal += len(items)
		for _, text := range items {
			if len(row.Blockers) < 8 {
				row.Blockers = append(row.Blockers, taskSummaryText(text))
			}
		}
	}
	if c := t.Coordination; c != nil {
		row.NativeComplete, row.Sequence, row.AckedThrough = &c.NativeComplete, &c.Sequence, &c.AckedThrough
		row.ProtocolError = taskSummaryText(c.Error)
		if c.Progress != nil {
			row.Progress = taskSummaryText(c.Progress.Summary)
		}
		for _, m := range c.Messages {
			if m.Source.Retry != t.Attempts {
				continue
			}
			// An acknowledgement is not an answer; retain every current-round
			// question ID even when its sequence is already acknowledged.
			if m.Kind == "question" {
				q := taskSummaryQuestion{ID: m.ID, Seq: m.Seq}
				if m.Question != nil {
					q.Blocking, q.Text = &m.Question.Blocking, taskSummaryText(m.Question.Text)
				}
				row.Questions = append(row.Questions, q)
			}
			addBlockers(m.Blockers)
		}
	}
	// Do not promote UnacceptedTaskResult evidence to an accepted report.
	if r := t.Report; r != nil {
		row.Report = &taskSummaryReport{Status: r.Status, Summary: taskSummaryText(r.Summary)}
		row.Verified = &taskSummaryVerified{Total: len(r.Verified)}
		for _, step := range r.Verified {
			if step.OK {
				row.Verified.OK++
			} else {
				row.Verified.Failed++
			}
		}
		addBlockers(r.Blockers)
	}
	if g := t.Guard; g != nil {
		row.Guard = &taskSummaryGuard{Hits: len(g.Hits), Total: g.Total, Unscanned: len(g.Unscanned), UnscannedTotal: g.UnscannedTotal, Error: taskSummaryText(g.Error)}
	}
	for _, step := range t.Crosscheck {
		row.Crosscheck.ByState[step.Found]++
	}
	row.BlockersOmitted = row.BlockersTotal - len(row.Blockers)
	return row
}

func summarizeTasks(tasks []providers.TaskMeta) []taskSummary {
	return summarizeTasksMode(tasks, false)
}

func summarizeTasksMode(tasks []providers.TaskMeta, snapshot bool) []taskSummary {
	rows := make([]taskSummary, 0, len(tasks))
	for _, t := range tasks {
		rows = append(rows, summarizeTaskMode(t, snapshot))
	}
	return rows
}
