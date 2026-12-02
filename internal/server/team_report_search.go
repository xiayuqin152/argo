package server

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/workspace"
)

const (
	reportSearchRecords = 2048
	reportSearchBytes   = 32 << 20
	reportSearchRecord  = 1 << 20
	reportSearchPage    = 25
)

type reportSearchMatch struct {
	Field   string `json:"field"`
	Snippet string `json:"snippet"`
	Path    string `json:"path,omitempty"`
}

type reportSearchRow struct {
	ID          string              `json:"id"`
	Family      string              `json:"family"`
	Name        string              `json:"name"`
	Round       int                 `json:"round"`
	Rounds      int                 `json:"rounds"`
	Latest      string              `json:"latest"`
	State       string              `json:"state"`
	Outcome     string              `json:"outcome"`
	Check       string              `json:"check"`
	ReportError string              `json:"reportError,omitempty"`
	Matches     []reportSearchMatch `json:"matches"`
	MoreMatches int                 `json:"moreMatches"`
	created     time.Time
}

type reportSearchCoverage struct {
	ScopeScanned    int      `json:"scopeScanned"`
	ScopeUnreadable int      `json:"scopeUnreadable"`
	Scanned         int      `json:"scanned"`
	Executions      int      `json:"executions"`
	Searched        int      `json:"searched"`
	MissingReports  int      `json:"missingReports"`
	ProtocolErrors  int      `json:"protocolErrors"`
	Unreadable      int      `json:"unreadable"`
	Errors          []string `json:"errors"`
	Truncated       bool     `json:"truncated"`
	Reason          string   `json:"reason,omitempty"`
}

type reportSearchReply struct {
	Workspace string               `json:"workspace"`
	Run       string               `json:"run"`
	Query     string               `json:"query"`
	History   bool                 `json:"history"`
	Rows      []reportSearchRow    `json:"rows"`
	Total     int                  `json:"total"`
	Next      *int                 `json:"next"`
	Coverage  reportSearchCoverage `json:"coverage"`
}

// This explicit query reads only task metadata. It does not load the Agent
// snapshot, reconcile processes, read report files or advance the task queue.
func (s *Server) searchTeamReports(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	budget := newReportSearchBudget(ctx)
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if q == "" || utf8.RuneCountInString(q) > 200 {
		fail(w, invalid("请输入 1–200 字的汇报关键词或文件路径"))
		return
	}
	wsID, run := r.URL.Query().Get("ws"), r.PathValue("run")
	if wsID == "" {
		fail(w, invalid("缺少工作区"))
		return
	}
	ws, err := s.workspaceOf(wsID)
	if err != nil {
		fail(w, err)
		return
	}
	limit, err := budget.Take()
	if err != nil {
		fail(w, err)
		return
	}
	m, n, err := store.ManifestLimited(run, limit)
	budget.BytesLeft -= n
	if err != nil {
		agentFail(w, err)
		return
	}
	if m.WorkspaceID != ws.ID {
		writeError(w, http.StatusNotFound, errors.New("该团队不在此工作区"))
		return
	}
	history := r.URL.Query().Get("history") == "1"
	offset := 0
	if value := r.URL.Query().Get("offset"); value != "" {
		offset, err = strconv.Atoi(value)
		if err != nil || offset < 0 || offset > reportSearchRecords {
			fail(w, invalid("无效的搜索页"))
			return
		}
	}
	team, err := providers.ReportSearchTeamOf(m, budget)
	if err != nil {
		fail(w, err)
		return
	}
	rows, coverage, err := scanTeamReports(ctx, ws, team, q, history, budget)
	if err != nil {
		fail(w, err)
		return
	}
	start, end := min(offset, len(rows)), min(offset+reportSearchPage, len(rows))
	out := reportSearchReply{Workspace: ws.ID, Run: run, Query: q, History: history,
		Rows: rows[start:end], Total: len(rows), Coverage: coverage}
	if end < len(rows) {
		out.Next = &end
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, out)
}

func newReportSearchBudget(ctx context.Context) *providers.ReportSearchBudget {
	return &providers.ReportSearchBudget{Context: ctx, RecordsLeft: reportSearchRecords, BytesLeft: reportSearchBytes, RecordLimit: reportSearchRecord}
}

func reportSearchStop(c *reportSearchCoverage, err error) error {
	if errors.Is(err, context.Canceled) {
		return err
	}
	c.Truncated = true
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		c.Reason = "已达到 3 秒读取时限"
	case errors.Is(err, providers.ErrReportSearchBytes):
		c.Reason = "已达到 32 MiB 元数据读取上限"
	default:
		c.Reason = "已达到 2048 项元数据读取上限"
	}
	return nil
}

