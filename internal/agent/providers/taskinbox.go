package providers

import (
	"cmp"
	"encoding/base64"
	"encoding/json"
	"os"
	"slices"
	"time"

	"loom/internal/agent/model"
	"loom/internal/control"
)

// TaskInboxItem is receipt evidence from one retained message. ResultStatus is
// the worker's claim; Status and Outcome describe the execution, not review.
type TaskInboxItem struct {
	ExecutionID   string    `json:"execution_id"`
	TaskID        string    `json:"task_id"`
	Run           string    `json:"run"`
	ParentTaskID  *string   `json:"parent_task_id,omitempty"`
	Level         *int      `json:"level,omitempty"`
	MessageID     string    `json:"message_id"`
	Seq           uint64    `json:"seq"`
	Retry         int       `json:"retry"`
	Kind          string    `json:"kind"`
	At            time.Time `json:"at"`
	Summary       string    `json:"summary"`
	ReportFile    string    `json:"report_file,omitempty"`
	Status        string    `json:"status"`
	Outcome       string    `json:"outcome"`
	ResultStatus  string    `json:"result_status,omitempty"`
	ProtocolError string    `json:"protocol_error,omitempty"`
}

// TaskInboxOptions configures ReadTaskInboxWithOptions.
type TaskInboxOptions struct {
	Run      string
	Limit    int
	After    string
	Children bool
}

// Diagnostics are grouped by cause to keep output bounded even when many
// records are unreadable. Unknown ownership never exposes an ID or path.
type TaskInboxDiagnostic struct {
	Code    string `json:"code"`
	Count   int    `json:"count"`
	Message string `json:"message"`
}

type TaskInboxView struct {
	Run         string                `json:"run"`
	Items       []TaskInboxItem       `json:"items"`
	NextCursor  string                `json:"next_cursor,omitempty"`
	HasMore     bool                  `json:"has_more"`
	Incomplete  bool                  `json:"incomplete"`
	Diagnostics []TaskInboxDiagnostic `json:"diagnostics"`
}

type taskInboxCursor struct {
	Run         string    `json:"run"`
	Scope       string    `json:"scope,omitempty"`
	At          time.Time `json:"at"`
	ExecutionID string    `json:"execution_id"`
	Seq         uint64    `json:"seq"`
}

func compareInboxCursor(a, b taskInboxCursor) int {
	if n := a.At.Compare(b.At); n != 0 {
		return n
	}
	if n := cmp.Compare(a.ExecutionID, b.ExecutionID); n != 0 {
		return n
	}
	return cmp.Compare(a.Seq, b.Seq)
}

type taskInboxEntry struct {
	task    *TaskMeta
	message *TaskMessage
}

func (e taskInboxEntry) cursor(run, scope string) taskInboxCursor {
	return taskInboxCursor{Run: run, Scope: scope, At: e.message.At, ExecutionID: e.task.ID, Seq: e.message.Seq}
}

// ReadTaskInbox observes stored metadata only. It never refreshes executions,
// drains the queue, reads transcripts/reports, or acknowledges messages. Each
// record is an atomic read; pages are observations, not a frozen team snapshot.
func ReadTaskInbox(explicitRun string, limit int, after string) (TaskInboxView, error) {
	return ReadTaskInboxWithOptions(TaskInboxOptions{Run: explicitRun, Limit: limit, After: after})
}

