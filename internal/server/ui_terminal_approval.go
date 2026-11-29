package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"

	"loom/internal/argocli"
	"loom/internal/control"
	"loom/internal/uibus"
)

// ApproveUITerminal converts an authenticated Agent's validated UI new/split
// into the same immutable POST request used by ordinary terminal creation.
// Its 202 receipt is returned without dispatching an event or creating a PTY.
func (s *Server) ApproveUITerminal(ctx context.Context, req control.Request, ev uibus.Event) (any, error) {
	caller, err := s.resolveCLICaller(ctx, req, false)
	if err != nil {
		return nil, err
	}
	if ev.WS != "" && ev.WS != caller.Workspace {
		return nil, &control.Error{Msg: "目标终端不在调用方工作区", Code: control.CodeFailed}
	}
	body := terminalRequest{WS: caller.Workspace}
	switch ev.Op {
	case "terminal.new":
		body.UI, body.CWD, body.Title, body.Focus = true, ev.Cwd, ev.Title, ev.Focus
	case "terminal.split":
		body.SourceTerminal, body.SplitDirection = ev.TargetTerminal, ev.Direction
	default:
		return nil, &control.Error{Msg: "不支持的终端创建动作", Code: control.CodeUsage}
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	s.Handler()
	response, err := s.cliRequest(ctx, s.apiMux, argocli.Request{Method: "POST", Path: "/api/terminals", Body: raw}, caller)
	if err != nil {
		return nil, err
	}
	if response.Status != http.StatusAccepted {
		var failure struct{ Error string }
		if err := json.Unmarshal(response.Body, &failure); err != nil {
			return nil, err
		}
		return nil, &control.Error{Msg: fmt.Sprintf("终端创建审批失败（HTTP %d）：%s", response.Status, failure.Error), Code: control.CodeFailed}
	}
	return response.Body, nil
}