type latestReportRound struct {
	row          reportSearchRow
	rounds       int
	workdir      string
	report       *providers.TaskReport
	reportFile   string
	coordination *providers.TaskCoordination
	attempts     int
}

func scanTeamReports(ctx context.Context, ws workspace.Workspace, team providers.ReportSearchTeam, query string, history bool, budget *providers.ReportSearchBudget) ([]reportSearchRow, reportSearchCoverage, error) {
	c := reportSearchCoverage{Errors: []string{}, ScopeScanned: reportSearchRecords - budget.RecordsLeft, ScopeUnreadable: team.Unreadable}
	rows := []reportSearchRow{}
	if team.Stopped != nil {
		err := reportSearchStop(&c, team.Stopped)
		return rows, c, err
	}
	if err := ctx.Err(); err != nil {
		err = reportSearchStop(&c, err)
		return rows, c, err
	}
	dir, err := providers.TasksDir()
	if err != nil {
		return rows, c, err
	}
	f, err := os.OpenFile(dir, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) {
		return rows, c, nil
	}
	if err != nil {
		return rows, c, err
	}
	defer f.Close()
	entries, err := f.ReadDir(budget.RecordsLeft + 1)
	if err != nil && !errors.Is(err, io.EOF) {
		return rows, c, err
	}
	if len(entries) > budget.RecordsLeft {
		reportSearchStop(&c, providers.ErrReportSearchRecords)
		entries = entries[:budget.RecordsLeft]
	}
	qLower := strings.ToLower(query)
	resolveCache := map[string]error{}
	// Keep only metadata needed for family ordering and the allowed matches.
	var families map[string][]reportSearchRow
	var latestFamilies map[string]latestReportRound
	if history {
		families = map[string][]reportSearchRow{}
	} else {
		latestFamilies = map[string]latestReportRound{}
	}
	unknownRuns := map[string]bool{}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			if errors.Is(err, context.Canceled) {
				return rows, c, err
			}
			c.Truncated, c.Reason = true, "已达到 3 秒读取时限"
			break
		}
		if !entry.IsDir() {
			continue
		}
		limit, err := budget.Take()
		if err != nil {
			if err := reportSearchStop(&c, err); err != nil {
				return rows, c, err
			}
			break
		}
		c.Scanned++
		var task providers.TaskMeta
		var n int64
		task, n, err = providers.ReadTaskLimited(entry.Name(), limit)
		budget.BytesLeft -= n
		if err == nil && task.ID != entry.Name() {
			err = errors.New("执行 ID 与记录目录不一致")
		}
		if err != nil {
			c.Unreadable++
			if len(c.Errors) < 5 {
				// A damaged record's team cannot be established. Do not expose
				// another workspace's IDs, paths or contents in this response.
				c.Errors = append(c.Errors, reportSearchError(err))
			}
			continue
		}
		inWorkspace, err := taskInWorkspaceContextCached(ctx, ws, task, resolveCache)
		if err != nil {
			if ctx.Err() != nil {
				if err := reportSearchStop(&c, ctx.Err()); err != nil {
					return rows, c, err
				}
				break
			}
			c.Unreadable++
			if len(c.Errors) < 5 {
				c.Errors = append(c.Errors, "存在操作系统无法表示的任务路径，所属工作区未确认")
			}
			continue
		}
		if !inWorkspace {
			continue
		}
		if team.KnownRuns != nil && task.Run != "" && !team.KnownRuns[task.Run] && !unknownRuns[task.Run] {
			unknownRuns[task.Run] = true
			c.ScopeUnreadable++ // coverage only; never use this claim to join
		}
		if !team.Runs[task.Run] {
			continue
		}
		c.Executions++
		if task.Report == nil {
			c.MissingReports++
		}
		if task.Outcome == providers.OutcomeProtocolError {
			c.ProtocolErrors++
		}
		row := reportSearchRow{ID: task.ID, Family: providers.FamilyID(task), Name: model.Clean(task.Name),
			State: task.Status, Outcome: task.Outcome, Check: "none",
			ReportError: model.Clean(task.ReportError), created: task.Created}
		// TaskCheckView can refresh a disappeared runner and read its log.
		// Search displays only the saved check, within this metadata budget.
		if task.Check != nil {
			row.Check = task.Check.State
			if row.Check == providers.CheckStateRunning {
				row.Check = "checking"
			}
		}
		if history {
			row.Matches, row.MoreMatches = matchTaskReportLower(task, qLower)
			families[row.Family] = append(families[row.Family], row)
		} else {
			cur, ok := latestFamilies[row.Family]
			if !ok {
				latestFamilies[row.Family] = latestReportRound{
					row:          row,
					rounds:       1,
					workdir:      task.Workdir,
					report:       task.Report,
					reportFile:   task.ReportFile,
					coordination: task.Coordination,
					attempts:     task.Attempts,
				}
			} else {
				cur.rounds++
				if row.created.After(cur.row.created) || (row.created.Equal(cur.row.created) && row.ID > cur.row.ID) {
					cur.row = row
					cur.workdir = task.Workdir
					cur.report = task.Report
					cur.reportFile = task.ReportFile
					cur.coordination = task.Coordination
					cur.attempts = task.Attempts
				}
				latestFamilies[row.Family] = cur
			}
		}
	}
	// An unread record could be a newer round. Never present an older readable
	// round as the family's latest when collection was incomplete.
	if c.ScopeUnreadable > 0 {
		c.Errors = append(c.Errors, "团队范围元数据缺失、不可读或路径无效，关联轮次可能未加载")
	}
	if err := ctx.Err(); err != nil {
		if err := reportSearchStop(&c, err); err != nil {
			return rows, c, err
		}
	}
	if budget.BytesLeft < 0 {
		reportSearchStop(&c, providers.ErrReportSearchBytes)
	}
	if !history && (c.Truncated || c.Unreadable > 0 || c.ScopeUnreadable > 0) {
		return rows, c, nil
	}
	if history {
		for _, rounds := range families {
			sort.Slice(rounds, func(i, j int) bool {
				if rounds[i].created.Equal(rounds[j].created) {
					return rounds[i].ID < rounds[j].ID
				}
				return rounds[i].created.Before(rounds[j].created)
			})
			for i, row := range rounds {
				c.Searched++
				if len(row.Matches) == 0 {
					continue
				}
				row.Round, row.Rounds, row.Latest = i+1, len(rounds), rounds[len(rounds)-1].ID
				rows = append(rows, row)
			}
		}
	} else {
		for _, fam := range latestFamilies {
			if err := ctx.Err(); err != nil {
				if err := reportSearchStop(&c, err); err != nil {
					return []reportSearchRow{}, c, err
				}
				c.Searched = 0
				return []reportSearchRow{}, c, nil
			}
			c.Searched++
			meta := providers.TaskMeta{
				Workdir:      fam.workdir,
				Report:       fam.report,
				ReportFile:   fam.reportFile,
				Coordination: fam.coordination,
				Attempts:     fam.attempts,
			}
			matches, more := matchTaskReportLower(meta, qLower)
			if len(matches) == 0 {
				continue
			}
			row := fam.row
			row.Matches, row.MoreMatches = matches, more
			row.Round, row.Rounds, row.Latest = fam.rounds, fam.rounds, row.ID
			rows = append(rows, row)
		}
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].created.Equal(rows[j].created) {
			return rows[i].ID > rows[j].ID
		}
		return rows[i].created.After(rows[j].created)
	})
	return rows, c, nil
}

