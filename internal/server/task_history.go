package server

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/apierr"
)

// History is an explicit, paged metadata read. Never load transcripts, compute
// worktree distances or reschedule old tasks just to browse previous rounds.
type taskHistoryRow struct {
	ID           string     `json:"id"`
	TaskID       string     `json:"taskID"`
	Name         string     `json:"name"`
	Team         string     `json:"team,omitempty"`
	Run          string     `json:"run,omitempty"`
	ParentTaskID *string    `json:"parentTaskId"`
	Depth        *int       `json:"depth"`
	CLI          string     `json:"cli"`
	Model        string     `json:"model,omitempty"`
	State        string     `json:"state"`
	Outcome      string     `json:"outcome,omitempty"`
	Created      time.Time  `json:"created"`
	Started      *time.Time `json:"started,omitempty"`
	Finished     *time.Time `json:"finished,omitempty"`
	Round        int        `json:"round"`
	Rounds       int        `json:"rounds"`
	Summary      string     `json:"summary,omitempty"`
	AutoPending  bool       `json:"autoPending,omitempty"`
	AutoNext     string     `json:"autoNext,omitempty"`
}

type taskHistoryPage struct {
	Rows            []taskHistoryRow `json:"rows"`
	Total           int              `json:"total"`
	Next            string           `json:"next,omitempty"`
	Unreadable      int              `json:"unreadable"`
	ScopeRun        string           `json:"scopeRun,omitempty"`
	ScopeIncomplete bool             `json:"scopeIncomplete,omitempty"`
}

// A family crossing the boundary can be skipped or shown twice. Validate
// the unread identities before mutable state and text filters. Reordering
// them is harmless; adding or losing one requires a fresh first page.
func taskHistoryCursor(query, last string, remaining []string) string {
	ids := slices.Clone(remaining)
	slices.Sort(ids)
	h := sha256.New()
	h.Write([]byte(query))
	h.Write([]byte("\x00" + last))
	for _, id := range ids {
		h.Write([]byte("\x00" + id))
	}
	return base64.RawURLEncoding.EncodeToString(h.Sum(nil)) + "." + last
}

func taskHistoryStatus(t *providers.TaskMeta) string {
	switch {
	case t.Outcome == providers.OutcomeBlocked:
		return "attention"
	case !t.Ended() || t.AutoPending:
		return "active"
	case t.Outcome == providers.OutcomeReportedDone:
		return "done"
	case t.Outcome == providers.OutcomeCancelled || t.AutoNext != "":
		return "closed"
	default:
		return "attention"
	}
}

func taskHistoryText(t *providers.TaskMeta) string {
	if t.Outcome == providers.OutcomeBlocked {
		if t.BlockedReason != "" {
			return t.BlockedReason
		}
		if ask := providers.TaskAsk(*t); ask != "" {
			return ask
		}
	}
	if t.Report != nil && t.Report.Summary != "" {
		return t.Report.Summary
	}
	if t.ErrorSummary != "" {
		return t.ErrorSummary
	}
	if t.Error != "" {
		return t.Error
	}
	return t.QueueMessage
}

func taskHistory(ctx context.Context, w http.ResponseWriter, params url.Values, locations *taskLocations) {
	const pageSize = 50
	// The original history filter selects one exact run, including after exit.
	run := params.Get("run")
	family, q, state := params.Get("family"), strings.ToLower(strings.TrimSpace(params.Get("q"))), params.Get("state")
	switch state {
	case "", "active", "attention", "done", "closed":
	default:
		fail(w, invalid("未知的任务状态"))
		return
	}
	tasks, unreadable, err := providers.TaskHistory()
	if err != nil {
		fail(w, err)
		return
	}
	var ordered []*providers.TaskMeta
	counts := make(map[string]int)
	for i := range tasks {
		if ctx.Err() != nil {
			return
		}
		t := &tasks[i]
		id := providers.FamilyID(*t)
		if run != "" && t.Run != run || family != "" && family != id || !locations.includes(t) {
			continue
		}
		ordered = append(ordered, t)
		counts[id]++
	}
	slices.SortFunc(ordered, func(a, b *providers.TaskMeta) int {
		return providers.CompareTaskRounds(b.Created, b.ID, a.Created, a.ID)
	})
	page := taskHistoryPage{Rows: []taskHistoryRow{}, Unreadable: unreadable, ScopeRun: params.Get("teamRun"), ScopeIncomplete: locations.scopeIncomplete}
	seen := make(map[string]int)
	// Copied workspaces can share task IDs across servers.
	query := url.Values{
		"server": {locations.index.historyID}, "ws": {locations.wsID},
		"run": {run}, "teamRun": {params.Get("teamRun")},
		"family": {family}, "q": {q}, "state": {state},
	}
	if locations.parent != nil {
		query.Set("parentTaskId", *locations.parent)
	}
	before := params.Get("before")
	_, boundary, cursor := strings.Cut(before, ".")
	// Older servers returned a bare execution ID for these queries.
	if !cursor && !locations.scoped() {
		boundary = before
	}
	past := before == ""
	byFamily := family == "" && q == ""
	remaining := make([]string, 0, len(ordered))
	var next int
	var more bool
	for _, t := range ordered {
		// A later round or a status change can hide the cursor row between
		// pages. Its chronological position still bounds the next page.
		afterCursor := past
		if t.ID == boundary {
			past = true
		}
		id := providers.FamilyID(*t)
		round := counts[id] - seen[id]
		seen[id]++
		// Ordinarily show just the latest state. When searching, an earlier
		// matching result should open that exact execution.
		if byFamily && round < counts[id] {
			continue
		}
		if afterCursor {
			key := t.ID
			if byFamily {
				key = id
			}
			remaining = append(remaining, key)
		}
		if state != "" && taskHistoryStatus(t) != state {
			continue
		}
		summary, at := taskHistoryText(t), 0
		if q != "" {
			lower := strings.ToLower(summary)
			if pos := strings.Index(lower, q); pos >= 0 {
				at = utf8.RuneCountInString(lower[:pos])
			} else if !strings.Contains(strings.ToLower(strings.Join([]string{t.Name, t.CLI, t.Model, t.Team, t.ID, id, t.Run}, "\n")), q) {
				continue
			}
		}
		page.Total++
		if !afterCursor {
			continue
		}
		if len(page.Rows) == pageSize {
			more = true
			continue
		}
		page.Rows = append(page.Rows, taskHistoryRow{
			ID: t.ID, TaskID: id, Name: t.Name, Team: t.Team, Run: t.Run, CLI: t.CLI, Model: t.Model, State: t.Status, Outcome: t.Outcome, Created: t.Created,
			ParentTaskID: t.ParentTaskID, Depth: t.Level, Started: t.Started, Finished: t.Finished,
			Round: round, Rounds: counts[id], Summary: model.OneLine(reportSearchSnippet(summary, at)), AutoNext: t.AutoNext, AutoPending: t.AutoPending,
		})
		next = len(remaining)
	}
	if ctx.Err() != nil {
		return
	}
	if !past || cursor && before != taskHistoryCursor(query.Encode(), boundary, remaining) {
		apierr.WriteBody(w, http.StatusBadRequest, apierr.Body{Code: "task_history_changed", Error: "任务列表已变化，请刷新"})
		return
	}
	if more {
		page.Next = taskHistoryCursor(query.Encode(), page.Rows[pageSize-1].ID, remaining[next:])
	}
	writeJSON(w, http.StatusOK, page)
}
