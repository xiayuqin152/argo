package providers

import (
	"fmt"
	"os"
	"sort"
	"strings"
)

// StopTarget describes one execution in a stop-preview or cascade-stop set.
type StopTarget struct {
	ID           string  `json:"id"`
	TaskID       string  `json:"taskId"`
	Name         string  `json:"name"`
	CLI          string  `json:"cli"`
	Role         string  `json:"role,omitempty"`
	Status       string  `json:"status"`
	Outcome      string  `json:"outcome"`
	Level        *int    `json:"level,omitempty"`
	ParentTaskID *string `json:"parentTaskId,omitempty"`
	Active       bool    `json:"active"`
}

// StopPreview summarizes what stopping id (with or without cascading to active
// descendants) will affect, strictly read-only.
type StopPreview struct {
	Root              StopTarget   `json:"root"`
	ActiveDescendants []StopTarget `json:"activeDescendants"`
	TotalDescendants  int          `json:"totalDescendants"`
	UnreadableCount   int          `json:"unreadableCount,omitempty"`
}

// TaskTreeRollup aggregates non-history descendant lifecycle states under a node.
type TaskTreeRollup struct {
	Total     int `json:"total"`
	Active    int `json:"active"`
	Running   int `json:"running"`
	Starting  int `json:"starting"`
	Queued    int `json:"queued"`
	Waiting   int `json:"waiting"`
	Done      int `json:"done"`
	Failed    int `json:"failed"`
	Cancelled int `json:"cancelled"`
}

// TaskTreeNode is one node of the read-only hierarchy projection (`argo task tree`).
type TaskTreeNode struct {
	ID               string          `json:"id"`
	TaskID           string          `json:"task_id"`
	Name             string          `json:"name"`
	CLI              string          `json:"cli"`
	Role             string          `json:"role,omitempty"`
	Model            string          `json:"model,omitempty"`
	Autonomy         string          `json:"autonomy"`
	Run              string          `json:"run,omitempty"`
	Team             string          `json:"team,omitempty"`
	Status           string          `json:"status"`
	Outcome          string          `json:"outcome"`
	ParentTaskID     *string         `json:"parent_task_id"`
	Level            *int            `json:"level"`
	TreeDepth        int             `json:"tree_depth"`
	Round            int             `json:"round"`
	Rounds           int             `json:"rounds"`
	History          bool            `json:"history,omitempty"`
	ParentUnrecorded bool            `json:"parent_unrecorded,omitempty"`
	Subtree          TaskTreeRollup  `json:"subtree"`
	Children         []*TaskTreeNode `json:"children"`
}

// TaskTreeOptions selects and filters `BuildTaskTree`.
type TaskTreeOptions struct {
	RootID     string
	ParentID   string
	Run        string
	Team       string
	ActiveOnly bool
	AllRounds  bool
}

func stopTargetOf(t TaskMeta) StopTarget {
	active := !t.Ended() || checkQueued(t.Check) || t.AutoPending
	return StopTarget{
		ID:           t.ID,
		TaskID:       FamilyID(t),
		Name:         t.Name,
		CLI:          t.CLI,
		Role:         t.Role,
		Status:       t.Status,
		Outcome:      t.Outcome,
		Level:        taskCloneIntPtr(t.Level),
		ParentTaskID: taskCloneStringPtr(t.ParentTaskID),
		Active:       active,
	}
}

// TaskDescendants returns all delegated descendants of rootID (and rounds in
// rootID's family within the same team), ordered parent-before-child by BFS
// distance then Created/ID.
func TaskDescendants(tasks []TaskMeta, rootID string) []TaskMeta {
	byID := make(map[string]TaskMeta, len(tasks))
	for _, t := range tasks {
		byID[t.ID] = t
	}
	root, ok := byID[rootID]
	if !ok {
		for _, t := range tasks {
			if FamilyID(t) == rootID {
				root = t
				ok = true
			}
		}
	}
	if !ok {
		return nil
	}
	var teamRuns map[string]bool
	if root.Run != "" {
		if r, err := TeamRuns(root.Run); err == nil {
			teamRuns = r
		}
	}
	inSameTeam := func(t TaskMeta) bool {
		if root.Run == "" {
			return t.Run == "" && t.Team == root.Team
		}
		if teamRuns != nil {
			return teamRuns[t.Run]
		}
		return t.Run == root.Run
	}
	rootFam := FamilyID(root)
	dist := map[string]int{root.ID: 0}
	for _, t := range tasks {
		if inSameTeam(t) && FamilyID(t) == rootFam {
			dist[t.ID] = 0
		}
	}
	for pass := 0; pass < 8; pass++ {
		changed := false
		for _, t := range tasks {
			if _, seen := dist[t.ID]; seen || !inSameTeam(t) {
				continue
			}
			if t.ParentTaskID == nil || *t.ParentTaskID == "" {
				continue
			}
			if d, ok := dist[*t.ParentTaskID]; ok {
				dist[t.ID] = d + 1
				changed = true
			}
		}
		if !changed {
			break
		}
	}
	type item struct {
		task TaskMeta
		dist int
	}
	var items []item
	for _, t := range tasks {
		if d, ok := dist[t.ID]; ok && d > 0 {
			items = append(items, item{task: t, dist: d})
		}
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].dist != items[j].dist {
			return items[i].dist < items[j].dist
		}
		return CompareTaskRounds(items[i].task.Created, items[i].task.ID, items[j].task.Created, items[j].task.ID) < 0
	})
	out := make([]TaskMeta, len(items))
	for i, it := range items {
		out[i] = it.task
	}
	return out
}

