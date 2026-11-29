package server

// `loomd agent continue --cancel <run>` (docs/api.md v1.45). The CLI talks to
// the running daemon over the private control socket, the same way
// `loomd agent fork` does.

import (
	"context"
	"encoding/json"
	"errors"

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
	c.Handle("agent.continue", func(ctx context.Context, req control.Request) (any, error) {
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
	})
}

func continueControlCode(err error) int {
	if errors.Is(err, errInvalid) {
		return control.CodeUsage
	}
	return control.CodeFailed
}