// The same authorization as taskInWorkspace, with the query's context at
// every path lookup. A managed worktree may still belong through its repo;
// a missing directory alone never grants membership.
func taskInWorkspaceContext(ctx context.Context, ws workspace.Workspace, task providers.TaskMeta) (bool, error) {
	return taskInWorkspaceContextCached(ctx, ws, task, nil)
}

func taskInWorkspaceContextCached(ctx context.Context, ws workspace.Workspace, task providers.TaskMeta, cache map[string]error) (bool, error) {
	var locations [2]string
	n := 1
	locations[0] = task.Workdir
	if task.Worktree != nil {
		locations[1] = task.Worktree.Repo
		n = 2
	}
	for _, path := range locations[:n] {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		var err error
		if cache != nil {
			var cached bool
			err, cached = cache[path]
			if !cached {
				_, err = ws.ResolveContext(ctx, path)
				if ctx.Err() == nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
					cache[path] = err
				}
			}
		} else {
			_, err = ws.ResolveContext(ctx, path)
		}
		if err == nil {
			return true, nil
		}
		if !errors.Is(err, workspace.ErrForbidden) && !errors.Is(err, os.ErrNotExist) {
			return false, err
		}
	}
	return false, nil
}

func reportSearchError(err error) string {
	if errors.Is(err, os.ErrNotExist) {
		return "存在尚未发布或已删除的任务记录"
	}
	return "存在损坏、不支持或超过读取上限的任务记录"
}