// PreviewStopTask reads id and its descendants strictly read-only to preview
// what a cascade stop will affect.
func PreviewStopTask(id string) (StopPreview, error) {
	auth, err := callerTaskTeamAuth()
	if err != nil {
		return StopPreview{}, err
	}
	var root TaskMeta
	if auth.scoped {
		root, err = auth.authorizeTaskReadOnly(id)
		if err != nil {
			return StopPreview{}, err
		}
	} else {
		root, err = ReadTaskReadOnly(id)
		if err != nil {
			return StopPreview{}, err
		}
	}
	tasks, broken, err := scanTaskRecords(true, taskScanLenient)
	if err != nil {
		return StopPreview{}, err
	}
	desc := TaskDescendants(tasks, root.ID)
	preview := StopPreview{
		Root:              stopTargetOf(root),
		ActiveDescendants: []StopTarget{},
		TotalDescendants:  len(desc),
		UnreadableCount:   len(broken),
	}
	for _, d := range desc {
		st := stopTargetOf(d)
		if st.Active {
			preview.ActiveDescendants = append(preview.ActiveDescendants, st)
		}
	}
	return preview, nil
}

func classifyTreeRollupSelf(t TaskMeta, isLatest bool, r *TaskTreeRollup) {
	r.Total++
	switch t.Status {
	case TaskQueued:
		r.Queued++
		r.Active++
	case TaskStarting:
		r.Starting++
		r.Active++
	case TaskRunning:
		if TaskAsk(t) != "" {
			r.Waiting++
		} else {
			r.Running++
		}
		r.Active++
	case TaskDone:
		if isLatest && t.Outcome == OutcomeBlocked && !t.AutoPending && t.AutoNext == "" && TaskAsk(t) != "" {
			r.Waiting++
			r.Active++
		} else {
			r.Done++
		}
	case TaskFailed, TaskCrashed:
		r.Failed++
	case TaskCancelled:
		r.Cancelled++
	}
}

func addTreeRollup(dst *TaskTreeRollup, src TaskTreeRollup) {
	dst.Total += src.Total
	dst.Active += src.Active
	dst.Running += src.Running
	dst.Starting += src.Starting
	dst.Queued += src.Queued
	dst.Waiting += src.Waiting
	dst.Done += src.Done
	dst.Failed += src.Failed
	dst.Cancelled += src.Cancelled
}

