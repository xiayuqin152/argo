package providers

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"loom/internal/agent/model"
	"loom/internal/control"
)

// A task family is every execution sharing one TaskID: the first start and
// the send, answer, --again and automatic continuations after it (UT-03).
// Its id is the first execution's id; its rounds are its executions in
// creation order. A caller that only remembers the family — its id or its
// name — reaches the latest round through ResolveTaskRef.

// FamilyID is the family t belongs to.
func FamilyID(t TaskMeta) string { return firstNonEmpty(t.TaskID, t.ID) }

// CompareTaskRounds orders executions oldest first, breaking ties by ID.
// Projections need only these fields, even when the task has a large report.
func CompareTaskRounds(at time.Time, a string, bt time.Time, b string) int {
	if c := at.Compare(bt); c != 0 {
		return c
	}
	return strings.Compare(a, b)
}

// LatestTaskRounds selects the current execution of each family without
// copying or sorting reports. The result points into the supplied snapshot.
func LatestTaskRounds(tasks []TaskMeta) map[string]*TaskMeta {
	latest := make(map[string]*TaskMeta)
	for i := range tasks {
		t := &tasks[i]
		family := FamilyID(*t)
		if prev := latest[family]; prev == nil || CompareTaskRounds(t.Created, t.ID, prev.Created, prev.ID) > 0 {
			latest[family] = t
		}
	}
	return latest
}

func sortRounds(rounds []TaskMeta) {
	sort.SliceStable(rounds, func(i, j int) bool {
		a, b := &rounds[i], &rounds[j]
		return CompareTaskRounds(a.Created, a.ID, b.Created, b.ID) < 0
	})
}

// TaskFamilies groups tasks by family; each family's rounds are oldest first.
func TaskFamilies(tasks []TaskMeta) map[string][]TaskMeta {
	out := map[string][]TaskMeta{}
	for _, t := range tasks {
		id := FamilyID(t)
		out[id] = append(out[id], t)
	}
	for _, rounds := range out {
		sortRounds(rounds)
	}
	return out
}

// familyRounds projects just the requested family from an existing snapshot.
func familyRounds(tasks []TaskMeta, family string) []TaskMeta {
	var rounds []TaskMeta
	for i := range tasks {
		if FamilyID(tasks[i]) == family {
			rounds = append(rounds, tasks[i])
		}
	}
	sortRounds(rounds)
	return rounds
}

// TaskRef names one execution: ID exactly, or the latest round of the family
// Family, or of the family whose first or latest round is called Name among
// the tasks of Run (empty Run: the tasks started without a leader run).
type TaskRef struct {
	ID, Family, Name, Run string
	Team                  string // with Name: only the families of this --team
}

func refUsage(format string, a ...any) error {
	return &control.Error{Msg: fmt.Sprintf(format, a...), Code: control.CodeUsage}
}

// ResolveTaskRef finds the execution a reference names. An unknown family or
// name, or a name shared by several families, is a usage error that lists
// what to use instead.
func ResolveTaskRef(ref TaskRef) (TaskMeta, error) {
	if ref.ID != "" {
		return ReadTask(ref.ID)
	}
	if ref.Family == "" && ref.Name == "" {
		return TaskMeta{}, refUsage("需要任务 id、--family 或 --name")
	}
	tasks, err := ListTasksLenient()
	if tasks == nil && err != nil {
		return TaskMeta{}, err
	}
	families := TaskFamilies(tasks)
	if ref.Family != "" {
		rounds := families[ref.Family]
		if len(rounds) == 0 {
			// An execution id that is not the first round still names its family.
			for _, t := range tasks {
				if t.ID == ref.Family {
					rounds = families[FamilyID(t)]
				}
			}
		}
		if len(rounds) == 0 {
			return TaskMeta{}, refUsage("任务族不存在：%s", model.OneLine(ref.Family))
		}
		return rounds[len(rounds)-1], nil
	}
	runs, err := TeamRuns(ref.Run)
	if err != nil {
		return TaskMeta{}, err
	}
	var matches [][]TaskMeta
	for _, rounds := range families {
		first, last := rounds[0], rounds[len(rounds)-1]
		// A family is appended at most once, whether its stable first-round
		// name, its latest round's name, or both match.
		if (first.Name == ref.Name || last.Name == ref.Name) && runs[last.Run] && (ref.Team == "" || last.Team == ref.Team) {
			matches = append(matches, rounds)
		}
	}
	scope := "没有 Lead 的任务"
	if ref.Run != "" {
		scope = "团队 " + ref.Run
	}
	if ref.Team != "" {
		scope += "（--team " + ref.Team + "）"
	}
	switch len(matches) {
	case 0:
		return TaskMeta{}, refUsage("%s里没有名为「%s」的任务；用 argo task board 或 task list 查看名字", scope, model.OneLine(ref.Name))
	case 1:
		return matches[0][len(matches[0])-1], nil
	}
	sort.Slice(matches, func(i, j int) bool { return matches[i][0].Created.Before(matches[j][0].Created) })
	var list []string
	for _, rounds := range matches {
		list = append(list, fmt.Sprintf("%s（%d 轮，%s 创建）", rounds[0].ID, len(rounds), rounds[0].Created.Local().Format("01-02 15:04")))
	}
	return TaskMeta{}, refUsage("%s里有 %d 个名为「%s」的任务族：%s；用 --family <id> 指定一个", scope, len(matches), model.OneLine(ref.Name), strings.Join(list, "、"))
}

