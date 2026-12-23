package workspace

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"loom/internal/discover"
	"loom/internal/gitx"
)

// RepoRoots maps repository ids to the workspace's repository checkouts
// (kind main or repo). An id is a root's repo name ("a", "flat/svc") or its
// absolute path; a name that two roots share must be given as a path.
// Unknown names are ErrInvalid, paths outside the workspace ErrForbidden.
// The result keeps the request order without duplicates.
func (w Workspace) RepoRoots(ids []string) ([]Root, error) {
	var out []Root
	seen := map[string]bool{}
	for _, id := range ids {
		var match []Root
		abs := filepath.IsAbs(id)
		if abs {
			id = filepath.Clean(id)
		}
		for _, r := range w.Roots {
			if r.Kind != discover.KindMain && r.Kind != discover.KindRepo {
				continue
			}
			if (abs && r.Path == id) || (!abs && (r.Repo == id || r.Name == id)) {
				match = append(match, r)
			}
		}
		switch {
		case len(match) == 0 && abs:
			return nil, fmt.Errorf("%w：%s 不是该工作区的仓库", ErrForbidden, id)
		case len(match) == 0:
			return nil, fmt.Errorf("%w：工作区里没有仓库 %q", ErrInvalid, id)
		case len(match) > 1:
			return nil, fmt.Errorf("%w：有多个仓库叫 %q，请用路径指定", ErrInvalid, id)
		}
		if !seen[match[0].Path] {
			seen[match[0].Path] = true
			out = append(out, match[0])
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%w：至少选择一个仓库", ErrInvalid)
	}
	return out, nil
}

// TaskRoots are the worktree roots of task name (the grouping of Tasks), in
// workspace order.
func (w Workspace) TaskRoots(name string) []Root {
	names := taskNames(w.Roots, w.TaskOf, w.HiddenTasks)
	var out []Root
	for _, r := range w.Roots {
		if n, ok := names[r.Path]; ok && n == name {
			out = append(out, r)
		}
	}
	return out
}

// TaskOfRoot is the task the worktree root at path belongs to, "" if none.
func (w Workspace) TaskOfRoot(path string) string {
	return taskNames(w.Roots, w.TaskOf, w.HiddenTasks)[path]
}

// TaskRetired changes navigation and task mutations, never context authorization.
func (w Workspace) TaskRetired(name string) bool { return slices.Contains(w.HiddenTasks, name) }

// FinishTask appends only explicitly created worktrees to the owning Project
// and to the focus of the Workspace that created them. req, when not nil,
// is the new task's requirement (FT39-01).
// Task handlers serialize Git operations; the Store rechecks under its own lock.
// nonce (create only, may be empty) is stored as the task's (BG251-01).
func (s *Store) FinishTask(id, name string, roots []Root, create bool, req *Requirement, nonce string) (Workspace, error) {
	return s.mutateTask(id, func(p *Project, w *Workspace) error {
		if w.TaskRetired(name) || (!create && len(w.TaskRoots(name)) == 0) {
			return ErrNotFound
		}
		// A new task conflicts with saved directories only: the worktrees just
		// created may already show as linked worktrees of their repositories
		// (D65), and a same-named worktree in another repository is not this
		// request's task.
		if create && len(Workspace{Roots: p.Roots, TaskOf: w.TaskOf, HiddenTasks: p.HiddenTasks}.TaskRoots(name)) > 0 {
			return ErrConflict
		}
		seen := map[string]bool{}
		for _, r := range p.Roots {
			seen[r.Path] = true
		}
		for _, r := range roots {
			if !seen[r.Path] {
				p.Roots = append(p.Roots, r)
				seen[r.Path] = true
			}
			// The requesting Workspace shows what it created, a new task or a
			// repository added to one; the sidebar lists only focused roots.
			if !slices.Contains(w.Focus, r.Path) {
				w.Focus = append(w.Focus, r.Path)
			}
		}
		if req != nil {
			setRequirement(p, name, *req)
		}
		if create && nonce != "" {
			if p.TaskNonces == nil {
				p.TaskNonces = map[string]string{}
			}
			p.TaskNonces[name] = nonce
		}
		w.Updated = time.Now().UTC()
		return nil
	})
}

// Requirement is what a task was made for (FT39-01): free text and/or one
// link (a Feishu doc, a Tracker item, a PRD), exactly as the user gave them.
type Requirement struct {
	Text string `json:"text,omitempty"`
	URL  string `json:"url,omitempty"`
}

// Limits of a requirement.
const (
	maxRequirementText = 4000 // runes
	maxRequirementURL  = 2000 // bytes
)

// CleanRequirement trims a requirement and checks it: text without control
// characters other than newline and tab, at most maxRequirementText runes;
// url an absolute http(s) URL with a host. Both empty is a valid (cleared)
// requirement.
func CleanRequirement(r Requirement) (Requirement, error) {
	r.Text = strings.TrimSpace(strings.ReplaceAll(r.Text, "\r\n", "\n"))
	r.URL = strings.TrimSpace(r.URL)
	if utf8.RuneCountInString(r.Text) > maxRequirementText {
		return r, fmt.Errorf("%w：需求文字最多 %d 个字", ErrInvalid, maxRequirementText)
	}
	for _, c := range r.Text {
		if unicode.IsControl(c) && c != '\n' && c != '\t' {
			return r, fmt.Errorf("%w：需求文字里有控制字符", ErrInvalid)
		}
	}
	if r.URL != "" {
		var err error
		if r.URL, err = cleanHTTPURL(r.URL, "需求链接", maxRequirementURL); err != nil {
			return r, err
		}
	}
	return r, nil
}

func setRequirement(p *Project, name string, req Requirement) {
	if req == (Requirement{}) {
		delete(p.TaskRequirements, name)
		return
	}
	if p.TaskRequirements == nil {
		p.TaskRequirements = map[string]Requirement{}
	}
	p.TaskRequirements[name] = req
}

// SetTaskRequirement replaces (or, when empty, clears) the requirement of
// an existing task, retired or not (FT39-01).
func (s *Store) SetTaskRequirement(id, name string, req Requirement) (Workspace, error) {
	return s.mutateTask(id, func(p *Project, w *Workspace) error {
		if len(w.TaskRoots(name)) == 0 {
			return ErrNotFound
		}
		setRequirement(p, name, req)
		return nil
	})
}

// RetireTask hides the project-wide group but preserves roots and task metadata.
func (s *Store) RetireTask(id, name string) (Workspace, error) {
	return s.mutateTask(id, func(p *Project, w *Workspace) error {
		if w.TaskRetired(name) || len(w.TaskRoots(name)) == 0 {
			return ErrNotFound
		}
		p.HiddenTasks = append(p.HiddenTasks, name)
		return nil
	})
}

// UnretireTask shows a retired task again (FT46-04): its name leaves
// HiddenTasks; the global used-name list keeps it (it is the same task).
// missing lists the task's worktree directories that are gone from disk.
func (s *Store) UnretireTask(id, name string) (saved Workspace, missing []string, err error) {
	saved, err = s.mutateTask(id, func(p *Project, w *Workspace) error {
		if !w.TaskRetired(name) || len(w.TaskRoots(name)) == 0 {
			return ErrNotFound
		}
		p.HiddenTasks = slices.DeleteFunc(p.HiddenTasks, func(n string) bool { return n == name })
		for _, r := range w.TaskRoots(name) {
			if _, statErr := os.Stat(r.Path); errors.Is(statErr, os.ErrNotExist) {
				missing = append(missing, r.Path)
			}
		}
		return nil
	})
	return saved, missing, err
}

func (s *Store) mutateTask(id string, change func(*Project, *Workspace) error) (Workspace, error) {
	f, unlock, err := s.beginTaskUpdate()
	if err != nil {
		return Workspace{}, err
	}
	defer unlock()
	for j := range f.Workspaces {
		record := &f.Workspaces[j]
		if record.ID != id {
			continue
		}
		w, err := f.workspace(*record)
		if err != nil {
			return Workspace{}, err
		}
		for i := range f.Projects {
			p := &f.Projects[i]
			if p.ID != record.ProjectID {
				continue
			}
			saved := len(p.Roots)
			if err := change(p, &w); err != nil {
				return Workspace{}, err
			}
			record.Focus, record.Updated = w.Focus, w.Updated
			if err := s.write(f); err != nil {
				return Workspace{}, err
			}
			// Only FinishTask can append roots. Metadata-only edits can
			// reuse the checked workspace membership from this transaction.
			if len(p.Roots) != saved {
				return f.workspace(*record)
			}
			return workspaceFromProject(*record, *p, f.taskOf[p.ID], w.Roots), nil
		}
	}
	return Workspace{}, ErrNotFound
}

// Change limits of the delete-task summary (docs/reference/BORROW.md #8).
const (
	changesTimeout  = 2500 * time.Millisecond
	changesListed   = 20
	changesParallel = 8
)

// WorktreeChanges summarises the uncommitted work of one worktree.
type WorktreeChanges struct {
	Name   string `json:"name"`
	Root   string `json:"root"`
	Repo   string `json:"repo"`
	Branch string `json:"branch"`
	Ahead  int    `json:"ahead"`
	Behind int    `json:"behind"`
	// FT39-02: commits not on any remote-tracking branch (ahead when there is
	// an upstream; -1 when the repository has no remote refs), and commits
	// since the task's recorded start (WF-10; -1 without a record).
	Unpushed  int               `json:"unpushed"`
	BaseAhead int               `json:"baseAhead"`
	Count     int               `json:"count"`     // changed paths, at most gitx.StatusLimit
	Truncated bool              `json:"truncated"` // more than Count
	Files     []gitx.FileStatus `json:"files"`     // the first changesListed of them
	Error     string            `json:"error,omitempty"`
}

// Changes reads git status (read-only, no optional locks, 2.5 s each) of
// every root.
func Changes(ctx context.Context, roots []Root) []WorktreeChanges {
	out := make([]WorktreeChanges, len(roots))
	var wg sync.WaitGroup
	sem := make(chan struct{}, changesParallel)
	for i, r := range roots {
		wg.Add(1)
		go func(i int, r Root) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			name := r.Name
			if r.Worktree != "" {
				name = strings.TrimSuffix(name, " · "+r.Worktree)
			}
			c := WorktreeChanges{Name: name, Root: r.Path, Repo: r.Repo, Files: []gitx.FileStatus{}}
			ctx, cancel := context.WithTimeout(ctx, changesTimeout)
			defer cancel()
			st, truncated, err := gitx.ReadStatusLimit(ctx, r.Path, gitx.StatusLimit)
			if err != nil {
				c.Error = fmt.Sprintf("读取 git 状态失败：%v", err)
				out[i] = c
				return
			}
			c.Branch, c.Ahead, c.Behind = st.Branch, st.Ahead, st.Behind
			c.Unpushed, c.BaseAhead = st.Ahead, -1
			if st.Upstream == "" && st.Branch != "" {
				if n, ok := gitx.Unpushed(ctx, r.Path); ok {
					c.Unpushed = n
				} else {
					c.Unpushed = -1 // no remote-tracking refs: nothing to compare with
				}
			}
			if base := gitx.BranchBase(ctx, r.Path, st.Branch); base != "" {
				if out, err := gitx.Run(ctx, r.Path, nil, "rev-list", "--count", base+"..HEAD"); err == nil {
					if n, err := strconv.Atoi(strings.TrimSpace(string(out))); err == nil {
						c.BaseAhead = n
					}
				}
			}
			c.Count, c.Truncated = len(st.Files), truncated
			c.Files = st.Files[:min(len(st.Files), changesListed)]
			out[i] = c
		}(i, r)
	}
	wg.Wait()
	return out
}