// BuildTaskTree constructs a cycle-safe, family-grouped hierarchy projection
// from a read-only slice of TaskMeta records.
func BuildTaskTree(tasks []TaskMeta, runs map[string]bool, opts TaskTreeOptions) ([]*TaskTreeNode, TaskTreeRollup, error) {
	filtered := make([]TaskMeta, 0, len(tasks))
	for _, t := range tasks {
		if opts.Run != "" && !runs[t.Run] {
			continue
		}
		if opts.Team != "" && t.Team != opts.Team {
			continue
		}
		filtered = append(filtered, t)
	}
	sort.Slice(filtered, func(i, j int) bool {
		return CompareTaskRounds(filtered[i].Created, filtered[i].ID, filtered[j].Created, filtered[j].ID) < 0
	})

	families := TaskFamilies(filtered)
	var nodes []*TaskTreeNode
	byExecID := map[string]*TaskTreeNode{}
	canonicalByExec := map[string]*TaskTreeNode{}

	placedFam := map[string]bool{}
	for _, t := range filtered {
		fam := FamilyID(t)
		if placedFam[fam] {
			continue
		}
		placedFam[fam] = true
		rounds := families[fam]
		last := rounds[len(rounds)-1]
		pid := familyParentTaskID(rounds)
		lvl := familyLevel(rounds)
		rep := &TaskTreeNode{
			ID:               last.ID,
			TaskID:           fam,
			Name:             last.Name,
			CLI:              last.CLI,
			Role:             last.Role,
			Model:            last.Model,
			Autonomy:         last.Autonomy,
			Run:              last.Run,
			Team:             last.Team,
			Status:           last.Status,
			Outcome:          last.Outcome,
			ParentTaskID:     pid,
			Level:            lvl,
			Round:            len(rounds),
			Rounds:           len(rounds),
			ParentUnrecorded: pid == nil,
			Children:         []*TaskTreeNode{},
		}
		nodes = append(nodes, rep)
		byExecID[rep.ID] = rep
		for idx, r := range rounds {
			canonicalByExec[r.ID] = rep
			if opts.AllRounds && idx < len(rounds)-1 {
				hist := &TaskTreeNode{
					ID:               r.ID,
					TaskID:           fam,
					Name:             r.Name,
					CLI:              r.CLI,
					Role:             r.Role,
					Model:            r.Model,
					Autonomy:         r.Autonomy,
					Run:              r.Run,
					Team:             r.Team,
					Status:           r.Status,
					Outcome:          r.Outcome,
					ParentTaskID:     taskCloneStringPtr(r.ParentTaskID),
					Level:            taskCloneIntPtr(r.Level),
					Round:            idx + 1,
					Rounds:           len(rounds),
					History:          true,
					ParentUnrecorded: r.ParentTaskID == nil,
					Children:         []*TaskTreeNode{},
				}
				rep.Children = append(rep.Children, hist)
				byExecID[hist.ID] = hist
			}
		}
	}

	// Link representative nodes to their parent representative node.
	var roots []*TaskTreeNode
	for _, node := range nodes {
		if node.ParentTaskID == nil || *node.ParentTaskID == "" {
			roots = append(roots, node)
			continue
		}
		parent := canonicalByExec[*node.ParentTaskID]
		if parent == nil || parent == node {
			roots = append(roots, node)
			continue
		}
		parent.Children = append(parent.Children, node)
	}

	// Break any corrupted parent cycles so every node remains reachable.
	visited := map[*TaskTreeNode]bool{}
	var mark func(*TaskTreeNode)
	mark = func(n *TaskTreeNode) {
		if visited[n] {
			return
		}
		visited[n] = true
		kept := n.Children[:0]
		for _, c := range n.Children {
			if !visited[c] {
				kept = append(kept, c)
				mark(c)
			}
		}
		n.Children = kept
	}
	for _, r := range roots {
		mark(r)
	}
	for _, n := range nodes {
		if !visited[n] {
			n.ParentUnrecorded = true
			roots = append(roots, n)
			mark(n)
		}
	}

	if rootID := strings.TrimSpace(opts.RootID); rootID != "" {
		target := byExecID[rootID]
		if target == nil {
			target = canonicalByExec[rootID]
		}
		if target == nil {
			return nil, TaskTreeRollup{}, fmt.Errorf("任务不存在：%s (%w)", rootID, os.ErrNotExist)
		}
		roots = []*TaskTreeNode{target}
	} else if parentID := strings.TrimSpace(opts.ParentID); parentID != "" {
		if strings.EqualFold(parentID, "lead") || strings.EqualFold(parentID, "l0") {
			leadRoots := make([]*TaskTreeNode, 0, len(roots))
			for _, r := range roots {
				if r.ParentTaskID != nil && *r.ParentTaskID == "" {
					leadRoots = append(leadRoots, r)
				}
			}
			roots = leadRoots
		} else {
			target := canonicalByExec[parentID]
			if target == nil {
				target = byExecID[parentID]
			}
			if target == nil {
				return nil, TaskTreeRollup{}, fmt.Errorf("父任务不存在：%s (%w)", parentID, os.ErrNotExist)
			}
			direct := make([]*TaskTreeNode, 0, len(target.Children))
			for _, c := range target.Children {
				if !c.History {
					direct = append(direct, c)
				}
			}
			roots = direct
		}
	}

	byTaskMeta := make(map[string]TaskMeta, len(filtered))
	for _, t := range filtered {
		byTaskMeta[t.ID] = t
	}

	var rollup func(n *TaskTreeNode, depth int) (TaskTreeRollup, bool)
	rollup = func(n *TaskTreeNode, depth int) (TaskTreeRollup, bool) {
		n.TreeDepth = depth
		var selfAndSub TaskTreeRollup
		if !n.History {
			classifyTreeRollupSelf(byTaskMeta[n.ID], true, &selfAndSub)
		}
		var sub TaskTreeRollup
		keptChildren := n.Children[:0]
		for _, c := range n.Children {
			childTotal, keepChild := rollup(c, depth+1)
			if !c.History {
				addTreeRollup(&sub, childTotal)
				addTreeRollup(&selfAndSub, childTotal)
			}
			if keepChild {
				keptChildren = append(keptChildren, c)
			}
		}
		n.Children = keptChildren
		n.Subtree = sub
		if !opts.ActiveOnly {
			return selfAndSub, true
		}
		tm := byTaskMeta[n.ID]
		selfActive := !n.History && (!tm.Ended() || checkQueued(tm.Check) || tm.AutoPending || (tm.Status == TaskDone && tm.Outcome == OutcomeBlocked && TaskAsk(tm) != ""))
		return selfAndSub, selfActive || len(n.Children) > 0
	}

	var totalRollup TaskTreeRollup
	keptRoots := roots[:0]
	for _, r := range roots {
		sub, keep := rollup(r, 1)
		addTreeRollup(&totalRollup, sub)
		if keep {
			keptRoots = append(keptRoots, r)
		}
	}
	return keptRoots, totalRollup, nil
}
