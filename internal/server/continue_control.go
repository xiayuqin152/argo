package server

// `loomd agent continue --cancel <run>` (docs/api.md v1.45). The CLI talks to
// the running daemon over the private control socket, the same way
// `loomd agent fork` does.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/control"
)

// continueControlParams is what the CLI sends. Run is explicit: unlike
// `agent fork`, the target is usually another Agent's run.
type continueControlParams struct {
	Run    string `json:"run"`
	Action string `json:"action"` // cancel
}

// RegisterContinueControl adds agent.continue to the control socket.
func (s *Server) RegisterContinueControl(c *control.Server) {
	c.Handle("agent.continue", s.handleContinueControl)
}

func (s *Server) handleContinueControl(ctx context.Context, req control.Request) (any, error) {
	var p continueControlParams
	if len(req.Params) > 0 {
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return nil, &control.Error{Msg: "参数无效：" + err.Error(), Code: control.CodeUsage}
		}
	}
	if p.Run == "" {
		return nil, &control.Error{Msg: "需要 run", Code: control.CodeUsage}
	}
	if p.Action != "cancel" {
		return nil, &control.Error{Msg: "action 只能是 cancel", Code: control.CodeUsage}
	}
	// Enforce WriteOwnWS parity with POST /api/agents/{run}/continue/cancel
	// for Agent callers while preserving plain user terminals and unbound shells.
	isAgent := req.Run != "" || req.TaskRun != "" || req.Agent
	var callerWS string
	if isAgent {
		if req.Run != "" || req.Terminal != "" || req.TaskRun != "" {
			ws, err := s.CallerWorkspace(ctx, control.Caller{Run: req.Run, Terminal: req.Terminal, TaskRun: req.TaskRun}, "")
			if err != nil {
				return nil, &control.Error{Msg: err.Error(), Code: control.CodeFailed}
			}
			callerWS = ws
		}
	} else if req.Terminal == "" && req.Task == "" && s.WS != nil && req.Peer > 0 {
		if ext := s.externalPeer(req.Peer); ext != nil {
			isAgent = true
			callerWS = ext.Workspace
		} else if _, ok := providers.PeerDescendsFromAgentCLI(req.Peer); ok {
			isAgent = true
		}
	}
	if isAgent {
		if callerWS == "" {
			return nil, &control.Error{Msg: "Agent 调用方没有可信的工作区绑定", Code: control.CodeFailed}
		}
		m, err := store.Manifest(p.Run)
		if err != nil {
			return nil, &control.Error{Msg: err.Error(), Code: continueControlCode(err)}
		}
		if m.WorkspaceID == "" {
			return nil, &control.Error{Msg: "目标 Agent 没有工作区", Code: control.CodeFailed}
		}
		if m.WorkspaceID != callerWS {
			return nil, &control.Error{Msg: fmt.Sprintf("目标工作区 %s 不属于调用方工作区 %s", m.WorkspaceID, callerWS), Code: control.CodeFailed}
		}
		info, err := s.agentViewTerminal(p.Run)
		if err != nil {
			return nil, &control.Error{Msg: err.Error(), Code: continueControlCode(err)}
		}
		if info.WS != "" && info.WS != callerWS {
			return nil, &control.Error{Msg: fmt.Sprintf("目标工作区 %s 不属于调用方工作区 %s", info.WS, callerWS), Code: control.CodeFailed}
		}
	}
	if _, err := s.cancelContinue(p.Run); err != nil {
		return nil, &control.Error{Msg: err.Error(), Code: continueControlCode(err)}
	}
	info, err := s.agentViewTerminal(p.Run)
	if err != nil {
		return nil, &control.Error{Msg: err.Error(), Code: continueControlCode(err)}
	}
	if _, err := s.agents.team(p.Run, info.ID); err != nil {
		return nil, &control.Error{Msg: err.Error(), Code: continueControlCode(err)}
	}
	cv, err := s.continues.view(p.Run)
	if err != nil {
		return nil, &control.Error{Msg: err.Error(), Code: control.CodeFailed}
	}
	return map[string]any{
		"run": p.Run, "action": p.Action,
		"status": map[string]string{"plan": cv.Plan.Status},
	}, nil
}

func continueControlCode(err error) int {
	if errors.Is(err, errInvalid) {
		return control.CodeUsage
	}
	return control.CodeFailed
}