func matchTaskReport(t providers.TaskMeta, query string) ([]reportSearchMatch, int) {
	return matchTaskReportLower(t, strings.ToLower(query))
}

func reportSearchSnippet(text string, atRune int) string {
	startRune := max(0, atRune-35)
	endRune := atRune + 125
	startByte := 0
	endByte := len(text)
	truncatedTail := false

	runeIdx := 0
	for i := 0; i < len(text); {
		if runeIdx == startRune {
			startByte = i
		}
		if runeIdx == endRune {
			endByte = i
			truncatedTail = true
			break
		}
		if text[i] < utf8.RuneSelf {
			i++
		} else {
			_, size := utf8.DecodeRuneInString(text[i:])
			i += size
		}
		runeIdx++
	}
	if startRune > 0 && runeIdx <= startRune {
		startByte = len(text)
	}
	window := text[startByte:endByte]
	switch {
	case startRune > 0 && truncatedTail:
		return "…" + window + "…"
	case startRune > 0:
		return "…" + window
	case truncatedTail:
		return window + "…"
	default:
		return window
	}
}

func matchTaskReportLower(t providers.TaskMeta, q string) ([]reportSearchMatch, int) {
	matches := []reportSearchMatch{}
	more := 0
	add := func(field, text, rawPath string, resolvePath bool) {
		if text == "" && q != "" {
			return
		}
		text = model.Clean(text)
		if text == "" && q != "" {
			return
		}
		lower := strings.ToLower(text)
		at := strings.Index(lower, q)
		if at < 0 {
			return
		}
		if len(matches) >= 4 {
			more++
			return
		}
		var path string
		if resolvePath {
			path = reportSearchPath(t.Workdir, rawPath)
		}
		// Match before shortening, including long paths and Chinese text.
		atRune := utf8.RuneCountInString(lower[:at])
		snippet := reportSearchSnippet(text, atRune)
		matches = append(matches, reportSearchMatch{Field: field, Snippet: snippet, Path: path})
	}
	if t.Report != nil {
		add("summary", t.Report.Summary, "", false)
		for _, path := range t.Report.Changed {
			add("changed", path, path, true)
		}
	}
	addReferences := func(m *providers.TaskMessage, includeReportFile bool) {
		if includeReportFile {
			add("reportFile", m.ReportFile, m.ReportFile, true)
		}
		for i := range m.Artifacts {
			artifact := &m.Artifacts[i]
			add("artifact.label", artifact.Label, artifact.Path, true)
			add("artifact.path", artifact.Path, artifact.Path, true)
		}
	}
	// A later protocol error does not revoke a previously accepted result.
	// Recover its own references from the message matching the accepted
	// projection. ReportFile and Progress may since hold receipt-only data.
	if t.Coordination != nil && t.Coordination.Error != "" {
		for i := range t.Coordination.Messages {
			m := &t.Coordination.Messages[i]
			if t.Report != nil && m.Kind == "result" && m.Source.Retry == t.Attempts && reflect.DeepEqual(m.Report, t.Report) {
				addReferences(m, true)
				// Progress preceding the accepted result was accepted too.
				// A later progress may be receipt-only and supplies no proof.
				if p := t.Coordination.Progress; p != nil && p.Source.Retry == t.Attempts && p.Seq > 0 && p.Seq < m.Seq {
					addReferences(p, true)
				}
				break
			}
		}
		return matches, more
	}
	add("reportFile", t.ReportFile, t.ReportFile, true)
	if c := t.Coordination; c != nil {
		for i := range c.Messages {
			m := &c.Messages[i]
			if m.Source.Retry != t.Attempts || m.Kind == "result" && t.Report == nil {
				continue
			}
			// The current reportFile projection was added once above.
			addReferences(m, false)
		}
		if p := c.Progress; p != nil {
			if p.Source.Retry == t.Attempts && (p.Kind != "result" || t.Report != nil) {
				addReferences(p, false)
			}
		}
	}
	return matches, more
}

func reportSearchPath(workdir, path string) string {
	if path == "" || !filepath.IsAbs(path) && !filepath.IsAbs(workdir) {
		return ""
	}
	return providers.ReportPath(providers.TaskMeta{Workdir: workdir, ReportFile: path})
}