// latestRoundHint tells a sender that id is not the latest round of its
// family, and which execution is.
func latestRoundHint(tasks []TaskMeta, orig TaskMeta) string {
	rounds := familyRounds(tasks, FamilyID(orig))
	if len(rounds) == 0 {
		return ""
	}
	last := rounds[len(rounds)-1]
	if last.ID == orig.ID {
		return ""
	}
	return fmt.Sprintf("；最新一轮是 %s（第 %d 轮，%s）：对它 send，或用 --family %s / --name %q", last.ID, len(rounds), last.Status, FamilyID(orig), last.Name)
}

// ReportPath is t's report file as an absolute path, "" when it has none.
func ReportPath(t TaskMeta) string {
	if t.ReportFile == "" || filepath.IsAbs(t.ReportFile) {
		return t.ReportFile
	}
	return filepath.Join(t.Workdir, t.ReportFile)
}

// BoardRow is one family of the review board (UT-07, `loomd task board`,
// GET /api/tasks/board): its rounds, the latest round's state and report,
// and its worktree's commits and line counts against base.
type BoardRow struct {
	Family       string      `json:"family"`
	Name         string      `json:"name"`
	FamilyName   string      `json:"familyName,omitempty"`
	CLI          string      `json:"cli"`
	Role         string      `json:"role,omitempty"`
	Run          string      `json:"run,omitempty"`
	ParentTaskID *string     `json:"parentTaskId,omitempty"`
	Level        *int        `json:"level,omitempty"`
	Latest       string      `json:"latest"`
	Rounds      int         `json:"rounds"`
	State       string      `json:"state"`
	Outcome     string      `json:"outcome"`
	DurationSec int64       `json:"durationSec"` // all rounds' running time
	Summary     string      `json:"summary,omitempty"`
	ReportError string      `json:"reportError,omitempty"`
	Error       string      `json:"error,omitempty"`
	Gateway     bool        `json:"gateway,omitempty"`
	Workdir     string      `json:"workdir"`
	Created     time.Time   `json:"created"`
	Finished    *time.Time  `json:"finished,omitempty"`
	Worktree    *BoardDiff  `json:"worktree,omitempty"`
	StatsError  string      `json:"statsError,omitempty"`
	Report      *TaskReport `json:"report,omitempty"`
	// ReportFile is the newest round's report file (UT-08), absolute.
	ReportFile string `json:"reportFile,omitempty"`
	// Review is the LD's review record (UT-09); ReviewError why it could
	// not be read.
	Review            *TaskReview `json:"review,omitempty"`
	ReviewError       string      `json:"reviewError,omitempty"`
	ReviewStale       bool        `json:"reviewStale,omitempty"`
	ReviewStaleReason string      `json:"reviewStaleReason,omitempty"`
	roundIDs          []string
}

