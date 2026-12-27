package server

import (
	"context"
	"encoding/json"
	"errors"

	"loom/internal/agent/providers"
	"loom/internal/control"
	"loom/internal/workspace"
)

// task.stuck (FT129-02): the 卡住检测 of running background tasks for
// `loomd task status/list/wait`. Read-only: it parses each task's own
// transcript (incrementally, between calls) and converges nothing.

type taskStuckParams struct {
	IDs []string `json:"ids"`
}

// maxStuckIDs bounds one request.
const maxStuckIDs = 64

type taskStuckScope struct {
	unrestricted bool
	locations    []taskLocations
	taskID       string // standalone task outside all workspaces
}

func (sc *taskStuckScope) allows(id string) bool {
	if sc.unrestricted {
		return true
	}
	meta, err := providers.ReadTaskReadOnly(id)
	if err != nil {
		return false
	}
	if len(sc.locations) > 0 {
		for i := range sc.locations {
			if sc.locations[i].includes(&meta) {
				return true
			}
		}
		return false
	}
	if sc.taskID != "" {
		return id == sc.taskID || (meta.ParentTaskID != nil && *meta.ParentTaskID == sc.taskID)
	}
	return false
}

func (s *Server) workspaceTaskLocations(wsID string) (taskLocations, error) {
	ws, siblings, err := s.WS.TaskRootsReadOnly(wsID)
	if err != nil {
		return taskLocations{}, err
	}
	locations := s.tasks.locations(ws)
	locations.siblings = siblings
	return locations, nil
}

func (s *Server) standaloneTaskStuckScope(taskID string) (taskStuckScope, error) {
	callerMeta, err := providers.ReadTaskReadOnly(taskID)
	if err != nil {
		return taskStuckScope{}, &control.Error{Msg: err.Error(), Code: control.CodeFailed}
	}
	if callerMeta.Run != "" {
		wsID, err := s.reportCallerWorkspace("", "", callerMeta.Run)
		if err != nil {
			return taskStuckScope{}, &control.Error{Msg: err.Error(), Code: control.CodeFailed}
		}
		if s.WS == nil {
			return taskStuckScope{}, &control.Error{Msg: "Agent 调用方没有可信的工作区绑定", Code: control.CodeFailed}
		}
		loc, err := s.workspaceTaskLocations(wsID)
		if err != nil {
			return taskStuckScope{}, &control.Error{Msg: err.Error(), Code: control.CodeFailed}
		}
		return taskStuckScope{locations: []taskLocations{loc}}, nil
	}
	if callerMeta.WorkspaceID != "" {
		if s.WS == nil {
			return taskStuckScope{}, &control.Error{Msg: "Agent 调用方没有可信的工作区绑定", Code: control.CodeFailed}
		}
		loc, err := s.workspaceTaskLocations(callerMeta.WorkspaceID)
		if err != nil {
			return taskStuckScope{}, &control.Error{Msg: err.Error(), Code: control.CodeFailed}
		}
		return taskStuckScope{locations: []taskLocations{loc}}, nil
	}
	if s.WS != nil {
		list, _, err := s.WS.ListReadOnlyWithRevision()
		if err != nil {
			return taskStuckScope{}, &control.Error{Msg: err.Error(), Code: control.CodeFailed}
		}
		var matched []taskLocations
		for _, w := range list {
			loc, err := s.workspaceTaskLocations(w.ID)
			if err != nil {
				if errors.Is(err, workspace.ErrNotFound) {
					continue
				}
				return taskStuckScope{}, &control.Error{Msg: err.Error(), Code: control.CodeFailed}
			}
			if loc.includes(&callerMeta) {
				matched = append(matched, loc)
			}
		}
		if len(matched) > 0 {
			return taskStuckScope{locations: matched}, nil
		}
	}
	// Standalone task outside all workspaces: allow only itself and direct children.
	return taskStuckScope{taskID: taskID}, nil
}

func (s *Server) resolveTaskStuckScope(req control.Request) (taskStuckScope, error) {
	isAgent := req.Agent || req.Run != "" || req.TaskRun != "" || req.Task != ""
	var wsID string
	if isAgent {
		switch {
		case req.TaskRun != "" || req.Run != "" || req.Terminal != "":
			ws, err := s.reportCallerWorkspace(req.Run, req.Terminal, req.TaskRun)
			if err != nil {
				return taskStuckScope{}, &control.Error{Msg: err.Error(), Code: control.CodeFailed}
			}
			wsID = ws
		case req.Task != "":
			return s.standaloneTaskStuckScope(req.Task)
		default:
			return taskStuckScope{}, &control.Error{Msg: "Agent 调用方没有可信的工作区绑定", Code: control.CodeFailed}
		}
	} else if req.Terminal == "" && req.Task == "" && s.WS != nil && req.Peer > 0 {
		if ext := s.externalPeer(req.Peer); ext != nil {
			isAgent = true
			wsID = ext.Workspace
		} else if _, ok := providers.PeerDescendsFromAgentCLI(req.Peer); ok {
			isAgent = true
		}
	}
	if !isAgent {
		return taskStuckScope{unrestricted: true}, nil
	}
	if wsID == "" || s.WS == nil {
		return taskStuckScope{}, &control.Error{Msg: "Agent 调用方没有可信的工作区绑定", Code: control.CodeFailed}
	}
	loc, err := s.workspaceTaskLocations(wsID)
	if err != nil {
		return taskStuckScope{}, &control.Error{Msg: err.Error(), Code: control.CodeFailed}
	}
	return taskStuckScope{locations: []taskLocations{loc}}, nil
}

// RegisterTaskStuckControl adds task.stuck to the control socket.
func (s *Server) RegisterTaskStuckControl(c *control.Server) {
	c.Handle("task.stuck", s.handleTaskStuckControl)
}

func (s *Server) handleTaskStuckControl(ctx context.Context, req control.Request) (any, error) {
	var p taskStuckParams
	if err := json.Unmarshal(req.Params, &p); err != nil || len(p.IDs) > maxStuckIDs {
		return nil, &control.Error{Msg: "参数无效：需要最多 64 个任务 id", Code: control.CodeUsage}
	}
	scope, err := s.resolveTaskStuckScope(req)
	if err != nil {
		return nil, err
	}
	out := map[string]*providers.TaskStuck{}
	for _, id := range p.IDs {
		if !scope.allows(id) {
			continue
		}
		if st, err := s.taskAgents.Stuck(id); err == nil && st != nil {
			out[id] = st
		}
	}
	return map[string]any{"stuck": out}, nil
}
