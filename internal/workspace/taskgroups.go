package workspace

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"

	"loom/internal/discover"
	"loom/internal/statefile"
)

// taskGroups is the user's 「归入任务」 (FT105-01): per Project, worktree
// root path → task name; it overrides the automatic grouping. It lives in
// task-groups.json next to workspaces.json, so the A2 workspaces format
// stays as it is and an older build that does not know this file cannot
// drop it when it rewrites workspaces.json.
type taskGroups map[string]map[string]string

type taskGroupsFile struct {
	Version  int        `json:"version"`
	Projects taskGroups `json:"projects"`
}

var taskGroupsKind = statefile.Register(statefile.Kind{
	Text: statefile.NoText,
	Name: "task-groups", Class: "workspaces", Label: "任务手动归组",
	Root: statefile.ConfigRoot, Glob: "task-groups.json", Current: 1, Legacy: 1,
})

func (s *Store) taskGroupsPath() string {
	return filepath.Join(filepath.Dir(s.path), "task-groups.json")
}

func (s *Store) loadTaskGroups(mode workspaceLoadMode) (taskGroups, error) {
	path := s.taskGroupsPath()
	stamp, statErr := statFileStamp(path)
	if statErr == nil && s.tgCache.valid && s.tgCache.stamp == stamp && (!stamp.exists || stamp.mode.IsRegular()) {
		return s.tgCache.groups, nil
	}
	s.tgCache = tgFileCache{}
	k := taskGroupsKind
	load := k.LoadReadOnly
	if mode == workspaceWriteLocked {
		load = k.Load
	}
	doc, err := load(path)
	var f taskGroupsFile
	var decodeErr error
	if err == nil && doc.Data != nil {
		decodeErr = json.Unmarshal(doc.Data, &f)
	}
	if mode == workspaceQuery && (err != nil || doc.Warning != nil || decodeErr != nil) {
		lock, lockErr := s.lockWorkspaceRecovery()
		if lockErr != nil {
			return nil, lockErr
		}
		if lock == nil {
			return s.loadTaskGroups(workspaceReadOnly)
		}
		defer lock.Close()
		return s.loadTaskGroups(workspaceWriteLocked)
	}
	if err != nil {
		return taskGroups{}, err
	}
	if doc.Data == nil {
		if statErr == nil && !stamp.exists && doc.Warning == nil {
			if after, err := statFileStamp(path); err == nil && after == stamp {
				s.tgCache = tgFileCache{valid: true, stamp: stamp, groups: taskGroups{}}
			}
		}
		return taskGroups{}, nil
	}
	if decodeErr != nil {
		if mode == workspaceReadOnly {
			return nil, decodeErr
		}
		if _, err := k.Reject(path, doc, decodeErr); err != nil {
			return nil, err
		}
		return taskGroups{}, nil
	}
	if f.Projects == nil {
		f.Projects = taskGroups{}
	}
	if statErr == nil && stamp.exists && stamp.mode.IsRegular() && doc.From == k.Current && !doc.ReadOnly && doc.Warning == nil {
		if after, err := statFileStamp(path); err == nil && after == stamp {
			s.tgCache = tgFileCache{valid: true, stamp: stamp, groups: cloneTaskGroups(f.Projects)}
		}
	}
	return f.Projects, nil
}

// SetTaskOf puts the worktree root path of the Workspace's Project into
// task name (「归入任务」); an empty name returns it to the automatic
// grouping. The root must be a worktree the Workspace shows, and a name must
// be a task-name a directory can have. Nothing on disk besides
// task-groups.json changes: no directory, no branch.
func (s *Store) SetTaskOf(id, path, name string) (Workspace, error) {
	name = strings.TrimSpace(name)
	if name != "" && (name != TaskDir(name) || strings.HasPrefix(name, ".") || len(name) > 200) {
		return Workspace{}, fmt.Errorf("%w：任务名 %q 不能用作目录名", ErrInvalid, name)
	}
	f, unlock, err := s.beginUpdate()
	if err != nil {
		return Workspace{}, err
	}
	defer unlock()
	if f.taskOfErr != nil {
		return Workspace{}, fmt.Errorf("读取任务手动归组失败，未修改：%w", f.taskOfErr)
	}
	for i := range f.Workspaces {
		rec := &f.Workspaces[i]
		if rec.ID != id {
			continue
		}
		w, err := f.workspace(*rec)
		if err != nil {
			return Workspace{}, err
		}
		known, shown := false, map[string]bool{}
		for _, r := range w.Roots {
			shown[r.Path] = true
			if r.Path == path && r.Kind == discover.KindWorktree {
				known = true
			}
		}
		if !known {
			return Workspace{}, fmt.Errorf("%w：%s 不是这个工作区的 worktree", ErrForbidden, path)
		}
		groups := f.taskOf
		if groups == nil {
			groups = taskGroups{}
		}
		m := groups[w.ProjectID]
		if m == nil {
			m = map[string]string{}
		}
		if name == "" {
			delete(m, path)
		} else {
			m[path] = name
		}
		for p := range m {
			if !shown[p] { // a worktree that is gone
				delete(m, p)
			}
		}
		if len(m) == 0 {
			delete(groups, w.ProjectID)
		} else {
			groups[w.ProjectID] = m
		}
		if err := taskGroupsKind.Write(s.taskGroupsPath(), taskGroupsFile{Version: taskGroupsKind.Current, Projects: groups}); err != nil {
			return Workspace{}, err
		}
		s.tgCache = tgFileCache{}
		f.taskOf = groups
		return f.workspace(*rec)
	}
	return Workspace{}, ErrNotFound
}
