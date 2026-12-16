package server

import (
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/workspace"
)

// History is an explicit, paged metadata read. Never load transcripts, compute
// worktree distances or reschedule old tasks just to browse previous rounds.
type taskHistoryRow struct {
	ID          string    `json:"id"`
	TaskID      string    `json:"taskID"`
	Name        string    `json:"name"`
	Team        string    `json:"team,omitempty"`
	Run         string    `json:"run,omitempty"`
	CLI         string    `json:"cli"`
	Model       string    `json:"model,omitempty"`
	State       string    `json:"state"`
	Outcome     string    `json:"outcome,omitempty"`
	Created     time.Time `json:"created"`
	Round       int       `json:"round"`
	Rounds      int       `json:"rounds"`
	Summary     string    `json:"summary,omitempty"`
	AutoPending bool      `json:"autoPending,omitempty"`
	AutoNext    string    `json:"autoNext,omitempty"`
}

type taskHistoryPage struct {
	Rows       []taskHistoryRow `json:"rows"`
	Total      int              `json:"total"`
	Next       string           `json:"next,omitempty"`
	Unreadable int              `json:"unreadable"`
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

func (s *Server) taskHistory(w http.ResponseWriter, r *http.Request, ws workspace.Workspace) {
	const pageSize = 50
	params := r.URL.Query()
	run, family, q, state := params.Get("run"), params.Get("family"), strings.ToLower(strings.TrimSpace(params.Get("q"))), params.Get("state")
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
	locations := s.tasks.locations(ws)
	var ordered []*providers.TaskMeta
	counts := make(map[string]int)
	for i := range tasks {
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
	page := taskHistoryPage{Rows: []taskHistoryRow{}, Unreadable: unreadable}
	seen := make(map[string]int)
	before := params.Get("before")
	for _, t := range ordered {
		// A later round or a status change can hide the cursor row between
		// pages. Its chronological position still bounds the next page.
		afterCursor := before == ""
		if t.ID == before {
			before = ""
		}
		id := providers.FamilyID(*t)
		round := counts[id] - seen[id]
		seen[id]++
		// Ordinarily show just the latest state. When searching, an earlier
		// matching result should open that exact execution.
		if family == "" && q == "" && round < counts[id] {
			continue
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
			page.Next = page.Rows[pageSize-1].ID
			continue
		}
		page.Rows = append(page.Rows, taskHistoryRow{
			ID: t.ID, TaskID: id, Name: t.Name, Team: t.Team, Run: t.Run, CLI: t.CLI, Model: t.Model, State: t.Status, Outcome: t.Outcome, Created: t.Created,
			Round: round, Rounds: counts[id], Summary: model.OneLine(reportSearchSnippet(summary, at)), AutoNext: t.AutoNext, AutoPending: t.AutoPending,
		})
	}
	if before != "" {
		fail(w, invalid("任务列表已变化，请刷新"))
		return
	}
	writeJSON(w, http.StatusOK, page)
}
