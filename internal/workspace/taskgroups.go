package workspace

import (
	"encoding/json"
	"fmt"
	"maps"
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
	if statErr == nil && !stamp.exists {
		s.tgCache = tgFileCache{valid: true, stamp: stamp, groups: taskGroups{}}
		return s.tgCache.groups, nil
	}
	k := taskGroupsKind
	doc, err := mode.load(k, path)
	var f taskGroupsFile
	var decodeErr error
	if err == nil && doc.Data != nil {
		decodeErr = json.Unmarshal(doc.Data, &f)
	}
	if (err != nil || decodeErr != nil) && mode.canRecover(doc, err) {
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
			s.tgCache = tgFileCache{valid: true, stamp: stamp, groups: f.Projects}
		}
	}
	return f.Projects, nil
}

// Task edits and root removal depend on the exact assignments. Don't
// substitute automatic groups or quarantine a failed read during an edit.
func (s *Store) beginTaskUpdate() (file, func(), error) {
	f, unlock, err := s.beginUpdate()
	if err != nil || len(f.Projects) == 0 {
		return f, unlock, err
	}
	f.taskOf, err = s.loadTaskGroups(workspaceReadOnly)
	if err != nil {
		unlock()
		return file{}, nil, fmt.Errorf("读取任务手动归组失败，未修改：%w", err)
	}
	return f, unlock, nil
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
	f, unlock, err := s.beginTaskUpdate()
	if err != nil {
		return Workspace{}, err
	}
	defer unlock()
	for i := range f.Workspaces {
		rec := &f.Workspaces[i]
		if rec.ID != id {
			continue
		}
		w, err := f.workspace(*rec)
		if err != nil {
			return Workspace{}, err
		}
		known := false
		for _, r := range w.Roots {
			if r.Path == path && r.Kind == discover.KindWorktree {
				known = true
				break
			}
		}
		if !known {
			return Workspace{}, fmt.Errorf("%w：%s 不是这个工作区的 worktree", ErrForbidden, path)
		}
		// The view already owns a copy of this project's assignments. Other
		// projects remain unchanged and can share their cached maps.
		groups := maps.Clone(f.taskOf)
		m := w.TaskOf
		if m == nil {
			m = map[string]string{}
		}
		if name == "" {
			delete(m, path)
		} else {
			m[path] = name
		}
		// A cold Store may not have discovered another Store's linked
		// worktrees yet. Only the requested path can change here.
		if len(m) == 0 {
			delete(groups, w.ProjectID)
		} else {
			groups[w.ProjectID] = m
		}
		if err := s.replace(taskGroupsKind, s.taskGroupsPath(), taskGroupsFile{Version: taskGroupsKind.Current, Projects: groups}); err != nil {
			return Workspace{}, err
		}
		s.tgCache = tgFileCache{}
		w.TaskOf = groups[w.ProjectID]
		return w, nil
	}
	return Workspace{}, ErrNotFound
}