// BoardDiff is a family worktree's changes against its base, counted the
// same way as a race comparison (raceStats).
type BoardDiff struct {
	Repo        string     `json:"repo"`
	Branch      string     `json:"branch"`
	Base        string     `json:"base"`
	BaseCommit  string     `json:"baseCommit"`
	Path        string     `json:"path"`
	Adopted     bool       `json:"adopted,omitempty"`
	Removed     bool       `json:"removed,omitempty"`
	Commits     int        `json:"commits"`
	Committed   RaceChange `json:"committed"`
	Uncommitted RaceChange `json:"uncommitted"`
	Total       RaceChange `json:"total"`
}

// BoardFilter selects the families of a board: those of IDs (any execution
// or family id), of Run, or with a workdir (or worktree repository) inside
// Dir; Since leaves out families whose latest round ended and was created
// and finished before it. At least one
// of IDs, Run and Dir is required.
type BoardFilter struct {
	IDs          []string
	Run          string
	Team         string // families with a round started with --team Team
	Dir          string
	Since        time.Time
	Parent       string // direct child families of this parent execution/family id
	LeadChildren bool   // direct L1 child families of Lead (parent_task_id == "")
}

func familyParentTaskID(rounds []TaskMeta) *string {
	for i := len(rounds) - 1; i >= 0; i-- {
		if rounds[i].ParentTaskID != nil {
			return taskCloneStringPtr(rounds[i].ParentTaskID)
		}
	}
	return nil
}

func familyLevel(rounds []TaskMeta) *int {
	for i := len(rounds) - 1; i >= 0; i-- {
		if rounds[i].Level != nil {
			return taskCloneIntPtr(rounds[i].Level)
		}
	}
	return nil
}

func boardMatchesParent(rounds []TaskMeta, parentIDs map[string]bool, leadChildren bool) bool {
	if len(parentIDs) == 0 && !leadChildren {
		return true
	}
	pid := familyParentTaskID(rounds)
	if pid == nil {
		return false
	}
	if leadChildren {
		return *pid == ""
	}
	return *pid != "" && parentIDs[*pid]
}