// ReadTaskInboxWithOptions reads unacknowledged coordination messages for the
// verified team or (when opts.Children is true) only direct child executions of
// the calling task/Leader.
func ReadTaskInboxWithOptions(opts TaskInboxOptions) (TaskInboxView, error) {
	explicitRun, limit, after := opts.Run, opts.Limit, opts.After
	view := TaskInboxView{Items: []TaskInboxItem{}, Diagnostics: []TaskInboxDiagnostic{}}
	usage := func(message string) (TaskInboxView, error) {
		return view, &control.Error{Msg: message, Code: control.CodeUsage}
	}
	if limit < 1 || limit > 200 {
		return usage("--limit must be between 1 and 200")
	}
	var cursor taskInboxCursor
	if after != "" {
		data, err := base64.RawURLEncoding.DecodeString(after)
		if err != nil || strictJSON(string(data), &cursor) != nil || (cursor.Run == "" && cursor.Scope == "") || cursor.At.IsZero() || cursor.ExecutionID == "" || cursor.Seq == 0 {
			return usage("invalid task inbox --after cursor")
		}
	}
	teamAuth, err := callerTaskTeamAuth()
	if err != nil {
		return view, err
	}
	var (
		run        string
		runs       map[string]bool
		childScope TaskChildScope
		scopeTag   string
	)
	if opts.Children {
		childScope, err = CallerChildScope(explicitRun)
		if err != nil {
			return view, err
		}
		run, runs, scopeTag = childScope.Run, childScope.Runs, childScope.ScopeTag()
		view.Run = run
		if after != "" {
			if cursor.Scope != scopeTag {
				return usage("task inbox --after cursor belongs to a different scope")
			}
			if run != "" && !runs[cursor.Run] {
				return usage("task inbox --after cursor belongs to a different team")
			}
		}
	} else {
		run, err = TaskRunIdentity(os.Getpid(), explicitRun, os.Getenv("LOOM_RUN_ID"))
		if err != nil {
			return view, err
		}
		if run == "" {
			return usage("task inbox needs a verified team; use --run RUN from an unaffiliated user terminal")
		}
		view.Run = run
		runs, err = TeamRuns(run)
		if err != nil {
			return view, err
		}
		if teamAuth.enforceSubtree {
			scopeTag = "subtree:" + firstNonEmpty(teamAuth.callerFamilyID, teamAuth.callerTaskID)
		}
		if after != "" {
			if cursor.Scope != scopeTag {
				return usage("task inbox --after cursor belongs to a different scope")
			}
			if !runs[cursor.Run] {
				return usage("task inbox --after cursor belongs to a different team")
			}
		}
	}
	tasks, broken, err := listTaskRecords(true)
	if err != nil {
		return view, err
	}
	var byID map[string]TaskMeta
	if opts.Children || teamAuth.enforceSubtree || teamAuth.blindReviewTarget != "" {
		byID = make(map[string]TaskMeta, len(tasks))
		for _, t := range tasks {
			byID[t.ID] = t
		}
	}
	problem := func(code, message string, count int) {
		view.Incomplete = true
		for i := range view.Diagnostics {
			if view.Diagnostics[i].Code == code {
				view.Diagnostics[i].Count += count
				return
			}
		}
		view.Diagnostics = append(view.Diagnostics, TaskInboxDiagnostic{Code: code, Count: count, Message: message})
	}
	if len(broken) > 0 {
		problem("unreadable_records", "Task records could not be read; their team membership is unknown.", len(broken))
	}
	cursorRun := firstNonEmpty(run, scopeTag)
	var entries []taskInboxEntry
	for i := range tasks {
		t := &tasks[i]
		if opts.Children {
			if !childScope.MatchesDirectChild(*t, byID) || teamAuth.checkBlindReviewBarrier(*t) != nil {
				continue
			}
		} else {
			if !runs[t.Run] {
				continue
			}
			if teamAuth.scoped && !teamAuth.isSelfOrSubtree(*t, byID) {
				continue
			}
		}
		if t.ProtocolVersion != TaskProtocolVersion {
			problem("unsupported_protocol", "Team executions use an unsupported message protocol.", 1)
			continue
		}
		c := t.Coordination
		if c == nil {
			problem("missing_coordination", "Team executions have no coordination snapshot.", 1)
			continue
		}
		if c.Error != "" {
			problem("protocol_error", "Team executions have protocol errors; retained messages are receipt evidence.", 1)
		}
		for j := range c.Messages {
			m := &c.Messages[j]
			if m.Seq <= c.AckedThrough || m.Kind == "progress" {
				continue
			}
			if m.ID == "" || m.At.IsZero() || m.Version != TaskProtocolVersion || (m.Kind != "result" && m.Kind != "question" && m.Kind != "blocked" && m.Kind != "error") {
				problem("invalid_message", "Team messages lack delivery metadata or use an unsupported frame; omitted.", 1)
				continue
			}
			// Runner-synthesized native stream errors (taskStreamWriter.record)
			// are valid v1 coordination records, not actionable inbox items.
			if m.Kind == "error" {
				continue
			}
			e := taskInboxEntry{task: t, message: m}
			if after == "" || compareInboxCursor(e.cursor(cursorRun, scopeTag), cursor) > 0 {
				entries = append(entries, e)
			}
		}
	}
	slices.SortFunc(entries, func(a, b taskInboxEntry) int {
		return compareInboxCursor(a.cursor(cursorRun, scopeTag), b.cursor(cursorRun, scopeTag))
	})
	slices.SortFunc(view.Diagnostics, func(a, b TaskInboxDiagnostic) int { return cmp.Compare(a.Code, b.Code) })
	view.HasMore = len(entries) > limit
	if view.HasMore {
		entries = entries[:limit]
		data, err := json.Marshal(entries[len(entries)-1].cursor(cursorRun, scopeTag))
		if err != nil {
			return view, err
		}
		view.NextCursor = base64.RawURLEncoding.EncodeToString(data)
	}
	// Project only the requested page; report bodies and non-page summaries
	// need no copying or cleaning.
	for _, e := range entries {
		t, m := e.task, e.message
		item := TaskInboxItem{
			ExecutionID: t.ID, TaskID: FamilyID(*t), Run: t.Run,
			ParentTaskID: taskCloneStringPtr(t.ParentTaskID), Level: taskCloneIntPtr(t.Level),
			MessageID: m.ID, Seq: m.Seq, Retry: m.Source.Retry, Kind: m.Kind, At: m.At,
			Summary: m.Summary, ReportFile: m.ReportFile, Status: t.Status, Outcome: t.Outcome,
			ProtocolError: model.OneLineBounded(t.Coordination.Error, 200),
		}
		if m.Kind == "result" && m.Report != nil {
			item.Summary, item.ResultStatus = m.Report.Summary, m.Report.Status
		}
		item.Summary = model.OneLineBounded(item.Summary, 200)
		view.Items = append(view.Items, item)
	}
	return view, nil
}
