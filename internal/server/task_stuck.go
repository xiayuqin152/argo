package server

import (
	"context"
	"encoding/json"

	"loom/internal/agent/providers"
	"loom/internal/control"
)

// task.stuck (FT129-02): the 卡住检测 of running background tasks for
// `loomd task status/list/wait`. Read-only: it parses each task's own
// transcript (incrementally, between calls) and converges nothing.

type taskStuckParams struct {
	IDs []string `json:"ids"`
}

// maxStuckIDs bounds one request.
const maxStuckIDs = 64

// RegisterTaskStuckControl adds task.stuck to the control socket.
func (s *Server) RegisterTaskStuckControl(c *control.Server) {
	c.Handle("task.stuck", func(ctx context.Context, req control.Request) (any, error) {
		var p taskStuckParams
		if err := json.Unmarshal(req.Params, &p); err != nil || len(p.IDs) > maxStuckIDs {
			return nil, &control.Error{Msg: "参数无效：需要最多 64 个任务 id", Code: control.CodeUsage}
		}
		out := map[string]*providers.TaskStuck{}
		for _, id := range p.IDs {
			if st, err := s.taskAgents.Stuck(id); err == nil && st != nil {
				out[id] = st
			}
		}
		return map[string]any{"stuck": out}, nil
	})
}