func within(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// TaskBoard reads one row per selected family, oldest family first. Git runs
// only for the families shown; a family whose worktree cannot be read keeps
// its row with StatsError. refresh reconciles each unfinished latest round
// first (the CLI, like task list); the page reads without changing anything.
// Damaged task records are left out and returned as the error next to the
// rows of every readable family.
func TaskBoard(f BoardFilter, refresh bool) ([]BoardRow, error) {
	if f.Parent != "" && f.LeadChildren {
		return nil, refUsage("--parent 和 --children 不能同时指定")
	}
	if len(f.IDs) == 0 && f.Run == "" && f.Team == "" && f.Dir == "" && f.Since.IsZero() && f.Parent == "" && !f.LeadChildren {
		return nil, refUsage("需要选择任务：<id…>、--run、--team、--parent、--children、-w <目录> 或 --since")
	}
	tasks, damaged := listTasksLenient(!refresh)
	if tasks == nil && damaged != nil {
		return nil, damaged
	}
	tasks, err := FilterVisibleTasksForCaller(tasks)
	if err != nil {
		return nil, err
	}
	families := TaskFamilies(tasks)
	want := map[string]bool{}
	for _, id := range f.IDs {
		found := false
		for _, t := range tasks {
			if t.ID == id || FamilyID(t) == id {
				want[FamilyID(t)], found = true, true
			}
		}
		if !found {
			return nil, refUsage("任务不存在：%s", model.OneLine(id))
		}
	}
	var parentIDs map[string]bool
	if f.Parent != "" {
		parentIDs = map[string]bool{f.Parent: true}
		for _, t := range tasks {
			if t.ID == f.Parent || FamilyID(t) == f.Parent {
				famID := FamilyID(t)
				parentIDs[famID] = true
				for _, pr := range families[famID] {
					parentIDs[pr.ID] = true
				}
				break
			}
		}
	}
	runs, err := TeamRuns(f.Run)
	if err != nil {
		return nil, err
	}
	rows := []BoardRow{}
	for fam, rounds := range families {
		if !boardSelects(f, runs, want[fam], rounds) {
			continue
		}
		if !boardMatchesParent(rounds, parentIDs, f.LeadChildren) {
			continue
		}
		if last := rounds[len(rounds)-1]; !f.Since.IsZero() && last.Ended() && last.Created.Before(f.Since) && (last.Finished == nil || last.Finished.Before(f.Since)) {
			continue
		}
		if last := &rounds[len(rounds)-1]; refresh && !last.Ended() && last.Status != TaskQueued {
			fresh, err := RefreshTask(last.ID)
			if err != nil {
				return nil, err
			}
			*last = fresh
		}
		rows = append(rows, boardRow(fam, rounds))
	}
	sort.Slice(rows, func(i, j int) bool {
		if !rows[i].Created.Equal(rows[j].Created) {
			return rows[i].Created.Before(rows[j].Created)
		}
		return rows[i].Family < rows[j].Family
	})
	return rows, damaged
}

func boardSelects(f BoardFilter, runs map[string]bool, named bool, rounds []TaskMeta) bool {
	if named {
		return true
	}
	if len(f.IDs) == 0 && f.Run == "" && f.Team == "" && f.Dir == "" && (!f.Since.IsZero() || f.Parent != "" || f.LeadChildren) {
		return true
	}
	for _, t := range rounds {
		if f.Run != "" && runs[t.Run] || f.Team != "" && t.Team == f.Team {
			return true
		}
		if f.Dir != "" {
			if within(f.Dir, t.Workdir) || t.Worktree != nil && within(f.Dir, t.Worktree.Repo) {
				return true
			}
		}
	}
	return false
}

func boardRow(fam string, rounds []TaskMeta) BoardRow {
	last := rounds[len(rounds)-1]
	rids := make([]string, 0, len(rounds)+1)
	rids = append(rids, fam)
	for _, rt := range rounds {
		rids = append(rids, rt.ID)
	}
	row := BoardRow{
		Family: fam, Name: last.Name, FamilyName: rounds[0].Name, CLI: last.CLI, Role: last.Role, Run: last.Run,
		ParentTaskID: familyParentTaskID(rounds), Level: familyLevel(rounds),
		Latest: last.ID, Rounds: len(rounds), roundIDs: rids,
		State: last.Status, Outcome: last.Outcome, ReportError: last.ReportError, Error: model.Clean(last.Error), Gateway: last.Gateway,
		Workdir: last.Workdir, Created: rounds[0].Created, Finished: last.Finished, Report: last.Report,
	}
	if last.Report != nil {
		row.Summary = model.Clip(model.OneLine(last.Report.Summary), 200)
	}
	if r, err := ReadTaskReview(fam); err != nil {
		row.ReviewError = model.OneLine(err.Error())
	} else {
		row.Review = r
	}
	for i := len(rounds) - 1; i >= 0 && row.ReportFile == ""; i-- {
		row.ReportFile = ReportPath(rounds[i])
	}
	for _, t := range rounds {
		if t.Started == nil {
			continue
		}
		end := time.Now()
		if t.Finished != nil {
			end = *t.Finished
		}
		row.DurationSec += int64(end.Sub(*t.Started).Seconds())
	}
	// The latest round's worktree: send and --again keep the same one.
	var w *TaskWorktree
	for i := len(rounds) - 1; i >= 0 && w == nil; i-- {
		w = rounds[i].Worktree
	}
	if w == nil {
		return row
	}
	base := w.baseOf()
	d := &BoardDiff{Repo: w.Repo, Branch: w.Branch, Base: w.Base, BaseCommit: base, Path: w.Path, Adopted: w.Adopted, Removed: w.RemovedAt != nil}
	row.Worktree = d
	if row.Review != nil && row.ReviewError == "" && row.Review.State == ReviewAccepted {
		row.ReviewStale, row.ReviewStaleReason = TaskReviewFreshness(row.Review, w)
	}
	if !d.Removed {
		if _, err := os.Stat(w.Path); errors.Is(err, os.ErrNotExist) {
			row.StatsError = "工作树目录不存在：" + w.Path
			return row
		}
	}
	var mv RaceMemberView
	if err := raceStats(base, w, &mv); err != nil {
		row.StatsError = model.OneLine(err.Error())
	}
	d.Commits, d.Committed, d.Uncommitted, d.Total = mv.Commits, mv.Committed, mv.Uncommitted, mv.Total
	return row
}
